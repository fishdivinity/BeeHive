package etl

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func fixturePath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("testdata", "python_head.db")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func copyFixture(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "python.db")
	copyFile(t, fixturePath(t), dst)
	return dst
}

func testdataDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func TestMigrateVerifyFixtureAllTables(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	before := mustSHA(t, srcPath)
	to := filepath.Join(t.TempDir(), "go.db")
	backupOut := filepath.Join(t.TempDir(), "src-backup.db")
	res, err := Run(ctx, Options{
		From: srcPath, To: to, Verify: true,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
		BackupOut:     backupOut, BatchSize: 3,
	})
	if err != nil {
		t.Fatalf("Run: %v (result=%+v)", err, res)
	}
	if !res.OK || res.Mode != "migrate" || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("result not ok: %+v", res)
	}
	if after := mustSHA(t, srcPath); after != before {
		t.Fatalf("源库被修改：before=%s after=%s", before, after)
	}
	if st, err := os.Stat(backupOut); err != nil || st.Size() == 0 {
		t.Fatalf("backup missing: %v", err)
	}
	if sum, _ := fileSHA256(backupOut); sum != res.BackupSHA256 {
		t.Fatalf("backup sha mismatch")
	}
	if _, err := os.Stat(to + ".etl-tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp db should be renamed away")
	}

	dst, err := store.Open(ctx, to)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()
	// 上游 updated_by_device_id NULL 保留，updated_by_user_id 保留。
	var device, actor sql.NullString
	var scopeKey, createdAt string
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT updated_by_device_id, updated_by_user_id, scope_key, created_at
		FROM change_log WHERE seq=2`).Scan(&device, &actor, &scopeKey, &createdAt); err != nil {
		t.Fatal(err)
	}
	if device.Valid {
		t.Fatalf("seq=2 device = %q, want NULL", device.String)
	}
	if !actor.Valid || actor.String != "u2" || scopeKey != "l1" || createdAt == "" {
		t.Fatalf("seq=2 actor=%v scope=%q created=%q", actor, scopeKey, createdAt)
	}
	// 序号空洞保留，seq_counter 抬高。
	var seq int64
	_ = dst.DB().QueryRowContext(context.Background(), `SELECT value FROM seq_counter WHERE name='change_log'`).Scan(&seq)
	if seq != 15 {
		t.Fatalf("seq_counter=%d want 15", seq)
	}
	var n int
	for _, q := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM users`, 3},
		{`SELECT COUNT(*) FROM change_log`, 8},
		{`SELECT COUNT(*) FROM entity`, 8},
		{`SELECT COUNT(*) FROM sync_cursors`, 2},
		{`SELECT COUNT(*) FROM transaction_move_receipts`, 1},
		{`SELECT COUNT(*) FROM transaction_move_retirements`, 1},
		{`SELECT COUNT(*) FROM user_notification_reads`, 2},
		{`SELECT COUNT(*) FROM mcp_source_references`, 1},
		{`SELECT COUNT(*) FROM backup_run_targets`, 1},
		{`SELECT COUNT(*) FROM attachment_files`, 2},
		{`SELECT COUNT(*) FROM read_tx_projection`, 2},
		{`SELECT COUNT(*) FROM user_account_projection`, 2},
		{`SELECT COUNT(*) FROM annual_reminders`, 2},
		{`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='ws_relay_frames'`, 0},
	} {
		if err := dst.DB().QueryRowContext(context.Background(), q.query).Scan(&n); err != nil || n != q.want {
			t.Fatalf("%s = %d (err=%v) want %d", q.query, n, err, q.want)
		}
	}
	// 账户“不计入总资产”开关与年度提醒逐列保留，含 true/false 与默认零值。
	var excluded int
	for _, tc := range []struct {
		userID, syncID string
		want           int
	}{
		{"u1", "acc-1", 0},
		{"u2", "acc-2", 1},
	} {
		if err := dst.DB().QueryRowContext(context.Background(), `SELECT exclude_from_total FROM user_account_projection WHERE user_id=? AND sync_id=?`, tc.userID, tc.syncID).Scan(&excluded); err != nil || excluded != tc.want {
			t.Fatalf("account %s/%s exclude_from_total=%d err=%v want %d", tc.userID, tc.syncID, excluded, err, tc.want)
		}
	}
	var muted, shownYear, shownAt, viewedYear, hiddenYear int64
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT muted, shown_year, shown_at, viewed_year, hidden_year FROM annual_reminders WHERE user_id='u1'`).Scan(&muted, &shownYear, &shownAt, &viewedYear, &hiddenYear); err != nil {
		t.Fatalf("read annual_reminders u1: %v", err)
	}
	if muted != 1 || shownYear != 2026 || shownAt != 1767323045 || viewedYear != 2025 || hiddenYear != 2024 {
		t.Fatalf("annual_reminders u1 = %d,%d,%d,%d,%d", muted, shownYear, shownAt, viewedYear, hiddenYear)
	}
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT muted, shown_year, shown_at, viewed_year, hidden_year FROM annual_reminders WHERE user_id='u2'`).Scan(&muted, &shownYear, &shownAt, &viewedYear, &hiddenYear); err != nil {
		t.Fatalf("read annual_reminders u2: %v", err)
	}
	if muted != 0 || shownYear != 0 || shownAt != 0 || viewedYear != 0 || hiddenYear != 0 {
		t.Fatalf("annual_reminders u2 = %d,%d,%d,%d,%d, want defaults", muted, shownYear, shownAt, viewedYear, hiddenYear)
	}
	// GitHub 社区配置作为 JSON 文本逐字保留，不在这里解释其中的令牌。
	var githubCommunity sql.NullString
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT github_community_json FROM user_profiles WHERE user_id='u1'`).Scan(&githubCommunity); err != nil {
		t.Fatalf("read github_community_json: %v", err)
	}
	if !githubCommunity.Valid || !strings.Contains(githubCommunity.String, `"token":"github_pat_fixture_token_12345"`) {
		t.Fatalf("github_community_json = %v", githubCommunity)
	}
	// 唯一空账本 l3 为空快照边界；l1 有投影 tx-1；l2 有 tx-3。
	var name sql.NullString
	_ = dst.DB().QueryRowContext(context.Background(), `SELECT name FROM ledgers WHERE id='l3'`).Scan(&name)
	if name.Valid {
		t.Fatalf("ledger l3 name = %q, want NULL", name.String)
	}
	// 事务 actor 的回退字段保留在 payload 中。
	var payload string
	_ = dst.DB().QueryRowContext(context.Background(), `SELECT payload FROM change_log WHERE seq=2`).Scan(&payload)
	if !strings.Contains(payload, "updatedByUserId") {
		t.Fatalf("payload lost actor: %s", payload)
	}
	// 迁移按原始字节搬运 payload：源库与目标库的同一事件字节必须一致。
	srcDB, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatalf("open source db: %v", err)
	}
	defer func() { _ = srcDB.Close() }()
	var srcPayload string
	if err := srcDB.QueryRowContext(context.Background(), `SELECT payload_json FROM sync_changes WHERE change_id=2`).Scan(&srcPayload); err != nil {
		t.Fatalf("read source payload: %v", err)
	}
	if srcPayload != payload {
		t.Fatalf("migrated payload bytes changed:\n src %s\n dst %s", srcPayload, payload)
	}
	var dstEntityPayload string
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT payload FROM entity WHERE entity_type='transaction' AND sync_id='tx-1'`).Scan(&dstEntityPayload); err != nil {
		t.Fatalf("read destination entity payload: %v", err)
	}
	var latestChangePayload string
	if err := dst.DB().QueryRowContext(context.Background(), `SELECT payload FROM change_log
		WHERE entity_type='transaction' AND entity_sync_id='tx-1' ORDER BY seq DESC LIMIT 1`).Scan(&latestChangePayload); err != nil {
		t.Fatalf("read latest change payload: %v", err)
	}
	if dstEntityPayload != latestChangePayload {
		t.Fatalf("entity payload bytes diverged:\n entity %s\n change %s", dstEntityPayload, latestChangePayload)
	}

	// 已迁移目标：--verify 只读校验模式。
	verifyOnly, err := Run(ctx, Options{
		From: srcPath, To: to, Verify: true,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
	})
	if err != nil || !verifyOnly.OK || verifyOnly.Mode != "verify" {
		t.Fatalf("verify-only mode: err=%v res=%+v", err, verifyOnly)
	}
	// 不带 --verify 再迁到已存在目标必须拒绝。
	if _, err := Run(ctx, Options{From: srcPath, To: to}); err == nil {
		t.Fatal("existing target should be rejected")
	}
}

func TestVerifyDetectsTargetTampering(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	base := filepath.Join(t.TempDir(), "go.db")
	if res, err := Run(ctx, Options{
		From: srcPath, To: base, Verify: true,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
	}); err != nil || !res.OK {
		t.Fatalf("baseline migrate: %v %+v", err, res)
	}
	cases := []struct {
		name      string
		exec      string
		wantCheck string
	}{
		{"payload", `UPDATE change_log SET payload='{"changed":true}' WHERE seq=3`, "table.sync_changes"},
		{"device-null-to-empty", `UPDATE change_log SET updated_by_device_id='' WHERE seq=2`, "table.sync_changes"},
		{"extra-row", `INSERT INTO user_notification_reads(user_id, notification_id) VALUES ('u1','n-extra')`, "table.user_notification_reads"},
		{"missing-row", `DELETE FROM read_tx_projection WHERE sync_id='tx-3'`, "table.read_tx_projection"},
		{"seq-counter", `UPDATE seq_counter SET value=1 WHERE name='change_log'`, "events.seq_counter"},
		{"entity", `UPDATE entity SET payload='{"x":1}' WHERE sync_id='tx-1'`, "events.entity_latest_state"},
		{"scope-key", `UPDATE change_log SET scope_key='wrong' WHERE seq=3`, "table.sync_changes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "tampered.db")
			copyFile(t, base, target)
			db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(target))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(context.Background(), tc.exec); err != nil {
				_ = db.Close()
				t.Fatalf("tamper: %v", err)
			}
			_ = db.Close()
			rep, err := Verify(ctx, srcPath, target, VerifyOptions{
				AttachmentDir: filepath.Join(testdataDir(t), "assets"),
				BackupDir:     filepath.Join(testdataDir(t), "backups"),
			})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if rep.OK {
				t.Fatalf("tampered target passed verify")
			}
			found := false
			for _, e := range rep.Errors {
				if strings.HasPrefix(e, tc.wantCheck) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want failing check %q, got %v", tc.wantCheck, rep.Errors)
			}
		})
	}
}

func TestVerifyAssetFailuresAndOrphans(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	to := filepath.Join(t.TempDir(), "go.db")
	if res, err := Run(ctx, Options{
		From: srcPath, To: to, Verify: true,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
	}); err != nil || !res.OK {
		t.Fatalf("migrate: %v %+v", err, res)
	}
	assets := filepath.Join(t.TempDir(), "assets")
	backups := filepath.Join(t.TempDir(), "backups")
	copyDir(t, filepath.Join(testdataDir(t), "assets"), assets)
	copyDir(t, filepath.Join(testdataDir(t), "backups"), backups)
	// 基线（含目录）通过；多一个孤儿文件只报告不失败。
	orphan := filepath.Join(assets, "ledger-a", "orphan.bin")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(ctx, srcPath, to, VerifyOptions{AttachmentDir: assets, BackupDir: backups})
	if err != nil || !rep.OK {
		t.Fatalf("baseline with assets: err=%v errors=%v", err, rep.Errors)
	}
	foundOrphan := false
	for _, c := range rep.Checks {
		if c.Name == "assets.attachments.orphans" && c.OK && strings.Contains(c.Detail, "orphans=1") {
			foundOrphan = true
		}
	}
	if !foundOrphan {
		t.Fatalf("orphan not reported: %+v", rep.Checks)
	}
	// 篡改内容 → sha/size 失败。
	if err := os.WriteFile(filepath.Join(assets, "ledger-a", "att-1.png"), []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, _ = Verify(ctx, srcPath, to, VerifyOptions{AttachmentDir: assets, BackupDir: backups})
	if rep.OK {
		t.Fatal("changed asset should fail verify")
	}
	rep, _ = Verify(ctx, srcPath, to, VerifyOptions{AttachmentDir: assets, BackupDir: backups})
	found := false
	for _, e := range rep.Errors {
		if strings.HasPrefix(e, "assets.attachments") {
			found = true
		}
	}
	if !found {
		t.Fatalf("asset failure not surfaced: %v", rep.Errors)
	}
	// 删除附件 → 缺失失败。
	_ = os.Remove(filepath.Join(assets, "ledger-a", "att-1.png"))
	rep, _ = Verify(ctx, srcPath, to, VerifyOptions{AttachmentDir: assets, BackupDir: backups})
	if rep.OK {
		t.Fatal("missing asset should fail verify")
	}
	// 备份产物缺失 → 失败。
	_ = os.Remove(filepath.Join(backups, "backup-assets", "b.zip"))
	rep, _ = Verify(ctx, srcPath, to, VerifyOptions{AttachmentDir: assets, BackupDir: backups})
	if rep.OK {
		t.Fatal("missing backup artifact should fail verify")
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return os.WriteFile(target, mustRead(t, p), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustSHA(t *testing.T, p string) string {
	t.Helper()
	sum, err := fileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func TestResumeFromPartialTempAndFingerprintGuard(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	root := t.TempDir()
	to := filepath.Join(root, "go.db")
	backupOut := filepath.Join(root, "backup.db")
	opts := Options{From: srcPath, To: to, BatchSize: 2, BackupOut: backupOut}
	src, fp, err := sourcePreflight(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	srcSize, _ := fileSize(srcPath)
	tmpPath := to + ".etl-tmp"
	dst, err := store.Open(ctx, tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := setupRunState(ctx, dst, srcPath, to, fp, srcSize, opts, false); err != nil {
		t.Fatal(err)
	}
	usersSpec, _ := SpecByName("users")
	if _, err := copyTable(ctx, src, dst, usersSpec, opts, false); err != nil {
		t.Fatal(err)
	}
	changeSpec, _ := SpecByName("sync_changes")
	if _, err := copyTable(ctx, src, dst, changeSpec, opts, false); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()

	// 指纹不匹配：改动源库（新增一行）后 --resume 必须拒绝。
	tamperedSrc := filepath.Join(root, "tampered-src.db")
	copyFile(t, srcPath, tamperedSrc)
	tdb, _ := sql.Open("sqlite", "file:"+filepath.ToSlash(tamperedSrc))
	if _, err := tdb.ExecContext(context.Background(), `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at,totp_enabled) VALUES ('u9','x@example.com','x',0,1,'2026-01-01 00:00:00.000000',0)`); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	_ = tdb.Close()
	if _, err := Run(ctx, Options{From: tamperedSrc, To: to, BatchSize: 2, Resume: true, BackupOut: backupOut}); err == nil || !strings.Contains(err.Error(), "指纹") {
		t.Fatalf("resume with changed source should fail on fingerprint, got %v", err)
	}

	// 原源库续跑：已经完成的表跳过，最终成功且无重复。
	res, err := Run(ctx, Options{
		From: srcPath, To: to, BatchSize: 2, Resume: true, BackupOut: backupOut, Verify: true,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
	})
	if err != nil || !res.OK || !res.Resumed || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("resume run: err=%v res=%+v", err, res)
	}
	final, err := store.Open(ctx, to)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = final.Close() }()
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM users`: 3, `SELECT COUNT(*) FROM change_log`: 8, `SELECT COUNT(*) FROM entity`: 8,
	} {
		var n int
		if err := final.DB().QueryRowContext(context.Background(), q).Scan(&n); err != nil || n != want {
			t.Fatalf("%s=%d want %d err=%v", q, n, want, err)
		}
	}
	// 续跑后不应残留临时库。
	if _, err := os.Stat(to + ".etl-tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp db still exists after resume")
	}
}

func TestPreflightRejections(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	// 只接受精确基准；上一版、更早版本与未记录的后续版本都必须拒绝。
	for _, rev := range []string{"0026_ws_relay", "0030_annual_reminders", "0031_github_community_future"} {
		wrongRev := filepath.Join(root, "wrong-"+rev+".db")
		copyFile(t, fixturePath(t), wrongRev)
		db, _ := sql.Open("sqlite", "file:"+filepath.ToSlash(wrongRev))
		if _, err := db.ExecContext(context.Background(), `UPDATE alembic_version SET version_num=?`, rev); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		if _, err := Run(ctx, Options{From: wrongRev, To: filepath.Join(root, "a-"+rev+".db"), BackupOut: filepath.Join(root, "a-"+rev+".bak")}); err == nil ||
			!strings.Contains(err.Error(), "alembic") || !strings.Contains(err.Error(), BaselineCloudRelease) ||
			!strings.Contains(err.Error(), ExpectedAlembicRevision) || !strings.Contains(err.Error(), "不支持更低版本") {
			t.Fatalf("alembic revision %q should be rejected: %v", rev, err)
		}
	}
	// 非空 WAL 默认拒绝。
	walSrc := filepath.Join(root, "wal.db")
	copyFile(t, fixturePath(t), walSrc)
	if err := os.WriteFile(walSrc+"-wal", []byte("pending"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, Options{From: walSrc, To: filepath.Join(root, "b.db"), BackupOut: filepath.Join(root, "b.bak")}); err == nil || !strings.Contains(err.Error(), "WAL") {
		t.Fatalf("non-empty WAL should be rejected: %v", err)
	}
	// --source-running-ok 放行后应当成功（备份走一致性 VACUUM INTO；伪造 WAL 不是合法 WAL 文件，
	// 所以这里只验证预检分支，不要求迁移成功）。
	// 备份输出指向源库必须拒绝。
	target := filepath.Join(root, "c.db")
	if _, err := Run(ctx, Options{From: fixturePath(t), To: target, BackupOut: fixturePath(t)}); err == nil || !strings.Contains(err.Error(), "backup-out") {
		t.Fatalf("backup-out == from should be rejected: %v", err)
	}
	// from == to 拒绝。
	if _, err := Run(ctx, Options{From: fixturePath(t), To: fixturePath(t)}); err == nil {
		t.Fatal("from == to should be rejected")
	}
}

func TestReverseExportRoundTripAndLossReport(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	goPath := filepath.Join(t.TempDir(), "go.db")
	assetsDir := filepath.Join(testdataDir(t), "assets")
	backupsDir := filepath.Join(testdataDir(t), "backups")
	if res, err := Run(ctx, Options{From: srcPath, To: goPath, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir}); err != nil || !res.OK {
		t.Fatalf("migrate: %v %+v", err, res)
	}
	pyPath := filepath.Join(t.TempDir(), "reverse.db")
	res, err := RunReverse(ctx, ReverseOptions{From: goPath, To: pyPath, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
	if err != nil || !res.OK || res.Mode != "reverse-export" || res.LossReport == nil {
		t.Fatalf("reverse: err=%v res=%+v", err, res)
	}
	if res.Verify == nil || !res.Verify.OK {
		t.Fatalf("reverse verify failed: %+v", res.Verify)
	}
	// loss report 必须列出 Go 专有表与 change_log.created_at。
	seen := map[string]bool{}
	for _, it := range res.LossReport.Items {
		seen[it.Kind+":"+it.Table+":"+it.Column] = true
	}
	for _, want := range []string{
		"table:entity:", "table:seq_counter:", "table:schema_migrations:", "table:etl_run:", "table:etl_progress:",
		"column:change_log:created_at",
	} {
		if !seen[want] {
			t.Fatalf("loss report missing %s: %+v", want, res.LossReport.Items)
		}
	}
	if res.LossReport.Items[0].Rows == 0 {
		t.Fatalf("loss item rows should be counted")
	}

	pyDB, err := OpenReadOnly(pyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pyDB.Close() }()
	var rev string
	if err := pyDB.QueryRowContext(context.Background(), `SELECT version_num FROM alembic_version`).Scan(&rev); err != nil || rev != ExpectedAlembicRevision {
		t.Fatalf("reverse alembic_version=%q err=%v", rev, err)
	}
	var n int
	_ = pyDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sync_changes`).Scan(&n)
	if n != 8 {
		t.Fatalf("reverse sync_changes rows=%d want 8", n)
	}
	var device, actor sql.NullString
	var payload string
	if err := pyDB.QueryRowContext(context.Background(), `SELECT updated_by_device_id, updated_by_user_id, payload_json FROM sync_changes WHERE change_id=2`).Scan(&device, &actor, &payload); err != nil {
		t.Fatal(err)
	}
	if device.Valid || !actor.Valid || actor.String != "u2" || !strings.Contains(payload, "tx-1") {
		t.Fatalf("reverse change 2 device=%v actor=%v payload=%s", device, actor, payload)
	}
	var githubCommunity sql.NullString
	if err := pyDB.QueryRowContext(context.Background(), `SELECT github_community_json FROM user_profiles WHERE user_id='u1'`).Scan(&githubCommunity); err != nil {
		t.Fatalf("reverse github_community_json: %v", err)
	}
	if !githubCommunity.Valid || !strings.Contains(githubCommunity.String, `"token":"github_pat_fixture_token_12345"`) {
		t.Fatalf("reverse github_community_json = %v", githubCommunity)
	}
	hasGoOnly := 0
	_ = pyDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('entity','seq_counter','schema_migrations','change_log')`).Scan(&hasGoOnly)
	if hasGoOnly != 0 {
		t.Fatalf("reverse target leaked Go-only tables: %d", hasGoOnly)
	}
	_ = pyDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM ws_relay_frames`).Scan(&n)
	if n != 0 {
		t.Fatalf("reverse ws_relay_frames rows=%d want 0", n)
	}

	// 反向库再迁回 Go：二次往返仍通过校验（sync_cursors.id 丢失不影响业务键）。
	again := filepath.Join(t.TempDir(), "again.db")
	if rerun, err := Run(ctx, Options{From: pyPath, To: again, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir}); err != nil || !rerun.OK || !rerun.Verify.OK {
		t.Fatalf("second migrate: %v %+v", err, rerun)
	}

	// 对已存在的反向目标做 --verify 只读校验。
	vres, err := RunReverse(ctx, ReverseOptions{From: goPath, To: pyPath, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
	if err != nil || vres.Mode != "reverse-verify" || !vres.OK {
		t.Fatalf("reverse verify-only: err=%v res=%+v", err, vres)
	}
}

func TestSampleVerifyAndManifestDisposition(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	to := filepath.Join(t.TempDir(), "go.db")
	if res, err := Run(ctx, Options{
		From: srcPath, To: to, Verify: true, Sample: 2,
		AttachmentDir: filepath.Join(testdataDir(t), "assets"),
		BackupDir:     filepath.Join(testdataDir(t), "backups"),
	}); err != nil || !res.OK {
		t.Fatalf("sample verify migrate: %v %+v", err, res)
	}
	// 39 张上游表全部有 disposition（复制或显式跳过）。
	if len(Tables) != 39 {
		t.Fatalf("Tables=%d want 39", len(Tables))
	}
	skipped := 0
	for _, s := range Tables {
		if s.Skip {
			skipped++
			if s.SkipReason == "" {
				t.Fatalf("skipped table %s missing reason", s.Source)
			}
		}
	}
	if skipped != 1 {
		t.Fatalf("skipped=%d want 1 (ws_relay_frames)", skipped)
	}
	if len(CopyOrder) != 38 {
		t.Fatalf("CopyOrder=%d want 38", len(CopyOrder))
	}
}
