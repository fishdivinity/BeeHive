//go:build windows

package backup

import (
	"os"

	"golang.org/x/sys/windows"
)

// diskFreeBytes 返回目标目录所在卷的可用字节数；无法获取时放行（true, 0），对齐上游 shutil.disk_usage 失败策略。
func diskFreeBytes(dir string) (bool, int64) {
	_ = os.MkdirAll(dir, 0o755)
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return true, 0
	}
	var freeAvail, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &total, &totalFree); err != nil {
		return false, 0
	}
	return true, int64(freeAvail)
}
