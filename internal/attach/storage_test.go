package attach

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestResolveStorageRootRelativeToCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	rootDir := filepath.Join(dir, "data", "attachments")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := ResolveStorageRoot("./data/attachments"); got != want {
		t.Fatalf("relative root = %q, want %q", got, want)
	}
	if got := ResolveStorageRoot(""); got != want {
		t.Fatalf("empty root = %q, want default %q", got, want)
	}
}

func TestStoragePathContainmentAndSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "attachments")
	insideDir := filepath.Join(root, "u1", "l1", "aa")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	insideFile := filepath.Join(insideDir, "f.bin")
	if err := os.WriteFile(insideFile, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := ResolveStoragePath(root, filepath.Join("u1", "l1", "aa", "f.bin")); err != nil || got != insideFile {
		t.Fatalf("relative stored path = %q err=%v, want %q", got, err, insideFile)
	}
	for _, bad := range []string{
		outsideFile,
		filepath.Join(root, "..", "outside", "secret.txt"),
		filepath.Join("..", "outside", "secret.txt"),
		filepath.Join(root, "u1", "..", "..", "outside", "secret.txt"),
		"",
		root,
	} {
		if got, err := ResolveStoragePath(root, bad); err == nil {
			t.Fatalf("outside path %q resolved to %q", bad, got)
		}
	}
	if _, _, err := StatStorageFile(root, insideDir); err == nil {
		t.Fatalf("directory accepted as storage file")
	}
	if _, err := RemoveStorageFile(root, insideFile); err != nil {
		t.Fatalf("remove inside file: %v", err)
	}
	if _, err := os.Stat(insideFile); !os.IsNotExist(err) {
		t.Fatalf("inside file still exists: %v", err)
	}
	if _, err := RemoveStorageFile(root, outsideFile); !errors.Is(err, os.ErrNotExist) {
		// A missing file may surface directly; the important part is that the
		// outside path is never deleted.
		t.Logf("remove outside file returned %v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file was deleted: %v", err)
	}

	linkDir := filepath.Join(root, "linkdir")
	if err := os.Symlink(outsideDir, linkDir); err == nil {
		if _, err := ResolveStoragePath(root, filepath.Join(root, "linkdir", "secret.txt")); err == nil {
			t.Fatalf("symlink directory escape resolved")
		}
		_, _ = RemoveStorageFile(root, filepath.Join(root, "linkdir", "secret.txt"))
		if _, err := os.Stat(outsideFile); err != nil {
			t.Fatalf("symlink directory escape deleted outside file: %v", err)
		}
	} else {
		t.Logf("directory symlinks unavailable: %v", err)
	}
	linkFile := filepath.Join(root, "link-file")
	if err := os.Symlink(outsideFile, linkFile); err == nil {
		if _, err := RemoveStorageFile(root, linkFile); err == nil {
			t.Fatalf("symlink file accepted for removal")
		}
		if _, err := os.Stat(outsideFile); err != nil {
			t.Fatalf("symlink file removal touched outside file: %v", err)
		}
	} else {
		t.Logf("file symlinks unavailable: %v", err)
	}
}

func TestAttachmentReferenceScanIsExact(t *testing.T) {
	e := newTestEnv(t, 1<<20)
	ctx := context.Background()
	now := store.FormatTime(e.now)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := e.st.DB().Exec(query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, attachments_json)
		VALUES ('l-1', 'tx-1', ?, 'expense', 1, ?, '[{"cloudFileId":"attXA1"},{"cloudFileId":"attX_1"},{"cloudFileId" : "attSpaced"}]')`,
		e.users["owner"], now)
	exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, pending_attachment_gc_json)
		VALUES ('l-1', 'tx-2', ?, 'expense', 1, ?, '{"attP_1":["f"]}')`, e.users["owner"], now)
	exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, attachments_json)
		VALUES ('l-1', 'tx-bad', ?, 'expense', 1, ?, 'not-json')`, e.users["owner"], now)
	exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-other', ?, 'L-OTHER', 'Other Ledger', 'CNY', 1, ?)`, e.users["editor"], now)
	exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, attachments_json)
		VALUES ('l-other', 'tx-other', ?, 'expense', 1, ?, '[{"cloudFileId":"attOther"}]')`, e.users["editor"], now)
	exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, icon_cloud_file_id)
		VALUES (?, 'cat-1', 'Cat', 'expense', 1, 'iconA1')`, e.users["owner"])

	cases := []struct {
		id   string
		want bool
	}{
		{"attXA1", true},    // exact match
		{"attX_1", true},    // exact match; '_' is literal
		{"attX%1", false},   // '%' must not act as a wildcard
		{"attXA", false},    // substring is not a reference
		{"attSpaced", true}, // JSON whitespace is irrelevant
		{"attP_1", true},    // pending key exact
		{"attP%1", false},   // pending '%' literal
		{"attPA1", false},   // pending substring
		{"iconA1", true},    // category icon exact
		{"icon%1", false},   // category icon wildcard must not match
		{"attOther", false}, // other user's rows do not count
		{"att-missing", false},
	}
	for _, tc := range cases {
		got, err := AttachmentReferencedByUser(ctx, e.st.DB(), e.users["owner"], tc.id)
		if err != nil {
			t.Fatalf("user reference %q: %v", tc.id, err)
		}
		if got != tc.want {
			t.Errorf("user reference %q = %v, want %v", tc.id, got, tc.want)
		}
	}
	if got, err := AttachmentReferencedInLedger(ctx, e.st.DB(), "l-1", "attXA1"); err != nil || !got {
		t.Errorf("ledger reference l-1 attXA1 = %v err=%v, want true", got, err)
	}
	if got, err := AttachmentReferencedInLedger(ctx, e.st.DB(), "l-1", "attOther"); err != nil || got {
		t.Errorf("ledger reference l-1 attOther = %v err=%v, want false", got, err)
	}
	if got, err := AttachmentReferencedInLedger(ctx, e.st.DB(), "l-other", "attOther"); err != nil || !got {
		t.Errorf("ledger reference l-other attOther = %v err=%v, want true", got, err)
	}
	// Category icons are user-scoped, not ledger-scoped.
	if got, err := AttachmentReferencedInLedger(ctx, e.st.DB(), "l-1", "iconA1"); err != nil || got {
		t.Errorf("ledger reference iconA1 = %v err=%v, want false", got, err)
	}
}
