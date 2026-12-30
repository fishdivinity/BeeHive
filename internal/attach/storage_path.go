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
	// ThumbnailCacheDir 存放存储根下可重建的缩略图。
	// 备份与孤儿附件扫描都会排除它。
	ThumbnailCacheDir = ".thumbnails"
	// ProfileAvatarDir 存放存储根下的用户头像。头像属于用户数据，
	// 不是 attachment_files 行，因此孤儿扫描会跳过该目录。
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

// IsNonAttachmentDir 报告 name 是否是根级目录，且其中从不存放
// attachment_files 行（可重建缓存与用户头像）。
func IsNonAttachmentDir(name string) bool {
	return IsRegenerableCacheDir(name) || name == ProfileAvatarDir
}

// ResolveStorageRoot 展开 ~，把配置的根转为绝对路径并清理，
// 再对最深的存在路径前缀解析符号链接。存储写入、
// 孤儿扫描与删除都使用这同一套解析规则。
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

// ResolveStoragePath 把 raw（相对路径相对于存储根）解析为 root 内
// 的清理后路径，并对最深的存在前缀跟随符号链接。
// 解析到 root 之外的路径会被拒绝。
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

// StatStorageFile 在 root 下解析 raw，返回普通文件的真实路径与
// FileInfo。末级路径组件为符号链接、或路径解析到 root 之外，
// 都会被拒绝。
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

// RemoveStorageFile 删除解析后位于 root 内的普通文件。
// root 之外的路径、符号链接与非普通文件都会在任何 unlink 之前被拒绝。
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

// resolveExistingPrefix 解析 abs 最深存在祖先的符号链接，
// 再追加尚不存在的路径组件。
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

// withinStorageRoot 报告 target 是否严格位于 root 之下。
func withinStorageRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
