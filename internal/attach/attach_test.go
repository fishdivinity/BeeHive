package attach

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type testEnv struct {
	t     *testing.T
	st    *store.Store
	root  string
	now   time.Time
	svc   *Service
	users map[string]string // name 映射到 user id
}

func newTestEnv(t *testing.T, maxBytes int64) *testEnv {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "attach.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	root := t.TempDir()
	e := &testEnv{
		t:     t,
		st:    st,
		root:  root,
		now:   time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		users: map[string]string{},
	}
	e.svc = New(st, WithRoot(root), WithMaxUploadBytes(maxBytes), WithClock(func() time.Time { return e.now }))
	for _, name := range []string{"owner", "editor", "viewer", "other", "admin"} {
		id := "u-" + name
		e.users[name] = id
		if _, err := st.DB().ExecContext(context.Background(), `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES (?, ?, 'x', ?, 1, ?)`, id, name+"@example.com", boolInt(name == "admin"), store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert user: %v", err)
		}
	}
	if _, err := st.DB().ExecContext(context.Background(), `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-1', ?, 'L1', 'Ledger 1', 'CNY', 1, ?)`, e.users["owner"], store.FormatTime(e.now)); err != nil {
		t.Fatalf("insert ledger: %v", err)
	}
	for _, m := range []struct{ user, role string }{{"owner", "owner"}, {"editor", "editor"}, {"viewer", "viewer"}} {
		if _, err := st.DB().ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES ('l-1', ?, ?, ?)`, e.users[m.user], m.role, store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert member: %v", err)
		}
	}
	return e
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (e *testEnv) user(name string) *store.User {
	u, err := e.st.UserByID(context.Background(), e.users[name])
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", name, err)
	}
	return u
}

func shaOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func countRegularFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	if err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	}); err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return n
}

func countRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// TestResolveLedgerTxPrecedenceAndOwnerFallback 覆盖：
// 同名 external_id 优先本人账本；本人账本缺 owner 成员行时按 owner 处理；
// 共享 viewer 与空/未知/大小写不符角色仍 fail-closed。
func TestResolveLedgerTxPrecedenceAndOwnerFallback(t *testing.T) {
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	db := e.st.DB()
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	const tsEarly = "2026-06-01 08:00:00.000000"
	const tsLate = "2026-06-01 09:00:00.000000"
	// B 较早的共享账本 DUP（owner 所有；editor 是 viewer，viewer 是 viewer）。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-dup-b', ?, 'DUP', 'Earlier Shared DUP', 'CNY', 1, ?)`, e.users["owner"], tsEarly)
	mustExec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES
		('l-dup-b', ?, 'owner', ?), ('l-dup-b', ?, 'viewer', ?), ('l-dup-b', ?, 'viewer', ?)`,
		e.users["owner"], tsEarly, e.users["editor"], tsEarly, e.users["viewer"], tsEarly)
	// A 较新的本人账本 DUP（editor 所有）。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-dup-a', ?, 'DUP', 'Later Own DUP', 'CNY', 1, ?)`, e.users["editor"], tsLate)
	mustExec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l-dup-a', ?, 'owner', ?)`,
		e.users["editor"], tsLate)

	editorData := []byte("editor-own-dup")
	rowA, err := e.svc.Upload(ctx, e.users["editor"], "DUP", "own.png", "image/png", editorData)
	if err != nil {
		t.Fatalf("editor own same-name upload: %v", err)
	}
	if !rowA.LedgerID.Valid || rowA.LedgerID.String != "l-dup-a" || rowA.UserID != e.users["editor"] {
		t.Fatalf("editor upload row ledger/user = %+v want l-dup-a/%s", rowA, e.users["editor"])
	}
	shaA := shaOf(editorData)
	wantDirA := filepath.Join(e.root, e.users["editor"], "DUP", shaA[:2])
	if filepath.Dir(rowA.StoragePath) != wantDirA {
		t.Fatalf("editor same-name storage dir = %s want %s", filepath.Dir(rowA.StoragePath), wantDirA)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = 'l-dup-b'`); n != 0 {
		t.Fatalf("earlier B ledger attachment rows after editor upload = %d want 0", n)
	}

	// B 的 owner 上传同 external_id 仍落 B 自己的账本。
	ownerData := []byte("owner-shared-dup")
	rowB, err := e.svc.Upload(ctx, e.users["owner"], "DUP", "shared.png", "image/png", ownerData)
	if err != nil {
		t.Fatalf("owner same-name shared upload: %v", err)
	}
	if !rowB.LedgerID.Valid || rowB.LedgerID.String != "l-dup-b" || rowB.UserID != e.users["owner"] {
		t.Fatalf("owner upload row ledger/user = %+v want l-dup-b/%s", rowB, e.users["owner"])
	}
	shaB := shaOf(ownerData)
	wantDirB := filepath.Join(e.root, e.users["owner"], "DUP", shaB[:2])
	if filepath.Dir(rowB.StoragePath) != wantDirB {
		t.Fatalf("owner same-name storage dir = %s want %s", filepath.Dir(rowB.StoragePath), wantDirB)
	}

	// BatchExists 同名优先本人账本：editor 只见 A 的附件，owner 只见 B 的附件。
	editorItems, err := e.svc.BatchExists(ctx, e.users["editor"], "DUP", []string{shaA, shaB})
	if err != nil || len(editorItems) != 2 {
		t.Fatalf("editor batch same-name = %+v err=%v", editorItems, err)
	}
	if !editorItems[0].Exists || editorItems[0].FileID == nil || *editorItems[0].FileID != rowA.ID || editorItems[1].Exists || editorItems[1].FileID != nil {
		t.Fatalf("editor batch same-name items = %+v want shaA exists/shaB missing", editorItems)
	}
	ownerItems, err := e.svc.BatchExists(ctx, e.users["owner"], "DUP", []string{shaA, shaB})
	if err != nil || len(ownerItems) != 2 {
		t.Fatalf("owner batch same-name = %+v err=%v", ownerItems, err)
	}
	if ownerItems[0].Exists || !ownerItems[1].Exists || ownerItems[1].FileID == nil || *ownerItems[1].FileID != rowB.ID {
		t.Fatalf("owner batch same-name items = %+v want shaA missing/shaB exists", ownerItems)
	}

	// 纯 viewer 账号（只加入 B）：上传被拒且无副作用；只读 BatchExists 仍可命中 B。
	rowsBefore := countRows(t, db, `SELECT COUNT(*) FROM attachment_files`)
	filesBefore := countRegularFiles(t, e.root)
	if _, err := e.svc.Upload(ctx, e.users["viewer"], "DUP", "v.png", "image/png", []byte("viewer-dup")); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("same-name viewer upload err = %v want ErrLedgerNotFound", err)
	}
	if gotRows := countRows(t, db, `SELECT COUNT(*) FROM attachment_files`); gotRows != rowsBefore {
		t.Fatalf("attachment rows after viewer upload = %d want %d", gotRows, rowsBefore)
	}
	if gotFiles := countRegularFiles(t, e.root); gotFiles != filesBefore {
		t.Fatalf("attachment files after viewer upload = %d want %d", gotFiles, filesBefore)
	}
	viewerItems, err := e.svc.BatchExists(ctx, e.users["viewer"], "DUP", []string{shaB, shaA})
	if err != nil || len(viewerItems) != 2 || !viewerItems[0].Exists || viewerItems[0].FileID == nil || *viewerItems[0].FileID != rowB.ID || viewerItems[1].Exists {
		t.Fatalf("viewer batch same-name = %+v err=%v want shaB exists/shaA missing", viewerItems, err)
	}

	// 无 ledger_members 行的个人账本（旧库/恢复库）：其 user_id 本人按 owner 处理；其他用户不可见/不可写。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-solo', ?, 'SOLO', 'Legacy Solo', 'CNY', 1, ?)`, e.users["other"], tsEarly)
	soloData := []byte("solo-owner-legacy")
	soloRow, err := e.svc.Upload(ctx, e.users["other"], "SOLO", "solo.png", "image/png", soloData)
	if err != nil {
		t.Fatalf("legacy owner without member row upload: %v", err)
	}
	if !soloRow.LedgerID.Valid || soloRow.LedgerID.String != "l-solo" || soloRow.UserID != e.users["other"] {
		t.Fatalf("legacy solo row = %+v want l-solo/%s", soloRow, e.users["other"])
	}
	soloSha := shaOf(soloData)
	soloItems, err := e.svc.BatchExists(ctx, e.users["other"], "SOLO", []string{soloSha})
	if err != nil || len(soloItems) != 1 || !soloItems[0].Exists || soloItems[0].FileID == nil || *soloItems[0].FileID != soloRow.ID {
		t.Fatalf("legacy owner batch SOLO = %+v err=%v", soloItems, err)
	}
	rowsBefore = countRows(t, db, `SELECT COUNT(*) FROM attachment_files`)
	filesBefore = countRegularFiles(t, e.root)
	if _, err := e.svc.Upload(ctx, e.users["owner"], "SOLO", "intruder.png", "image/png", []byte("intruder")); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("non-owner legacy SOLO upload err = %v want ErrLedgerNotFound", err)
	}
	if _, err := e.svc.BatchExists(ctx, e.users["owner"], "SOLO", []string{soloSha}); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("non-owner legacy SOLO batch err = %v want ErrLedgerNotFound", err)
	}
	if gotRows := countRows(t, db, `SELECT COUNT(*) FROM attachment_files`); gotRows != rowsBefore {
		t.Fatalf("attachment rows after non-owner SOLO = %d want %d", gotRows, rowsBefore)
	}
	if gotFiles := countRegularFiles(t, e.root); gotFiles != filesBefore {
		t.Fatalf("attachment files after non-owner SOLO = %d want %d", gotFiles, filesBefore)
	}

	// 空/未知/大小写不符角色 fail-closed，不得转成 owner；无副作用。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-bad-role', ?, 'BADROLE', 'Bad Role', 'CNY', 1, ?)`, e.users["owner"], tsEarly)
	mustExec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES
		('l-bad-role', ?, '', ?),
		('l-bad-role', ?, 'superuser', ?),
		('l-bad-role', ?, 'Owner', ?),
		('l-bad-role', ?, 'admin', ?)`,
		e.users["editor"], tsEarly, e.users["viewer"], tsEarly, e.users["admin"], tsEarly, e.users["other"], tsEarly)
	rowsBefore = countRows(t, db, `SELECT COUNT(*) FROM attachment_files`)
	filesBefore = countRegularFiles(t, e.root)
	for _, uid := range []string{e.users["editor"], e.users["viewer"], e.users["admin"], e.users["other"]} {
		if _, err := e.svc.Upload(ctx, uid, "BADROLE", "bad.png", "image/png", []byte("bad-role-"+uid)); !errors.Is(err, ErrLedgerNotFound) {
			t.Fatalf("bad role upload for %s err = %v want ErrLedgerNotFound", uid, err)
		}
	}
	if gotRows := countRows(t, db, `SELECT COUNT(*) FROM attachment_files`); gotRows != rowsBefore {
		t.Fatalf("attachment rows after bad-role uploads = %d want %d", gotRows, rowsBefore)
	}
	if gotFiles := countRegularFiles(t, e.root); gotFiles != filesBefore {
		t.Fatalf("attachment files after bad-role uploads = %d want %d", gotFiles, filesBefore)
	}
}

func TestUploadDedupStorageAndErrors(t *testing.T) {
	e := newTestEnv(t, 64)
	ctx := context.Background()

	if _, err := e.svc.Upload(ctx, e.users["owner"], "missing", "a.png", "image/png", nil); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("missing ledger + empty file err = %v, want ErrLedgerNotFound", err)
	}
	if _, err := e.svc.Upload(ctx, e.users["owner"], "L1", "a.png", "image/png", nil); !errors.Is(err, ErrFileEmpty) {
		t.Fatalf("empty err = %v", err)
	}
	big := make([]byte, 65)
	if _, err := e.svc.Upload(ctx, e.users["owner"], "L1", "a.png", "image/png", big); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("too large err = %v", err)
	}
	// 非成员不可上传：404 不泄露存在性。
	if _, err := e.svc.Upload(ctx, e.users["other"], "L1", "a.png", "image/png", []byte("x")); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("non-member err = %v", err)
	}
	// 共享账本 viewer 只读：上传拒绝（与不存在返回同样的 404），且无附件行/文件副作用。
	if _, err := e.svc.Upload(ctx, e.users["viewer"], "L1", "viewer.png", "image/png", []byte("viewer-bytes")); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("viewer upload err = %v, want ErrLedgerNotFound", err)
	}
	var viewerRows, viewerFiles int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files`).Scan(&viewerRows); err != nil || viewerRows != 0 {
		t.Fatalf("attachment rows after viewer upload = %d err=%v want 0", viewerRows, err)
	}
	if err := filepath.WalkDir(e.root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			viewerFiles++
		}
		return err
	}); err != nil {
		t.Fatalf("walk attachment root: %v", err)
	}
	if viewerFiles != 0 {
		t.Fatalf("attachment files after viewer upload = %d want 0", viewerFiles)
	}

	data := []byte("png-bytes-1")
	row, err := e.svc.Upload(ctx, e.users["editor"], "L1", `..\..\evil\icon name.png`, "image/png", data)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	sha := shaOf(data)
	if row.ID == "" || row.SHA256 != sha || row.SizeBytes != int64(len(data)) || row.AttachmentKind != "transaction" {
		t.Fatalf("row = %+v", row)
	}
	if row.UserID != e.users["editor"] || row.FileName.String != "icon name.png" {
		t.Fatalf("row uploader/name = %+v", row)
	}
	// 路径用 ledger owner 的 user_id 与 external_id，而不是上传者。
	wantDir := filepath.Join(e.root, e.users["owner"], "L1", sha[:2])
	if filepath.Dir(row.StoragePath) != wantDir {
		t.Fatalf("storage dir = %s want %s", filepath.Dir(row.StoragePath), wantDir)
	}
	base := filepath.Base(row.StoragePath)
	if !strings.HasSuffix(base, "_icon name.png") || len(base) != 32+1+len("icon name.png") {
		t.Fatalf("storage base = %q", base)
	}
	if got, err := os.ReadFile(row.StoragePath); err != nil || string(got) != string(data) {
		t.Fatalf("file content = %q err=%v", got, err)
	}
	if !strings.HasPrefix(row.StoragePath, e.root+string(filepath.Separator)) {
		t.Fatalf("path escaped root: %s", row.StoragePath)
	}

	dup, err := e.svc.Upload(ctx, e.users["owner"], "L1", "another.png", "image/png", data)
	if err != nil {
		t.Fatalf("dedup upload: %v", err)
	}
	if dup.ID != row.ID || dup.StoragePath != row.StoragePath || dup.FileName.String != row.FileName.String {
		t.Fatalf("dedup row = %+v want %+v", dup, row)
	}
	var count int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("attachment rows = %d err=%v", count, err)
	}

	// batch-exists：strip+lower、去空、按序、重复保留、不存在项带 null 字段。
	items, err := e.svc.BatchExists(ctx, e.users["editor"], "L1", []string{"  " + strings.ToUpper(sha) + " ", "", "deadbeef", sha})
	if err != nil {
		t.Fatalf("batch-exists: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items len = %d: %+v", len(items), items)
	}
	if !items[0].Exists || items[0].SHA256 != sha || items[0].FileID == nil || *items[0].FileID != row.ID ||
		items[0].Size == nil || *items[0].Size != int64(len(data)) || items[0].MimeType == nil || *items[0].MimeType != "image/png" {
		t.Fatalf("items[0] = %+v", items[0])
	}
	if items[1].Exists || items[1].SHA256 != "deadbeef" || items[1].FileID != nil || items[1].Size != nil || items[1].MimeType != nil {
		t.Fatalf("items[1] = %+v", items[1])
	}
	if !items[2].Exists || items[2].SHA256 != sha {
		t.Fatalf("items[2] = %+v", items[2])
	}
	empty, err := e.svc.BatchExists(ctx, e.users["owner"], "L1", []string{"", "  "})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty batch = %#v err=%v", empty, err)
	}
	if _, err := e.svc.BatchExists(ctx, e.users["other"], "L1", []string{sha}); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("batch other err = %v", err)
	}
	// viewer 仍可只读查询已有附件。
	viewerItems, err := e.svc.BatchExists(ctx, e.users["viewer"], "L1", []string{sha})
	if err != nil || len(viewerItems) != 1 || !viewerItems[0].Exists || viewerItems[0].FileID == nil || *viewerItems[0].FileID != row.ID {
		t.Fatalf("viewer batch-exists = %+v err=%v want existing %s", viewerItems, err, row.ID)
	}
}

func TestSafeFileName(t *testing.T) {
	cases := map[string]string{
		"":                       "attachment.bin",
		"   ":                    "attachment.bin",
		"a/b/c.png":              "c.png",
		`a\b\c.png`:              "c.png",
		`..\..\evil.png`:         "evil.png",
		"..":                     "attachment.bin",
		".":                      "attachment.bin",
		"bad\x00\nname\r.txt":    "badname.txt",
		"../../../":              "attachment.bin",
		strings.Repeat("x", 300): strings.Repeat("x", 255),
	}
	for in, want := range cases {
		if got := SafeFileName(in); got != want {
			t.Errorf("SafeFileName(%q) = %q want %q", in, got, want)
		}
	}
	// UTF-8 多字节名按字节截到 255 以内且保持合法字符串。
	multi := strings.Repeat("图", 200)
	got := SafeFileName(multi)
	if len(got) > 255 || !strings.HasPrefix(multi, got) {
		t.Fatalf("utf8 name len=%d prefix ok=%v", len(got), strings.HasPrefix(multi, got))
	}
}

func TestCategoryIconAndDownloadAuthorization(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	owner := e.user("owner")
	editor := e.user("editor")
	other := e.user("other")
	admin := e.user("admin")

	iconData := []byte("icon-png")
	icon, err := e.svc.UploadCategoryIcon(ctx, owner.ID, "my icon.png", "image/png", iconData)
	if err != nil {
		t.Fatalf("category icon: %v", err)
	}
	sha := shaOf(iconData)
	if icon.LedgerID.Valid || icon.AttachmentKind != "category_icon" || icon.SHA256 != sha {
		t.Fatalf("icon row = %+v", icon)
	}
	wantDir := filepath.Join(e.root, owner.ID, "category-icons", sha[:2])
	if filepath.Dir(icon.StoragePath) != wantDir {
		t.Fatalf("icon dir = %s want %s", filepath.Dir(icon.StoragePath), wantDir)
	}
	dup, err := e.svc.UploadCategoryIcon(ctx, owner.ID, "again.png", "image/png", iconData)
	if err != nil || dup.ID != icon.ID {
		t.Fatalf("icon dedup = %+v err=%v", dup, err)
	}
	editorIcon, err := e.svc.UploadCategoryIcon(ctx, editor.ID, "e.png", "image/png", iconData)
	if err != nil || editorIcon.ID == icon.ID {
		t.Fatalf("other user icon must not dedup: %+v err=%v", editorIcon, err)
	}
	if _, err := e.svc.UploadCategoryIcon(ctx, owner.ID, "x.png", "image/png", nil); !errors.Is(err, ErrFileEmpty) {
		t.Fatalf("icon empty err = %v", err)
	}
	tooBig := make([]byte, 1025)
	if _, err := e.svc.UploadCategoryIcon(ctx, owner.ID, "x.png", "image/png", tooBig); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("icon too large err = %v", err)
	}

	// 上传者本人、共享账本中 owner 的图标可被同账本成员下载；他人 403；admin 旁路。
	if _, err := e.svc.DownloadAuthorized(ctx, owner, icon.ID); err != nil {
		t.Fatalf("owner download own icon: %v", err)
	}
	if dl, err := e.svc.DownloadAuthorized(ctx, editor, icon.ID); err != nil || dl.MimeType != "image/png" || dl.FileName != "my icon.png" {
		t.Fatalf("editor download owner icon: %+v err=%v", dl, err)
	}
	if _, err := e.svc.DownloadAuthorized(ctx, other, icon.ID); !errors.Is(err, ErrAccessForbidden) {
		t.Fatalf("other download owner icon err = %v", err)
	}
	if _, err := e.svc.DownloadAuthorized(ctx, admin, icon.ID); err != nil {
		t.Fatalf("admin bypass: %v", err)
	}
	// editor 不是 owner：其 user-global 图标不共享给同账本 owner。
	if _, err := e.svc.DownloadAuthorized(ctx, owner, editorIcon.ID); !errors.Is(err, ErrAccessForbidden) {
		t.Fatalf("owner download editor icon err = %v", err)
	}
	if _, err := e.svc.DownloadAuthorized(ctx, editor, editorIcon.ID); err != nil {
		t.Fatalf("editor download own icon: %v", err)
	}

	// 交易附件：成员可下载，非成员 403，管理旁路。
	txFile, err := e.svc.Upload(ctx, editor.ID, "L1", "receipt.pdf", "application/pdf", []byte("pdf-data"))
	if err != nil {
		t.Fatalf("upload tx file: %v", err)
	}
	for _, u := range []*store.User{owner, editor, admin} {
		if _, err := e.svc.DownloadAuthorized(ctx, u, txFile.ID); err != nil {
			t.Fatalf("download tx as %s: %v", u.Email, err)
		}
	}
	if _, err := e.svc.DownloadAuthorized(ctx, other, txFile.ID); !errors.Is(err, ErrAccessForbidden) {
		t.Fatalf("other tx download err = %v", err)
	}
	if _, err := e.svc.DownloadAuthorized(ctx, owner, "no-such-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row err = %v", err)
	}
	if err := os.Remove(txFile.StoragePath); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	if _, err := e.svc.DownloadAuthorized(ctx, owner, txFile.ID); !errors.Is(err, ErrFileMissing) {
		t.Fatalf("missing file err = %v", err)
	}

	// 无 mime 时默认 application/octet-stream。
	noMime, err := e.svc.Upload(ctx, owner.ID, "L1", "bin.dat", "", []byte("raw"))
	if err != nil {
		t.Fatalf("upload no mime: %v", err)
	}
	dl, err := e.svc.DownloadAuthorized(ctx, owner, noMime.ID)
	if err != nil || dl.MimeType != "application/octet-stream" || dl.FileName != "bin.dat" {
		t.Fatalf("no mime download = %+v err=%v", dl, err)
	}
}

func TestGCPendingHoldExpireAndRetain(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	owner := e.users["owner"]
	editor := e.users["editor"]

	file1, err := e.svc.Upload(ctx, owner, "L1", "draft.png", "image/png", []byte("f1"))
	if err != nil {
		t.Fatalf("upload f1: %v", err)
	}
	// 已有投影引用 file1，并含一个缺 cloudFileId 的未完成上传条目。
	existingAtts := []any{
		map[string]any{"cloudFileId": file1.ID, "fileName": "old.png", "cloudSha256": file1.SHA256},
		map[string]any{"fileName": "draft.png"},
	}
	encodedExisting, _ := json.Marshal(existingAtts)
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
		(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,source_change_id)
		VALUES ('l-1','tx-1',?, 'expense', 1, ?, ?, 1)`, owner, store.FormatTime(e.now), string(encodedExisting)); err != nil {
		t.Fatalf("insert projection: %v", err)
	}

	// 更新：新值仍有缺 cloudFileId 条目且移除了 file1 → 进入 pending，保留 1 天。
	newAtts := []any{map[string]any{"fileName": "draft.png"}}
	var (
		gotPending any
		gotAfter   any
		gotRemoved []string
	)
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		gotPending, gotAfter, gotRemoved, err = PrepareTxAttachmentGC(ctx, tx, "l-1", "tx-1", newAtts, e.now)
		return err
	})
	if err != nil {
		t.Fatalf("prepare tx: %v", err)
	}
	if gotPending == nil || gotAfter == nil || len(gotRemoved) != 1 || gotRemoved[0] != file1.ID {
		t.Fatalf("prepare pending=%v gcAfter=%v removed=%#v want id=%s", gotPending, gotAfter, gotRemoved, file1.ID)
	}
	wantDeadline := store.FormatTime(e.now.Add(24 * time.Hour))
	if gotAfter != wantDeadline {
		t.Fatalf("gcAfter = %v want %s", gotAfter, wantDeadline)
	}
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(), `UPDATE read_tx_projection SET attachments_json=?, pending_attachment_gc_json=?, attachment_gc_after=?
			WHERE ledger_id='l-1' AND sync_id='tx-1'`, string(mustJSON(newAtts)), gotPending, gotAfter); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("write pending row: %v", err)
	}

	// 23 小时后未到期。
	if n, err := ExpirePendingAttachmentGC(ctx, e.st, e.now.Add(23*time.Hour), 128, nil); err != nil || n != 0 {
		t.Fatalf("expire before deadline = %d err=%v", n, err)
	}
	var pending string
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json FROM read_tx_projection WHERE sync_id='tx-1'`).Scan(&pending); err != nil || pending == "" {
		t.Fatalf("pending before deadline = %q err=%v", pending, err)
	}

	// 24h 后到期：新条目不提供可匹配 sha/文件名 → 删除行与物理文件。
	if n, err := ExpirePendingAttachmentGC(ctx, e.st, e.now.Add(25*time.Hour), 128, nil); err != nil || n != 1 {
		t.Fatalf("expire at deadline = %d err=%v", n, err)
	}
	var cnt int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, file1.ID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("attachment row after expire = %d err=%v", cnt, err)
	}
	if _, err := os.Stat(file1.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("file still exists after expire: %v", err)
	}
	var pendingAfter, gcAfterAfter sql.NullString
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE sync_id='tx-1'`).Scan(&pendingAfter, &gcAfterAfter); err != nil {
		t.Fatalf("read projection: %v", err)
	}
	if pendingAfter.Valid || gcAfterAfter.Valid {
		t.Fatalf("pending/gc_after not cleared: %+v %+v", pendingAfter, gcAfterAfter)
	}

	// 保留场景：pending 中的 sha 与新不完整条目引用 sha 匹配 → 保留并清 deadline。
	file2, err := e.svc.Upload(ctx, owner, "L1", "keep.png", "image/png", []byte("f2"))
	if err != nil {
		t.Fatalf("upload f2: %v", err)
	}
	atts2 := []any{map[string]any{"cloudFileId": file2.ID, "fileName": "keep.png"}}
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
		(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,source_change_id)
		VALUES ('l-1','tx-2',?, 'expense', 1, ?, ?, 1)`, owner, store.FormatTime(e.now), string(mustJSON(atts2))); err != nil {
		t.Fatalf("insert tx-2: %v", err)
	}
	pendingMap := map[string][]string{file2.ID: {"keep.png"}}
	pendingJSON, _ := json.Marshal(pendingMap)
	// 新值缺 cloudFileId 但 fileName 为 sha_<sha>.*，按上游规则与新值条目补齐。
	newAtts2 := []any{map[string]any{"fileName": "sha_" + file2.SHA256 + ".png"}}
	if _, err := e.st.DB().ExecContext(context.Background(), `UPDATE read_tx_projection SET attachments_json=?, pending_attachment_gc_json=?, attachment_gc_after=?
		WHERE sync_id='tx-2'`, string(mustJSON(newAtts2)), string(pendingJSON), store.FormatTime(e.now)); err != nil {
		t.Fatalf("prepare retain row: %v", err)
	}
	// 再加一条只有本地文件名、没有 cloudFileId 的未完成条目，按本地文件名保留。
	file3, err := e.svc.Upload(ctx, owner, "L1", "legacy.png", "image/png", []byte("f3"))
	if err != nil {
		t.Fatalf("upload f3: %v", err)
	}
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
		(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,source_change_id)
		VALUES ('l-1','tx-3',?, 'expense', 1, ?, ?, 1)`, owner, store.FormatTime(e.now), string(mustJSON([]any{map[string]any{"cloudFileId": file3.ID, "fileName": "legacy.png"}}))); err != nil {
		t.Fatalf("insert tx-3: %v", err)
	}
	p3, _ := json.Marshal(map[string][]string{file3.ID: {"legacy.png"}})
	if _, err := e.st.DB().ExecContext(context.Background(), `UPDATE read_tx_projection SET attachments_json=?, pending_attachment_gc_json=?, attachment_gc_after=?
		WHERE sync_id='tx-3'`, string(mustJSON([]any{map[string]any{"fileName": "legacy.png"}})), string(p3), store.FormatTime(e.now)); err != nil {
		t.Fatalf("prepare legacy retain row: %v", err)
	}

	// 批量上限 1：两条到期行只处理一条。
	n, err := ExpirePendingAttachmentGC(ctx, e.st, e.now.Add(25*time.Hour), 1, nil)
	if err != nil || n != 1 {
		t.Fatalf("bounded expire = %d err=%v", n, err)
	}
	// 再跑一批处理剩下一条。
	if n, err := ExpirePendingAttachmentGC(ctx, e.st, e.now.Add(25*time.Hour), 128, nil); err != nil || n != 1 {
		t.Fatalf("second expire = %d err=%v", n, err)
	}
	for _, fid := range []string{file2.ID, file3.ID} {
		if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, fid).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("retained row %s count=%d err=%v", fid, cnt, err)
		}
	}
	for _, syncID := range []string{"tx-2", "tx-3"} {
		var p, g sql.NullString
		if err := e.st.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE sync_id=?`, syncID).Scan(&p, &g); err != nil {
			t.Fatalf("read %s: %v", syncID, err)
		}
		if g.Valid {
			t.Fatalf("%s gc_after should be cleared", syncID)
		}
		if !p.Valid || p.String == "" {
			t.Fatalf("%s pending should keep retained id, got %+v", syncID, p)
		}
	}
	_ = editor
}

func TestExpirePendingGCReleasesMultipleRowsForSameUser(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	owner := e.users["owner"]

	upload := func(name string, data []byte) *Attachment {
		t.Helper()
		row, err := e.svc.Upload(ctx, owner, "L1", name, "image/png", data)
		if err != nil {
			t.Fatalf("upload %s: %v", name, err)
		}
		return row
	}
	f1 := upload("f1.png", []byte("one"))
	f2 := upload("f2.png", []byte("two"))
	keep := upload("keep.png", []byte("keep"))

	insertRow := func(syncID, attachmentsJSON, pendingJSON string, due bool) {
		t.Helper()
		var after any
		var pending any
		if due {
			after = store.FormatTime(e.now)
			pending = pendingJSON
		}
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
			(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,pending_attachment_gc_json,attachment_gc_after,source_change_id)
			VALUES ('l-1',?,?, 'expense', 1, ?, ?, ?, ?, 1)`,
			syncID, owner, store.FormatTime(e.now), attachmentsJSON, pending, after); err != nil {
			t.Fatalf("insert %s: %v", syncID, err)
		}
	}
	// 同用户两条到期行各自释放一个附件（pending 条目名字与新值不完全匹配 → 不保留）。
	pending1, _ := json.Marshal(map[string][]string{f1.ID: {"old-name-1.png"}})
	pending2, _ := json.Marshal(map[string][]string{f2.ID: {"old-name-2.png"}})
	insertRow("tx-a", `[{"fileName":"incomplete.png"}]`, string(pending1), true)
	insertRow("tx-b", `[{"fileName":"incomplete.png"}]`, string(pending2), true)
	// 对照：第三条到期行释放 keep，但另一条投影仍引用它 → 保留行与文件。
	pendingKeep, _ := json.Marshal(map[string][]string{keep.ID: {"old-keep.png"}})
	insertRow("tx-c", `[{"fileName":"incomplete.png"}]`, string(pendingKeep), true)
	insertRow("tx-proof", `[{"cloudFileId":"`+keep.ID+`","fileName":"keep.png"}]`, "", false)

	n, err := ExpirePendingAttachmentGC(ctx, e.st, e.now.Add(25*time.Hour), 128, nil)
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if n != 3 {
		t.Fatalf("processed = %d, want 3", n)
	}
	for _, row := range []*Attachment{f1, f2} {
		var cnt int
		if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, row.ID).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("released attachment row %s count=%d err=%v", row.ID, cnt, err)
		}
		if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
			t.Fatalf("released attachment file %s still exists: %v", row.StoragePath, err)
		}
	}
	var cnt int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, keep.ID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("referenced keep attachment count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(keep.StoragePath); err != nil {
		t.Fatalf("referenced keep attachment file removed: %v", err)
	}
	for _, syncID := range []string{"tx-a", "tx-b", "tx-c"} {
		var pending, after sql.NullString
		if err := e.st.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after
			FROM read_tx_projection WHERE ledger_id='l-1' AND sync_id=?`, syncID).Scan(&pending, &after); err != nil {
			t.Fatalf("read %s: %v", syncID, err)
		}
		if pending.Valid || after.Valid {
			t.Fatalf("%s pending/deadline not cleared: %+v %+v", syncID, pending, after)
		}
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestGCCollectorLedgerSharedRefsAndCategory(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	owner := e.users["owner"]
	editor := e.users["editor"]

	f1, err := e.svc.Upload(ctx, owner, "L1", "a.png", "image/png", []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	f2, err := e.svc.Upload(ctx, editor, "L1", "b.png", "image/png", []byte("b"))
	if err != nil {
		t.Fatal(err)
	}
	insertTx := func(ledger, syncID, userID, fid string) {
		atts, _ := json.Marshal([]any{map[string]any{"cloudFileId": fid, "fileName": "x.png"}})
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection
			(ledger_id,sync_id,user_id,tx_type,amount,happened_at,attachments_json,source_change_id)
			VALUES (?,?,?, 'expense', 1, ?, ?, 1)`, ledger, syncID, userID, store.FormatTime(e.now), string(atts)); err != nil {
			t.Fatalf("insert tx %s: %v", syncID, err)
		}
	}
	insertTx("l-1", "tx-a", owner, f1.ID)
	insertTx("l-1", "tx-b", editor, f1.ID)
	insertTx("l-1", "tx-c", editor, f2.ID)

	// 删除 tx-a 后 file1 仍被另一用户投影引用 → 保留。
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, collector := WithGCCollector(ctx)
		ids, err := CollectTxAttachmentFileIDs(gcCtx, tx, "l-1", "tx-a")
		if err != nil {
			return err
		}
		if len(ids) != 1 || ids[0] != f1.ID {
			t.Fatalf("collected ids = %v", ids)
		}
		if _, err := tx.ExecContext(context.Background(), `DELETE FROM read_tx_projection WHERE ledger_id='l-1' AND sync_id='tx-a'`); err != nil {
			return err
		}
		ScheduleLedgerGC(gcCtx, "l-1", ids)
		return collector.Flush(gcCtx, tx)
	})
	if err != nil {
		t.Fatalf("delete tx-a: %v", err)
	}
	var cnt int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, f1.ID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("shared ref file1 must remain count=%d err=%v", cnt, err)
	}

	// 删除 tx-b 与 tx-c，二者都无引用 → 删行，提交后 unlink。
	var paths []string
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, collector := WithGCCollector(ctx)
		for _, id := range []string{"tx-b", "tx-c"} {
			ids, err := CollectTxAttachmentFileIDs(gcCtx, tx, "l-1", id)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(context.Background(), `DELETE FROM read_tx_projection WHERE ledger_id='l-1' AND sync_id=?`, id); err != nil {
				return err
			}
			ScheduleLedgerGC(gcCtx, "l-1", ids)
		}
		if err := collector.Flush(gcCtx, tx); err != nil {
			return err
		}
		paths = append(paths, collector.unlinks...)
		return nil
	})
	if err != nil {
		t.Fatalf("delete tx-b/c: %v", err)
	}
	for _, fid := range []string{f1.ID, f2.ID} {
		if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, fid).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("orphan %s count=%d err=%v", fid, cnt, err)
		}
	}
	// Flush 只收集路径；事务提交后由调用方 unlink。
	if len(paths) != 2 {
		t.Fatalf("unlink paths = %v", paths)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("file should still exist before Unlink: %v", err)
		}
	}
	UnlinkFiles(nil, paths)
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("file should be unlinked: %v", err)
		}
	}

	// 分类图标：先被自身/子分类引用则保留，全部解除后清理。
	icon, err := e.svc.UploadCategoryIcon(ctx, owner, "cat.png", "image/png", []byte("cat-icon"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO user_category_projection(user_id,sync_id,name,kind,icon_cloud_file_id,source_change_id)
		VALUES (?, 'cat-1', 'Food', 'expense', ?, 1)`, owner, icon.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO user_category_projection(user_id,sync_id,name,kind,parent_name,icon_cloud_file_id,source_change_id)
		VALUES (?, 'cat-2', 'Coffee', 'expense', 'Food', ?, 1)`, owner, icon.ID); err != nil {
		t.Fatal(err)
	}
	// 用事务删除父分类前先收集（自身 + 子分类图标），删行后 flush 仍被 cat-2 引用 → 保留。
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, collector := WithGCCollector(ctx)
		ids, err := CollectCategoryIconFileIDs(gcCtx, tx, owner, "cat-1")
		if err != nil {
			return err
		}
		if len(ids) != 1 || ids[0] != icon.ID {
			t.Fatalf("category icon ids = %v", ids)
		}
		if _, err := tx.ExecContext(context.Background(), `DELETE FROM user_category_projection WHERE user_id=? AND sync_id='cat-1'`, owner); err != nil {
			return err
		}
		ScheduleUserGC(gcCtx, owner, ids)
		return collector.Flush(gcCtx, tx)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, icon.ID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("icon still referenced by child must remain count=%d err=%v", cnt, err)
	}
	// 删除子分类后 flush → 图标行删除、物理文件 unlink。
	var iconPaths []string
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, collector := WithGCCollector(ctx)
		ids, err := CollectCategoryIconFileIDs(gcCtx, tx, owner, "cat-2")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(context.Background(), `DELETE FROM user_category_projection WHERE user_id=? AND sync_id='cat-2'`, owner); err != nil {
			return err
		}
		ScheduleUserGC(gcCtx, owner, ids)
		if err := collector.Flush(gcCtx, tx); err != nil {
			return err
		}
		iconPaths = append(iconPaths, collector.unlinks...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, icon.ID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("icon row count=%d err=%v", cnt, err)
	}
	UnlinkFiles(nil, iconPaths)
	if _, err := os.Stat(icon.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("icon file still exists: %v", err)
	}
}

func TestRemoveEmptyParentsSafe(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "u", "l", "ab", "cd")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "f.bin")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 非空目录：Remove 失败即停，不应删上层。
	RemoveEmptyParents(file, root)
	if _, err := os.Stat(nested); err != nil {
		t.Fatalf("non-empty dir removed: %v", err)
	}
	// 删文件后应逐级删到 root 之下，但保留 root 本身。
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	RemoveEmptyParents(file, root)
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "u")); !os.IsNotExist(err) {
		t.Fatalf("nested dirs should be removed: %v", err)
	}
	// 非空上层不越级：在 root/u 放个文件后重建 deeper 空目录。
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(root, "u", "keep.txt")
	if err := os.WriteFile(keep, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	RemoveEmptyParents(filepath.Join(nested, "ghost"), root)
	if _, err := os.Stat(filepath.Join(root, "u")); err != nil {
		t.Fatalf("non-empty ancestor should remain: %v", err)
	}
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatalf("empty dirs should be removed even without file: %v", err)
	}
	// 根外路径不动。
	outside := t.TempDir()
	outFile := filepath.Join(outside, "o.bin")
	RemoveEmptyParents(outFile, root)
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside dir touched: %v", err)
	}
}

func TestImageCacheConsumeTTLUserAndResolve(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	cache := NewImageCache(e.st, e.root, func() time.Time { return e.now }, time.Minute)
	id := cache.StoreImage(e.users["owner"], "image/png", []byte("img"))
	if id == "" {
		t.Fatal("empty image id")
	}
	if _, _, ok := cache.ConsumeImage(ctx, e.users["editor"], id); ok {
		t.Fatal("wrong user must not consume")
	}
	if _, _, ok := cache.ConsumeImage(ctx, e.users["owner"], id); !ok {
		t.Fatal("owner consume failed after wrong user")
	}
	if _, _, ok := cache.ConsumeImage(ctx, e.users["owner"], id); ok {
		t.Fatal("image must be one-shot")
	}
	// TTL 过期。
	id2 := cache.StoreImage(e.users["owner"], "image/jpeg", []byte("img2"))
	e.now = e.now.Add(2 * time.Minute)
	if _, _, ok := cache.ConsumeImage(ctx, e.users["owner"], id2); ok {
		t.Fatal("expired image must miss")
	}

	// Resolve：同事务入库、路径、去重与扩展名。
	data := []byte("screenshot-bytes")
	var firstID string
	err := e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, _ := WithGCCollector(ctx)
		var err error
		firstID, err = cache.ResolveImageToAttachment(gcCtx, tx, "l-1", e.users["editor"], "img", "image/webp", data)
		return err
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	var storagePath, fileName, sha string
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT storage_path, file_name, sha256 FROM attachment_files WHERE id=?`, firstID).Scan(&storagePath, &fileName, &sha); err != nil {
		t.Fatalf("read attachment: %v", err)
	}
	if fileName != "screenshot.webp" || sha != shaOf(data) || !strings.Contains(storagePath, string(filepath.Separator)+filepath.Join(e.users["owner"], "L1", shaOf(data)[:2])+string(filepath.Separator)) {
		t.Fatalf("resolved path/name = %s %s %s", storagePath, fileName, sha)
	}
	if !strings.HasSuffix(filepath.Base(storagePath), "_screenshot.webp") {
		t.Fatalf("storage base = %s", filepath.Base(storagePath))
	}
	if _, err := os.Stat(storagePath); err != nil {
		t.Fatalf("resolved file missing: %v", err)
	}
	// 同 sha 再次落盘复用旧行，不产生第二个文件。
	var secondID string
	err = e.st.WithTx(ctx, func(tx *sql.Tx) error {
		gcCtx, _ := WithGCCollector(ctx)
		var err error
		secondID, err = cache.ResolveImageToAttachment(gcCtx, tx, "l-1", e.users["owner"], "img2", "image/png", data)
		return err
	})
	if err != nil || secondID != firstID {
		t.Fatalf("dedup resolve id=%s want %s err=%v", secondID, firstID, err)
	}
	var cnt int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id='l-1'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("attachment count = %d err=%v", cnt, err)
	}
	for mime, want := range map[string]string{
		"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "image/gif": ".gif", "application/octet-stream": ".bin",
	} {
		if got := screenshotExt(mime); got != want {
			t.Errorf("screenshotExt(%q) = %q want %q", mime, got, want)
		}
	}
}

func TestGCLoopComponentRunOnceSuccessfulAndFailureIntervals(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()

	var calls atomic.Int32
	var successMode int32 = 1
	nowVal := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	loop := NewGCLoop(e.st,
		WithGCLoopBatchLimit(2),
		WithGCLoopClock(func() time.Time { return nowVal }),
		WithGCLoopRunner(func(ctx context.Context, st *store.Store, now time.Time, limit int, logger *slog.Logger) (int, error) {
			n := calls.Add(1)
			if atomic.LoadInt32(&successMode) == 0 {
				return 0, errors.New("boom")
			}
			if n == 1 {
				return limit, nil // 满批 → 快速再跑
			}
			return 0, nil // 未满批 → 长等待
		}),
		WithGCLoopIntervals(5*time.Millisecond, 200*time.Millisecond),
	)
	if err := loop.Start(ctx); err != nil {
		t.Fatalf("gc loop start: %v", err)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("saturated batch should trigger quick follow-up, calls=%d", calls.Load())
	}
	// 不满足满批后进入 200ms 等待：短窗口内不应继续刷调用。
	beforeWait := calls.Load()
	time.Sleep(60 * time.Millisecond)
	if got := calls.Load(); got != beforeWait {
		t.Fatalf("idle wait violated: calls %d -> %d", beforeWait, got)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := loop.Close(closeCtx); err != nil {
		t.Fatalf("gc loop close: %v", err)
	}
	if loop.Name() != "attachment-gc" {
		t.Fatalf("name = %q", loop.Name())
	}
}
