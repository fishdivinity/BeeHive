//go:build !windows

package instance

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lockFile 用 flock 对锁文件加非阻塞独占锁。
// flock 绑定打开的文件描述符，同一进程再次打开同一路径也会互斥，不依赖进程内状态。
func lockFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// unlockFile 显式释放 flock；即使不调用，关闭文件描述符时内核也会释放。
func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

// isLockedErr 判断 flock 是否因锁已被其他打开文件占用而失败；
// EWOULDBLOCK 与 EAGAIN 在部分系统上取值相同，两个都要认。
func isLockedErr(err error) bool {
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN)
}
