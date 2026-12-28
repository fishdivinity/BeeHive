package ledger

import (
	"fmt"
	"testing"
	"time"
)

type inviteFakeClock struct{ now time.Time }

func (c *inviteFakeClock) Now() time.Time          { return c.now }
func (c *inviteFakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newInviteTestLimiter(t *testing.T) (*InviteRedeemRateLimiter, *inviteFakeClock) {
	t.Helper()
	clock := &inviteFakeClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	return NewInviteRedeemRateLimiter(clock.Now), clock
}

func TestInviteLimiterSlidingWindowPerUserAndRecovery(t *testing.T) {
	l, clock := newInviteTestLimiter(t)
	cfg := DefaultInviteRateLimitConfig()
	cfg.WindowSeconds = 60
	cfg.UserMaxRequests = 2
	cfg.IPMaxRequests = 100

	for i := range 2 {
		if d := l.checkAndRecordRequest("u1", "ip-1", cfg); !d.Allowed {
			t.Fatalf("request %d denied: %+v", i, d)
		}
	}
	d := l.checkAndRecordRequest("u1", "ip-1", cfg)
	if d.Allowed || d.Reason != "rate_limit" || d.Scope != "user" || d.RetryAfterSeconds != 60 {
		t.Fatalf("third request decision = %+v", d)
	}
	// 另一个用户同 IP 不受该用户窗口影响。
	if d := l.checkAndRecordRequest("u2", "ip-1", cfg); !d.Allowed {
		t.Fatalf("other user denied: %+v", d)
	}
	clock.Advance(30 * time.Second)
	d = l.checkAndRecordRequest("u1", "ip-1", cfg)
	if d.Allowed || d.RetryAfterSeconds != 30 {
		t.Fatalf("half-window decision = %+v", d)
	}
	clock.Advance(31 * time.Second)
	if d := l.checkAndRecordRequest("u1", "ip-1", cfg); !d.Allowed {
		t.Fatalf("after window denied: %+v", d)
	}
}

func TestInviteLimiterSlidingWindowPerIP(t *testing.T) {
	l, clock := newInviteTestLimiter(t)
	cfg := DefaultInviteRateLimitConfig()
	cfg.WindowSeconds = 60
	cfg.UserMaxRequests = 100
	cfg.IPMaxRequests = 2

	if d := l.checkAndRecordRequest("u1", "shared-ip", cfg); !d.Allowed {
		t.Fatalf("request 1 denied: %+v", d)
	}
	if d := l.checkAndRecordRequest("u2", "shared-ip", cfg); !d.Allowed {
		t.Fatalf("request 2 denied: %+v", d)
	}
	d := l.checkAndRecordRequest("u3", "shared-ip", cfg)
	if d.Allowed || d.Reason != "rate_limit" || d.Scope != "ip" || d.RetryAfterSeconds != 60 {
		t.Fatalf("third IP request decision = %+v", d)
	}
	if d := l.checkAndRecordRequest("u3", "clean-ip", cfg); !d.Allowed {
		t.Fatalf("clean ip denied: %+v", d)
	}
	clock.Advance(60 * time.Second)
	if d := l.checkAndRecordRequest("u3", "shared-ip", cfg); !d.Allowed {
		t.Fatalf("after IP window denied: %+v", d)
	}
}

func TestInviteLimiterFailureLockoutPerUserAndRecovery(t *testing.T) {
	l, clock := newInviteTestLimiter(t)
	cfg := DefaultInviteRateLimitConfig()
	cfg.LockoutWindowSeconds = 900
	cfg.UserMaxFailures = 3
	cfg.IPMaxFailures = 100
	cfg.LockoutDurationSeconds = 300

	// 同一账号轮换 IP，失败计数仍按 user 累计。
	if got := l.recordFailure("u1", "ip-1", cfg); len(got) != 0 {
		t.Fatalf("failure 1 triggered %v", got)
	}
	if got := l.recordFailure("u1", "ip-2", cfg); len(got) != 0 {
		t.Fatalf("failure 2 triggered %v", got)
	}
	if got := l.recordFailure("u1", "ip-3", cfg); len(got) != 1 || got[0] != "user" {
		t.Fatalf("failure 3 triggered %v", got)
	}
	d := l.checkAndRecordRequest("u1", "ip-4", cfg)
	if d.Allowed || d.Reason != "lockout" || d.Scope != "user" || d.RetryAfterSeconds != 300 {
		t.Fatalf("locked request decision = %+v", d)
	}
	clock.Advance(100 * time.Second)
	d = l.checkAndRecordRequest("u1", "ip-4", cfg)
	if d.Allowed || d.Reason != "lockout" || d.RetryAfterSeconds != 200 {
		t.Fatalf("countdown decision = %+v", d)
	}
	// 其他用户不受影响。
	if d := l.checkAndRecordRequest("u2", "ip-4", cfg); !d.Allowed {
		t.Fatalf("other user denied during lockout: %+v", d)
	}
	clock.Advance(200 * time.Second)
	if d := l.checkAndRecordRequest("u1", "ip-5", cfg); !d.Allowed {
		t.Fatalf("after lockout denied: %+v", d)
	}
	// 触发锁定时清空失败历史，恢复后需要重新累计满阈值。
	if got := l.recordFailure("u1", "ip-5", cfg); len(got) != 0 {
		t.Fatalf("post-lockout first failure triggered %v", got)
	}
	if got := l.recordFailure("u1", "ip-5", cfg); len(got) != 0 {
		t.Fatalf("post-lockout second failure triggered %v", got)
	}
	if got := l.recordFailure("u1", "ip-5", cfg); len(got) != 1 || got[0] != "user" {
		t.Fatalf("post-lockout third failure triggered %v", got)
	}
}

func TestInviteLimiterFailureLockoutPerIPAndExpiredFailures(t *testing.T) {
	l, clock := newInviteTestLimiter(t)
	cfg := DefaultInviteRateLimitConfig()
	cfg.LockoutWindowSeconds = 900
	cfg.UserMaxFailures = 100
	cfg.IPMaxFailures = 3
	cfg.LockoutDurationSeconds = 900

	for _, uid := range []string{"u1", "u2"} {
		if got := l.recordFailure(uid, "bot-ip", cfg); len(got) != 0 {
			t.Fatalf("%s failure triggered %v", uid, got)
		}
	}
	clock.Advance(100 * time.Second)
	// 慢速第三个失败触发 IP 锁定：仍按 IP 窗口累计。
	if got := l.recordFailure("u3", "bot-ip", cfg); len(got) != 1 || got[0] != "ip" {
		t.Fatalf("ip failure triggered %v", got)
	}
	d := l.checkAndRecordRequest("u4", "bot-ip", cfg)
	if d.Allowed || d.Reason != "lockout" || d.Scope != "ip" || d.RetryAfterSeconds != 900 {
		t.Fatalf("ip lockout decision = %+v", d)
	}
	// 换干净 IP 的同账号仍可访问，证明是 IP 维度锁定。
	if d := l.checkAndRecordRequest("u4", "clean-ip", cfg); !d.Allowed {
		t.Fatalf("clean ip denied: %+v", d)
	}
	// 过期失败不参与累计：另一个 IP 上每次失败间隔超过窗口。
	for i := range 2 {
		if got := l.recordFailure("slow", fmt.Sprintf("slow-ip-%d", i), cfg); len(got) != 0 {
			t.Fatalf("slow failure %d triggered %v", i, got)
		}
		clock.Advance(901 * time.Second)
	}
	if got := l.recordFailure("slow", "slow-ip-2", cfg); len(got) != 0 {
		t.Fatalf("expired failures should not trigger lockout: %v", got)
	}
}

func TestInviteLimiterBoundedMemoryPruning(t *testing.T) {
	l, clock := newInviteTestLimiter(t)
	cfg := DefaultInviteRateLimitConfig()
	cfg.WindowSeconds = 1
	cfg.LockoutWindowSeconds = 1
	cfg.UserMaxRequests = 100000
	cfg.IPMaxRequests = 100000
	// 低限额只为让失败桶快速写入大量键，验证 prune 不会保留过期键。
	cfg.UserMaxFailures = 1000000
	cfg.IPMaxFailures = 1000000
	for i := range defaultInvitePruneKeyThreshold + 500 {
		if d := l.checkAndRecordRequest(fmt.Sprintf("user-%d", i), fmt.Sprintf("ip-%d", i), cfg); !d.Allowed {
			t.Fatalf("request %d denied: %+v", i, d)
		}
		l.recordFailure(fmt.Sprintf("fail-user-%d", i), fmt.Sprintf("fail-ip-%d", i), cfg)
	}
	clock.Advance(2 * time.Second)
	if d := l.checkAndRecordRequest("fresh-user", "fresh-ip", cfg); !d.Allowed {
		t.Fatalf("fresh request denied: %+v", d)
	}
	l.recordFailure("fresh-fail", "fresh-fail-ip", cfg)
	if got := l.trackedKeyCount(); got > 4 {
		t.Fatalf("stale buckets retained after prune: tracked=%d", got)
	}
	l.reset()
	if got := l.trackedKeyCount(); got != 0 {
		t.Fatalf("reset tracked=%d", got)
	}
}
