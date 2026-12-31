package instance

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAcquireRejectsSameDir(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, LockName)
	first := mustAcquire(t, dir)

	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("实例锁文件 %q 不存在：%v", lockPath, err)
	}

	second, err := Acquire(dir)
	if err == nil {
		_ = second.Close()
		t.Fatal("同目录第二次 Acquire 成功了，独占锁未生效")
	}
	if !errors.Is(err, ErrInUse) {
		t.Fatalf("同目录第二次 Acquire 的错误 = %v，期望 errors.Is(err, ErrInUse)", err)
	}
	if !strings.Contains(err.Error(), lockPath) {
		t.Errorf("占用错误 %q 未包含锁文件路径 %q", err, lockPath)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
}

func TestCloseReleasesLockAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, LockName)
	first := mustAcquire(t, dir)

	if err := first.Close(); err != nil {
		t.Fatalf("首次 Close 失败：%v", err)
	}
	if err := first.Close(); err != nil {
		t.Errorf("重复 Close 返回错误：%v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Errorf("Close 之后实例锁文件被删除：%v", err)
	}

	second := mustAcquire(t, dir)
	// 重复 Close 旧锁不得释放当前持有者的锁。
	if err := first.Close(); err != nil {
		t.Errorf("旧锁再次 Close 返回错误：%v", err)
	}
	third, err := Acquire(dir)
	if err == nil {
		_ = third.Close()
		t.Fatal("Close 旧锁后同目录可以再次 Acquire，说明当前持有者的锁被误释放")
	}
	if !errors.Is(err, ErrInUse) {
		t.Fatalf("同目录再次 Acquire 的错误 = %v，期望 errors.Is(err, ErrInUse)", err)
	}
	if err := second.Close(); err != nil {
		t.Errorf("Close 失败：%v", err)
	}

	// 释放后仍可重新获取。
	reacquired := mustAcquire(t, dir)
	if err := reacquired.Close(); err != nil {
		t.Errorf("Close 失败：%v", err)
	}
}

func TestAcquireDifferentDirs(t *testing.T) {
	first := mustAcquire(t, t.TempDir())
	second := mustAcquire(t, t.TempDir())

	if err := first.Close(); err != nil {
		t.Errorf("Close 第一个目录的锁失败：%v", err)
	}
	if err := second.Close(); err != nil {
		t.Errorf("Close 第二个目录的锁失败：%v", err)
	}
}

func TestAcquireCreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	lock := mustAcquire(t, dir)
	if err := lock.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Acquire 未创建数据目录 %q：%v", dir, err)
	}
	if !info.IsDir() {
		t.Fatalf("%q 不是目录", dir)
	}
	lockInfo, err := os.Stat(filepath.Join(dir, LockName))
	if err != nil {
		t.Fatalf("实例锁文件不存在：%v", err)
	}
	if runtime.GOOS != "windows" && lockInfo.Mode().Perm() != 0o600 {
		t.Errorf("实例锁文件权限 = %v，期望 0600", lockInfo.Mode().Perm())
	}
}

func TestAcquireReportsSetupError(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "data-file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatalf("准备普通文件失败：%v", err)
	}

	lock, err := Acquire(notDir)
	if err == nil {
		_ = lock.Close()
		t.Fatal("数据目录是普通文件时 Acquire 成功了")
	}
	if errors.Is(err, ErrInUse) {
		t.Errorf("创建数据目录失败被误判为 ErrInUse：%v", err)
	}
	if !strings.Contains(err.Error(), notDir) {
		t.Errorf("错误 %q 未包含路径 %q", err, notDir)
	}
}

// mustAcquire 获取 dir 的锁并在测试结束时兜底关闭，避免失败路径泄漏句柄。
func mustAcquire(t *testing.T, dir string) *Lock {
	t.Helper()
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire(%q) 失败：%v", dir, err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Errorf("Close(%q) 失败：%v", dir, err)
		}
	})
	return lock
}
