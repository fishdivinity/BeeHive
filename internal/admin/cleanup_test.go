package admin

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

type fakeNotifier struct {
	sent []map[string]any
	last string
}

func (f *fakeNotifier) BroadcastToUser(userID string, payload map[string]any) error {
	f.last = userID
	f.sent = append(f.sent, payload)
	return nil
}

type fakeRAG struct {
	status  RAGStatus
	checks  int
	refresh int
}

func (f *fakeRAG) Status(context.Context) (RAGStatus, error) { return f.status, nil }
func (f *fakeRAG) CheckLatest(context.Context) (RAGStatus, error) {
	f.checks++
	return f.status, nil
}

func (f *fakeRAG) Refresh(context.Context) (RAGStatus, error) {
	f.refresh++
	return f.status, nil
}

type adminEnv struct {
	svc    *Service
	st     *store.Store
	cfg    *config.Config
	ring   *loggingring.Ring
	notify *fakeNotifier
	rag    *fakeRAG
	now    time.Time
	root   string
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "test",
		APIPrefix:                 "/api/v1",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		AttachmentStorageDir:      filepath.Join(root, "attachments"),
		BackupStorageDir:          filepath.Join(root, "backups"),
		BackupMaxUploadBytes:      64 << 20,
		DeviceOnlineWindowMinutes: 10,
		EmbeddingModel:            "BAAI/bge-m3",
	}
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir attachments: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(root, "admin.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	env := &adminEnv{
		st: st, cfg: cfg, ring: loggingring.New(100), notify: &fakeNotifier{},
		rag: &fakeRAG{status: RAGStatus{
			Source: "bundled-image", CorpusHash: new("abc"),
			IsLatest: new(true),
		}},
		now: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), root: root,
	}
	svc, err := New(st, cfg, Options{
		Now:  func() time.Time { return env.now },
		Ring: env.ring,
		Hub:  env.notify,
		RAG:  env.rag,
	})
	if err != nil {
		t.Fatalf("admin service: %v", err)
	}
	env.svc = svc
	return env
}

func (e *adminEnv) exec(query string, args ...any) {
	if _, err := e.st.DB().ExecContext(context.Background(), query, args...); err != nil {
		panic(err)
	}
}

func (e *adminEnv) seedUser(id, email string, admin, enabled bool) {
	now := store.FormatTime(e.now)
	e.exec(`INSERT INTO users(id, email, password_hash, is_admin, is_enabled, created_at)
		VALUES (?, ?, 'x', ?, ?, ?)`, id, email, boolToInt(admin), boolToInt(enabled), now)
}

func (e *adminEnv) seedLedger(id, userID, external string) {
	e.exec(`INSERT INTO ledgers(id, user_id, external_id, name, created_at) VALUES (?, ?, ?, 'L', ?)`,
		id, userID, external, store.FormatTime(e.now))
	e.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'owner', ?)`,
		id, userID, store.FormatTime(e.now))
}

func (e *adminEnv) seedTx(ledgerID, syncID, userID string, amount float64, cols map[string]any) {
	set := map[string]any{
		"ledger_id": ledgerID, "sync_id": syncID, "user_id": userID, "tx_type": "expense",
		"amount": amount, "happened_at": store.FormatTime(e.now),
	}
	maps.Copy(set, cols)
	keys := make([]string, 0, len(set))
	vals := make([]any, 0, len(set))
	ph := make([]string, 0, len(set))
	for k, v := range set {
		keys = append(keys, k)
		vals = append(vals, v)
		ph = append(ph, "?")
	}
	e.exec(`INSERT INTO read_tx_projection(`+strings.Join(keys, ",")+`) VALUES (`+strings.Join(ph, ",")+`)`, vals...)
}

// TestScanAllOrphanTypes 构造 10 类孤儿 + category_missing_parent 的 fixture，校验分类/计数/unique_key/total_size。
func TestScanAllOrphanTypes(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")

	// 存在的 account 供 from/to 正常引用
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES ('u1', 'acc-ok', 'OK')`)

	env.seedTx("l1", "tx-cat", "u1", 12.5, map[string]any{"category_sync_id": "cat-missing"})
	env.seedTx("l1", "tx-acc", "u1", 13.5, map[string]any{"account_sync_id": "acc-missing"})
	env.seedTx("l1", "tx-from", "u1", 14.5, map[string]any{"from_account_sync_id": "acc-from-missing", "to_account_sync_id": "acc-ok"})
	env.seedTx("l1", "tx-to", "u1", 15.5, map[string]any{"from_account_sync_id": "acc-ok", "to_account_sync_id": "acc-to-missing"})
	env.seedTx("l1", "tx-ok", "u1", 1, nil)

	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, category_sync_id, amount)
		VALUES ('l1', 'bud-1', 'u1', 'monthly', 'cat-missing', 100)`)

	// category_missing_parent: child 的父分类已删除（change_log 最新事件是 delete 且晚于 source_change_id）
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, parent_name, parent_sync_id, source_change_id)
		VALUES ('u1', 'child-1', 'Child', 'expense', 2, 'Gone', 'gone-parent', 1)`)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (5, 'user', 'u1', NULL, 'u1', 'category', 'gone-parent', 'delete', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.exec(`INSERT INTO seq_counter(name, value) VALUES ('change_log', 5)
		ON CONFLICT(name) DO UPDATE SET value = 5`)

	// sync_change_missing_entity：entity 不存在的 upsert 事件
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (6, 'ledger', 'l1', 'l1', 'u1', 'transaction', 'tx-gone', 'upsert', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))

	// B1 attachment_no_ref（附件无引用）
	attRoot := env.cfg.AttachmentStorageDir
	noRefPath := filepath.Join(attRoot, "u1", "l1", "aa", "orphan.bin")
	if err := os.MkdirAll(filepath.Dir(noRefPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noRefPath, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-noref', 'l1', 'u1', 'sha1', 5, 'orphan.bin', ?, 'transaction', ?)`, noRefPath, store.FormatTime(env.now))

	// 被 tx 引用的附件（不得判为 no_ref）
	refPath := filepath.Join(attRoot, "u1", "l1", "bb", "keep.bin")
	if err := os.MkdirAll(filepath.Dir(refPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-keep', 'l1', 'u1', 'sha2', 4, 'keep.bin', ?, 'transaction', ?)`, refPath, store.FormatTime(env.now))
	env.seedTx("l1", "tx-att", "u1", 2, map[string]any{
		"attachments_json": `[{"cloudFileId":"att-keep"},{"cloudFileId":"att-broken"}]`,
	})

	// B2 attachment_file_missing（附件文件缺失）
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-missing', 'l1', 'u1', 'sha3', 7, 'missing.bin', ?, 'transaction', ?)`,
		filepath.Join(attRoot, "u1", "l1", "cc", "missing.bin"), store.FormatTime(env.now))

	// B3 disk_file_no_row + 顶层 profile-avatars 排除
	diskDir := filepath.Join(attRoot, "u1", "l1", "dd")
	if err := os.MkdirAll(diskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	diskFile := filepath.Join(diskDir, "disk.bin")
	if err := os.WriteFile(diskFile, []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	avatarDir := filepath.Join(attRoot, "profile-avatars", "u1")
	if err := os.MkdirAll(avatarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(avatarDir, "avatar.png"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := env.svc.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	countByType := map[string]int{}
	var attachmentNoRef, diskRecord *OrphanRecord
	for _, list := range [][]OrphanRecord{report.DBOrphans, report.FileOrphans, report.SyncOrphans} {
		for i := range list {
			r := list[i]
			countByType[r.Type]++
			if r.Type == OrphanAttachmentNoRef && r.RowID != nil && *r.RowID == "att-noref" {
				attachmentNoRef = &list[i]
			}
			if r.Type == OrphanDiskFileNoRow && r.FilePath != nil && *r.FilePath == diskFile {
				diskRecord = &list[i]
			}
		}
	}
	want := map[string]int{
		OrphanTxMissingCategory:       1,
		OrphanTxMissingAccount:        1,
		OrphanTxMissingFromAccount:    1,
		OrphanTxMissingToAccount:      1,
		OrphanBudgetMissingCategory:   1,
		OrphanCategoryMissingParent:   1,
		OrphanSyncChangeMissingEntity: 1,
		// B2 的 att-missing 在磁盘与引用扫描中均无命中，按上游 _scan_attachment_no_ref
		// 的判定同时记为 attachment_no_ref（与 attachment_file_missing 并列）。
		OrphanAttachmentNoRef:       2,
		OrphanAttachmentFileMissing: 1,
		OrphanDiskFileNoRow:         1,
		OrphanTxRefBrokenAttachment: 1,
	}
	for typ, n := range want {
		if countByType[typ] != n {
			t.Errorf("type %s count = %d, want %d (all=%v)", typ, countByType[typ], n, countByType)
		}
	}
	if attachmentNoRef == nil {
		t.Fatalf("att-noref not reported as attachment_no_ref")
	}
	if attachmentNoRef.UniqueKey() != "attachment_no_ref:att-noref" {
		t.Errorf("unique_key = %q", attachmentNoRef.UniqueKey())
	}
	if diskRecord == nil {
		t.Fatalf("disk orphan not reported")
	}
	if diskRecord.UniqueKey() != "disk_file_no_row:"+diskFile {
		t.Errorf("disk unique_key = %q", diskRecord.UniqueKey())
	}
	for _, r := range report.FileOrphans {
		if r.FilePath != nil && strings.Contains(*r.FilePath, "profile-avatars") {
			t.Errorf("profile-avatars must be excluded: %+v", r)
		}
	}
	// total_size_bytes 只累加 file_orphans：att-noref 5 + missing 两次（no_ref 7 + file_missing 7）
	// + disk 10 → 29；keep 被引用不算孤儿。
	if report.TotalSizeBytes != 29 {
		t.Errorf("total_size_bytes = %d, want 29 (file_orphans=%d)", report.TotalSizeBytes, len(report.FileOrphans))
	}
	if report.TotalCount != len(report.DBOrphans)+len(report.FileOrphans)+len(report.SyncOrphans) {
		t.Errorf("total_count mismatch")
	}
}

// TestCleanDispatchAndFileOps 校验每类清理语义、失败继续、commit 后文件 IO、root 安全。
func TestCleanDispatchAndFileOps(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES ('u1', 'acc-ok', 'OK')`)
	env.seedTx("l1", "tx-cat", "u1", 12.5, map[string]any{"category_sync_id": "cat-missing", "category_name": "Cat"})
	env.seedTx("l1", "tx-acc", "u1", 13.5, map[string]any{"account_sync_id": "acc-missing", "account_name": "Acc"})
	env.seedTx("l1", "tx-from", "u1", 14.5, map[string]any{"from_account_sync_id": "acc-from", "from_account_name": "From", "to_account_sync_id": "acc-ok"})
	env.seedTx("l1", "tx-to", "u1", 15.5, map[string]any{"to_account_sync_id": "acc-to", "to_account_name": "To"})
	env.seedTx("l1", "tx-att", "u1", 2, map[string]any{
		"attachments_json": `[{"cloudFileId":"att-keep"},{"cloudFileId":"att-broken"}]`,
	})
	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, category_sync_id, amount)
		VALUES ('l1', 'bud-1', 'u1', 'monthly', 'cat-missing', 100)`)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, parent_name, parent_sync_id, source_change_id)
		VALUES ('u1', 'child-1', 'Child', 'expense', 2, 'Gone', 'gone-parent', 1)`)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (5, 'user', 'u1', NULL, 'u1', 'category', 'gone-parent', 'delete', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (6, 'ledger', 'l1', 'l1', 'u1', 'transaction', 'tx-gone', 'upsert', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.exec(`INSERT INTO seq_counter(name, value) VALUES ('change_log', 6)
		ON CONFLICT(name) DO UPDATE SET value = 6`)

	attRoot := env.cfg.AttachmentStorageDir
	noRefPath := filepath.Join(attRoot, "u1", "l1", "aa", "orphan.bin")
	if err := os.MkdirAll(filepath.Dir(noRefPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noRefPath, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-noref', 'l1', 'u1', 'sha1', 5, 'orphan.bin', ?, 'transaction', ?)`, noRefPath, store.FormatTime(env.now))
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-missing', 'l1', 'u1', 'sha3', 7, 'missing.bin', ?, 'transaction', ?)`,
		filepath.Join(attRoot, "u1", "l1", "cc", "missing.bin"), store.FormatTime(env.now))
	// 被 tx-att 正常引用的附件（DB 行 + 磁盘文件都在，不得被清理）
	keepPath := filepath.Join(attRoot, "u1", "l1", "bb", "keep.bin")
	if err := os.MkdirAll(filepath.Dir(keepPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('att-keep', 'l1', 'u1', 'sha2', 4, 'keep.bin', ?, 'transaction', ?)`, keepPath, store.FormatTime(env.now))
	diskDir := filepath.Join(attRoot, "u1", "l1", "dd")
	if err := os.MkdirAll(diskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	diskFile := filepath.Join(diskDir, "disk.bin")
	if err := os.WriteFile(diskFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// root 之外的文件：removeEmptyParents 不得越界处理
	outsideDir := filepath.Join(env.root, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "outside.bin")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := env.svc.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	records := make([]OrphanRecord, 0, 32)
	records = append(records, report.DBOrphans...)
	records = append(records, report.FileOrphans...)
	records = append(records, report.SyncOrphans...)

	result, err := env.svc.Clean(ctx, records)
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if len(result.Failures) != 0 {
		t.Fatalf("unexpected failures: %+v", result.Failures)
	}
	if result.SuccessCount != len(records) {
		t.Fatalf("success=%d records=%d", result.SuccessCount, len(records))
	}

	// A 类字段置 NULL（交易本体保留）
	assertColNull := func(table, syncCol, syncID, col string) {
		t.Helper()
		var value any
		if err := env.st.DB().QueryRowContext(ctx, `SELECT `+col+` FROM `+table+` WHERE sync_id = ?`, syncID).Scan(&value); err != nil {
			t.Fatalf("query %s %s: %v", table, syncID, err)
		}
		if value != nil {
			t.Errorf("%s.%s = %v, want NULL", table, col, value)
		}
	}
	assertColNull("read_tx_projection", "sync_id", "tx-cat", "category_sync_id")
	assertColNull("read_tx_projection", "sync_id", "tx-cat", "category_name")
	assertColNull("read_tx_projection", "sync_id", "tx-acc", "account_sync_id")
	assertColNull("read_tx_projection", "sync_id", "tx-from", "from_account_sync_id")
	assertColNull("read_tx_projection", "sync_id", "tx-to", "to_account_sync_id")
	assertColNull("read_budget_projection", "sync_id", "bud-1", "category_sync_id")

	// tx-ok / tx-att 本体仍在
	var count int
	if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id='l1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 5 {
		t.Errorf("tx count = %d, want 5 (bodies kept)", count)
	}
	// B4 broken attachment 被剔除，保留 att-keep
	var attachments string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT attachments_json FROM read_tx_projection WHERE sync_id='tx-att'`).Scan(&attachments); err != nil {
		t.Fatal(err)
	}
	// 上游 cleaner.py:276 json.dumps(kept)（默认 ensure_ascii=True、默认分隔符、保留数组/对象键序）。
	if attachments != `[{"cloudFileId": "att-keep"}]` {
		t.Errorf("attachments_json = %s", attachments)
	}

	// category_missing_parent：投影删除并追加 delete 事件
	if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_category_projection WHERE sync_id='child-1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("child category not deleted")
	}
	var deleteEvents int
	if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM change_log WHERE entity_type='category' AND entity_sync_id='child-1' AND action='delete'`).Scan(&deleteEvents); err != nil {
		t.Fatal(err)
	}
	if deleteEvents != 1 {
		t.Errorf("category delete events = %d, want 1", deleteEvents)
	}

	// sync_change_missing_entity 行删除
	if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM change_log WHERE seq=6`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("sync change 6 not deleted")
	}

	// 文件 IO 在 commit 之后：文件已删、空目录向上删除，但 root 保留
	if _, err := os.Stat(noRefPath); !os.IsNotExist(err) {
		t.Errorf("orphan file still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(attRoot, "u1", "l1", "aa")); !os.IsNotExist(err) {
		t.Errorf("empty parent dir not removed")
	}
	if _, err := os.Stat(attRoot); err != nil {
		t.Errorf("storage root must remain: %v", err)
	}
	if _, err := os.Stat(diskFile); !os.IsNotExist(err) {
		t.Errorf("disk orphan not removed")
	}
	if _, err := os.Stat(filepath.Join(attRoot, "u1", "l1", "dd")); !os.IsNotExist(err) {
		t.Errorf("disk orphan parent not removed")
	}
	if _, err := os.Stat(outsideDir); err != nil {
		t.Errorf("outside dir touched: %v", err)
	}
	// DB 行删除；被引用且文件存在的 att-keep 保留
	if err := env.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachment_files`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("attachment_files remaining = %d, want 1 (att-keep)", count)
	}
	var keepID string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT id FROM attachment_files`).Scan(&keepID); err != nil {
		t.Fatal(err)
	}
	if keepID != "att-keep" {
		t.Errorf("remaining attachment = %q, want att-keep", keepID)
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Errorf("referenced attachment file removed: %v", err)
	}
}

// TestCleanFailureContinuesAndUnknownType 校验单条失败不阻断其余，未知 type 返回 400 文案。
func TestCleanFailureContinuesAndUnknownType(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")
	env.seedTx("l1", "tx-cat", "u1", 1, map[string]any{"category_sync_id": "cat-missing"})
	env.seedTx("l1", "tx-cat2", "u1", 2, map[string]any{"category_sync_id": "cat-missing2"})

	records := []OrphanRecord{
		{Type: OrphanTxMissingCategory, Title: "t", Subtitle: "s", RowID: new("l1:tx-cat"), SyncID: new("tx-cat")}, // 缺 extra → 失败
		{
			Type: OrphanTxMissingCategory, Title: "t", Subtitle: "s", RowID: new("l1:tx-cat"), SyncID: new("tx-cat"),
			Extra: map[string]any{"ledger_id": "l1", "sync_id": "tx-cat"},
		},
	}
	result, err := env.svc.Clean(ctx, records)
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if result.SuccessCount != 1 || len(result.Failures) != 1 {
		t.Fatalf("result = %+v", result)
	}
	if result.Failures[0].RecordKey != "tx_missing_category:l1:tx-cat" {
		t.Errorf("failure key = %q", result.Failures[0].RecordKey)
	}
	if result.Failures[0].Error == "" {
		t.Errorf("failure error empty")
	}
	var catValue any
	if err := env.st.DB().QueryRowContext(ctx, `SELECT category_sync_id FROM read_tx_projection WHERE sync_id='tx-cat'`).Scan(&catValue); err != nil {
		t.Fatal(err)
	}
	if catValue != nil {
		t.Errorf("successful record after failure not applied")
	}

	_, err = env.svc.Clean(ctx, []OrphanRecord{{Type: "bogus", Title: "t", Subtitle: "s"}})
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Message != "unknown orphan type: bogus" {
		t.Fatalf("unknown type error = %v", err)
	}
}

// TestRemoveEmptyParentsRootSafety 校验越界路径与 root 本身不被删除。
func TestRemoveEmptyParentsRootSafety(t *testing.T) {
	root := t.TempDir()
	stop := filepath.Join(root, "attachments")
	deep := filepath.Join(stop, "u1", "l1", "aa")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	attach.RemoveEmptyParents(filepath.Join(deep, "f.bin"), stop)
	if _, err := os.Stat(stop); err != nil {
		t.Fatalf("root removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stop, "u1")); !os.IsNotExist(err) {
		t.Fatalf("expected u1 removed")
	}
	// outside root：不能删除 root 之外的目录
	outside := filepath.Join(root, "outside", "x")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	attach.RemoveEmptyParents(filepath.Join(outside, "f.bin"), stop)
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside dir removed: %v", err)
	}
}

func TestCleanDiskFileWithoutPathIsRejected(t *testing.T) {
	env := newAdminEnv(t)
	result, err := env.svc.Clean(context.Background(), []OrphanRecord{
		{Type: OrphanDiskFileNoRow, Title: "t", Subtitle: "s"},
	})
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if result.SuccessCount != 0 || len(result.Failures) != 1 {
		t.Fatalf("record without file_path must be rejected: %+v", result)
	}
}

var _ = json.Marshal
