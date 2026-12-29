package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/store"
)

type lookupProbe struct {
	proxy *rates.Proxy
	env   *testEnv
}

func (l *lookupProbe) Rates(ctx context.Context, base string) (map[string]float64, error) {
	// 预取必须在写锁与写事务之外：这里尝试拿写锁并开独立事务。
	if l.env != nil {
		if !l.env.eng.writeMu.TryLock() {
			return nil, errors.New("rate lookup called while write lock held")
		}
		l.env.eng.writeMu.Unlock()
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		if err := l.env.st.WithTx(probeCtx, func(tx *sql.Tx) error {
			var one int
			return tx.QueryRowContext(probeCtx, `SELECT 1`).Scan(&one)
		}); err != nil {
			return nil, fmt.Errorf("rate lookup called inside write tx: %w", err)
		}
	}
	return l.proxy.Rates(ctx, base)
}

func newProxyRecalcEnv(t *testing.T, handler http.HandlerFunc) (*testEnv, *rates.Proxy, *atomic.Int32) {
	t.Helper()
	probe := &lookupProbe{}
	env := newTestEnv(t, WithRateLookup(probe))
	probe.env = env
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	proxy := rates.NewProxy(env.st,
		rates.WithProxyClock(func() time.Time { return env.now }),
		rates.WithProxyTTL(12*time.Hour),
		rates.WithProxyUpstream(server.URL))
	probe.proxy = proxy
	if _, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 720.0, "happened_at": "2026-05-01T00:00:00+00:00",
	}); err != nil {
		t.Fatalf("create tx: %v", err)
	}
	return env, proxy, &calls
}

func TestLedgerRecalcWithSharedProxyRateLookup(t *testing.T) {
	t.Run("读命中历史数字 payload", func(t *testing.T) {
		env, proxy, calls := newProxyRecalcEnv(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "should not be called", http.StatusInternalServerError)
		})
		env.putRateCache("USD", `{"CNY":7.2}`, env.now)
		row := env.recalcUSD()
		if calls.Load() != 0 || row["nativeAmount"].(float64) != 100 || row["currencyCode"] != "CNY" {
			t.Fatalf("fresh cache: calls=%d row=%+v", calls.Load(), row)
		}
		got, err := proxy.Rates(env.ctx, "usd")
		if err != nil || got["CNY"] != 7.2 || calls.Load() != 0 {
			t.Fatalf("读命中 = %v err=%v calls=%d", got, err, calls.Load())
		}
	})

	t.Run("过期刷新成功更新缓存并重算", func(t *testing.T) {
		env, proxy, calls := newProxyRecalcEnv(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":8.0}}`)
		})
		env.putRateCache("USD", `{"CNY":"7.2"}`, env.now.Add(-13*time.Hour))
		row := env.recalcUSD()
		if calls.Load() != 1 || row["nativeAmount"].(float64) != 90 || row["currencyCode"] != "CNY" {
			t.Fatalf("stale refresh: calls=%d row=%+v", calls.Load(), row)
		}
		var payload, fetched, source string
		if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(env.ctx, `SELECT payload_json, fetched_at, source FROM exchange_rate_cache WHERE base_currency='USD'`).Scan(&payload, &fetched, &source)
		}); err != nil {
			t.Fatal(err)
		}
		var stored map[string]string
		if err := json.Unmarshal([]byte(payload), &stored); err != nil || stored["CNY"] != "8.0" {
			t.Fatalf("canonical 字符串缓存 = %s err=%v", payload, err)
		}
		if fetched != store.FormatTime(env.now) || source != "custom" {
			t.Fatalf("刷新缓存元信息 = fetched=%q source=%q", fetched, source)
		}
		got, err := proxy.Rates(env.ctx, "USD")
		if err != nil || got["CNY"] != 8.0 || calls.Load() != 1 {
			t.Fatalf("刷新后读 = %v err=%v calls=%d", got, err, calls.Load())
		}
	})

	t.Run("上游失败用 stale 旧值", func(t *testing.T) {
		env, proxy, calls := newProxyRecalcEnv(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		})
		env.putRateCache("USD", `{"CNY":"7.2"}`, env.now.Add(-13*time.Hour))
		row := env.recalcUSD()
		if calls.Load() != 1 || row["nativeAmount"].(float64) != 100 || row["currencyCode"] != "CNY" {
			t.Fatalf("stale fallback: calls=%d row=%+v", calls.Load(), row)
		}
		got, err := proxy.Rates(env.ctx, "USD")
		if err != nil || got["CNY"] != 7.2 || calls.Load() != 1 {
			t.Fatalf("stale 读 = %v err=%v calls=%d", got, err, calls.Load())
		}
		env.now = env.now.Add(11 * time.Second)
		got, err = proxy.Rates(env.ctx, "USD")
		if err != nil || got["CNY"] != 7.2 || calls.Load() != 2 {
			t.Fatalf("负缓存过期后 stale 读 = %v err=%v calls=%d", got, err, calls.Load())
		}
	})

	t.Run("无缓存失败 1:1", func(t *testing.T) {
		env, proxy, calls := newProxyRecalcEnv(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		})
		row := env.recalcUSD()
		if calls.Load() != 1 || row["nativeAmount"].(float64) != 720 {
			t.Fatalf("missing fallback: calls=%d row=%+v", calls.Load(), row)
		}
		got, err := proxy.Rates(env.ctx, "USD")
		if err == nil || len(got) != 0 || calls.Load() != 1 {
			t.Fatalf("无缓存失败应返回 error：got=%v err=%v calls=%d", got, err, calls.Load())
		}
		env.now = env.now.Add(11 * time.Second)
		got, err = proxy.Rates(env.ctx, "USD")
		if err == nil || len(got) != 0 || calls.Load() != 2 {
			t.Fatalf("负缓存过期后无缓存失败应返回 error：got=%v err=%v calls=%d", got, err, calls.Load())
		}
	})
}

func TestLedgerRecalcRateTTLZeroAndNegative(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		t.Run(ttl.String(), func(t *testing.T) {
			var calls atomic.Int32
			provider := rates.ProviderFunc(func(ctx context.Context, base string) (rates.Rates, error) {
				calls.Add(1)
				return rates.Rates{
					RateDate: "2026-06-20",
					Source:   "stub",
					Values:   map[string]float64{"CNY": 8.0},
				}, nil
			})
			env := newTestEnv(t, WithRateProvider(provider), WithRateTTL(ttl))
			if _, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
				"tx_type": "expense", "amount": 720.0, "happened_at": "2026-05-01T00:00:00+00:00",
			}); err != nil {
				t.Fatalf("create tx: %v", err)
			}
			env.putRateCache("USD", `{"CNY":"7.2"}`, env.now)
			row := env.recalcUSD()
			if calls.Load() != 1 || row["nativeAmount"].(float64) != 90 {
				t.Fatalf("TTL=%v 刚写入缓存也应刷新：calls=%d row=%+v", ttl, calls.Load(), row)
			}

			var failCalls atomic.Int32
			failProvider := rates.ProviderFunc(func(ctx context.Context, base string) (rates.Rates, error) {
				failCalls.Add(1)
				return rates.Rates{}, errors.New("down")
			})
			env2 := newTestEnv(t, WithRateProvider(failProvider), WithRateTTL(ttl))
			if _, err := env2.eng.CreateTransaction(env2.ctx, env2.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
				"tx_type": "expense", "amount": 720.0, "happened_at": "2026-05-01T00:00:00+00:00",
			}); err != nil {
				t.Fatalf("create tx: %v", err)
			}
			env2.putRateCache("USD", `{"CNY":"7.2"}`, env2.now)
			row = env2.recalcUSD()
			if failCalls.Load() != 1 || row["nativeAmount"].(float64) != 100 {
				t.Fatalf("TTL=%v 上游失败应回退旧值：calls=%d row=%+v", ttl, failCalls.Load(), row)
			}
		})
	}
}
