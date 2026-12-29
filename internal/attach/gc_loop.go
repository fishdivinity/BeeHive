package attach

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

// 后台到期附件 GC 的默认节奏（对齐上游 main.py:384-404）：
// 单批处理满 batchLimit（128）条后 1s 再跑；其它成功/失败情况 300s 后再跑。
const (
	DefaultGCBatchLimit  = 128
	DefaultGCSuccessWait = time.Second
	DefaultGCIdleWait    = 300 * time.Second
)

// StoreProvider 让 GC 部件由已启动的存储提供 *store.Store（如 *app.Storage）。
type StoreProvider interface {
	Store() *store.Store
}

// GCLoop 是到期 pending 附件清理的后台循环，实现 app.Component。
type GCLoop struct {
	st          *store.Store
	provider    StoreProvider
	clock       func() time.Time
	logger      *slog.Logger
	storageRoot string

	batchLimit      int
	successInterval time.Duration
	idleInterval    time.Duration
	runner          func(ctx context.Context, st *store.Store, now time.Time, limit int, logger *slog.Logger) (int, error)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// GCLoopOption 配置 GCLoop。
type GCLoopOption func(*GCLoop)

// WithGCLoopClock 注入时钟。
func WithGCLoopClock(clock func() time.Time) GCLoopOption {
	return func(g *GCLoop) {
		if clock != nil {
			g.clock = clock
		}
	}
}

// WithGCLoopLogger 注入日志。
func WithGCLoopLogger(logger *slog.Logger) GCLoopOption {
	return func(g *GCLoop) {
		if logger != nil {
			g.logger = logger
		}
	}
}

// WithGCLoopBatchLimit 设置单批上限。
func WithGCLoopBatchLimit(limit int) GCLoopOption {
	return func(g *GCLoop) {
		if limit > 0 {
			g.batchLimit = limit
		}
	}
}

// WithGCLoopIntervals 设置满批成功间隔与其它（空闲/失败）间隔。
func WithGCLoopIntervals(success, idle time.Duration) GCLoopOption {
	return func(g *GCLoop) {
		if success > 0 {
			g.successInterval = success
		}
		if idle > 0 {
			g.idleInterval = idle
		}
	}
}

// WithGCLoopRunner 替换单次清理函数（测试注入失败/计数）。
func WithGCLoopRunner(run func(ctx context.Context, st *store.Store, now time.Time, limit int, logger *slog.Logger) (int, error)) GCLoopOption {
	return func(g *GCLoop) {
		if run != nil {
			g.runner = run
		}
	}
}

// WithGCLoopStorageRoot 注入到期 GC 的附件存储根；到期行的物理 unlink 只允许落在根内。
func WithGCLoopStorageRoot(root string) GCLoopOption {
	return func(g *GCLoop) {
		// An explicitly supplied option opts into root containment; an empty
		// configured directory resolves to the same default as attachment storage.
		g.storageRoot = ResolveStorageRoot(root)
	}
}

// NewGCLoop 用已打开的 store 构造后台 GC 部件。
func NewGCLoop(st *store.Store, opts ...GCLoopOption) *GCLoop {
	g := &GCLoop{
		st:              st,
		clock:           time.Now,
		logger:          loggingring.Named(slog.Default(), loggingring.NameAttachments),
		storageRoot:     ResolveStorageRoot(""),
		batchLimit:      DefaultGCBatchLimit,
		successInterval: DefaultGCSuccessWait,
		idleInterval:    DefaultGCIdleWait,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

// NewGCLoopWithProvider 从 StoreProvider 取存储（启动顺序保证 storage 先启动）。
func NewGCLoopWithProvider(provider StoreProvider, opts ...GCLoopOption) *GCLoop {
	g := NewGCLoop(nil, opts...)
	g.provider = provider
	return g
}

func (g *GCLoop) resolveStore() *store.Store {
	if g.st != nil {
		return g.st
	}
	if g.provider != nil {
		return g.provider.Store()
	}
	return nil
}

// Name 进 app.Start/Close 的错误链。
func (g *GCLoop) Name() string { return "attachment-gc" }

func (g *GCLoop) runOnce(ctx context.Context, st *store.Store) (int, error) {
	if g.runner != nil {
		return g.runner(ctx, st, g.clock().UTC(), g.batchLimit, g.logger)
	}
	return ExpirePendingAttachmentGC(ctx, st, g.clock().UTC(), g.batchLimit, g.logger, g.storageRoot)
}

// RunOnce 同步执行一批到期清理（测试与运维用）。
func (g *GCLoop) RunOnce(ctx context.Context) (int, error) {
	st := g.resolveStore()
	if st == nil {
		return 0, errors.New("附件 GC 缺少存储")
	}
	return g.runOnce(ctx, st)
}

// Start 启动后台循环并立即执行一次清理。
func (g *GCLoop) Start(_ context.Context) error {
	st := g.resolveStore()
	if st == nil {
		return errors.New("附件 GC 缺少存储")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done != nil {
		return errors.New("附件 GC 已启动")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	g.cancel = cancel
	g.done = done
	go func() {
		defer close(done)
		for {
			processed := 0
			var err error
			if runCtx.Err() != nil {
				return
			}
			processed, err = g.runOnce(runCtx, st)
			if err != nil && !errors.Is(err, context.Canceled) && g.logger != nil {
				g.logger.Error("Pending attachment cleanup failed", "error", err)
			}
			if runCtx.Err() != nil {
				return
			}
			wait := g.idleInterval
			if err == nil && processed >= g.batchLimit {
				wait = g.successInterval
			}
			if wait <= 0 {
				wait = time.Millisecond
			}
			timer := time.NewTimer(wait)
			select {
			case <-runCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return nil
}

// Close 取消后台循环并等待其退出；未启动为无操作。
func (g *GCLoop) Close(ctx context.Context) error {
	g.mu.Lock()
	cancel := g.cancel
	done := g.done
	g.cancel = nil
	g.done = nil
	g.mu.Unlock()
	if cancel == nil || done == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
