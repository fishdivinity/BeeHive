package etl

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	errAssetSymlink      = errors.New("symlink 组件")
	errAssetBadComponent = errors.New("路径组件不是目录")
)

// canonicalizePath 返回路径的真实规范形式：已存在的最长前缀用 EvalSymlinks
// 解析符号链接/联接点，剩余尚不存在的组件原样拼回（不创建任何目录/文件）。
func canonicalizePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("路径为空")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	var suffix []string
	cur := abs
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	for _, part := range suffix {
		resolved = filepath.Join(resolved, part)
	}
	return filepath.Clean(resolved), nil
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// validateAssetRelPath 校验 DB/清单里的相对资产路径：无绝对路径、盘符、冒号、
// NUL、.. 越界；返回平台 cleaned 相对路径。
func validateAssetRelPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("资产路径为空")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("资产路径含 NUL")
	}
	if strings.ContainsRune(p, ':') {
		return "", fmt.Errorf("资产路径含冒号/盘符")
	}
	if filepath.VolumeName(p) != "" || filepath.IsAbs(p) {
		return "", fmt.Errorf("资产路径为绝对路径")
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == "" || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("资产相对路径越界")
	}
	return clean, nil
}

func relSlashParts(rel string) ([]string, error) {
	relSlash := filepath.ToSlash(rel)
	if relSlash == "" || strings.HasPrefix(relSlash, "/") {
		return nil, fmt.Errorf("非法相对路径 %q", rel)
	}
	parts := strings.Split(relSlash, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("非法相对路径组件 %q", rel)
		}
	}
	return parts, nil
}

// checkRootPathNoSymlink 在根句柄内逐级 Lstat 检查相对路径：任意组件缺失返回
// 原始 ErrNotExist，任意中间/末级 symlink 返回 errAssetSymlink，中间非目录返回
// errAssetBadComponent。返回末级 FileInfo（调用方判定普通文件/目录）。
func checkRootPathNoSymlink(root *os.Root, rel string) (os.FileInfo, error) {
	parts, err := relSlashParts(rel)
	if err != nil {
		return nil, err
	}
	prefix := ""
	var leaf os.FileInfo
	for i, part := range parts {
		if i == 0 {
			prefix = part
		} else {
			prefix += "/" + part
		}
		info, err := root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return info, fmt.Errorf("%w：%s", errAssetSymlink, prefix)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return info, fmt.Errorf("%w：%s", errAssetBadComponent, prefix)
		}
		leaf = info
	}
	return leaf, nil
}

// ensureRootDirNoSymlink 在根句柄内创建/确认目录路径：已有任意组件为 symlink
// 或非目录时失败；缺失组件逐级 Mkdir，不跟随中间 symlink。
func ensureRootDirNoSymlink(root *os.Root, rel string) error {
	rel = filepath.ToSlash(rel)
	if rel == "" || rel == "." {
		return nil
	}
	parts, err := relSlashParts(rel)
	if err != nil {
		return err
	}
	prefix := ""
	for _, part := range parts {
		if prefix == "" {
			prefix = part
		} else {
			prefix += "/" + part
		}
		info, err := root.Lstat(prefix)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w：%s", errAssetSymlink, prefix)
			}
			if !info.IsDir() {
				return fmt.Errorf("%w：%s", errAssetBadComponent, prefix)
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(prefix, 0o770); err != nil {
			// 并发创建/已存在：重新 Lstat 必须仍是真实目录。
			if recheckInfo, recheckErr := root.Lstat(prefix); recheckErr == nil {
				if recheckInfo.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%w：%s", errAssetSymlink, prefix)
				}
				if !recheckInfo.IsDir() {
					return fmt.Errorf("%w：%s", errAssetBadComponent, prefix)
				}
				continue
			}
			return fmt.Errorf("创建目标目录 %s：%w", prefix, err)
		}
	}
	return nil
}

// ensureCanonicalDir 在已规范的绝对路径上安全创建目录：现有祖先必须为真实目录
// （祖先链无 symlink），缺失组件在 os.Root 句柄内逐级创建并拒绝 symlink。
func ensureCanonicalDir(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	var suffix []string
	cur := abs
	var existing os.FileInfo
	for {
		info, lerr := os.Lstat(cur)
		if lerr == nil {
			existing = info
			break
		}
		if !errors.Is(lerr, fs.ErrNotExist) {
			return lerr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return fmt.Errorf("无法定位已存在祖先目录：%s", abs)
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
	}
	if existing.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w：现有路径 %s 是 symlink", errAssetSymlink, cur)
	}
	if !existing.IsDir() {
		return fmt.Errorf("%w：现有路径 %s 不是目录", errAssetBadComponent, cur)
	}
	ev, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return err
	}
	if !samePath(ev, cur) {
		return fmt.Errorf("目标路径祖先含 symlink（%s → %s），拒绝在未解析路径上创建", cur, ev)
	}
	root, err := os.OpenRoot(cur)
	if err != nil {
		return err
	}
	defer root.Close()
	prefix := ""
	for _, comp := range suffix {
		if prefix == "" {
			prefix = comp
		} else {
			prefix += "/" + comp
		}
		info, lerr := root.Lstat(prefix)
		if lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w：%s", errAssetSymlink, filepath.Join(cur, filepath.FromSlash(prefix)))
			}
			if !info.IsDir() {
				return fmt.Errorf("%w：%s", errAssetBadComponent, filepath.Join(cur, filepath.FromSlash(prefix)))
			}
			continue
		}
		if !errors.Is(lerr, fs.ErrNotExist) {
			return lerr
		}
		if mkdirErr := root.Mkdir(prefix, 0o770); mkdirErr != nil {
			recheckInfo, recheckErr := root.Lstat(prefix)
			if recheckErr == nil {
				if recheckInfo.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%w：%s", errAssetSymlink, filepath.Join(cur, filepath.FromSlash(prefix)))
				}
				if recheckInfo.IsDir() {
					continue
				}
			}
			return fmt.Errorf("创建目录 %s：%w", filepath.Join(cur, filepath.FromSlash(prefix)), mkdirErr)
		}
	}
	// 创建后再解析一次，确保最终路径仍是规范真实目录（未被注入 symlink）。
	ev, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	if !samePath(ev, abs) {
		return fmt.Errorf("目标目录 %s 创建后解析为 %s（疑似 symlink 组件），拒绝继续", abs, ev)
	}
	return nil
}

// checkAbsPathNoSymlink 用于无资产根时的绝对路径：从卷根逐级 Lstat 拒绝任意
// symlink 组件，并返回末级信息。
func checkAbsPathNoSymlink(path string) (os.FileInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	abs = filepath.Clean(abs)
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	rest = strings.TrimLeft(rest, `/\`)
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' })
	cur := vol
	if cur == "" {
		cur = string(filepath.Separator)
	} else {
		cur += string(filepath.Separator)
	}
	var leaf os.FileInfo
	for i, part := range parts {
		if i == 0 {
			cur = filepath.Join(cur, part)
		} else {
			cur = filepath.Join(cur, part)
		}
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			return nil, lerr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return info, fmt.Errorf("%w：%s", errAssetSymlink, cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return info, fmt.Errorf("%w：%s", errAssetBadComponent, cur)
		}
		leaf = info
	}
	if leaf == nil {
		leaf, err = os.Lstat(abs)
		if err != nil {
			return nil, err
		}
	}
	return leaf, nil
}

func fileSHA256FromRoot(root *os.Root, rel string) (string, error) {
	f, err := root.Open(filepath.ToSlash(rel))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA256FromFile(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
