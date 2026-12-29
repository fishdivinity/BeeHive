package rates

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type requestRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *requestRecorder) add(raw string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, raw)
}

func (r *requestRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *requestRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNewProxyDefaults(t *testing.T) {
	p := NewProxy(nil)
	if p.ttl != DefaultTTL || p.timeout != DefaultUpstreamTimeout {
		t.Fatalf("默认 TTL/超时 = %v/%v", p.ttl, p.timeout)
	}
	if p.timeout != 8*time.Second {
		t.Fatalf("默认上游超时应为 8s，实际 %v", p.timeout)
	}
	if p.client == nil || p.client.Timeout != 8*time.Second {
		t.Fatalf("默认 HTTP client 超时 = %#v", p.client)
	}
	wantHosts := []string{
		"https://fastly.jsdelivr.net",
		"https://testingcf.jsdelivr.net",
		"https://cdn.jsdelivr.net",
	}
	if len(p.fawazHosts) != len(wantHosts) {
		t.Fatalf("默认 CDN 主机 = %v", p.fawazHosts)
	}
	for i := range wantHosts {
		if p.fawazHosts[i] != wantHosts[i] {
			t.Fatalf("默认 CDN 顺序 = %v", p.fawazHosts)
		}
	}
	if p.frankfurterBaseURL != "https://api.frankfurter.dev" {
		t.Fatalf("默认 frankfurter 地址 = %q", p.frankfurterBaseURL)
	}
}

func TestProxyFreshCacheDoesNotFetch(t *testing.T) {
	env := newRatesTestEnv(t)
	fetchedAt := time.Date(2026, 6, 20, 11, 0, 0, 123456000, time.UTC)
	env.seedCache("USD", "2026-06-19", "fawazahmed0", `{"CNY":"7.2","EUR":7.1}`, fetchedAt)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))
	resp, err := proxy.GetExchangeRates(env.ctx, "usd")
	if err != nil {
		t.Fatalf("GetExchangeRates：%v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("新鲜缓存不应访问上游，调用 %d 次", calls.Load())
	}
	if resp.Base != "USD" || resp.RateDate != "2026-06-19" || resp.Source != "fawazahmed0" ||
		resp.FetchedAt != "2026-06-20T11:00:00.123456+00:00" || resp.Stale {
		t.Fatalf("缓存响应 = %+v", resp)
	}
	if resp.Rates["CNY"] != "7.2" || resp.Rates["EUR"] != "7.1" {
		t.Fatalf("缓存 rates = %v", resp.Rates)
	}
}

func TestProxyExpiredCacheRefreshesAndWrites(t *testing.T) {
	env := newRatesTestEnv(t)
	env.seedCache("USD", "2026-06-01", "old-source", `{"CNY":"1"}`, env.now.Add(-13*time.Hour))
	rec := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.3,"eur":"6.9"}}`)
	}))
	t.Cleanup(server.Close)

	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL+"/"))
	resp, err := proxy.GetExchangeRates(env.ctx, "usd")
	if err != nil {
		t.Fatalf("GetExchangeRates：%v", err)
	}
	if resp.Base != "USD" || resp.RateDate != "2026-06-20" || resp.Source != SourceCustom ||
		resp.FetchedAt != "2026-06-20T12:00:00+00:00" || resp.Stale {
		t.Fatalf("刷新响应 = %+v", resp)
	}
	if resp.Rates["CNY"] != "7.3" || resp.Rates["EUR"] != "6.9" {
		t.Fatalf("刷新 rates = %v", resp.Rates)
	}
	if calls := rec.list(); len(calls) != 1 || calls[0] != "/v1/latest?base=USD" {
		t.Fatalf("custom 请求 = %v", calls)
	}

	snap := env.cacheRow("USD")
	if !snap.found || snap.rateDate != "2026-06-20" || snap.source != SourceCustom ||
		snap.fetchedAt != store.FormatTime(env.now) {
		t.Fatalf("刷新后的缓存行 = %+v", snap)
	}
	var stored map[string]string
	if err := json.Unmarshal([]byte(snap.payload), &stored); err != nil {
		t.Fatalf("解析缓存 payload：%v", err)
	}
	if stored["CNY"] != "7.3" || stored["EUR"] != "6.9" {
		t.Fatalf("缓存 payload = %s", snap.payload)
	}

	// 刷新后的第二次请求应命中缓存。
	if _, err := proxy.GetExchangeRates(env.ctx, "USD"); err != nil {
		t.Fatalf("第二次 GetExchangeRates：%v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("刷新后再次请求不应重打上游：%v", rec.list())
	}
}

func TestProxyTTLExpiryBoundary(t *testing.T) {
	env := newRatesTestEnv(t)
	env.seedCache("USD", "2026-06-01", "old", `{"CNY":"1"}`, env.now.Add(-12*time.Hour))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))
	resp, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err != nil {
		t.Fatalf("GetExchangeRates：%v", err)
	}
	if calls.Load() != 1 || resp.Stale || resp.Rates["CNY"] != "7.2" {
		t.Fatalf("到期边界应刷新：calls=%d resp=%+v", calls.Load(), resp)
	}
}

func TestProxySingleflightPerBase(t *testing.T) {
	env := newRatesTestEnv(t)
	rec := &requestRecorder{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		if r.URL.Query().Get("base") == "USD" {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.2}}`)
	}))
	t.Cleanup(server.Close)

	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))

	const n = 8
	results := make([]ExchangeRatesResponse, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			base := "USD"
			if i%2 == 0 {
				base = "usd"
			}
			results[i], errs[i] = proxy.GetExchangeRates(env.ctx, base)
		}(i)
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("等待首个上游请求超时")
	}
	time.Sleep(50 * time.Millisecond)

	// 锁按 base 划分：USD 还在等上游时，EUR 不应被挡住。
	eurResp, err := proxy.GetExchangeRates(env.ctx, "EUR")
	if err != nil || eurResp.Base != "EUR" || eurResp.Rates["CNY"] != "7.2" {
		t.Fatalf("EUR 独立刷新 = %+v err=%v", eurResp, err)
	}
	close(release)
	wg.Wait()

	if got := rec.count(); got != 2 {
		t.Fatalf("上游调用次数 = %d want 2 calls=%v", got, rec.list())
	}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d err=%v", i, errs[i])
		}
		if results[i].Base != "USD" || results[i].Rates["CNY"] != "7.2" || results[i].Stale {
			t.Fatalf("goroutine %d resp=%+v", i, results[i])
		}
	}
	if snap := env.cacheRow("USD"); !snap.found || snap.fetchedAt != store.FormatTime(env.now) {
		t.Fatalf("USD 缓存行 = %+v", snap)
	}
	if snap := env.cacheRow("EUR"); !snap.found {
		t.Fatalf("EUR 缓存行未写入")
	}
}

func TestProxyUpstreamFailureNegativeCacheThenRetry(t *testing.T) {
	env := newRatesTestEnv(t)
	rec := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream(server.URL))
	for i := range 2 {
		_, err := proxy.GetExchangeRates(env.ctx, "USD")
		if _, ok := errors.AsType[*UpstreamError](err); !ok {
			t.Fatalf("第 %d 次应返回 UpstreamError：%v", i+1, err)
		}
		if !strings.HasPrefix(err.Error(), "exchange rate upstreams all failed: custom:") {
			t.Fatalf("错误文案 = %q", err.Error())
		}
	}
	if rec.count() != 1 {
		t.Fatalf("负缓存窗口内不应重复打上游：calls=%d", rec.count())
	}
	env.now = env.now.Add(rateNegativeTTL + time.Second)
	_, err := proxy.GetExchangeRates(env.ctx, "USD")
	if _, ok := errors.AsType[*UpstreamError](err); !ok {
		t.Fatalf("负缓存过期后应重新请求并返回 UpstreamError：%v", err)
	}
	if rec.count() != 2 {
		t.Fatalf("负缓存过期后应重打上游：calls=%d", rec.count())
	}
	if snap := env.cacheRow("USD"); snap.found {
		t.Fatalf("失败不应写缓存：%+v", snap)
	}
}

func TestProxyUpstreamFailureServesStaleWithNegativeCache(t *testing.T) {
	env := newRatesTestEnv(t)
	oldFetched := env.now.Add(-13 * time.Hour)
	env.seedCache("USD", "2026-06-01", "old-source", `{"CNY":"7.1"}`, oldFetched)
	rec := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))
	for i := range 2 {
		resp, err := proxy.GetExchangeRates(env.ctx, "USD")
		if err != nil {
			t.Fatalf("第 %d 次 stale 回退：%v", i+1, err)
		}
		if !resp.Stale || resp.Base != "USD" || resp.RateDate != "2026-06-01" ||
			resp.Source != "old-source" || resp.FetchedAt != "2026-06-19T23:00:00+00:00" ||
			resp.Rates["CNY"] != "7.1" {
			t.Fatalf("第 %d 次 stale 响应 = %+v", i+1, resp)
		}
	}
	if rec.count() != 1 {
		t.Fatalf("stale 回退在负缓存窗口内应复用失败结果：calls=%d", rec.count())
	}
	env.now = env.now.Add(rateNegativeTTL + time.Second)
	freshResp, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err != nil || !freshResp.Stale || freshResp.RateDate != "2026-06-01" {
		t.Fatalf("负缓存过期后的 stale 响应 = %+v err=%v", freshResp, err)
	}
	if rec.count() != 2 {
		t.Fatalf("负缓存过期后应重打上游：calls=%d", rec.count())
	}
	snap := env.cacheRow("USD")
	if snap.source != "old-source" || snap.fetchedAt != store.FormatTime(oldFetched) || snap.payload != `{"CNY":"7.1"}` {
		t.Fatalf("stale 回退不应改写缓存：%+v", snap)
	}
}

func TestProxyCustomSuccessAndFailureOnlyCustom(t *testing.T) {
	t.Run("custom 成功不碰 CDN/frankfurter", func(t *testing.T) {
		env := newRatesTestEnv(t)
		var customCalls, fallbackCalls atomic.Int32
		custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			customCalls.Add(1)
			if r.URL.RequestURI() != "/v1/latest?base=USD" {
				t.Errorf("custom 请求 = %q", r.URL.RequestURI())
			}
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.2}}`)
		}))
		t.Cleanup(custom.Close)
		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fallbackCalls.Add(1)
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":1}}`)
		}))
		t.Cleanup(fallback.Close)
		proxy := NewProxy(env.st,
			WithProxyClock(env.clock()),
			WithProxyUpstream(custom.URL),
			WithProxyFawazHosts(fallback.URL),
			WithProxyFrankfurterBaseURL(fallback.URL))
		resp, err := proxy.GetExchangeRates(env.ctx, "usd")
		if err != nil || resp.Source != SourceCustom || resp.Rates["CNY"] != "7.2" {
			t.Fatalf("custom 成功 = %+v err=%v", resp, err)
		}
		if customCalls.Load() != 1 || fallbackCalls.Load() != 0 {
			t.Fatalf("custom/fallback 调用 = %d/%d", customCalls.Load(), fallbackCalls.Load())
		}
	})

	t.Run("custom 失败不回退 CDN/frankfurter", func(t *testing.T) {
		env := newRatesTestEnv(t)
		var customCalls, fallbackCalls atomic.Int32
		custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			customCalls.Add(1)
			http.Error(w, "down", http.StatusBadGateway)
		}))
		t.Cleanup(custom.Close)
		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fallbackCalls.Add(1)
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":1}}`)
		}))
		t.Cleanup(fallback.Close)
		proxy := NewProxy(env.st,
			WithProxyClock(env.clock()),
			WithProxyUpstream(custom.URL),
			WithProxyFawazHosts(fallback.URL),
			WithProxyFrankfurterBaseURL(fallback.URL))
		_, err := proxy.GetExchangeRates(env.ctx, "USD")
		if _, ok := errors.AsType[*UpstreamError](err); !ok {
			t.Fatalf("custom 失败应返回 UpstreamError：%v", err)
		}
		if customCalls.Load() != 1 || fallbackCalls.Load() != 0 {
			t.Fatalf("custom 失败不应回退：custom=%d fallback=%d", customCalls.Load(), fallbackCalls.Load())
		}
		if snap := env.cacheRow("USD"); snap.found {
			t.Fatalf("失败不应写缓存：%+v", snap)
		}
	})

	t.Run("custom 失败有旧缓存时 stale 不回退", func(t *testing.T) {
		env := newRatesTestEnv(t)
		env.seedCache("USD", "2026-06-01", "old", `{"CNY":"7.1"}`, env.now.Add(-13*time.Hour))
		var customCalls, fallbackCalls atomic.Int32
		custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			customCalls.Add(1)
			http.Error(w, "down", http.StatusBadGateway)
		}))
		t.Cleanup(custom.Close)
		fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fallbackCalls.Add(1)
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":1}}`)
		}))
		t.Cleanup(fallback.Close)
		proxy := NewProxy(env.st,
			WithProxyClock(env.clock()),
			WithProxyUpstream(custom.URL),
			WithProxyFawazHosts(fallback.URL),
			WithProxyFrankfurterBaseURL(fallback.URL))
		resp, err := proxy.GetExchangeRates(env.ctx, "USD")
		if err != nil || !resp.Stale || resp.Rates["CNY"] != "7.1" {
			t.Fatalf("custom 失败 stale = %+v err=%v", resp, err)
		}
		if customCalls.Load() != 1 || fallbackCalls.Load() != 0 {
			t.Fatalf("stale 时也不应回退：custom=%d fallback=%d", customCalls.Load(), fallbackCalls.Load())
		}
	})
}

func TestProxyRejectsForbiddenUpstream(t *testing.T) {
	env := newRatesTestEnv(t)
	for _, upstream := range []string{
		"https://open.er-api.com/v6",
		"HTTPS://OPEN.ER-API.COM/v6",
	} {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("unexpected network call")
		})}
		proxy := NewProxy(env.st,
			WithProxyClock(env.clock()),
			WithProxyUpstream(upstream),
			WithProxyHTTPClient(client))
		_, err := proxy.GetExchangeRates(env.ctx, "USD")
		var upstreamErr *UpstreamError
		if !errors.As(err, &upstreamErr) || !strings.Contains(err.Error(), "open.er-api.com is forbidden") {
			t.Fatalf("禁止上游 %q 错误 = %v", upstream, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("禁止上游 %q 不应发起请求", upstream)
		}
	}
}

func TestProxyInjectedHTTPClientAndUpstreamURL(t *testing.T) {
	env := newRatesTestEnv(t)
	var gotURL string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"date":"2026-06-20","rates":{"CNY":7.2}}`)),
			Request:    req,
		}, nil
	})}
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyHTTPClient(client),
		WithProxyUpstream("https://rates.example/"))
	resp, err := proxy.GetExchangeRates(env.ctx, "usd")
	if err != nil || resp.Source != SourceCustom || resp.Rates["CNY"] != "7.2" {
		t.Fatalf("注入 client 请求 = %+v err=%v", resp, err)
	}
	if gotURL != "https://rates.example/v1/latest?base=USD" {
		t.Fatalf("custom URL = %q", gotURL)
	}
}

func TestProxyUpstreamTimeout(t *testing.T) {
	env := newRatesTestEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
		}
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream(server.URL),
		WithProxyTimeout(50*time.Millisecond))
	start := time.Now()
	_, err := proxy.GetExchangeRates(env.ctx, "USD")
	elapsed := time.Since(start)
	if _, ok := errors.AsType[*UpstreamError](err); !ok {
		t.Fatalf("慢上游应超时：%v", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("超时耗时 = %v，应使用注入的短超时", elapsed)
	}
}

func TestProxyTTLZeroAndNegative(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		t.Run(ttl.String(), func(t *testing.T) {
			env := newRatesTestEnv(t)
			env.seedCache("USD", "2026-06-19", "old", `{"CNY":"7.1"}`, env.now)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
			}))
			t.Cleanup(server.Close)
			proxy := NewProxy(env.st,
				WithProxyClock(env.clock()),
				WithProxyTTL(ttl),
				WithProxyUpstream(server.URL))
			resp, err := proxy.GetExchangeRates(env.ctx, "USD")
			if err != nil || calls.Load() != 1 || resp.Stale || resp.Rates["CNY"] != "7.2" {
				t.Fatalf("TTL=%v 刚写入缓存也应刷新：resp=%+v calls=%d err=%v", ttl, resp, calls.Load(), err)
			}

			env.seedCache("USD", "2026-06-01", "old", `{"CNY":"7.1"}`, env.now)
			failCalls := 0
			failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				failCalls++
				http.Error(w, "down", http.StatusInternalServerError)
			}))
			t.Cleanup(failServer.Close)
			proxy = NewProxy(env.st,
				WithProxyClock(env.clock()),
				WithProxyTTL(ttl),
				WithProxyUpstream(failServer.URL))
			resp, err = proxy.GetExchangeRates(env.ctx, "USD")
			if err != nil || !resp.Stale || resp.Rates["CNY"] != "7.1" || failCalls != 1 {
				t.Fatalf("TTL=%v 上游失败应返回 stale 旧行：resp=%+v calls=%d err=%v", ttl, resp, failCalls, err)
			}
		})
	}
}

func TestProxyRatesParsesAndFiltersAndWritesCanonicalStrings(t *testing.T) {
	env := newRatesTestEnv(t)
	// 历史数字 payload 可读；Proxy.Rates 仅保留 >0。
	env.seedCache("USD", "2026-06-19", "legacy", `{"CNY":7.2,"EUR":"6.9","JPY":0,"BAD":-1,"TXT":"abc"}`, env.now.Add(-time.Hour))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.3,"eur":"6.9","jpy":0,"bad":-1}}`)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))
	got, err := proxy.Rates(env.ctx, "usd")
	if err != nil || calls.Load() != 0 {
		t.Fatalf("新鲜历史缓存：got=%v err=%v calls=%d", got, err, calls.Load())
	}
	if len(got) != 2 || got["CNY"] != 7.2 || got["EUR"] != 6.9 {
		t.Fatalf("历史数字 payload 解析 = %v", got)
	}

	env.seedCache("USD", "2026-06-01", "old", `{"CNY":"1"}`, env.now.Add(-13*time.Hour))
	got, err = proxy.Rates(env.ctx, "USD")
	if err != nil || calls.Load() != 1 || len(got) != 2 || got["CNY"] != 7.3 || got["EUR"] != 6.9 {
		t.Fatalf("过期刷新后解析 = %v err=%v calls=%d", got, err, calls.Load())
	}
	snap := env.cacheRow("USD")
	var stored map[string]string
	if err := json.Unmarshal([]byte(snap.payload), &stored); err != nil {
		t.Fatalf("缓存 payload 应为字符串 JSON：%s err=%v", snap.payload, err)
	}
	if len(stored) != 4 || stored["CNY"] != "7.3" || stored["EUR"] != "6.9" ||
		stored["JPY"] != "0" || stored["BAD"] != "-1" {
		t.Fatalf("canonical 缓存应保留全部键值：%v", stored)
	}
}

func TestProxySharedSingleflightReadAndWrite(t *testing.T) {
	env := newRatesTestEnv(t)
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.2}}`)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyTTL(12*time.Hour),
		WithProxyUpstream(server.URL))

	var wg sync.WaitGroup
	var readResp ExchangeRatesResponse
	var readErr error
	var writeRates map[string]float64
	var writeErr error
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		readResp, readErr = proxy.GetExchangeRates(env.ctx, "usd")
	}()
	go func() {
		defer wg.Done()
		<-start
		writeRates, writeErr = proxy.Rates(env.ctx, "USD")
	}()
	close(start)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("等待上游请求超时")
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if readErr != nil || writeErr != nil {
		t.Fatalf("读写共享刷新：readErr=%v writeErr=%v", readErr, writeErr)
	}
	if calls.Load() != 1 {
		t.Fatalf("同 Proxy 读写并发刷新只应打一次上游：calls=%d", calls.Load())
	}
	if readResp.Base != "USD" || readResp.Rates["CNY"] != "7.2" || readResp.Stale {
		t.Fatalf("读响应 = %+v", readResp)
	}
	if writeRates["CNY"] != 7.2 || len(writeRates) != 1 {
		t.Fatalf("写解析 = %v", writeRates)
	}
	snap := env.cacheRow("USD")
	var stored map[string]string
	if err := json.Unmarshal([]byte(snap.payload), &stored); err != nil || stored["CNY"] != "7.2" {
		t.Fatalf("共享缓存 payload = %s err=%v", snap.payload, err)
	}
}

func TestProxyWhitespaceCustomUpstreamDoesNotFallback(t *testing.T) {
	env := newRatesTestEnv(t)
	rec := &requestRecorder{}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(fallback.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream("   "),
		WithProxyFawazHosts(fallback.URL+"/h1", fallback.URL+"/h2", fallback.URL+"/h3"),
		WithProxyFrankfurterBaseURL(fallback.URL+"/fr"))
	_, err := proxy.GetExchangeRates(env.ctx, "USD")
	var upstreamErr *UpstreamError
	if !errors.As(err, &upstreamErr) || !strings.Contains(err.Error(), "custom:") {
		t.Fatalf("空白 custom 应失败：%v", err)
	}
	if rec.count() != 0 {
		t.Fatalf("空白 custom 不应回退内置链：%v", rec.list())
	}
	if snap := env.cacheRow("USD"); snap.found {
		t.Fatalf("失败不应写缓存：%+v", snap)
	}
}
