// Package rates 是写/读路径共用的汇率缓存加载器：TTL 新鲜直接用，
// 过期或缺失时调用注入的 provider 刷新并回写 exchange_rate_cache。
// Provider 为 nil 时只按 TTL 判旧行回退（无行返回空→调用方 1:1）。
package rates

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DefaultTTL 与配置 EXCHANGE_RATE_CACHE_TTL_HOURS 默认值一致。
const DefaultTTL = 12 * time.Hour

const (
	rateMaxRefreshConc  = 4
	rateNegativeTTL     = 10 * time.Second
	rateMaxNegativeKeys = 256
)

// DBTX 是缓存核心需要的存储能力。
type DBTX interface {
	WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error
	WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error
}

// Rates 是 provider 返回的一次汇率快照（1 base = x quote）。
type Rates struct {
	RateDate string
	Source   string
	Values   map[string]float64
}

// Provider 是外部汇率来源接缝；真实代理/HTTP 实现见 Proxy。
type Provider interface {
	Fetch(ctx context.Context, base string) (Rates, error)
}

// ProviderFunc 适配函数为 Provider。
type ProviderFunc func(ctx context.Context, base string) (Rates, error)

// Fetch 调用被适配的汇率获取函数。
func (f ProviderFunc) Fetch(ctx context.Context, base string) (Rates, error) {
	return f(ctx, base)
}

// Loader 是写路径的兼容适配器：Provider.Fetch 结果转 canonical 字符串交给共享缓存核心。
type Loader struct {
	cache    *cacheCore
	provider Provider
	ttl      time.Duration
	now      func() time.Time
}

// Option 配置汇率加载器 Loader。
type Option func(*Loader)

// WithProvider 设置 Loader 使用的外部汇率来源。
func WithProvider(p Provider) Option {
	return func(l *Loader) { l.provider = p }
}

// WithTTL 设置 Loader 的缓存有效期。
func WithTTL(d time.Duration) Option {
	return func(l *Loader) { l.ttl = d }
}

// WithClock 注入 Loader 使用的时钟。
func WithClock(clock func() time.Time) Option {
	return func(l *Loader) {
		if clock != nil {
			l.now = clock
		}
	}
}

// New 创建汇率加载器并初始化共享缓存核心。
func New(db DBTX, opts ...Option) *Loader {
	l := &Loader{ttl: DefaultTTL, now: func() time.Time { return time.Now().UTC() }}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	l.cache = newCacheCore(db, l.ttl, l.now)
	return l
}

// GetRates 返回 base 币种对新币种的汇率表；任何失败都退化为旧缓存或空表。
func (l *Loader) GetRates(ctx context.Context, base string) map[string]float64 {
	base = strings.ToUpper(strings.TrimSpace(base))
	if base == "" {
		return map[string]float64{}
	}
	snapshot, _, err := l.cache.get(ctx, base, l.fetch)
	if err != nil {
		return map[string]float64{}
	}
	return snapshot.floats()
}

func (l *Loader) fetch(ctx context.Context, base string) (FetchedRates, error) {
	if l.provider == nil {
		return FetchedRates{}, errors.New("rate provider unavailable")
	}
	fetched, err := l.provider.Fetch(ctx, base)
	if err != nil {
		return FetchedRates{}, err
	}
	values := make(map[string]string, len(fetched.Values))
	for key, value := range fetched.Values {
		values[key] = strconv.FormatFloat(value, 'g', -1, 64)
	}
	return FetchedRates{
		RateDate: fetched.RateDate,
		Source:   fetched.Source,
		Rates:    values,
	}, nil
}
