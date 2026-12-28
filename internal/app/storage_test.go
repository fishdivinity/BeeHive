package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestStorageLifecycle 锁住"起了就有库、关了就不认"。
//
// 探针在启动前后必须给出相反答案：都返回成功的话，编排会在数据库还没可用时
// 就把流量放进来；都返回失败的话，正常进程永远不会被标记就绪。
func TestStorageLifecycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "beehive.db")
	storage := NewStorage(path)

	if err := storage.Ping(ctx); err == nil {
		t.Fatal("未启动时探针不应通过")
	}
	if err := storage.Start(ctx); err != nil {
		t.Fatalf("启动存储：%v", err)
	}
	if err := storage.Ping(ctx); err != nil {
		t.Fatalf("启动后探针失败：%v", err)
	}
	if err := storage.Close(ctx); err != nil {
		t.Fatalf("关闭存储：%v", err)
	}
	if err := storage.Ping(ctx); err == nil {
		t.Fatal("关闭后探针不应通过")
	}
	// 重复关闭不能报错：Group 的回滚路径可能已经关过一次。
	if err := storage.Close(ctx); err != nil {
		t.Fatalf("重复关闭报错：%v", err)
	}
}

// TestStorageReopensMigratedDatabase 锁住迁移幂等。
//
// 重启是常态：第二次启动若把已应用的迁移再跑一遍，进程就再也起不来了。
func TestStorageReopensMigratedDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "nested", "beehive.db")

	first := NewStorage(path)
	if err := first.Start(ctx); err != nil {
		t.Fatalf("首次启动：%v", err)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatalf("首次关闭：%v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("数据库文件没有落到 %s：%v", path, err)
	}

	second := NewStorage(path)
	if err := second.Start(ctx); err != nil {
		t.Fatalf("第二次启动：%v", err)
	}
	if err := second.Close(ctx); err != nil {
		t.Fatalf("第二次关闭：%v", err)
	}
}

// TestStorageRejectsEmptyPath 确认空路径在启动期就失败，而不是建出一个莫名目录。
func TestStorageRejectsEmptyPath(t *testing.T) {
	if err := NewStorage("").Start(context.Background()); err == nil {
		t.Fatal("空路径应当启动失败")
	}
}
