package admin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/store"
)

func writeCleanupFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *adminEnv) seedAttachment(id, userID, ledgerID, path string) {
	e.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES (?, ?, ?, 'sha', 1, 'f.bin', ?, 'transaction', ?)`,
		id, ledgerID, userID, path, store.FormatTime(e.now))
}

func (e *adminEnv) scalarInt(query string, args ...any) int {
	var out int
	if err := e.st.DB().QueryRow(query, args...).Scan(&out); err != nil {
		panic(err)
	}
	return out
}

func (e *adminEnv) scalarString(query string, args ...any) string {
	var out string
	if err := e.st.DB().QueryRow(query, args...).Scan(&out); err != nil {
		panic(err)
	}
	return out
}

func cleanOneRecord(t *testing.T, env *adminEnv, rec OrphanRecord) (bool, string) {
	t.Helper()
	result, err := env.svc.Clean(context.Background(), []OrphanRecord{rec})
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if result.SuccessCount == 1 {
		if len(result.Failures) != 0 {
			t.Fatalf("success with failures: %+v", result.Failures)
		}
		return true, ""
	}
	if len(result.Failures) != 1 {
		t.Fatalf("unexpected clean result %+v", result)
	}
	return false, result.Failures[0].Error
}

func requireStaleFailure(t *testing.T, ok bool, msg, label string) {
	t.Helper()
	if ok {
		t.Fatalf("%s: forged/stale record was cleaned", label)
	}
	if !strings.Contains(msg, "重新扫描") {
		t.Fatalf("%s: failure %q does not ask for a rescan", label, msg)
	}
}

// TestCleanRejectsForgedRecordsAndPaths asserts that the cleanup endpoint
// derives every deletion from server-side state and ignores all client
// supplied paths, ids that no longer qualify, flags and derived lists.
func TestCleanRejectsForgedRecordsAndPaths(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	root := env.cfg.AttachmentStorageDir
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level) VALUES ('u1', 'cat-ok', 'Cat', 'expense', 1)`)

	keepFile := filepath.Join(root, "u1", "l1", "aa", "keep.bin")
	norefFile := filepath.Join(root, "u1", "l1", "bb", "noref.bin")
	writeCleanupFile(t, keepFile, "keep")
	writeCleanupFile(t, norefFile, "noref")
	env.seedAttachment("att-keep", "u1", "l1", keepFile)
	env.seedAttachment("att-noref", "u1", "l1", norefFile)

	env.seedTx("l1", "tx-good", "u1", 3, map[string]any{
		"category_sync_id": "cat-ok", "category_name": "OK",
		"attachments_json": `[{"cloudFileId":"att-keep"}]`,
	})
	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, category_sync_id, amount)
		VALUES ('l1', 'bud-good', 'u1', 'monthly', 'cat-ok', 100)`)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (70, 'ledger', 'l1', 'l1', 'u1', 'transaction', 'tx-good', 'upsert', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.exec(`INSERT INTO seq_counter(name, value) VALUES ('change_log', 70)
		ON CONFLICT(name) DO UPDATE SET value = 70`)

	// Files that are outside the storage root or never attachment rows.
	outsideFile := filepath.Join(env.root, "secret.txt")
	writeCleanupFile(t, outsideFile, "secret")
	thumbnailFile := filepath.Join(root, ".thumbnails", "cache.jpg")
	writeCleanupFile(t, thumbnailFile, "cache")
	avatarFile := filepath.Join(root, "profile-avatars", "u1", "avatar.png")
	writeCleanupFile(t, avatarFile, "avatar")
	diskFile := filepath.Join(root, "u1", "l1", "cc", "disk.bin")
	writeCleanupFile(t, diskFile, "disk")
	diskFile2 := filepath.Join(root, "u1", "l1", "dd", "disk2.bin")
	writeCleanupFile(t, diskFile2, "disk2")

	for _, tc := range []struct {
		name string
		rec  OrphanRecord
	}{
		{"outside root", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(outsideFile), CanClean: true}},
		{"parent escape", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(filepath.Join("..", "secret.txt")), CanClean: true}},
		{"thumbnail cache", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(thumbnailFile), CanClean: true}},
		{"profile avatar", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(avatarFile), CanClean: true}},
		{"directory", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(filepath.Dir(diskFile)), CanClean: true}},
		{"file has db row", OrphanRecord{Type: OrphanDiskFileNoRow, FilePath: new(keepFile), CanClean: true}},
	} {
		ok, msg := cleanOneRecord(t, env, tc.rec)
		if ok || msg == "" {
			t.Fatalf("%s: clean result ok=%v msg=%q", tc.name, ok, msg)
		}
	}
	for _, path := range []string{outsideFile, thumbnailFile, avatarFile, diskFile} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("protected file %s was deleted: %v", path, err)
		}
	}

	// A referenced attachment must never be deleted, even when the client
	// claims it is unreferenced and supplies an arbitrary file path.
	ok, msg := cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanAttachmentNoRef, RowID: new("att-keep"), UserID: new("u1"),
		FilePath: new(outsideFile), CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged attachment_no_ref on referenced row")
	if n := env.scalarInt(`SELECT COUNT(*) FROM attachment_files WHERE id='att-keep'`); n != 1 {
		t.Fatalf("referenced attachment row deleted")
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("referenced attachment file deleted: %v", err)
	}

	// attachment_file_missing must be recomputed: the file still exists.
	ok, msg = cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanAttachmentFileMissing, RowID: new("att-keep"), CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged attachment_file_missing")
	if n := env.scalarInt(`SELECT COUNT(*) FROM attachment_files WHERE id='att-keep'`); n != 1 {
		t.Fatalf("existing attachment row deleted as file_missing")
	}

	// tx_missing_category must be recomputed: the referenced category exists.
	ok, msg = cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanTxMissingCategory, RowID: new("l1:tx-good"), SyncID: new("tx-good"),
		Extra: map[string]any{"ledger_id": "l1", "sync_id": "tx-good"}, CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged tx_missing_category")
	if got := env.scalarString(`SELECT category_sync_id FROM read_tx_projection WHERE ledger_id='l1' AND sync_id='tx-good'`); got != "cat-ok" {
		t.Fatalf("valid category reference cleared: %q", got)
	}

	ok, msg = cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanBudgetMissingCategory, RowID: new("l1:bud-good"), SyncID: new("bud-good"),
		Extra: map[string]any{"ledger_id": "l1", "sync_id": "bud-good"}, CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged budget_missing_category")
	if got := env.scalarString(`SELECT category_sync_id FROM read_budget_projection WHERE sync_id='bud-good'`); got != "cat-ok" {
		t.Fatalf("valid budget category reference cleared: %q", got)
	}

	// sync_change_missing_entity must be recomputed: the entity exists.
	ok, msg = cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanSyncChangeMissingEntity, RowID: new("70"), CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged sync_change_missing_entity")
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE seq=70`); n != 1 {
		t.Fatalf("valid change_log row deleted")
	}

	// broken_file_ids must be recomputed: att-keep is a live attachment.
	ok, msg = cleanOneRecord(t, env, OrphanRecord{
		Type: OrphanTxRefBrokenAttachment, RowID: new("l1:tx-good"), SyncID: new("tx-good"),
		Extra:    map[string]any{"ledger_id": "l1", "sync_id": "tx-good", "broken_file_ids": []any{"att-keep"}},
		CanClean: true,
	})
	requireStaleFailure(t, ok, msg, "forged broken_file_ids")
	if got := env.scalarString(`SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l1' AND sync_id='tx-good'`); !strings.Contains(got, "att-keep") {
		t.Fatalf("live attachment reference stripped by forged broken ids: %q", got)
	}

	// A real orphan cleans correctly and ignores forged size, title, path and
	// can_clean=false. The file removed is the one from the database row.
	result, err := env.svc.Clean(ctx, []OrphanRecord{{
		Type: OrphanAttachmentNoRef, RowID: new("att-noref"), FilePath: new(outsideFile),
		Title: "forged", Subtitle: "forged", UserID: new("someone-else"), CanClean: false,
	}})
	if err != nil || result.SuccessCount != 1 || len(result.Failures) != 0 {
		t.Fatalf("legit attachment clean = %+v err=%v", result, err)
	}
	if _, err := os.Stat(norefFile); !os.IsNotExist(err) {
		t.Fatalf("real orphan attachment file was not removed: %v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("forged file_path was deleted: %v", err)
	}

	// Disk cleaning ignores can_clean=false and deletes only a regular file
	// that is currently inside the root and absent from the DB.
	result, err = env.svc.Clean(ctx, []OrphanRecord{
		{Type: OrphanDiskFileNoRow, FilePath: new(diskFile), CanClean: false},
		{Type: OrphanDiskFileNoRow, FilePath: new(diskFile2), CanClean: true},
	})
	if err != nil || result.SuccessCount != 2 || len(result.Failures) != 0 {
		t.Fatalf("legit disk clean = %+v err=%v", result, err)
	}
	for _, path := range []string{diskFile, diskFile2} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("disk orphan %s not removed: %v", path, err)
		}
	}
}

// TestCleanRevalidatesStateChanges covers scan to clean transitions for every
// record type that changes eligibility.
func TestCleanRevalidatesStateChanges(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	root := env.cfg.AttachmentStorageDir
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")

	liveFile := filepath.Join(root, "u1", "l1", "aa", "live.bin")
	writeCleanupFile(t, liveFile, "live")
	env.seedAttachment("att-live", "u1", "l1", liveFile)
	missingPath := filepath.Join(root, "u1", "l1", "bb", "missing.bin")
	env.seedAttachment("att-missing", "u1", "l1", missingPath)
	diskFile := filepath.Join(root, "u1", "l1", "cc", "disk.bin")
	writeCleanupFile(t, diskFile, "disk")
	env.seedTx("l1", "tx-cat", "u1", 1, map[string]any{"category_sync_id": "cat-ghost"})
	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, category_sync_id, amount)
		VALUES ('l1', 'bud-1', 'u1', 'monthly', 'cat-ghost', 100)`)
	env.seedTx("l1", "tx-broken", "u1", 2, map[string]any{"attachments_json": `[{"cloudFileId":"att-ghost"}]`})
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (80, 'ledger', 'l1', 'l1', 'u1', 'transaction', 'tx-ghost', 'upsert', '{}', ?, 'd', ?)`,
		store.FormatTime(env.now), store.FormatTime(env.now))
	env.exec(`INSERT INTO seq_counter(name, value) VALUES ('change_log', 80)
		ON CONFLICT(name) DO UPDATE SET value = 80`)

	report, err := env.svc.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	find := func(typ, key string) OrphanRecord {
		t.Helper()
		for _, list := range [][]OrphanRecord{report.DBOrphans, report.FileOrphans, report.SyncOrphans} {
			for _, rec := range list {
				if rec.Type != typ {
					continue
				}
				if rec.RowID != nil && *rec.RowID == key {
					return rec
				}
				if rec.FilePath != nil && *rec.FilePath == key {
					return rec
				}
			}
		}
		t.Fatalf("scan record %s/%s not found", typ, key)
		return OrphanRecord{}
	}
	liveRec := find(OrphanAttachmentNoRef, "att-live")
	missingRec := find(OrphanAttachmentFileMissing, "att-missing")
	diskRec := find(OrphanDiskFileNoRow, diskFile)
	txRec := find(OrphanTxMissingCategory, "l1:tx-cat")
	budgetRec := find(OrphanBudgetMissingCategory, "l1:bud-1")
	brokenRec := find(OrphanTxRefBrokenAttachment, "l1:tx-broken")
	syncRec := find(OrphanSyncChangeMissingEntity, "80")

	// State changes after the scan.
	env.seedTx("l1", "tx-live", "u1", 4, map[string]any{"attachments_json": `[{"cloudFileId":"att-live"}]`})
	writeCleanupFile(t, missingPath, "reappeared")
	env.seedAttachment("att-disk", "u1", "l1", diskFile)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level) VALUES ('u1', 'cat-ghost', 'Ghost', 'expense', 1)`)
	env.seedTx("l1", "tx-ghost", "u1", 5, nil)
	env.seedAttachment("att-ghost", "u1", "l1", filepath.Join(root, "u1", "l1", "dd", "ghost.bin"))
	unrelated := OrphanRecord{Type: OrphanTxMissingCategory, RowID: new("l1:tx-cat"), SyncID: new("tx-cat"),
		Extra: map[string]any{"ledger_id": "l1", "sync_id": "tx-cat"}}

	for _, tc := range []struct {
		name string
		rec  OrphanRecord
	}{
		{"attachment now referenced", liveRec},
		{"attachment file reappeared", missingRec},
		{"disk file now has a row", diskRec},
		{"category now exists", txRec},
		{"budget category now exists", budgetRec},
		{"broken file now exists", brokenRec},
		{"sync entity now exists", syncRec},
		{"unrelated state", unrelated},
	} {
		ok, msg := cleanOneRecord(t, env, tc.rec)
		requireStaleFailure(t, ok, msg, tc.name)
	}
	if _, err := os.Stat(liveFile); err != nil {
		t.Fatalf("now-referenced file removed: %v", err)
	}
	if _, err := os.Stat(missingPath); err != nil {
		t.Fatalf("reappeared file removed: %v", err)
	}
	if _, err := os.Stat(diskFile); err != nil {
		t.Fatalf("disk file with a row removed: %v", err)
	}
	if got := env.scalarString(`SELECT category_sync_id FROM read_tx_projection WHERE ledger_id='l1' AND sync_id='tx-cat'`); got != "cat-ghost" {
		t.Fatalf("tx category cleared after category appeared: %q", got)
	}
	if got := env.scalarString(`SELECT category_sync_id FROM read_budget_projection WHERE sync_id='bud-1'`); got != "cat-ghost" {
		t.Fatalf("budget category cleared after category appeared: %q", got)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE seq=80`); n != 1 {
		t.Fatalf("sync change deleted after entity appeared")
	}
	if got := env.scalarString(`SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l1' AND sync_id='tx-broken'`); !strings.Contains(got, "att-ghost") {
		t.Fatalf("broken reference stripped after attachment appeared: %q", got)
	}
}

// TestScanAndCleanWithRelativeAttachmentRoot runs the default relative
// ATTACHMENT_STORAGE_DIR from a temporary working directory: in-use files are
// neither reported as disk orphans nor deleted.
func TestScanAndCleanWithRelativeAttachmentRoot(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	workDir := t.TempDir()
	t.Chdir(workDir)
	relRoot := "./data/attachments"
	rootAbs := filepath.Join(workDir, "data", "attachments")
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.AttachmentStorageDir = relRoot

	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")

	svc := attach.New(env.st, attach.WithRoot(relRoot), attach.WithClock(func() time.Time { return env.now }))
	row, err := svc.Upload(ctx, "u1", "ext1", "photo.png", "image/png", []byte("in-use-bytes"))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if !filepath.IsAbs(row.StoragePath) {
		t.Fatalf("uploaded path is not absolute: %s", row.StoragePath)
	}
	env.seedTx("l1", "tx-photo", "u1", 1, map[string]any{
		"attachments_json": `[{"cloudFileId":"` + row.ID + `"}]`,
	})
	// Regenerable cache and avatars must be skipped by the orphan scan.
	cacheFile := filepath.Join(rootAbs, ".thumbnails", "cache.jpg")
	writeCleanupFile(t, cacheFile, "cache")
	avatarFile := filepath.Join(rootAbs, "profile-avatars", "u1", "avatar.png")
	writeCleanupFile(t, avatarFile, "avatar")

	report, err := env.svc.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, list := range [][]OrphanRecord{report.DBOrphans, report.FileOrphans, report.SyncOrphans} {
		for _, rec := range list {
			if rec.FilePath != nil && (*rec.FilePath == row.StoragePath || strings.Contains(*rec.FilePath, ".thumbnails")) {
				t.Fatalf("in-use or cache file reported as orphan: %+v", rec)
			}
			if rec.RowID != nil && *rec.RowID == row.ID {
				t.Fatalf("in-use attachment reported as orphan: %+v", rec)
			}
		}
	}
	if report.TotalCount != 0 {
		// A stray file should not exist in this fixture; keep the failure
		// diagnostic explicit.
		t.Fatalf("unexpected orphans with relative root: %+v", report)
	}
	all := append(append(append([]OrphanRecord{}, report.DBOrphans...), report.FileOrphans...), report.SyncOrphans...)
	if result, err := env.svc.Clean(ctx, all); err != nil || len(result.Failures) != 0 {
		t.Fatalf("clean: %+v err=%v", result, err)
	}
	if _, err := os.Stat(row.StoragePath); err != nil {
		t.Fatalf("in-use attachment deleted: %v", err)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM attachment_files WHERE id=?`, row.ID); n != 1 {
		t.Fatalf("in-use attachment row deleted")
	}
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("thumbnail cache touched: %v", err)
	}
}

// TestScanAttachmentReferencesWithWildcardIDs verifies the admin scan uses
// the shared exact JSON reference check instead of LIKE wildcard matching.
func TestScanAttachmentReferencesWithWildcardIDs(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	root := env.cfg.AttachmentStorageDir
	env.seedUser("u1", "u1@example.com", false, true)
	env.seedLedger("l1", "u1", "ext1")

	file := filepath.Join(root, "u1", "l1", "aa", "wild.bin")
	writeCleanupFile(t, file, "x")
	env.seedAttachment("attX_1", "u1", "l1", file)
	env.seedTx("l1", "tx-wild", "u1", 1, map[string]any{
		"attachments_json": `[{"cloudFileId":"attXA1"}]`,
	})
	report, err := env.svc.Scan(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var noref *OrphanRecord
	for i := range report.FileOrphans {
		rec := &report.FileOrphans[i]
		if rec.Type == OrphanAttachmentNoRef && rec.RowID != nil && *rec.RowID == "attX_1" {
			noref = rec
		}
	}
	if noref == nil {
		t.Fatalf("attachment with a wildcard-like id was treated as referenced by a different id")
	}
	ok, msg := cleanOneRecord(t, env, *noref)
	if !ok {
		t.Fatalf("clean wildcard orphan failed: %s", msg)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("wildcard orphan file was not removed: %v", err)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM attachment_files WHERE id='attX_1'`); n != 0 {
		t.Fatalf("wildcard orphan row not removed")
	}
}
