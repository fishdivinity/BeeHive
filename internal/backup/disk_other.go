//go:build !windows

package backup

import (
	"os"
	"syscall"
)

// diskFreeBytes 返回目标目录所在文件系统的可用字节数；无法获取时放行（true, 0）。
func diskFreeBytes(dir string) (bool, int64) {
	_ = os.MkdirAll(dir, 0o755)
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false, 0
	}
	return true, int64(st.Bavail) * int64(st.Bsize)
}
