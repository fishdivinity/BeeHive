package rates

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type ratesTestEnv struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	now time.Time
}

func newRatesTestEnv(t *testing.T) *ratesTestEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rates.db"))
	if err != nil {
		t.Fatalf("打开存储：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	return &ratesTestEnv{
		t:   t,
		ctx: ctx,
		st:  st,
		now: time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC),
	}
}

func (e *ratesTestEnv) clock() func() time.Time {
	return func() time.Time { return e.now }
}

func (e *ratesTestEnv) seedCache(base, rateDate, source, payload string, fetchedAt time.Time) {
	e.t.Helper()
	err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(e.ctx, `
			INSERT INTO exchange_rate_cache(base_currency, rate_date, source, payload_json, fetched_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(base_currency) DO UPDATE SET
				rate_date = excluded.rate_date,
				source = excluded.source,
				payload_json = excluded.payload_json,
				fetched_at = excluded.fetched_at`,
			base, rateDate, source, payload, store.FormatTime(fetchedAt))
		return err
	})
	if err != nil {
		e.t.Fatalf("seed cache: %v", err)
	}
}

type cachedRow struct {
	rateDate  string
	source    string
	payload   string
	fetchedAt string
	found     bool
}

func (e *ratesTestEnv) cacheRow(base string) cachedRow {
	e.t.Helper()
	var snap cachedRow
	err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(e.ctx, `
			SELECT rate_date, source, payload_json, fetched_at FROM exchange_rate_cache
			WHERE base_currency = ?`, base).Scan(&snap.rateDate, &snap.source, &snap.payload, &snap.fetchedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		snap.found = true
		return nil
	})
	if err != nil {
		e.t.Fatalf("read cache: %v", err)
	}
	return snap
}

func TestLoaderGetRatesBehaviorUnchanged(t *testing.T) {
	env := newRatesTestEnv(t)
	calls := 0
	provider := ProviderFunc(func(ctx context.Context, base string) (Rates, error) {
		calls++
		if (base == "USD" && calls == 1) || base == "EUR" {
			return Rates{}, errors.New("upstream down")
		}
		return Rates{RateDate: "2026-06-20", Source: "stub", Values: map[string]float64{"CNY": 8.0}}, nil
	})

	env.seedCache("USD", "2026-06-19", "old", `{"CNY":"7.2","EUR":7.1}`, env.now.Add(-time.Hour))
	loader := New(env.st, WithClock(env.clock()), WithTTL(12*time.Hour), WithProvider(provider))
	if got := loader.GetRates(env.ctx, "usd"); got["CNY"] != 7.2 || got["EUR"] != 7.1 || calls != 0 {
		t.Fatalf("新鲜缓存 = %v calls=%d", got, calls)
	}

	env.seedCache("USD", "2026-06-19", "old", `{"CNY":"7.2"}`, env.now.Add(-13*time.Hour))
	if got := loader.GetRates(env.ctx, "USD"); got["CNY"] != 7.2 || calls != 1 {
		t.Fatalf("provider 失败回退旧缓存 = %v calls=%d", got, calls)
	}
	if snap := env.cacheRow("USD"); snap.source != "old" || snap.fetchedAt != store.FormatTime(env.now.Add(-13*time.Hour)) {
		t.Fatalf("provider 失败不应改写缓存：%+v", snap)
	}

	env.now = env.now.Add(rateNegativeTTL + time.Second)
	if got := loader.GetRates(env.ctx, "USD"); got["CNY"] != 8.0 || calls != 2 {
		t.Fatalf("provider 成功刷新 = %v calls=%d", got, calls)
	}
	snap := env.cacheRow("USD")
	if snap.source != "stub" || snap.rateDate != "2026-06-20" || snap.fetchedAt != store.FormatTime(env.now) {
		t.Fatalf("刷新后的缓存行 = %+v", snap)
	}

	if got := loader.GetRates(env.ctx, "EUR"); len(got) != 0 || calls != 3 {
		t.Fatalf("无缓存且 provider 失败应返回空表：%v calls=%d", got, calls)
	}
}

func TestLoaderTTLZeroAndNegativeRefreshAndStale(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		t.Run(ttl.String(), func(t *testing.T) {
			env := newRatesTestEnv(t)
			env.seedCache("USD", "2026-06-19", "old", `{"CNY":"7.2"}`, env.now)
			calls := 0
			provider := ProviderFunc(func(ctx context.Context, base string) (Rates, error) {
				calls++
				return Rates{
					RateDate: "2026-06-20",
					Source:   "stub",
					Values:   map[string]float64{"cny": 8.0, "bad": -1, "zero": 0},
				}, nil
			})
			loader := New(env.st, WithClock(env.clock()), WithTTL(ttl), WithProvider(provider))
			got := loader.GetRates(env.ctx, "USD")
			if calls != 1 || got["CNY"] != 8.0 || len(got) != 1 {
				t.Fatalf("TTL=%v 刚写入缓存也应刷新：got=%v calls=%d", ttl, got, calls)
			}
			snap := env.cacheRow("USD")
			var stored map[string]string
			if err := json.Unmarshal([]byte(snap.payload), &stored); err != nil {
				t.Fatalf("缓存 payload 应为字符串 JSON：%s err=%v", snap.payload, err)
			}
			if stored["CNY"] != "8" || stored["BAD"] != "-1" || stored["ZERO"] != "0" {
				t.Fatalf("canonical 缓存应保留全部键值：%v", stored)
			}

			env.seedCache("USD", "2026-06-19", "old", `{"CNY":"7.2"}`, env.now)
			failCalls := 0
			failProvider := ProviderFunc(func(ctx context.Context, base string) (Rates, error) {
				failCalls++
				return Rates{}, errors.New("down")
			})
			loader = New(env.st, WithClock(env.clock()), WithTTL(ttl), WithProvider(failProvider))
			if got := loader.GetRates(env.ctx, "USD"); got["CNY"] != 7.2 || failCalls != 1 {
				t.Fatalf("TTL=%v 上游失败应回退旧缓存：got=%v calls=%d", ttl, got, failCalls)
			}
		})
	}
}

func TestRateBaseValidationAndLockPoolRelease(t *testing.T) {
	for _, invalid := range []string{"", "US", "US D", "USD/../x", "USDT1", "ABCDEFGHI", "usd"} {
		if validRateBase(invalid) {
			t.Errorf("validRateBase(%q) = true", invalid)
		}
	}
	for _, valid := range []string{"USD", "USDT", "EUR"} {
		if !validRateBase(valid) {
			t.Errorf("validRateBase(%q) = false", valid)
		}
	}
	c := newCacheCore(nil, time.Hour, nil)
	unlock := c.lockBase("USD")
	c.locksMu.Lock()
	if len(c.baseLocks) != 1 {
		c.locksMu.Unlock()
		t.Fatalf("active locks = %d, want 1", len(c.baseLocks))
	}
	c.locksMu.Unlock()
	unlock()
	c.locksMu.Lock()
	defer c.locksMu.Unlock()
	if len(c.baseLocks) != 0 {
		t.Fatalf("lock pool leaked %d entries", len(c.baseLocks))
	}
}
