package ledger

import (
	"math"
	"sync"
	"time"
)

// InviteRateLimitConfig 对齐上游 INVITE_* 一组 env；零值由调用方补成默认值。
type InviteRateLimitConfig struct {
	WindowSeconds          int64
	UserMaxRequests        int64
	IPMaxRequests          int64
	LockoutWindowSeconds   int64
	UserMaxFailures        int64
	IPMaxFailures          int64
	LockoutDurationSeconds int64
}

// 上游 config.py 的默认值。
const (
	defaultInviteRateLimitWindowSeconds = 60
	defaultInviteRateLimitMaxRequests   = 10
	defaultInviteIPRateLimitMaxRequests = 30
	defaultInviteLockoutWindowSeconds   = 900
	defaultInviteLockoutMaxFailures     = 10
	defaultInviteIPLockoutMaxFailures   = 30
	defaultInviteLockoutDurationSeconds = 900
	defaultInvitePruneKeyThreshold      = 4096
)

// DefaultInviteRateLimitConfig 返回上游默认限流/锁定参数。
func DefaultInviteRateLimitConfig() InviteRateLimitConfig {
	return InviteRateLimitConfig{
		WindowSeconds:          defaultInviteRateLimitWindowSeconds,
		UserMaxRequests:        defaultInviteRateLimitMaxRequests,
		IPMaxRequests:          defaultInviteIPRateLimitMaxRequests,
		LockoutWindowSeconds:   defaultInviteLockoutWindowSeconds,
		UserMaxFailures:        defaultInviteLockoutMaxFailures,
		IPMaxFailures:          defaultInviteIPLockoutMaxFailures,
		LockoutDurationSeconds: defaultInviteLockoutDurationSeconds,
	}
}

// Normalized 把未设置的字段补成默认值；上游对每个字段都有 ge=1。
func (c InviteRateLimitConfig) Normalized() InviteRateLimitConfig {
	d := DefaultInviteRateLimitConfig()
	if c.WindowSeconds <= 0 {
		c.WindowSeconds = d.WindowSeconds
	}
	if c.UserMaxRequests <= 0 {
		c.UserMaxRequests = d.UserMaxRequests
	}
	if c.IPMaxRequests <= 0 {
		c.IPMaxRequests = d.IPMaxRequests
	}
	if c.LockoutWindowSeconds <= 0 {
		c.LockoutWindowSeconds = d.LockoutWindowSeconds
	}
	if c.UserMaxFailures <= 0 {
		c.UserMaxFailures = d.UserMaxFailures
	}
	if c.IPMaxFailures <= 0 {
		c.IPMaxFailures = d.IPMaxFailures
	}
	if c.LockoutDurationSeconds <= 0 {
		c.LockoutDurationSeconds = d.LockoutDurationSeconds
	}
	return c
}

// InviteRateLimitDecision 是一次请求准入检查的结果，字段与上游 dataclass 对齐。
type InviteRateLimitDecision struct {
	Allowed           bool
	Reason            string // 取值：rate_limit | lockout
	Scope             string // 取值：user | ip
	RetryAfterSeconds int
}

// InviteRedeemRateLimiter 是进程内、线程安全的邀请码兑换限流与失败锁定器。
//
// 语义对齐上游 services/invite_rate_limit.py：
//   - preview 与 accept 共享同一组计数器；成功不清失败计数，防攻击者用自建邀请码重置窗口；
//   - user_id 与 client_ip 双维度，各自滑动窗口与失败锁定；
//   - 仅在双方请求窗口都放行时才记录本次请求时间戳；
//   - 内存有界：键数超过阈值时清理过期桶与锁定记录。
type InviteRedeemRateLimiter struct {
	mu    sync.Mutex
	now   func() time.Time
	prune int

	userRequests map[string][]time.Time
	ipRequests   map[string][]time.Time
	userFailures map[string][]time.Time
	ipFailures   map[string][]time.Time
	userLockouts map[string]time.Time
	ipLockouts   map[string]time.Time

	lastRequestPruneAt   *time.Time
	lastFailurePruneAt   *time.Time
	nextRequestPruneKeys int
	nextFailurePruneKeys int
}

// NewInviteRedeemRateLimiter 创建限流器；now 为 nil 时使用 time.Now。
func NewInviteRedeemRateLimiter(now func() time.Time) *InviteRedeemRateLimiter {
	if now == nil {
		now = time.Now
	}
	return &InviteRedeemRateLimiter{
		now:                  now,
		prune:                defaultInvitePruneKeyThreshold,
		userRequests:         make(map[string][]time.Time),
		ipRequests:           make(map[string][]time.Time),
		userFailures:         make(map[string][]time.Time),
		ipFailures:           make(map[string][]time.Time),
		userLockouts:         make(map[string]time.Time),
		ipLockouts:           make(map[string]time.Time),
		nextRequestPruneKeys: defaultInvitePruneKeyThreshold,
		nextFailurePruneKeys: defaultInvitePruneKeyThreshold,
	}
}

func ceilRetryAfter(d time.Duration) int {
	seconds := int(math.Ceil(d.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

// checkAndRecordRequest 原子检查锁定状态与滑动窗口限流；双方均通过时记录本次请求。
func (l *InviteRedeemRateLimiter) checkAndRecordRequest(
	userID, clientIP string, cfg InviteRateLimitConfig,
) InviteRateLimitDecision {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if until, ok := l.userLockouts[userID]; ok {
		if now.Before(until) {
			return InviteRateLimitDecision{Reason: "lockout", Scope: "user", RetryAfterSeconds: ceilRetryAfter(until.Sub(now))}
		}
		delete(l.userLockouts, userID)
	}
	if until, ok := l.ipLockouts[clientIP]; ok {
		if now.Before(until) {
			return InviteRateLimitDecision{Reason: "lockout", Scope: "ip", RetryAfterSeconds: ceilRetryAfter(until.Sub(now))}
		}
		delete(l.ipLockouts, clientIP)
	}

	window := time.Duration(cfg.WindowSeconds) * time.Second
	userReqs := l.pruneBucket(l.userRequests, userID, now, window)
	ipReqs := l.pruneBucket(l.ipRequests, clientIP, now, window)

	if cfg.UserMaxRequests <= 0 {
		return InviteRateLimitDecision{Reason: "rate_limit", Scope: "user", RetryAfterSeconds: max(1, int(cfg.WindowSeconds))}
	}
	if len(userReqs) > 0 && int64(len(userReqs)) >= cfg.UserMaxRequests {
		retry := time.Duration(cfg.WindowSeconds)*time.Second - now.Sub(userReqs[0])
		return InviteRateLimitDecision{Reason: "rate_limit", Scope: "user", RetryAfterSeconds: ceilRetryAfter(retry)}
	}
	if cfg.IPMaxRequests <= 0 {
		return InviteRateLimitDecision{Reason: "rate_limit", Scope: "ip", RetryAfterSeconds: max(1, int(cfg.WindowSeconds))}
	}
	if len(ipReqs) > 0 && int64(len(ipReqs)) >= cfg.IPMaxRequests {
		retry := time.Duration(cfg.WindowSeconds)*time.Second - now.Sub(ipReqs[0])
		return InviteRateLimitDecision{Reason: "rate_limit", Scope: "ip", RetryAfterSeconds: ceilRetryAfter(retry)}
	}

	l.userRequests[userID] = append(userReqs, now)
	l.ipRequests[clientIP] = append(ipReqs, now)
	l.maybePruneRequests(now, window)
	return InviteRateLimitDecision{Allowed: true}
}

// recordFailure 记录一次无效/过期邀请码尝试，达到阈值时触发锁定并返回触发维度。
func (l *InviteRedeemRateLimiter) recordFailure(
	userID, clientIP string, cfg InviteRateLimitConfig,
) []string {
	now := l.now()
	var triggered []string
	l.mu.Lock()
	defer l.mu.Unlock()

	window := time.Duration(cfg.LockoutWindowSeconds) * time.Second
	userFailures := l.pruneBucket(l.userFailures, userID, now, window)
	userFailures = append(userFailures, now)
	l.userFailures[userID] = userFailures
	if int64(len(userFailures)) >= cfg.UserMaxFailures {
		until := now.Add(time.Duration(cfg.LockoutDurationSeconds) * time.Second)
		if existing, ok := l.userLockouts[userID]; ok && existing.After(until) {
			until = existing
		}
		l.userLockouts[userID] = until
		delete(l.userFailures, userID)
		triggered = append(triggered, "user")
	}

	ipFailures := l.pruneBucket(l.ipFailures, clientIP, now, window)
	ipFailures = append(ipFailures, now)
	l.ipFailures[clientIP] = ipFailures
	if int64(len(ipFailures)) >= cfg.IPMaxFailures {
		until := now.Add(time.Duration(cfg.LockoutDurationSeconds) * time.Second)
		if existing, ok := l.ipLockouts[clientIP]; ok && existing.After(until) {
			until = existing
		}
		l.ipLockouts[clientIP] = until
		delete(l.ipFailures, clientIP)
		triggered = append(triggered, "ip")
	}
	l.maybePruneFailures(now, window)
	return triggered
}

// reset 清空全部内存状态，仅用于测试隔离。
func (l *InviteRedeemRateLimiter) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.userRequests)
	clear(l.ipRequests)
	clear(l.userFailures)
	clear(l.ipFailures)
	clear(l.userLockouts)
	clear(l.ipLockouts)
	l.lastRequestPruneAt = nil
	l.lastFailurePruneAt = nil
	l.nextRequestPruneKeys = l.prune
	l.nextFailurePruneKeys = l.prune
}

func (l *InviteRedeemRateLimiter) trackedKeyCount() int {
	return len(l.userRequests) + len(l.ipRequests) + len(l.userFailures) + len(l.ipFailures) +
		len(l.userLockouts) + len(l.ipLockouts)
}

func (l *InviteRedeemRateLimiter) maybePruneRequests(now time.Time, window time.Duration) {
	tracked := l.trackedKeyCount()
	if tracked <= l.prune {
		return
	}
	minInterval := min(window, 10*time.Second)
	if l.lastRequestPruneAt != nil && now.Sub(*l.lastRequestPruneAt) < minInterval && tracked < l.nextRequestPruneKeys {
		return
	}
	pruneAllBuckets(l.userRequests, now, window)
	pruneAllBuckets(l.ipRequests, now, window)
	pruneExpiredLockouts(l.userLockouts, now)
	pruneExpiredLockouts(l.ipLockouts, now)
	at := now
	l.lastRequestPruneAt = &at
	remaining := l.trackedKeyCount()
	l.nextRequestPruneKeys = max(l.prune, remaining+max(1, l.prune/4))
}

func (l *InviteRedeemRateLimiter) maybePruneFailures(now time.Time, window time.Duration) {
	tracked := l.trackedKeyCount()
	if tracked <= l.prune {
		return
	}
	minInterval := min(window, 10*time.Second)
	if l.lastFailurePruneAt != nil && now.Sub(*l.lastFailurePruneAt) < minInterval && tracked < l.nextFailurePruneKeys {
		return
	}
	pruneAllBuckets(l.userFailures, now, window)
	pruneAllBuckets(l.ipFailures, now, window)
	pruneExpiredLockouts(l.userLockouts, now)
	pruneExpiredLockouts(l.ipLockouts, now)
	at := now
	l.lastFailurePruneAt = &at
	remaining := l.trackedKeyCount()
	l.nextFailurePruneKeys = max(l.prune, remaining+max(1, l.prune/4))
}

// pruneBucket 删除过期时间戳并返回仍活跃的切片；空桶直接删除并返回 nil。
func (l *InviteRedeemRateLimiter) pruneBucket(
	buckets map[string][]time.Time, key string, now time.Time, window time.Duration,
) []time.Time {
	times, ok := buckets[key]
	if !ok {
		return nil
	}
	kept := times[:0]
	for _, ts := range times {
		if now.Sub(ts) < window {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(buckets, key)
		return nil
	}
	buckets[key] = kept
	return kept
}

func pruneAllBuckets(buckets map[string][]time.Time, now time.Time, window time.Duration) {
	for key, times := range buckets {
		kept := times[:0]
		for _, ts := range times {
			if now.Sub(ts) < window {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(buckets, key)
		} else {
			buckets[key] = kept
		}
	}
}

func pruneExpiredLockouts(lockouts map[string]time.Time, now time.Time) {
	for key, until := range lockouts {
		if !now.Before(until) {
			delete(lockouts, key)
		}
	}
}
