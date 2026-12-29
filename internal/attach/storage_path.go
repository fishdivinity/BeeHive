package attach

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fishdivinity/beehive/internal/pathutil"
)

const (
	// ThumbnailCacheDir holds regenerable thumbnails under the storage root.
	// It is excluded from backups and orphan attachment scans.
	ThumbnailCacheDir = ".thumbnails"
	// ProfileAvatarDir holds user avatars under the storage root. Avatars are
	// user data, not attachment_files rows, so orphan scans skip this directory.
	ProfileAvatarDir = "profile-avatars"
	// UploadStagingDir 是附件流式上传尚未提交的临时目录；与缩略图缓存一样
	// 不属于附件数据，备份、恢复与孤儿清理都跳过它。
	UploadStagingDir = ".upload-staging"
)

// IsRegenerableCacheDir 报告 name 是否是根级可重建缓存或上传暂存目录。
// 备份、恢复与孤儿扫描都会跳过这些目录。
func IsRegenerableCacheDir(name string) bool {
	return name == ThumbnailCacheDir || name == UploadStagingDir
}

// IsNonAttachmentDir reports whether name is a root-level directory that never
// holds attachment_files rows (regenerable caches and profile avatars).
func IsNonAttachmentDir(name string) bool {
	return IsRegenerableCacheDir(name) || name == ProfileAvatarDir
}

// ResolveStorageRoot expands ~, makes the configured root absolute, cleans it,
// and resolves symlinks for the deepest existing path prefix. Storage writes,
// orphan scans and deletes all use this single resolution rule.
func ResolveStorageRoot(raw string) string {
	raw = pathutil.ExpandHome(strings.TrimSpace(raw))
	if raw == "" {
		raw = defaultRoot
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return filepath.Clean(raw)
	}
	abs = filepath.Clean(abs)
	if resolved, err := resolveExistingPrefix(abs); err == nil {
		return resolved
	}
	return abs
}

// ResolveStoragePath resolves raw (relative paths are relative to the storage
// root) to a cleaned path inside root, following symlinks for the deepest
// existing prefix. It rejects paths that resolve outside root.
func ResolveStoragePath(root, raw string) (string, error) {
	rootResolved := ResolveStorageRoot(root)
	abs, err := absStoragePath(rootResolved, raw)
	if err != nil {
		return "", err
	}
	resolved, err := resolveExistingPrefix(abs)
	if err != nil {
		return "", err
	}
	if !withinStorageRoot(rootResolved, resolved) {
		return "", fmt.Errorf("附件路径越出存储根目录")
	}
	return resolved, nil
}

// StatStorageFile resolves raw under root and returns the real path and
// FileInfo for a regular file. Symlinks at the final path component and any
// path resolving outside root are rejected.
func StatStorageFile(root, raw string) (string, os.FileInfo, error) {
	rootResolved := ResolveStorageRoot(root)
	abs, err := absStoragePath(rootResolved, raw)
	if err != nil {
		return "", nil, err
	}
	if linfo, lerr := os.Lstat(abs); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", nil, fmt.Errorf("附件路径不能是符号链接")
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", nil, lerr
	}
	resolved, err := ResolveStoragePath(rootResolved, abs)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("附件路径不是普通文件")
	}
	return resolved, info, nil
}

// RemoveStorageFile deletes a regular file resolved inside root. Paths outside
// root, symlinks and non-regular files are rejected before any unlink.
func RemoveStorageFile(root, raw string) (string, error) {
	resolved, info, err := StatStorageFile(root, raw)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("附件路径不是普通文件")
	}
	if err := os.Remove(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func absStoragePath(rootResolved, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("附件路径为空")
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	return filepath.Clean(filepath.Join(rootResolved, raw)), nil
}

// resolveExistingPrefix resolves symlinks of the deepest existing ancestor of
// abs and re-appends the components that do not exist yet.
func resolveExistingPrefix(abs string) (string, error) {
	abs = filepath.Clean(abs)
	current := abs
	var missing []string
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("无法解析路径 %s", abs)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

// withinStorageRoot reports whether target is strictly below root.
func withinStorageRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
