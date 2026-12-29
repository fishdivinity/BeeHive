package ai

import (
	"net/http"
	"testing"
	"time"
)

func TestCallLimiterRequestWindowAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewCallLimiter(time.Minute, 2, 2, 4, func() time.Time { return now })
	first, apiErr := limiter.Acquire("u1")
	if apiErr != nil {
		t.Fatalf("first acquire: %+v", apiErr)
	}
	first.Release()
	second, apiErr := limiter.Acquire("u1")
	if apiErr != nil {
		t.Fatalf("second acquire: %+v", apiErr)
	}
	second.Release()
	now = now.Add(10 * time.Second)
	if _, apiErr := limiter.Acquire("u1"); apiErr == nil || apiErr.Status != http.StatusTooManyRequests ||
		apiErr.Headers["Retry-After"] != "50" {
		t.Fatalf("rate limit apiErr = %+v", apiErr)
	}
	// 另一个用户不受影响；时间越过窗口后 u1 恢复。
	if lease, apiErr := limiter.Acquire("u2"); apiErr != nil || lease == nil {
		t.Fatalf("u2 acquire = %v, %+v", lease, apiErr)
	} else {
		lease.Release()
	}
	now = now.Add(51 * time.Second)
	if lease, apiErr := limiter.Acquire("u1"); apiErr != nil || lease == nil {
		t.Fatalf("u1 after window = %v, %+v", lease, apiErr)
	} else {
		lease.Release()
	}
}

func TestCallLimiterConcurrencyPerUserAndGlobal(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewCallLimiter(time.Minute, 100, 1, 2, func() time.Time { return now })
	u1, apiErr := limiter.Acquire("u1")
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	if _, apiErr := limiter.Acquire("u1"); apiErr == nil || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("per-user concurrency not limited: %+v", apiErr)
	}
	u2, apiErr := limiter.Acquire("u2")
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	if _, apiErr := limiter.Acquire("u3"); apiErr == nil || apiErr.Status != http.StatusTooManyRequests {
		t.Fatalf("global concurrency not limited: %+v", apiErr)
	}
	u1.Release()
	u1.Release() // 幂等
	if u3, apiErr := limiter.Acquire("u3"); apiErr != nil {
		t.Fatalf("slot not released: %+v", apiErr)
	} else {
		u3.Release()
	}
	u2.Release()
}

func TestCallLimiterSweepsIdleUsers(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewCallLimiter(time.Second, 1, 1, 1, func() time.Time { return now })
	for i := range 200 {
		lease, apiErr := limiter.Acquire(string(rune('a' + i%26)))
		if apiErr != nil {
			t.Fatalf("acquire %d: %+v", i, apiErr)
		}
		lease.Release()
		now = now.Add(time.Second)
	}
	now = now.Add(2 * time.Second)
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.sweepLocked(now)
	if len(limiter.users) != 0 {
		t.Fatalf("idle limiter users not swept: %d", len(limiter.users))
	}
}
