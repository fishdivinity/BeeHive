package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func writeBackupFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestAttachmentBackupExcludesRegenerableCaches 锁定备份拷贝步骤：
// <attachment root>/.thumbnails 下的缩略图会被跳过（恢复时按需重建），
// 而真实附件、分类图标与用户头像在 hardlink 与拷贝回退两条路径中
// 都会保留。
func TestAttachmentBackupExcludesRegenerableCaches(t *testing.T) {
	src := filepath.Join(t.TempDir(), "attachments")
	keep := []string{
		filepath.Join("u1", "L1", "ab", "photo.png"),
		filepath.Join("u1", "category-icons", "cd", "icon.png"),
		filepath.Join("profile-avatars", "u1", "avatar.png"),
	}
	for _, rel := range keep {
		writeBackupFixture(t, filepath.Join(src, rel))
	}
	writeBackupFixture(t, filepath.Join(src, ".thumbnails", "deadbeef.jpg"))
	writeBackupFixture(t, filepath.Join(src, ".thumbnails", "nested", "more.jpg"))
	// 用户目录下同名的目录不是根级缓存。
	nestedKeep := filepath.Join("u1", ".thumbnails", "nested-data.bin")
	writeBackupFixture(t, filepath.Join(src, nestedKeep))

	for _, hardlink := range []bool{true, false} {
		dst := filepath.Join(t.TempDir(), "attachments")
		n, err := copyAttachmentTree(src, dst, hardlink)
		if err != nil {
			t.Fatalf("copyAttachmentTree(hardlink=%v): %v", hardlink, err)
		}
		if _, err := os.Lstat(filepath.Join(dst, ".thumbnails")); !os.IsNotExist(err) {
			t.Fatalf("hardlink=%v: .thumbnails copied into backup: %v", hardlink, err)
		}
		for _, rel := range append(append([]string{}, keep...), nestedKeep) {
			if _, err := os.Stat(filepath.Join(dst, rel)); err != nil {
				t.Fatalf("hardlink=%v: %s missing from backup copy: %v", hardlink, rel, err)
			}
		}
		if want := len(keep) + 1; n != want {
			t.Fatalf("hardlink=%v: copied %d files, want %d", hardlink, n, want)
		}
	}

	// 备份归档由暂存的工作目录构建，因此也要锁定
	// 打包结果：不含 .thumbnails 目录，真实文件存在。
	workDir := filepath.Join(t.TempDir(), "work")
	if _, err := copyAttachmentTree(src, filepath.Join(workDir, "attachments"), true); err != nil {
		t.Fatalf("stage attachments: %v", err)
	}
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if _, err := BuildTargz(workDir, archive); err != nil {
		t.Fatalf("build archive: %v", err)
	}
	extractDir := filepath.Join(t.TempDir(), "extract")
	if err := ExtractTarGz(archive, extractDir); err != nil {
		t.Fatalf("extract archive: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(extractDir, "attachments", ".thumbnails")); !os.IsNotExist(err) {
		t.Fatalf("archive contains .thumbnails: %v", err)
	}
	for _, rel := range keep {
		if _, err := os.Stat(filepath.Join(extractDir, "attachments", rel)); err != nil {
			t.Fatalf("archive missing %s: %v", rel, err)
		}
	}
}
