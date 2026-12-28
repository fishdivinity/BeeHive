package routers

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxBuckets = 4096
	// defaultSweepEvery 控制全局过期清理的摊销频率：每 N 次 Allow 才扫描一次 map，
	// 容量触顶时再做一次定向清扫与淘汰，避免每个请求都 O(桶数)。
	defaultSweepEvery = 256
)

type rateBucket struct {
	times    []time.Time
	window   time.Duration
	lastSeen time.Time
}

// RateLimiter 是进程内滑动窗口限流器。由 Auth 实例持有注入，不依赖包级全局状态；
// 多个 handler 共享同一个 Auth 时共享桶，测试可注入时钟与限额。
type RateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*rateBucket
	now        func() time.Time
	maxBuckets int
	sweepEvery int
	ops        int
}

// NewRateLimiter 创建限流器；now 为 nil 时使用 time.Now。
func NewRateLimiter(now func() time.Time) *RateLimiter {
	return NewRateLimiterWithMaxBuckets(now, defaultMaxBuckets)
}

// NewRateLimiterWithMaxBuckets 创建带桶数硬上限的限流器。
func NewRateLimiterWithMaxBuckets(now func() time.Time, maxBuckets int) *RateLimiter {
	return NewRateLimiterWithOptions(now, maxBuckets, defaultSweepEvery)
}

// NewRateLimiterWithOptions 允许测试或特殊部署同时调整桶上限与全局清扫频率；
// 非正值回落到默认值。
func NewRateLimiterWithOptions(now func() time.Time, maxBuckets, sweepEvery int) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	if maxBuckets <= 0 {
		maxBuckets = defaultMaxBuckets
	}
	if sweepEvery <= 0 {
		sweepEvery = defaultSweepEvery
	}
	return &RateLimiter{
		buckets:    make(map[string]*rateBucket),
		now:        now,
		maxBuckets: maxBuckets,
		sweepEvery: sweepEvery,
	}
}

// Allow 记录一次尝试并报告是否放行。窗口内已满时拒绝且不追加时间戳，
// 语义对齐上游 `bucket = [ts for ts in bucket if now - ts < window]`。
func (l *RateLimiter) Allow(key string, limit int, window time.Duration) bool {
	return l.allow(key, "", 0, limit, window)
}

// AllowScoped 与 Allow 相同，但额外限制同一 scopePrefix 下的新桶数量，
// 防止单个来源用大量不同键填满全局桶上限。
func (l *RateLimiter) AllowScoped(key, scopePrefix string, maxScopeBuckets, limit int, window time.Duration) bool {
	return l.allow(key, scopePrefix, maxScopeBuckets, limit, window)
}

func (l *RateLimiter) allow(key, scopePrefix string, maxScopeBuckets, limit int, window time.Duration) bool {
	if l == nil {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ops++
	if l.sweepEvery > 0 && l.ops%l.sweepEvery == 0 {
		l.sweepExpiredLocked(now)
	}

	cutoff := now.Add(-window)
	if entry, ok := l.buckets[key]; ok {
		kept := entry.times[:0]
		for _, ts := range entry.times {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		entry.times = kept
		entry.window = window
		if len(kept) >= limit {
			if len(kept) == 0 {
				delete(l.buckets, key)
			}
			return false
		}
		entry.times = append(kept, now)
		entry.lastSeen = now
		return true
	}

	if limit <= 0 {
		return false
	}
	if scopePrefix != "" && maxScopeBuckets > 0 {
		if l.countScopeLocked(scopePrefix, now) >= maxScopeBuckets {
			return false
		}
	}
	if len(l.buckets) >= l.maxBuckets {
		l.sweepExpiredLocked(now)
	}
	// 清扫后仍满时对新键 fail-closed，绝不删除仍在活跃窗口内的桶。
	if len(l.buckets) >= l.maxBuckets {
		return false
	}
	l.buckets[key] = &rateBucket{
		times:    []time.Time{now},
		window:   window,
		lastSeen: now,
	}
	return true
}

// sweepExpiredLocked 删除所有已完全滑出窗口的桶；调用方必须持有 l.mu。
func (l *RateLimiter) sweepExpiredLocked(now time.Time) {
	for key, entry := range l.buckets {
		if l.bucketExpiredLocked(entry, now) {
			delete(l.buckets, key)
		}
	}
}

func (l *RateLimiter) bucketExpiredLocked(entry *rateBucket, now time.Time) bool {
	latest := entry.lastSeen
	if len(entry.times) > 0 {
		latest = entry.times[len(entry.times)-1]
	}
	return entry.window <= 0 || !latest.Add(entry.window).After(now)
}

// countScopeLocked 统计某个前缀下仍活跃的桶，并顺手清理已过期的同前缀桶。
// 调用方必须持有 l.mu。
func (l *RateLimiter) countScopeLocked(scopePrefix string, now time.Time) int {
	count := 0
	for key, entry := range l.buckets {
		if !strings.HasPrefix(key, scopePrefix) {
			continue
		}
		if l.bucketExpiredLocked(entry, now) {
			delete(l.buckets, key)
			continue
		}
		count++
	}
	return count
}

// Len 返回当前桶数量，供测试与诊断确认过期清理/硬上限生效。
func (l *RateLimiter) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// Reset 清空所有计数与清扫计数，仅用于测试。
func (l *RateLimiter) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buckets = make(map[string]*rateBucket)
	l.ops = 0
}
