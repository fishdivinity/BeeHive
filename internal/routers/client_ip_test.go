package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
)

// TestBuildFiberConfigTrustsOnlyLoopbackProxy 锁定生产装配的代理信任边界：
// 只读取回环代理解析后的单个 XFF 地址，不信任私网直连或其它代理段。
func TestBuildFiberConfigTrustsOnlyLoopbackProxy(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	appCfg := env.app.Config()
	if !appCfg.TrustProxy || !appCfg.EnableIPValidation {
		t.Fatalf("TrustProxy=%v EnableIPValidation=%v，两者都应为 true", appCfg.TrustProxy, appCfg.EnableIPValidation)
	}
	if appCfg.ProxyHeader != fiber.HeaderXForwardedFor {
		t.Fatalf("ProxyHeader = %q，期望 %q", appCfg.ProxyHeader, fiber.HeaderXForwardedFor)
	}
	if fiber.HeaderXForwardedFor != "X-Forwarded-For" {
		t.Fatalf("Fiber 的 XFF 常量 = %q，测试锁定的头名需要同步", fiber.HeaderXForwardedFor)
	}
	proxy := appCfg.TrustProxyConfig
	if !proxy.Loopback || proxy.Private || proxy.LinkLocal || proxy.UnixSocket || len(proxy.Proxies) != 0 {
		t.Fatalf("代理信任配置 = %+v，期望仅 Loopback", proxy)
	}
}

// startClientIPProbe 用生产 fiberConfig 起一个真实回环监听，直接读出 clientIP 的结果。
func startClientIPProbe(t *testing.T) string {
	t.Helper()
	cfg := &config.Config{AppName: "BeeCount Cloud", APIPrefix: "/api/v1"}
	transport := transportConfigFor(cfg)
	app := fiber.New(fiberConfig(cfg, routeLimitPolicy(cfg, transport), transport))
	app.Get("/ip", func(c fiber.Ctx) error {
		return c.SendString(clientIP(c))
	})
	return startLimitTestListener(t, app)
}

func probeClientIP(t *testing.T, addr string, forwardedFor *string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/ip", nil)
	if err != nil {
		t.Fatalf("构造探测请求：%v", err)
	}
	if forwardedFor != nil {
		req.Header.Set("X-Forwarded-For", *forwardedFor)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("请求探测端点：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取探测响应：%v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("探测端点状态 = %d：%s", resp.StatusCode, raw)
	}
	return strings.TrimSpace(string(raw))
}

func TestLoopbackProxyClientIPResolution(t *testing.T) {
	addr := startClientIPProbe(t)
	xff := func(value string) *string { return &value }
	cases := []struct {
		name         string
		forwardedFor *string
		want         string
	}{
		{name: "单值 XFF", forwardedFor: xff("203.0.113.5"), want: "203.0.113.5"},
		{name: "追加链取最右不可信地址", forwardedFor: xff("spoof, 203.0.113.5"), want: "203.0.113.5"},
		{name: "跳过链尾可信回环代理", forwardedFor: xff("198.51.100.7, 127.0.0.1"), want: "198.51.100.7"},
		{name: "无 XFF 回退 TCP 对端", want: "127.0.0.1"},
		{name: "空 XFF 回退 TCP 对端", forwardedFor: xff(""), want: "127.0.0.1"},
		{name: "非法 XFF 回退 TCP 对端", forwardedFor: xff("not-an-ip"), want: "127.0.0.1"},
		{name: "链尾非法回退 TCP 对端", forwardedFor: xff("203.0.113.5, garbage"), want: "127.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := probeClientIP(t, addr, tc.forwardedFor)
			if got != tc.want {
				t.Fatalf("clientIP = %q，期望 %q", got, tc.want)
			}
			if strings.Contains(got, ",") {
				t.Fatalf("clientIP 返回了整条链：%q", got)
			}
		})
	}
}

// TestUntrustedPeerCannotSpoofClientIP 用生产 fiberConfig 构造应用；app.Test 的
// 连接对端固定为 0.0.0.0，不在回环信任范围内，用来验证非回环对端的 XFF 不被采信。
func TestUntrustedPeerCannotSpoofClientIP(t *testing.T) {
	cfg := &config.Config{AppName: "BeeCount Cloud", APIPrefix: "/api/v1"}
	transport := transportConfigFor(cfg)
	appCfg := fiberConfig(cfg, routeLimitPolicy(cfg, transport), transport)
	if appCfg.TrustProxyConfig.Private {
		t.Fatal("生产配置不应信任私网代理")
	}
	app := fiber.New(appCfg)
	app.Get("/ip", func(c fiber.Ctx) error {
		return c.SendString(clientIP(c))
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/ip", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("请求探测端点：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取探测响应：%v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != "0.0.0.0" {
		t.Fatalf("非回环对端的 clientIP = %q，应为 TCP 对端 0.0.0.0 而非 XFF", got)
	}
}

func proxyLoginStatus(t *testing.T, addr, forwardedFor string) int {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"email":    "nobody@example.com",
		"password": "wrong-password",
	})
	if err != nil {
		t.Fatalf("序列化登录请求：%v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+"/api/v1/auth/login", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("构造登录请求：%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", forwardedFor)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("请求登录端点：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("读取登录响应：%v", err)
	}
	return resp.StatusCode
}

// TestLoopbackProxyAuthRateLimitIsolation 走生产 Build 与真实回环监听：不同 XFF
// 客户端各自占用登录限流桶；追加链按最右侧不可信地址计数，最左侧伪造值不生效。
func TestLoopbackProxyAuthRateLimitIsolation(t *testing.T) {
	env := newAuthTestEnv(t, func(c *config.Config) {
		c.RateLimitMaxRequests = 2
		c.RateLimitWindowSeconds = 60
	}, nil)
	addr := startLimitTestListener(t, env.app)
	login := func(forwardedFor string) int {
		return proxyLoginStatus(t, addr, forwardedFor)
	}

	const clientA, clientB = "203.0.113.10", "203.0.113.11"
	for i := range 2 {
		if got := login(clientA); got != http.StatusUnauthorized {
			t.Fatalf("客户端 A 第 %d 次登录状态 = %d，期望 401", i+1, got)
		}
	}
	if got := login(clientA); got != http.StatusTooManyRequests {
		t.Fatalf("客户端 A 超限后状态 = %d，期望 429", got)
	}
	if got := login(clientB); got != http.StatusUnauthorized {
		t.Fatalf("客户端 A 超限不应连累客户端 B：状态 = %d，期望 401", got)
	}

	const (
		spoofed = "198.51.100.99"
		real    = "203.0.113.12"
		chain   = spoofed + ", " + real
	)
	for i := range 2 {
		if got := login(chain); got != http.StatusUnauthorized {
			t.Fatalf("追加链第 %d 次登录状态 = %d，期望 401", i+1, got)
		}
	}
	if got := login(chain); got != http.StatusTooManyRequests {
		t.Fatalf("追加链超限后状态 = %d，期望 429", got)
	}
	if got := login(real); got != http.StatusTooManyRequests {
		t.Fatalf("链最右不可信地址应命中同一限流桶：状态 = %d，期望 429", got)
	}
	if got := login(spoofed); got != http.StatusUnauthorized {
		t.Fatalf("链最左地址不应被当作客户端：状态 = %d，期望 401", got)
	}
}
