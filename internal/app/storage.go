package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/fishdivinity/beehive/internal/store"
)

// Storage 把数据库的打开、迁移与关闭做成生命周期部件。
//
// 它实现本包的 Component，所以"什么时候打开、什么时候关"由 Start/Group 决定，
// 调用方只提供路径。迁移失败必须让启动失败：结构不完整的库继续服务，
// 错误会推迟到第一次写请求，那时已经分不清是数据坏还是代码错。
type Storage struct {
	path string

	mu sync.Mutex
	db *store.Store
}

// NewStorage 用一个数据库文件路径构造部件。
func NewStorage(path string) *Storage {
	return &Storage{path: path}
}

// Name 进错误链与关闭日志。
func (s *Storage) Name() string { return "store" }

// Start 打开数据库并应用迁移。
func (s *Storage) Start(ctx context.Context) error {
	if s.path == "" {
		return errors.New("数据库路径为空")
	}
	opened, err := store.Open(ctx, s.path)
	if err != nil {
		return err
	}
	if err := opened.Migrate(ctx); err != nil {
		// 迁移失败会留下半初始化的库；句柄先关掉，释放文件锁。
		return errors.Join(fmt.Errorf("迁移 %s：%w", s.path, err), opened.Close())
	}
	s.mu.Lock()
	s.db = opened
	s.mu.Unlock()
	return nil
}

// Close 关闭数据库；未启动或重复调用都是无操作。
func (s *Storage) Close(context.Context) error {
	s.mu.Lock()
	opened := s.db
	s.db = nil
	s.mu.Unlock()
	if opened == nil {
		return nil
	}
	if err := opened.Close(); err != nil {
		return fmt.Errorf("关闭数据库 %s：%w", s.path, err)
	}
	return nil
}

// Ping 供就绪探针调用。未打开时返回错误而不是成功：
// 探针说"就绪"而进程还没有库，正是编排要挡住的半启动状态。
func (s *Storage) Ping(ctx context.Context) error {
	s.mu.Lock()
	opened := s.db
	s.mu.Unlock()
	if opened == nil {
		return errors.New("数据库未打开")
	}
	return opened.Ping(ctx)
}

// Store 返回已启动的存储句柄；未启动时为 nil，供装配认证服务等部件使用。
func (s *Storage) Store() *store.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db
}
