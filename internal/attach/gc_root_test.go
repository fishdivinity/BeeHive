package attach

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeGCFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("gc"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGCCollectorStorageRootUnlinkAndRollback(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	inside := writeGCFile(t, filepath.Join(root, "u1"), "in.bin")
	outside := writeGCFile(t, outsideDir, "secret.txt")
	relative := writeGCFile(t, filepath.Join(root, "u1"), "rel.bin")

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	_, collector := WithGCCollector(context.Background(), root)
	collector.unlinks = []string{inside, outside, filepath.Join("u1", "rel.bin")}
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(outsideDir, escape); err == nil {
		collector.unlinks = append(collector.unlinks, filepath.Join(escape, "secret.txt"))
	} else {
		t.Logf("symlink unavailable: %v", err)
	}
	collector.Unlink(logger)

	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside file should be removed: %v", err)
	}
	if _, err := os.Stat(relative); !os.IsNotExist(err) {
		t.Fatalf("relative inside-root file should be removed: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file must survive GC unlink: %v", err)
	}
	if !strings.Contains(logs.String(), "outside storage root") {
		t.Fatalf("expected skipped warning, got %q", logs.String())
	}

	insideRollback := writeGCFile(t, filepath.Join(root, "u1"), "new.bin")
	outsideRollback := writeGCFile(t, outsideDir, "secret2.txt")
	_, rollbackCollector := WithGCCollector(context.Background(), root)
	rollbackCollector.created = []string{insideRollback, outsideRollback}
	rollbackCollector.Rollback(logger)
	if _, err := os.Stat(insideRollback); !os.IsNotExist(err) {
		t.Fatalf("inside created file should be rolled back: %v", err)
	}
	if _, err := os.Stat(outsideRollback); err != nil {
		t.Fatalf("outside created file must survive rollback: %v", err)
	}

	// 不传根时不校验存储根，只供校验 DB 语义的测试使用。
	legacyFile := writeGCFile(t, outsideDir, "legacy.txt")
	_, legacyCollector := WithGCCollector(context.Background())
	legacyCollector.unlinks = []string{legacyFile}
	legacyCollector.Unlink(nil)
	if _, err := os.Stat(legacyFile); !os.IsNotExist(err) {
		t.Fatalf("unrooted collector should keep legacy direct unlink: %v", err)
	}
}

// TestGCCollectorEmptyRootFallsBackToDefaultRoot 验证生产装配传入空的
// ATTACHMENT_STORAGE_DIR 时仍按默认附件根做包含性校验，根外路径不会被删。
func TestGCCollectorEmptyRootFallsBackToDefaultRoot(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	defaultRoot := filepath.Join(work, "data", "attachments")
	inside := writeGCFile(t, filepath.Join(defaultRoot, "u1"), "in.bin")
	outside := writeGCFile(t, t.TempDir(), "secret.txt")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	_, collector := WithGCCollector(context.Background(), "")
	collector.unlinks = []string{inside, outside}
	collector.Unlink(logger)

	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("inside default-root file should be removed: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file must survive empty-root fallback: %v", err)
	}
	if !strings.Contains(logs.String(), "outside storage root") {
		t.Fatalf("expected outside-root warning, got %q", logs.String())
	}
}

// TestGCCollectorSkipsFinalSymlinkInsideRoot 验证末级符号链接即使指向根内
// 普通文件也不会删除链接目标，链接本身也保留。
func TestGCCollectorSkipsFinalSymlinkInsideRoot(t *testing.T) {
	root := t.TempDir()
	target := writeGCFile(t, filepath.Join(root, "u1"), "target.bin")
	link := filepath.Join(root, "u1", "link.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	_, collector := WithGCCollector(context.Background(), root)
	collector.unlinks = []string{link}
	collector.Unlink(logger)

	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("final symlink should be skipped, not removed: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target inside root must survive GC: %v", err)
	}
	if !strings.Contains(logs.String(), "outside storage root") {
		t.Fatalf("expected skipped-symlink warning, got %q", logs.String())
	}
}
