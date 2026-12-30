package ai

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

const (
	defaultCallWindow            = time.Minute
	defaultCallRequestsPerUser   = 30
	defaultCallPerUserConcurrent = 2
	defaultCallGlobalConcurrent  = 8
	maxCallLimiterStates         = 1024
)

// CallLimiter 控制会触发外部 provider/embedding 调用的 AI 请求：
// 每用户滑动窗口请求数、每用户在飞并发与全局在飞并发。
//
// 拒绝发生在构造 prompt/调用外部服务之前；SSE 请求的租约由 AskRun 持有到
// 流结束，因此一条长流也会占用并发名额，避免慢流无限堆积。
type CallLimiter struct {
	mu             sync.Mutex
	now            func() time.Time
	window         time.Duration
	maxPerWindow   int
	maxPerUser     int
	maxGlobal      int
	globalInflight int
	acquisitions   int
	users          map[string]*callUserState
}

type callUserState struct {
	timestamps []time.Time
	inflight   int
}

// CallLease 是一次已获准的 AI 调用；Release 幂等。
type CallLease struct {
	limiter *CallLimiter
	userID  string
	once    sync.Once
}

// NewCallLimiter 构造 AI 外部调用限流器；非正参数回落到内置默认值。
func NewCallLimiter(window time.Duration, maxRequests, maxPerUser, maxGlobal int, now func() time.Time) *CallLimiter {
	if window <= 0 {
		window = defaultCallWindow
	}
	if maxRequests <= 0 {
		maxRequests = defaultCallRequestsPerUser
	}
	if maxPerUser <= 0 {
		maxPerUser = defaultCallPerUserConcurrent
	}
	if maxGlobal <= 0 {
		maxGlobal = defaultCallGlobalConcurrent
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &CallLimiter{
		now:          now,
		window:       window,
		maxPerWindow: maxRequests,
		maxPerUser:   maxPerUser,
		maxGlobal:    maxGlobal,
		users:        map[string]*callUserState{},
	}
}

// Acquire 在不等待的情况下申请调用名额；拒绝时返回 429 与 Retry-After。
func (l *CallLimiter) Acquire(userID string) (*CallLease, *httpx.APIError) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.acquisitions++
	if l.acquisitions%128 == 0 || len(l.users) > maxCallLimiterStates {
		l.sweepLocked(now)
	}
	state := l.users[userID]
	if state == nil {
		state = &callUserState{}
		l.users[userID] = state
	}
	cut := 0
	for cut < len(state.timestamps) && now.Sub(state.timestamps[cut]) > l.window {
		cut++
	}
	if cut > 0 {
		state.timestamps = append([]time.Time(nil), state.timestamps[cut:]...)
	}
	if len(state.timestamps) >= l.maxPerWindow {
		retry := int(math.Ceil(l.window.Seconds() - now.Sub(state.timestamps[0]).Seconds()))
		return nil, rateLimitError(max(retry, 1))
	}
	if state.inflight >= l.maxPerUser {
		return nil, rateLimitError(1)
	}
	if l.globalInflight >= l.maxGlobal {
		return nil, rateLimitError(1)
	}
	state.timestamps = append(state.timestamps, now)
	state.inflight++
	l.globalInflight++
	return &CallLease{limiter: l, userID: userID}, nil
}

// Release 归还一次调用名额；重复调用或 nil 安全。
func (l *CallLease) Release() {
	if l == nil || l.limiter == nil {
		return
	}
	l.once.Do(func() {
		limiter := l.limiter
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		state := limiter.users[l.userID]
		if state == nil {
			return
		}
		if state.inflight > 0 {
			state.inflight--
		}
		if limiter.globalInflight > 0 {
			limiter.globalInflight--
		}
	})
}

func (l *CallLimiter) sweepLocked(now time.Time) {
	for userID, state := range l.users {
		if state.inflight > 0 {
			continue
		}
		cut := 0
		for cut < len(state.timestamps) && now.Sub(state.timestamps[cut]) > l.window {
			cut++
		}
		if cut > 0 {
			state.timestamps = append([]time.Time(nil), state.timestamps[cut:]...)
		}
		if len(state.timestamps) == 0 {
			delete(l.users, userID)
		}
	}
}

func rateLimitError(retryAfterSeconds int) *httpx.APIError {
	return httpx.NewError(http.StatusTooManyRequests, "Too many requests").
		WithHeader("Retry-After", strconv.Itoa(max(retryAfterSeconds, 1)))
}
