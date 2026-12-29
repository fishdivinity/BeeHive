package attach

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func stagingFileCount(t *testing.T, root string) int {
	t.Helper()
	dir := filepath.Join(root, UploadStagingDir)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return 0
	}
	return countRegularFiles(t, dir)
}

func TestStagedUploadCommitDedupAndCleanup(t *testing.T) {
	env := newTestEnv(t, 64<<20)
	ctx := context.Background()
	data := []byte("staged-attachment-\x00-\xff-中文")

	staged, err := env.svc.NewStagedUpload()
	if err != nil {
		t.Fatalf("NewStagedUpload: %v", err)
	}
	if _, err := staged.Write(data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if staged.Size() != int64(len(data)) {
		t.Fatalf("Size = %d, want %d", staged.Size(), len(data))
	}
	if err := staged.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	row, err := env.svc.CommitStagedUpload(ctx, env.users["editor"], "L1", `..\evil\receipt name.txt`, "text/plain", staged)
	if err != nil {
		t.Fatalf("CommitStagedUpload: %v", err)
	}
	staged.Cleanup()
	if row == nil || row.SHA256 != shaOf(data) || row.SizeBytes != int64(len(data)) {
		t.Fatalf("committed row = %+v", row)
	}
	if !row.FileName.Valid || row.FileName.String != "receipt name.txt" {
		t.Fatalf("committed file_name = %+v", row.FileName)
	}
	if !row.MimeType.Valid || row.MimeType.String != "text/plain" {
		t.Fatalf("committed mime_type = %+v", row.MimeType)
	}
	fileData, err := os.ReadFile(row.StoragePath)
	if err != nil || string(fileData) != string(data) {
		t.Fatalf("stored bytes = %q err=%v", fileData, err)
	}
	if got := stagingFileCount(t, env.root); got != 0 {
		t.Fatalf("staging files after commit = %d, want 0", got)
	}
	if got := countRegularFiles(t, env.root); got != 1 {
		t.Fatalf("regular files after commit = %d, want 1", got)
	}

	dupStage, err := env.svc.NewStagedUpload()
	if err != nil {
		t.Fatalf("NewStagedUpload for dedup: %v", err)
	}
	if _, err := dupStage.Write(data); err != nil {
		t.Fatalf("dedup Write: %v", err)
	}
	if err := dupStage.Close(); err != nil {
		t.Fatalf("dedup Close: %v", err)
	}
	dup, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "L1", "another.txt", "text/plain", dupStage)
	if err != nil {
		t.Fatalf("dedup CommitStagedUpload: %v", err)
	}
	if dup.ID != row.ID {
		t.Fatalf("dedup id = %s, want %s", dup.ID, row.ID)
	}
	if got := stagingFileCount(t, env.root); got != 0 {
		t.Fatalf("staging files after dedup = %d, want 0", got)
	}
	if got := countRegularFiles(t, env.root); got != 1 {
		t.Fatalf("regular files after dedup = %d, want 1", got)
	}
	if got := countRows(t, env.st.DB(), `SELECT COUNT(*) FROM attachment_files`); got != 1 {
		t.Fatalf("attachment rows after dedup = %d, want 1", got)
	}
}

func TestStagedUploadErrorsCleanup(t *testing.T) {
	ctx := context.Background()

	env := newTestEnv(t, 32)
	stage := func(t *testing.T, data []byte, closeFile bool) *StagedUpload {
		t.Helper()
		staged, err := env.svc.NewStagedUpload()
		if err != nil {
			t.Fatalf("NewStagedUpload: %v", err)
		}
		if len(data) > 0 {
			if _, err := staged.Write(data); err != nil {
				t.Fatalf("Write: %v", err)
			}
		}
		if closeFile {
			if err := staged.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
		return staged
	}
	assertClean := func(t *testing.T) {
		t.Helper()
		if got := stagingFileCount(t, env.root); got != 0 {
			t.Fatalf("staging files = %d, want 0", got)
		}
		if got := countRegularFiles(t, env.root); got != 0 {
			t.Fatalf("regular files = %d, want 0", got)
		}
		if got := countRows(t, env.st.DB(), `SELECT COUNT(*) FROM attachment_files`); got != 0 {
			t.Fatalf("attachment rows = %d, want 0", got)
		}
	}

	t.Run("empty", func(t *testing.T) {
		s := stage(t, nil, true)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "L1", "a.txt", "text/plain", s); !errors.Is(err, ErrFileEmpty) {
			t.Fatalf("empty commit error = %v, want ErrFileEmpty", err)
		}
		assertClean(t)
	})
	t.Run("too_large", func(t *testing.T) {
		s := stage(t, []byte("012345678901234567890123456789012"), true)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "L1", "a.txt", "text/plain", s); !errors.Is(err, ErrUploadTooLarge) {
			t.Fatalf("oversize commit error = %v, want ErrUploadTooLarge", err)
		}
		assertClean(t)
	})
	t.Run("missing_ledger", func(t *testing.T) {
		s := stage(t, []byte("ok"), true)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "NOPE", "a.txt", "text/plain", s); !errors.Is(err, ErrLedgerNotFound) {
			t.Fatalf("missing ledger error = %v, want ErrLedgerNotFound", err)
		}
		assertClean(t)
	})
	t.Run("viewer", func(t *testing.T) {
		s := stage(t, []byte("ok"), true)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["viewer"], "L1", "a.txt", "text/plain", s); !errors.Is(err, ErrLedgerNotFound) {
			t.Fatalf("viewer error = %v, want ErrLedgerNotFound", err)
		}
		assertClean(t)
	})
	t.Run("not_closed", func(t *testing.T) {
		s := stage(t, []byte("ok"), false)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "L1", "a.txt", "text/plain", s); !errors.Is(err, errInvalidStagedUpload) {
			t.Fatalf("unclosed commit error = %v, want errInvalidStagedUpload", err)
		}
		assertClean(t)
	})
	t.Run("abandoned", func(t *testing.T) {
		s := stage(t, []byte("ok"), false)
		s.Cleanup()
		assertClean(t)
	})
	t.Run("insert_failure_rolls_back_file", func(t *testing.T) {
		if _, err := env.st.DB().ExecContext(context.Background(), `CREATE TRIGGER fail_attachment_insert
			BEFORE INSERT ON attachment_files BEGIN
			SELECT RAISE(ABORT, 'injected failure');
			END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		t.Cleanup(func() {
			_, _ = env.st.DB().ExecContext(context.Background(), `DROP TRIGGER IF EXISTS fail_attachment_insert`)
		})
		s := stage(t, []byte("ok"), true)
		if _, err := env.svc.CommitStagedUpload(ctx, env.users["owner"], "L1", "a.txt", "text/plain", s); err == nil {
			t.Fatal("commit with failing insert unexpectedly succeeded")
		}
		assertClean(t)
	})
}

func TestUploadStagingDirSkippedByCleanupScans(t *testing.T) {
	if !IsNonAttachmentDir(UploadStagingDir) || !IsRegenerableCacheDir(UploadStagingDir) {
		t.Fatalf("staging dir %q must be skipped by backup/restore/orphan scans", UploadStagingDir)
	}
}

func TestNewStagedUploadRemovesStaleFiles(t *testing.T) {
	env := newTestEnv(t, 1024)
	dir := filepath.Join(env.root, UploadStagingDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "upload-stale")
	fresh := filepath.Join(dir, "upload-fresh")
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := env.now.Add(-48 * time.Hour)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fresh, env.now, env.now); err != nil {
		t.Fatal(err)
	}
	staged, err := env.svc.NewStagedUpload()
	if err != nil {
		t.Fatalf("NewStagedUpload: %v", err)
	}
	t.Cleanup(staged.Cleanup)
	t.Cleanup(func() { _ = os.Remove(fresh) })
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale staging file still present: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh staging file removed: %v", err)
	}
}
