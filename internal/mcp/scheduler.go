package mcp

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	// DefaultCallLogRetention 是 mcp_call_logs 保留期（30 天）。
	DefaultCallLogRetention = 30 * 24 * time.Hour
	// DefaultRetentionInterval 是清理任务间隔（每 24h；启动后不立即清）。
	DefaultRetentionInterval = 24 * time.Hour
	// DefaultRecurringInterval 是云周期规则调度间隔（30s；启动即先跑一轮）。
	DefaultRecurringInterval = 30 * time.Second
)

// SchedulerOptions 注入调度器依赖；Ticker 通道非 nil 时替代 time.NewTicker（测试用）。
type SchedulerOptions struct {
	Clock             func() time.Time
	Store             *store.Store
	RecurringEnabled  bool
	RetentionAge      time.Duration
	RecurringInterval time.Duration
	RetentionInterval time.Duration
	RetentionTicks    <-chan time.Time
	RecurringTicks    <-chan time.Time
	Prune             func(ctx context.Context, cutoff time.Time) (int64, error)
	// PruneState overrides the default mcp_state_records retention pass.
	PruneState   func(ctx context.Context, now time.Time) (StatePruneResult, error)
	RunRecurring func(ctx context.Context, now time.Time)
	Logger       *slog.Logger
}

// StartSchedulers 启动 MCP 保留期清理循环（调用审计 + 工作流状态）与（按开关）周期规则循环。
// 返回的 stop 会取消两个循环并等待 goroutine 退出，可安全重复调用。
func StartSchedulers(ctx context.Context, opts SchedulerOptions) (stop func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := opts.Clock
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.RetentionAge <= 0 {
		opts.RetentionAge = DefaultCallLogRetention
	}
	if opts.RetentionInterval <= 0 {
		opts.RetentionInterval = DefaultRetentionInterval
	}
	if opts.RecurringInterval <= 0 {
		opts.RecurringInterval = DefaultRecurringInterval
	}
	prune := opts.Prune
	if prune == nil && opts.Store != nil {
		st := opts.Store
		prune = func(ctx context.Context, cutoff time.Time) (int64, error) {
			return st.PruneMCPCallLogs(ctx, cutoff)
		}
	}
	pruneState := opts.PruneState
	if pruneState == nil && opts.Store != nil {
		st := opts.Store
		pruneState = func(ctx context.Context, at time.Time) (StatePruneResult, error) {
			return pruneMCPState(ctx, st, at)
		}
	}

	loopCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup

	// 保留期清理：首次最多等一个完整间隔（不在启动时立即删）。
	if prune != nil || pruneState != nil {
		wg.Go(func() {
			ticks := opts.RetentionTicks
			var ticker *time.Ticker
			if ticks == nil {
				ticker = time.NewTicker(opts.RetentionInterval)
				defer ticker.Stop()
				ticks = ticker.C
			}
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-ticks:
					at := now()
					if prune != nil {
						cutoff := at.Add(-opts.RetentionAge)
						n, err := prune(loopCtx, cutoff)
						if err != nil {
							logger.Warn("mcp: prune call logs failed", "error", err)
						} else if n > 0 {
							logger.Info("mcp: pruned call logs", "deleted", n)
						}
					}
					if pruneState != nil {
						res, err := pruneState(loopCtx, at)
						if err != nil {
							logger.Warn("mcp: prune state records failed", "error", err)
						} else if res.Records > 0 || res.Files > 0 {
							logger.Info("mcp: pruned state records", "records", res.Records, "bytes", res.Bytes, "files", res.Files)
						}
					}
				}
			}
		})
	}

	// 周期规则调度：只在 MCP_RECURRING_ENABLED=true 时启动；启动即先跑一轮。
	if opts.RecurringEnabled && opts.RunRecurring != nil {
		wg.Go(func() {
			run := func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						logger.Error("mcp: recurring scheduler panic", "panic", recovered)
					}
				}()
				opts.RunRecurring(loopCtx, now())
			}
			run()
			ticks := opts.RecurringTicks
			var ticker *time.Ticker
			if ticks == nil {
				ticker = time.NewTicker(opts.RecurringInterval)
				defer ticker.Stop()
				ticks = ticker.C
			}
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-ticks:
					run()
				}
			}
		})
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
}
