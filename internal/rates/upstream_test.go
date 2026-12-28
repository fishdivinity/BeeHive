package rates

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyCDNOrderAndFrankfurterFallback(t *testing.T) {
	const (
		h1Path = "/h1/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json"
		h2Path = "/h2/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json"
		h3Path = "/h3/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json"
		frPath = "/fr/v1/latest?base=USD"
	)
	cases := []struct {
		name       string
		successAt  string
		wantSource string
		wantCalls  []string
		wantCNY    string
	}{
		{"第一 CDN 成功", "h1", SourceFawazahmed0, []string{h1Path}, "7.25"},
		{"第二 CDN 成功", "h2", SourceFawazahmed0, []string{h1Path, h2Path}, "7.25"},
		{"第三 CDN 成功", "h3", SourceFawazahmed0, []string{h1Path, h2Path, h3Path}, "7.25"},
		{"frankfurter 兜底", "fr", SourceFrankfurter, []string{h1Path, h2Path, h3Path, frPath}, "7.2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newRatesTestEnv(t)
			rec := &requestRecorder{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.add(r.URL.RequestURI())
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasPrefix(r.URL.Path, "/h1/"):
					if tc.successAt == "h1" {
						_, _ = io.WriteString(w, `{"date":"2026-06-20","usd":{"cny":7.25,"eur":"6.9"}}`)
						return
					}
					http.Error(w, "h1 down", http.StatusInternalServerError)
				case strings.HasPrefix(r.URL.Path, "/h2/"):
					if tc.successAt == "h2" {
						_, _ = io.WriteString(w, `{"date":"2026-06-20","usd":{"cny":7.25,"eur":"6.9"}}`)
						return
					}
					http.Error(w, "h2 down", http.StatusInternalServerError)
				case strings.HasPrefix(r.URL.Path, "/h3/"):
					if tc.successAt == "h3" {
						_, _ = io.WriteString(w, `{"date":"2026-06-20","usd":{"cny":7.25,"eur":"6.9"}}`)
						return
					}
					http.Error(w, "h3 down", http.StatusInternalServerError)
				case r.URL.Path == "/fr/v1/latest":
					if tc.successAt == "fr" {
						_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"cny":7.2,"jpy":155}}`)
						return
					}
					http.Error(w, "frankfurter down", http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			proxy := NewProxy(env.st,
				WithProxyClock(env.clock()),
				WithProxyFawazHosts(server.URL+"/h1", server.URL+"/h2", server.URL+"/h3"),
				WithProxyFrankfurterBaseURL(server.URL+"/fr"))
			resp, err := proxy.GetExchangeRates(env.ctx, "usd")
			if err != nil {
				t.Fatalf("GetExchangeRates：%v", err)
			}
			if resp.Base != "USD" || resp.RateDate != "2026-06-20" || resp.Source != tc.wantSource ||
				resp.FetchedAt != "2026-06-20T12:00:00+00:00" || resp.Stale {
				t.Fatalf("响应 = %+v", resp)
			}
			if resp.Rates["CNY"] != tc.wantCNY {
				t.Fatalf("rates = %v", resp.Rates)
			}
			if tc.wantSource == SourceFawazahmed0 && resp.Rates["EUR"] != "6.9" {
				t.Fatalf("fawaz rates = %v", resp.Rates)
			}
			if tc.wantSource == SourceFrankfurter && resp.Rates["JPY"] != "155" {
				t.Fatalf("frankfurter rates = %v", resp.Rates)
			}
			if got := rec.list(); !reflect.DeepEqual(got, tc.wantCalls) {
				t.Fatalf("调用顺序 = %v want %v", got, tc.wantCalls)
			}
		})
	}
}

func TestProxyAllUpstreamsFail(t *testing.T) {
	env := newRatesTestEnv(t)
	rec := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		http.Error(w, "down", http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyFawazHosts(server.URL+"/h1", server.URL+"/h2", server.URL+"/h3"),
		WithProxyFrankfurterBaseURL(server.URL+"/fr"))
	_, err := proxy.GetExchangeRates(env.ctx, "usd")
	if err == nil {
		t.Fatal("全部上游失败应报错")
	}
	if !strings.HasPrefix(err.Error(), "exchange rate upstreams all failed: ") ||
		!strings.Contains(err.Error(), "frankfurter:") {
		t.Fatalf("错误文案 = %q", err.Error())
	}
	want := []string{
		"/h1/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json",
		"/h2/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json",
		"/h3/npm/@fawazahmed0/currency-api@latest/v1/currencies/usd.min.json",
		"/fr/v1/latest?base=USD",
	}
	if got := rec.list(); !reflect.DeepEqual(got, want) {
		t.Fatalf("调用顺序 = %v want %v", got, want)
	}
}

func TestProxyFawazMissingBaseFallsBackAndMalformedPayloadFails(t *testing.T) {
	env := newRatesTestEnv(t)
	rec := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/h1/"):
			// 合法 JSON 但缺少请求 base 的嵌套键 -> 视为该跳失败，继续下一跳。
			_, _ = io.WriteString(w, `{"date":"2026-06-20","eur":{"cny":1}}`)
		case strings.HasPrefix(r.URL.Path, "/h2/"):
			_, _ = io.WriteString(w, `{"date":"2026-06-20","usd":{"cny":7.25}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyFawazHosts(server.URL+"/h1", server.URL+"/h2"),
		WithProxyFrankfurterBaseURL(server.URL+"/fr"))
	resp, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err != nil || resp.Source != SourceFawazahmed0 || resp.Rates["CNY"] != "7.25" {
		t.Fatalf("第二跳成功 = %+v err=%v", resp, err)
	}
	if got := rec.count(); got != 2 {
		t.Fatalf("调用次数 = %d calls=%v", got, rec.list())
	}

	env2 := newRatesTestEnv(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"date":"2026-06-20"}`)
	}))
	t.Cleanup(bad.Close)
	proxy2 := NewProxy(env2.st,
		WithProxyClock(env2.clock()),
		WithProxyUpstream(bad.URL))
	if _, err := proxy2.GetExchangeRates(env2.ctx, "USD"); err == nil || !strings.Contains(err.Error(), "missing rates") {
		t.Fatalf("缺少 rates 应失败：%v", err)
	}
}

func TestProxyFollowsRedirects(t *testing.T) {
	env := newRatesTestEnv(t)
	var redirected string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected = r.URL.RequestURI()
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/latest?base=USD", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream(source.URL),
		WithProxyTimeout(time.Second))
	resp, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err != nil || resp.Rates["CNY"] != "7.2" {
		t.Fatalf("重定向后响应 = %+v err=%v", resp, err)
	}
	if redirected != "/v1/latest?base=USD" {
		t.Fatalf("重定向目标 = %q", redirected)
	}
}

func TestProxyRejectsRedirectToForbiddenUpstream(t *testing.T) {
	env := newRatesTestEnv(t)
	var forbiddenHits atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(strings.ToLower(req.URL.String()), "open.er-api.com") {
			forbiddenHits.Add(1)
			return nil, errors.New("forbidden host reached")
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://open.er-api.com/v6/latest?base=USD", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	client := &http.Client{Transport: transport}
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream(source.URL),
		WithProxyHTTPClient(client))
	_, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("重定向到禁止上游应被拒：%v", err)
	}
	if forbiddenHits.Load() != 0 {
		t.Fatalf("禁止目标不应被访问：hits=%d", forbiddenHits.Load())
	}
	if client.CheckRedirect != nil {
		t.Fatal("注入的 client 不应被改写 CheckRedirect")
	}
}

func TestProxyPreservesInjectedCheckRedirect(t *testing.T) {
	env := newRatesTestEnv(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"date":"2026-06-20","rates":{"CNY":7.2}}`)
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/latest?base=USD", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	blocked := errors.New("blocked by original check")
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return blocked
	}}
	proxy := NewProxy(env.st,
		WithProxyClock(env.clock()),
		WithProxyUpstream(source.URL),
		WithProxyHTTPClient(client))
	_, err := proxy.GetExchangeRates(env.ctx, "USD")
	if err == nil || !strings.Contains(err.Error(), blocked.Error()) {
		t.Fatalf("原 CheckRedirect 应被保留并先调用：%v", err)
	}
	if client.CheckRedirect == nil {
		t.Fatal("注入 client 的原 CheckRedirect 不应被清掉")
	}
}
