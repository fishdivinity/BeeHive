//go:build windows

package instance

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile 用 LockFileEx 锁定锁文件从偏移 0 开始的 1 个字节。
// FAIL_IMMEDIATELY 让已被占用的区域立即报错而不是等待；字节范围锁按句柄生效，
// 同一进程再次打开同一文件同样会被拒绝。
func lockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
}

// unlockFile 释放与 lockFile 相同的 1 字节区域；解锁的偏移与长度必须和加锁时一致。
func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

// isLockedErr 判断 LockFileEx 是否因目标区域已被其他句柄锁定而失败。
func isLockedErr(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
