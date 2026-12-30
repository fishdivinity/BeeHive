package backup

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxTarEntries      = 1_000_000
	defaultTarEntryMax = int64(8 << 30)
	defaultTarTotalMax = int64(64 << 30)
	diskCheckStep      = int64(32 << 20)
	diskSafetyMargin   = int64(32 << 20)
)

type tarExtractLimits struct {
	maxEntries  int
	maxEntry    int64
	maxTotal    int64
	safetyBytes int64
}

func defaultTarExtractLimits() tarExtractLimits {
	return tarExtractLimits{
		maxEntries:  maxTarEntries,
		maxEntry:    defaultTarEntryMax,
		maxTotal:    defaultTarTotalMax,
		safetyBytes: diskSafetyMargin,
	}
}

// HardlinkTree 把 src 目录下的文件硬链接到 dst，返回处理的文件数。
// 跨文件系统会失败，由调用方回退到 CopyTree。
func HardlinkTree(src, dst string) (int, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	n := 0
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if _, err := os.Lstat(target); err == nil {
			return nil
		}
		if err := os.Link(path, target); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

// CopyTree 是 hardlink 失败后的逐文件复制回退。
func CopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		info, err := d.Info()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

// buildTargzBeforeFile 是测试故障注入点：非 nil 时在打开每个普通文件前调用，返回错误即中止并清理半成品。
var buildTargzBeforeFile func(path string) error

// BuildTargz 把 srcDir 整棵打包成 tar.gz；arcname 以 "." 为根，解压后直接铺平。
func BuildTargz(srcDir, outputPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(outputPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	success := false
	defer func() {
		if !success {
			_ = out.Close()
			_ = os.Remove(outputPath)
		}
	}()
	gz, err := gzip.NewWriterLevel(out, 6)
	if err != nil {
		return 0, err
	}
	tw := tar.NewWriter(gz)
	// 根目录 "."。
	if info, err := os.Stat(srcDir); err == nil && info.IsDir() {
		if err := tw.WriteHeader(&tar.Header{
			Name:     ".",
			Typeflag: tar.TypeDir,
			Mode:     int64(info.Mode().Perm()),
			ModTime:  info.ModTime(),
		}); err != nil {
			return 0, err
		}
	}
	entries := make([]string, 0)
	err = filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcDir {
			return nil
		}
		entries = append(entries, path)
		return nil
	})
	if err != nil {
		return 0, err
	}
	sort.Strings(entries)
	for _, path := range entries {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return 0, err
		}
		name := "./" + filepath.ToSlash(rel)
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return 0, err
		}
		hdr.Name = name
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			if buildTargzBeforeFile != nil {
				if err := buildTargzBeforeFile(path); err != nil {
					return 0, err
				}
			}
			f, err := os.Open(path)
			if err != nil {
				return 0, err
			}
			if _, err := io.Copy(tw, f); err != nil {
				_ = f.Close()
				return 0, err
			}
			if err := f.Close(); err != nil {
				return 0, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	st, err := os.Stat(outputPath)
	if err != nil {
		return 0, err
	}
	success = true
	return st.Size(), nil
}

// BuildEncryptedZip 把 srcDir 整棵打包成 WinZip AES-256 加密 zip。
func BuildEncryptedZip(srcDir, outputPath, passphrase string) (int64, error) {
	return buildEncryptedZip(srcDir, outputPath, passphrase)
}

// ExtractZip 解 WinZip AES 加密或不加密 zip 到 dstDir。
func ExtractZip(zipPath, dstDir, passphrase string) error {
	return extractZip(zipPath, dstDir, passphrase)
}

// ExtractTarGz 解 tar.gz（过滤绝对路径与 ..）到 dstDir。
// 解包先写同父目录临时目录，成功后再整体换入；失败不留下半套文件。
func ExtractTarGz(tarPath, dstDir string) error {
	return extractTarGzWithLimits(tarPath, dstDir, defaultTarExtractLimits())
}

func extractTarGzWithLimits(tarPath, dstDir string, limits tarExtractLimits) error {
	if limits.maxEntries <= 0 || limits.maxEntry <= 0 || limits.maxTotal <= 0 {
		return errors.New("invalid tar extraction limits")
	}
	if info, err := os.Stat(dstDir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("tar destination is not a directory")
		}
		entries, err := os.ReadDir(dstDir)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("tar destination is not empty")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dstDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".extract-tar-*")
	if err != nil {
		return err
	}
	stageReady := false
	defer func() {
		if !stageReady {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := extractTarGzInto(tarPath, stage, limits); err != nil {
		return err
	}
	// dstDir 已确认为不存在或空目录；先移除空目录，再整目录 rename。
	if err := os.Remove(dstDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := renameWithRetry(stage, dstDir); err != nil {
		return err
	}
	stageReady = true
	return nil
}

func extractTarGzInto(tarPath, dstDir string, limits tarExtractLimits) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	if ok, free := diskFreeBytes(dstDir); ok && free > 0 && free < limits.safetyBytes {
		return fmt.Errorf("insufficient disk space for restore extraction: free %d bytes", free)
	}
	entryCount := int64(0)
	totalWritten := int64(0)
	nextDiskCheck := diskCheckStep
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" || name == "." {
			continue
		}
		entryCount++
		if entryCount > int64(limits.maxEntries) {
			return fmt.Errorf("tar archive exceeds %d entries", limits.maxEntries)
		}
		target, err := safeZipTarget(dstDir, name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			remaining := limits.maxTotal - totalWritten
			if remaining <= 0 {
				_ = out.Close()
				return fmt.Errorf("tar archive exceeds total extracted size limit")
			}
			entryLimit := min(limits.maxEntry, remaining)
			copied, copyErr := io.Copy(out, io.LimitReader(tr, entryLimit+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if copied > entryLimit {
				if remaining < limits.maxEntry {
					return fmt.Errorf("tar archive exceeds total extracted size limit")
				}
				return fmt.Errorf("tar entry %q exceeds per-entry extraction limit", name)
			}
			totalWritten += copied
			if totalWritten >= nextDiskCheck {
				if ok, free := diskFreeBytes(dstDir); ok && free > 0 && free < limits.safetyBytes {
					return fmt.Errorf("insufficient disk space during restore extraction: free %d bytes", free)
				}
				nextDiskCheck = totalWritten + diskCheckStep
			}
			if copied < int64(hdr.Size) {
				return fmt.Errorf("tar entry %q is truncated", name)
			}
			if copied > int64(hdr.Size) {
				return fmt.Errorf("tar entry %q exceeds declared size", name)
			}
		case tar.TypeSymlink, tar.TypeLink:
			return errors.New("tar contains unsupported link entry")
		}
	}
	return nil
}
