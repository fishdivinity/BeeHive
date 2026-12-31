// Package instance 以本地数据目录为粒度提供进程间独占锁。
//
// SQLite 数据库与附件目录同一时刻只允许一个 BeeHive 进程写入；进程内的互斥量
// 约束不了另一个进程，因此锁由操作系统的文件锁实现。锁文件保留不删，
// 否则删除后重建会让新旧进程锁住不同 inode，从而同时进入。
package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// LockName 是数据目录中实例锁文件的固定文件名，使指向同一目录的进程落到同一个文件上。
const LockName = ".beehive.lock"

// ErrInUse 表示数据目录已被另一个 BeeHive 实例占用；调用方可用 errors.Is 与 I/O 失败区分。
var ErrInUse = errors.New("数据目录已有另一个 BeeHive 实例在运行")

// Lock 是已获取的实例锁，持有锁文件的打开句柄；句柄关闭前锁一直有效，进程退出时由操作系统回收。
type Lock struct {
	file *os.File

	mu     sync.Mutex
	closed bool
}

// Acquire 以非阻塞方式独占 dir 对应的数据目录，并返回持有锁的 Lock。
// dir 不存在时按 0o755 创建；锁已被占用时返回可用 errors.Is(err, ErrInUse) 判断的错误。
// 拿不到锁时立即失败而不等待，让启动阶段的第二个实例尽快退出。
func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s 失败：%w", dir, err)
	}
	path := filepath.Join(dir, LockName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开实例锁文件 %s 失败：%w", path, err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if isLockedErr(err) {
			return nil, fmt.Errorf("%w（锁文件：%s）", ErrInUse, path)
		}
		return nil, fmt.Errorf("锁定实例锁文件 %s 失败：%w", path, err)
	}
	return &Lock{file: f}, nil
}

// Close 释放实例锁并关闭锁文件，重复调用返回 nil。
// 锁文件保留在磁盘上，避免删除与重建之间出现新旧进程各锁一个 inode 的窗口。
func (l *Lock) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	path := l.file.Name()
	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	var errs []error
	if unlockErr != nil {
		errs = append(errs, fmt.Errorf("释放实例锁 %s 失败：%w", path, unlockErr))
	}
	if closeErr != nil {
		errs = append(errs, fmt.Errorf("关闭实例锁文件 %s 失败：%w", path, closeErr))
	}
	return errors.Join(errs...)
}
