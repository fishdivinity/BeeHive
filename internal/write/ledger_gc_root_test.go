package write

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestDeleteLedgerAttachmentCleanupHonorsStorageRoot(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	insideDir := filepath.Join(root, "u1", "ab")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(insideDir, "in.bin")
	outside := filepath.Join(outsideDir, "secret.txt")
	for _, path := range []string{inside, outside} {
		if err := os.WriteFile(path, []byte("gc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	env := newTestEnv(t, WithAttachmentStorageRoot(root), WithLogger(logger))
	linkPath := filepath.Join(root, "link.bin")
	linkCreated := false
	if err := os.Symlink(outside, linkPath); err == nil {
		linkCreated = true
	}
	insert := func(id, path string) {
		t.Helper()
		if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO attachment_files(id,ledger_id,user_id,sha256,size_bytes,storage_path,attachment_kind,created_at)
			VALUES (?, ?, ?, ?, 2, ?, 'transaction', ?)`,
			id, testLedgerI, testUser1, id, path, store.FormatTime(env.now)); err != nil {
			t.Fatalf("insert attachment %s: %v", id, err)
		}
	}
	insert("af-in", inside)
	insert("af-out", outside)
	if linkCreated {
		insert("af-link", linkPath)
	}
	sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1", "DELETE", "")
	if _, err := env.eng.DeleteLedger(env.ctx, sc); err != nil {
		t.Fatalf("delete ledger: %v", err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside attachment should be removed: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside attachment must not be removed: %v", err)
	}
	if linkCreated {
		if _, err := os.Lstat(linkPath); err != nil {
			t.Fatalf("escaping symlink should not be removed: %v", err)
		}
	}
	if !strings.Contains(logs.String(), "delete_ledger unlink skipped: path outside storage root") {
		t.Fatalf("expected outside-root warning, got %q", logs.String())
	}
	var rows int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = ?`, testLedgerI).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("attachment rows after delete = %d err=%v", rows, err)
	}
}

func TestCleanupAttachmentFileWithoutRootKeepsLegacyBehavior(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "legacy.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupAttachmentFile(nil, "L1", outside, "", "")
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("unrooted legacy cleanup should delete directly: %v", err)
	}
}

// TestDeleteLedgerEmptyRootFallsBackToDefaultRoot 验证 ATTACHMENT_STORAGE_DIR
// 为空时账本删除仍按默认附件根清理，根外 storage_path 不会被删除。
func TestDeleteLedgerEmptyRootFallsBackToDefaultRoot(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	insideDir := filepath.Join(work, "data", "attachments", "u1", "ab")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(insideDir, "in.bin")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	for _, path := range []string{inside, outside} {
		if err := os.WriteFile(path, []byte("gc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	env := newTestEnv(t, WithLogger(logger))
	insert := func(id, path string) {
		t.Helper()
		if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO attachment_files(id,ledger_id,user_id,sha256,size_bytes,storage_path,attachment_kind,created_at)
			VALUES (?, ?, ?, ?, 2, ?, 'transaction', ?)`,
			id, testLedgerI, testUser1, id, path, store.FormatTime(env.now)); err != nil {
			t.Fatalf("insert attachment %s: %v", id, err)
		}
	}
	insert("af-in", inside)
	insert("af-out", outside)
	sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1", "DELETE", "")
	if _, err := env.eng.DeleteLedger(env.ctx, sc); err != nil {
		t.Fatalf("delete ledger: %v", err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside default-root attachment should be removed: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside attachment must survive empty-root fallback: %v", err)
	}
	if !strings.Contains(logs.String(), "delete_ledger unlink skipped: path outside storage root") {
		t.Fatalf("expected outside-root warning, got %q", logs.String())
	}
}

// TestDeleteLedgerSkipsFinalSymlinkInsideRoot 验证指向根内文件的末级符号链接
// 不会被解引用删除，链接与目标文件都保留。
func TestDeleteLedgerSkipsFinalSymlinkInsideRoot(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "u1", "ab", "target.bin")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "u1", "ab", "link.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	env := newTestEnv(t, WithAttachmentStorageRoot(root), WithLogger(logger))
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO attachment_files(id,ledger_id,user_id,sha256,size_bytes,storage_path,attachment_kind,created_at)
		VALUES ('af-link', ?, ?, 'af-link', 6, ?, 'transaction', ?)`,
		testLedgerI, testUser1, link, store.FormatTime(env.now)); err != nil {
		t.Fatalf("insert attachment row: %v", err)
	}
	sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1", "DELETE", "")
	if _, err := env.eng.DeleteLedger(env.ctx, sc); err != nil {
		t.Fatalf("delete ledger: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("final symlink should be skipped, not removed: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target inside root must survive ledger cleanup: %v", err)
	}
	if !strings.Contains(logs.String(), "delete_ledger unlink skipped: path outside storage root") {
		t.Fatalf("expected skipped-symlink warning, got %q", logs.String())
	}
	var rows int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = ?`, testLedgerI).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("attachment rows after delete = %d err=%v", rows, err)
	}
}
