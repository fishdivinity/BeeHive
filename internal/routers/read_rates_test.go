package routers

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/store"
)

func buildRatesTestApp(t *testing.T, env *readTestEnv, provider ExchangeRatesProvider) *fiber.App {
	t.Helper()
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	app, _, err := Build(Options{
		Config:        env.auth.cfg,
		Auth:          env.auth,
		Read:          env.svc,
		ExchangeRates: provider,
		Probes:        Probes{Config: env.auth.cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatalf("Build rates app：%v", err)
	}
	return app
}

func newRatesRouterEnv(t *testing.T, enabled bool, upstream, email string, opts ...rates.ProxyOption) (*readTestEnv, *fiber.App, string) {
	t.Helper()
	env := newReadTestEnvWith(t, func(cfg *config.Config) {
		cfg.ExchangeRateProxyEnabled = enabled
	}, nil)
	now := env.now
	proxyOpts := []rates.ProxyOption{
		rates.WithProxyClock(func() time.Time { return now }),
		rates.WithProxyTTL(12 * time.Hour),
		rates.WithProxyUpstream(upstream),
	}
	proxyOpts = append(proxyOpts, opts...)
	proxy := rates.NewProxy(env.store, proxyOpts...)
	app := buildRatesTestApp(t, env, func(ctx context.Context, base string) (any, error) {
		return proxy.GetExchangeRates(ctx, base)
	})
	registered := registerUser(t, app, email, "web")
	token := readStringField(registered, "access_token")
	return env, app, token
}

func seedRouterRatesCache(t *testing.T, env *readTestEnv, base, rateDate, source, payload string, fetchedAt time.Time) {
	t.Helper()
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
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
		t.Fatalf("seed rates cache：%v", err)
	}
}

func routerRatesCacheRow(t *testing.T, env *readTestEnv, base string) (rateDate, source, payload, fetchedAt string, found bool) {
	t.Helper()
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		err := tx.QueryRowContext(context.Background(), `
			SELECT rate_date, source, payload_json, fetched_at FROM exchange_rate_cache
			WHERE base_currency = ?`, base).Scan(&rateDate, &source, &payload, &fetchedAt)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		t.Fatalf("read rates cache：%v", err)
	}
	return rateDate, source, payload, fetchedAt, found
}

func mountReadOnlyApp(t *testing.T, env *readTestEnv, injected *Read) *fiber.App {
	t.Helper()
	cfg := env.auth.cfg
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
	httpx.Install(app, httpx.Deps{})
	registrar, err := NewRegistrar(app, cfg.APIPrefixOrDefault(), false)
	if err != nil {
		t.Fatalf("NewRegistrar：%v", err)
	}
	if err := env.auth.Register(registrar); err != nil {
		t.Fatalf("注册 auth：%v", err)
	}
	if err := injected.Register(registrar); err != nil {
		t.Fatalf("注册 read：%v", err)
	}
	return app
}

func TestReadHTTPExchangeRatesProxyDisabled(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(upstream.Close)

	_, app, token := newRatesRouterEnv(t, false, upstream.URL, "rates-disabled@example.com")
	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate proxy disabled" {
		t.Fatalf("proxy=false = %d %s", status, raw)
	}
	if calls.Load() != 0 {
		t.Fatalf("proxy=false 不应访问上游，调用 %d 次", calls.Load())
	}

	// Read 路由自身未注入 provider 时仍按 disabled 处理（Build 会为生产组合
	// 自动接入 RateProxy，所以这里直接构造只挂 read 的应用验证路由行为）。
	env := newReadTestEnvWith(t, func(cfg *config.Config) {
		cfg.ExchangeRateProxyEnabled = true
	}, nil)
	injected, err := NewRead(env.auth, env.svc)
	if err != nil {
		t.Fatalf("NewRead without provider: %v", err)
	}
	noProvider := mountReadOnlyApp(t, env, injected)
	user := registerUser(t, noProvider, "rates-no-provider@example.com", "web")
	token = readStringField(user, "access_token")
	status, parsed, raw = readJSON(t, noProvider, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate proxy disabled" {
		t.Fatalf("无 provider = %d %s", status, raw)
	}
}

func TestReadHTTPExchangeRatesDisabledDirectProviderNotCalled(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) {
		cfg.ExchangeRateProxyEnabled = false
	}, nil)
	var calls atomic.Int32
	injected, err := NewRead(env.auth, env.svc, WithExchangeRatesProvider(func(ctx context.Context, base string) (any, error) {
		calls.Add(1)
		return map[string]any{"base": base}, nil
	}))
	if err != nil {
		t.Fatalf("NewRead provider：%v", err)
	}
	app := mountReadOnlyApp(t, env, injected)
	user := registerUser(t, app, "rates-direct-disabled@example.com", "web")
	headers := bearer(readStringField(user, "access_token"))

	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate proxy disabled" {
		t.Fatalf("直接注入 provider + 开关 false = %d %s", status, raw)
	}
	if calls.Load() != 0 {
		t.Fatalf("开关 false 不应调用 provider，调用 %d 次", calls.Load())
	}
	// disabled 时非法 base 仍先走 422。
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=US", headers)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("disabled + 非法 base = %d %s", status, raw)
	}
	errObj, _ := parsed["error"].(map[string]any)
	if readStringField(errObj, "code") != "VALIDATION_ERROR" || calls.Load() != 0 {
		t.Fatalf("disabled + 非法 base 校验 = %v calls=%d", parsed["error"], calls.Load())
	}
}

func TestReadHTTPExchangeRatesStrictAppRWScope(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) {
		cfg.AllowAppRWScopes = false
		cfg.ExchangeRateProxyEnabled = true
	}, nil)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(upstream.Close)
	now := env.now
	proxy := rates.NewProxy(env.store,
		rates.WithProxyClock(func() time.Time { return now }),
		rates.WithProxyTTL(12*time.Hour),
		rates.WithProxyUpstream(upstream.URL))
	app := buildRatesTestApp(t, env, func(ctx context.Context, base string) (any, error) {
		return proxy.GetExchangeRates(ctx, base)
	})
	appUser := registerUser(t, app, "rates-strict-app@example.com", "app")
	webUser := registerUser(t, app, "rates-strict-web@example.com", "web")
	appToken := readStringField(appUser, "access_token")
	webToken := readStringField(webUser, "access_token")

	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(appToken))
	if status != http.StatusForbidden {
		t.Fatalf("ALLOW_APP_RW_SCOPES=false app token = %d %s", status, raw)
	}
	errObj, _ := parsed["error"].(map[string]any)
	if readStringField(errObj, "code") != "AUTH_INSUFFICIENT_SCOPE" || calls.Load() != 0 {
		t.Fatalf("app token scope = %v calls=%d", parsed["error"], calls.Load())
	}
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(webToken))
	if status != http.StatusOK || parsed["base"] != "USD" || calls.Load() != 1 {
		t.Fatalf("ALLOW_APP_RW_SCOPES=false web token = %d %s calls=%d", status, raw, calls.Load())
	}
}

func TestReadHTTPExchangeRatesValidationBeforeUpstream(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(upstream.Close)

	env, app, token := newRatesRouterEnv(t, true, upstream.URL, "rates-validation@example.com")
	headers := bearer(token)
	for _, path := range []string{
		"/api/v1/read/exchange-rates",
		"/api/v1/read/exchange-rates?base=",
		"/api/v1/read/exchange-rates?base=US",
		"/api/v1/read/exchange-rates?base=US%20D",
		"/api/v1/read/exchange-rates?base=USD%24",
		"/api/v1/read/exchange-rates?base=USDDDDDDDD",
	} {
		status, parsed, raw := readJSON(t, app, path, headers)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s 状态 = %d %s", path, status, raw)
		}
		errObj, _ := parsed["error"].(map[string]any)
		if readStringField(errObj, "code") != "VALIDATION_ERROR" {
			t.Fatalf("GET %s error = %v", path, parsed["error"])
		}
		validation, ok := parsed["validation"].([]any)
		if !ok || len(validation) == 0 {
			t.Fatalf("GET %s 缺少 validation：%s", path, raw)
		}
		first, _ := validation[0].(map[string]any)
		loc, _ := first["loc"].([]any)
		foundBase := false
		for _, part := range loc {
			if part == "base" {
				foundBase = true
			}
		}
		if !foundBase {
			t.Fatalf("GET %s validation.loc = %v", path, loc)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("非法 base 不应访问上游，调用 %d 次", calls.Load())
	}
	var count int
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM exchange_rate_cache`).Scan(&count)
	}); err != nil {
		t.Fatalf("统计缓存：%v", err)
	}
	if count != 0 {
		t.Fatalf("非法 base 不应落缓存，行数 = %d", count)
	}
}

func TestReadHTTPExchangeRatesCacheAndRefresh(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	responseBody := `{"date":"2026-06-20","rates":{"cny":7.2,"eur":"6.9"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.RequestURI())
		body := responseBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)

	env, app, token := newRatesRouterEnv(t, true, upstream.URL, "rates-enabled@example.com")
	headers := bearer(token)
	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=usd", headers)
	if status != http.StatusOK {
		t.Fatalf("首次汇率 = %d %s", status, raw)
	}
	if parsed["base"] != "USD" || parsed["rate_date"] != "2026-06-20" ||
		parsed["source"] != "custom" || parsed["fetched_at"] != "2026-06-20T12:00:00+00:00" ||
		parsed["stale"] != false {
		t.Fatalf("首次汇率响应 = %s", raw)
	}
	ratesObj, ok := parsed["rates"].(map[string]any)
	if !ok || ratesObj["CNY"] != "7.2" || ratesObj["EUR"] != "6.9" {
		t.Fatalf("首次汇率 rates = %v", parsed["rates"])
	}
	if !strings.Contains(string(raw), `"CNY":"7.2"`) {
		t.Fatalf("rates 值应以字符串序列化：%s", raw)
	}
	mu.Lock()
	firstCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(firstCalls) != 1 || firstCalls[0] != "/v1/latest?base=USD" {
		t.Fatalf("首次上游调用 = %v", firstCalls)
	}

	// 第二次命中未过期缓存。
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusOK || parsed["base"] != "USD" || parsed["stale"] != false {
		t.Fatalf("缓存命中 = %d %s", status, raw)
	}
	mu.Lock()
	secondCallCount := len(calls)
	mu.Unlock()
	if secondCallCount != 1 {
		t.Fatalf("缓存命中不应访问上游，调用 %d 次", secondCallCount)
	}

	// 过期后刷新，写回新行并返回 stale=false。
	seedRouterRatesCache(t, env, "USD", "2026-06-01", "old", `{"CNY":"1"}`, env.now.Add(-13*time.Hour))
	mu.Lock()
	responseBody = `{"date":"2026-06-21","rates":{"cny":7.4}}`
	mu.Unlock()
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusOK {
		t.Fatalf("过期刷新 = %d %s", status, raw)
	}
	if parsed["base"] != "USD" || parsed["rate_date"] != "2026-06-21" ||
		parsed["source"] != "custom" || parsed["fetched_at"] != "2026-06-20T12:00:00+00:00" ||
		parsed["stale"] != false {
		t.Fatalf("过期刷新响应 = %s", raw)
	}
	ratesObj, _ = parsed["rates"].(map[string]any)
	if ratesObj["CNY"] != "7.4" {
		t.Fatalf("过期刷新 rates = %v", parsed["rates"])
	}
	mu.Lock()
	afterRefreshCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(afterRefreshCalls) != 2 || afterRefreshCalls[1] != "/v1/latest?base=USD" {
		t.Fatalf("过期刷新上游调用 = %v", afterRefreshCalls)
	}
	rateDate, source, payload, fetchedAt, found := routerRatesCacheRow(t, env, "USD")
	if !found || rateDate != "2026-06-21" || source != "custom" ||
		fetchedAt != store.FormatTime(env.now) || !strings.Contains(payload, `"CNY": "7.4"`) {
		t.Fatalf("刷新后缓存行 = %q %q %q %q found=%v", rateDate, source, payload, fetchedAt, found)
	}

	// 手动 override 读端点不受代理启用影响。
	status, _, raw = readJSON(t, app, "/api/v1/read/exchange-rate-overrides", headers)
	if status != http.StatusOK {
		t.Fatalf("override 列表 = %d %s", status, raw)
	}
}

func TestReadHTTPExchangeRatesUpstreamFailureAndStale(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	var env *readTestEnv
	var app *fiber.App
	var token string
	env, app, token = newRatesRouterEnv(t, true, upstream.URL, "rates-failure@example.com",
		rates.WithProxyClock(func() time.Time { return env.now }))
	headers := bearer(token)
	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("无缓存全挂 = %d %s", status, raw)
	}
	detail, _ := parsed["detail"].(string)
	if !strings.HasPrefix(detail, "exchange rate upstreams all failed: custom:") {
		t.Fatalf("503 detail = %q", detail)
	}
	status, _, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusServiceUnavailable || calls.Load() != 1 {
		t.Fatalf("负缓存窗口内不应重打上游 = %d calls=%d %s", status, calls.Load(), raw)
	}

	oldFetched := env.now.Add(-13 * time.Hour)
	seedRouterRatesCache(t, env, "USD", "2026-06-01", "old-source", `{"CNY":"7.1"}`, oldFetched)
	env.now = env.now.Add(11 * time.Second)
	for i := range 2 {
		status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", headers)
		if status != http.StatusOK {
			t.Fatalf("第 %d 次 stale = %d %s", i+1, status, raw)
		}
		if parsed["base"] != "USD" || parsed["rate_date"] != "2026-06-01" ||
			parsed["source"] != "old-source" || parsed["fetched_at"] != "2026-06-19T23:00:00+00:00" ||
			parsed["stale"] != true {
			t.Fatalf("第 %d 次 stale 响应 = %s", i+1, raw)
		}
		ratesObj, _ := parsed["rates"].(map[string]any)
		if ratesObj["CNY"] != "7.1" {
			t.Fatalf("第 %d 次 stale rates = %v", i+1, parsed["rates"])
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("负缓存过期后才应重打上游，窗口内复用失败结果：calls=%d", calls.Load())
	}
	rateDate, source, payload, fetchedAt, found := routerRatesCacheRow(t, env, "USD")
	if !found || rateDate != "2026-06-01" || source != "old-source" ||
		payload != `{"CNY":"7.1"}` || fetchedAt != store.FormatTime(oldFetched) {
		t.Fatalf("stale 不应改写缓存：%q %q %q %q found=%v", rateDate, source, payload, fetchedAt, found)
	}
}
