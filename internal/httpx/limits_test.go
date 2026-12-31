package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func newPolicyTestApp(t *testing.T, policy *RouteLimitPolicy, headerCount int) *fiber.App {
	t.Helper()
	app := fiber.New(fiber.Config{
		ErrorHandler:   ErrorHandler,
		BodyLimit:      policy.MaxBodyBytes(),
		ReadBufferSize: DefaultMaxHeaderBytes,
	})
	Install(app, Deps{RouteLimits: policy, MaxHeaderCount: headerCount})
	return app
}

func startTestServer(t *testing.T, app *fiber.App) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		_ = app.ShutdownWithTimeout(2 * time.Second)
		if err := <-served; err != nil {
			t.Logf("test listener exit: %v", err)
		}
	})
	return "http://" + ln.Addr().String()
}

// rawPostHeadersOnly 只发送请求头（带超大 Content-Length），验证服务端在读体前拒绝。
func rawPostHeadersOnly(t *testing.T, baseURL, path string, contentLength int) (int, []byte) {
	t.Helper()
	addr := strings.TrimPrefix(baseURL, "http://")
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial raw: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	head := "POST " + path + " HTTP/1.1\r\nHost: " + addr +
		"\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(contentLength) + "\r\n\r\n"
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write raw head: %v", err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read raw response: %v", err)
	}
	statusLine, rest, found := strings.Cut(string(raw), "\r\n")
	if !found {
		t.Fatalf("malformed raw response: %q", raw)
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("malformed status line: %q", statusLine)
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("bad status %q: %v", statusLine, err)
	}
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return status, []byte(body)
}

func TestDefaultRouteLimitPolicy(t *testing.T) {
	policy := DefaultRouteLimitPolicy()
	cases := []struct {
		method, path string
		wantBody     int
		wantAtLeast  int
	}{
		{"POST", "/api/v1/auth/login", DefaultAuthBodyLimit, 0},
		{"POST", "/api/v1/auth/register", DefaultAuthBodyLimit, 0},
		{"POST", "/api/v1/auth/refresh", DefaultAuthBodyLimit, 0},
		{"POST", "/api/v1/auth/2fa/verify", DefaultAuthBodyLimit, 0},
		{"POST", "/api/v1/attachments/upload", 0, 64 << 20},
		{"POST", "/api/v1/admin/backups/upload-db", 0, 64 << 20},
		{"POST", "/api/v1/import/upload", 0, 10 << 20},
		{"POST", "/api/v1/mcp", 0, 90 << 20},
		{"POST", "/api/v1/profile/me", ProfileBodyLimit, 0},
		{"PATCH", "/api/v1/profile/me", ProfileBodyLimit, 0},
	}
	for _, tc := range cases {
		got := policy.Resolve(tc.method, tc.path)
		if tc.wantBody > 0 && got.BodyBytes != tc.wantBody {
			t.Errorf("%s %s body limit = %d, want %d", tc.method, tc.path, got.BodyBytes, tc.wantBody)
		}
		if tc.wantAtLeast > 0 && got.BodyBytes < tc.wantAtLeast {
			t.Errorf("%s %s body limit = %d, want >= %d", tc.method, tc.path, got.BodyBytes, tc.wantAtLeast)
		}
	}
	if got := policy.Resolve("POST", "/api/v1/attachments/upload"); got.ReadTimeout != DefaultUploadReadTimeout {
		t.Fatalf("upload read timeout = %v", got.ReadTimeout)
	}
	if got := policy.Resolve("POST", "/api/v1/ai/parse-tx-image"); got.BodyBytes < 5<<20 || got.WriteTimeout != DefaultStreamWriteTimeout {
		t.Fatalf("ai image route = %+v", got)
	}
	if got := policy.Resolve("GET", "/api/v1/read/workspace/transactions.csv"); got.WriteTimeout != DefaultStreamWriteTimeout {
		t.Fatalf("csv write timeout = %v", got.WriteTimeout)
	}
	if got := policy.Resolve("POST", "/api/v1/mcp"); got.WriteTimeout != DefaultStreamWriteTimeout || got.ReadTimeout != DefaultUploadReadTimeout {
		t.Fatalf("mcp timeouts = %+v", got)
	}
	if policy.MaxBodyBytes() < policy.Resolve("POST", "/api/v1/mcp").BodyBytes {
		t.Fatalf("max body %d smaller than mcp route", policy.MaxBodyBytes())
	}
}

func TestSyncPushRouteLimitPolicy(t *testing.T) {
	if SyncPushBodyLimit != 8<<20 {
		t.Fatalf("SyncPushBodyLimit = %d, want 8MiB", SyncPushBodyLimit)
	}
	if LegacyApp40PushBodyLimit != 64<<20 {
		t.Fatalf("LegacyApp40PushBodyLimit = %d, want 64MiB", LegacyApp40PushBodyLimit)
	}
	if SyncPushBodyLimit <= DefaultBodyLimit || SyncPushBodyLimit >= DefaultAttachmentUploadMax {
		t.Fatalf("SyncPushBodyLimit = %d, want above default %d and below attachment upload %d",
			SyncPushBodyLimit, DefaultBodyLimit, DefaultAttachmentUploadMax)
	}
	policy := DefaultRouteLimitPolicy()
	push := policy.Resolve("POST", "/api/v1/sync/push")
	if push.BodyBytes != LegacyApp40PushBodyLimit {
		t.Fatalf("POST /sync/push body limit = %d, want legacy compatibility limit %d",
			push.BodyBytes, LegacyApp40PushBodyLimit)
	}
	if push.ReadTimeout != DefaultUploadReadTimeout || push.WriteTimeout != DefaultWriteTimeout {
		t.Fatalf("POST /sync/push timeouts = %+v, want read %v and write %v",
			push, DefaultUploadReadTimeout, DefaultWriteTimeout)
	}
	for _, path := range []string{
		"/api/v1/./sync/push",
		"/api/v1/%73ync/push",
		"/api/v1/x/../sync/push",
		"/api/v1/sync/push/",
		"/API/V1/SYNC/PUSH",
	} {
		if got := policy.Resolve("POST", path); got != push {
			t.Errorf("POST %s = %+v, want %+v", path, got, push)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v1/sync/push"},
		{"PUT", "/api/v1/sync/push"},
		{"PATCH", "/api/v1/sync/push"},
		{"POST", "/api/v1/sync/push/extra"},
		{"POST", "/api/v1/sync/pushx"},
		{"POST", "/api/v1/sync/pull"},
		{"POST", "/api/v1/sync/full"},
		{"POST", "/api/v1/./sync/pull"},
		{"POST", "/api/v1/auth/login"},
	} {
		got := policy.Resolve(tc.method, tc.path)
		wantBody := DefaultBodyLimit
		if tc.path == "/api/v1/auth/login" {
			wantBody = DefaultAuthBodyLimit
		}
		if got.BodyBytes != wantBody {
			t.Errorf("%s %s body limit = %d, want %d", tc.method, tc.path, got.BodyBytes, wantBody)
		}
		if got.ReadTimeout != DefaultReadTimeout {
			t.Errorf("%s %s read timeout = %v, want %v", tc.method, tc.path, got.ReadTimeout, DefaultReadTimeout)
		}
	}
	if got := policy.Resolve("GET", "/api/v1/sync/full"); got.BodyBytes != DefaultBodyLimit ||
		got.ReadTimeout != DefaultReadTimeout || got.WriteTimeout != DefaultStreamWriteTimeout {
		t.Fatalf("GET /sync/full limits = %+v, want default body/read and stream write", got)
	}

	transport := DefaultTransportConfig()
	transport.ReadTimeout = 7 * time.Second
	transport.UploadReadTimeout = 11 * time.Second
	custom := BuildRouteLimitPolicy("/custom", transport, DefaultUploadLimits())
	got := custom.Resolve("POST", "/custom/sync/push")
	if got.BodyBytes != LegacyApp40PushBodyLimit || got.ReadTimeout != 11*time.Second || got.WriteTimeout != DefaultWriteTimeout {
		t.Fatalf("custom prefix POST /sync/push = %+v", got)
	}
	if other := custom.Resolve("POST", "/api/v1/sync/push"); other.BodyBytes != DefaultBodyLimit ||
		other.ReadTimeout != 7*time.Second {
		t.Fatalf("wrong prefix POST /api/v1/sync/push = %+v, want default body/read", other)
	}
	if other := custom.Resolve("POST", "/custom/sync/pull"); other.BodyBytes != DefaultBodyLimit ||
		other.ReadTimeout != 7*time.Second {
		t.Fatalf("POST /custom/sync/pull = %+v, want default body/read", other)
	}
}

func TestTransportConfigFromEnv(t *testing.T) {
	defaults := TransportConfigFromEnv()
	if defaults.ReadTimeout != DefaultReadTimeout || defaults.WriteTimeout != DefaultWriteTimeout ||
		defaults.IdleTimeout != DefaultIdleTimeout || defaults.MaxHeaderBytes != DefaultMaxHeaderBytes ||
		defaults.MaxHeaderCount != DefaultMaxHeaderCount {
		t.Fatalf("defaults = %+v", defaults)
	}
	t.Setenv("HTTP_READ_TIMEOUT", "250ms")
	t.Setenv("HTTP_WRITE_TIMEOUT", "3s")
	t.Setenv("HTTP_IDLE_TIMEOUT", "2s")
	t.Setenv("HTTP_UPLOAD_READ_TIMEOUT", "4s")
	t.Setenv("HTTP_STREAM_WRITE_TIMEOUT", "5s")
	t.Setenv("HTTP_MAX_HEADER_BYTES", "8192")
	t.Setenv("HTTP_MAX_HEADER_COUNT", "77")
	got := TransportConfigFromEnv()
	if got.ReadTimeout != 250*time.Millisecond || got.WriteTimeout != 3*time.Second || got.IdleTimeout != 2*time.Second ||
		got.UploadReadTimeout != 4*time.Second || got.StreamWriteTimeout != 5*time.Second ||
		got.MaxHeaderBytes != 8192 || got.MaxHeaderCount != 77 {
		t.Fatalf("env overrides = %+v", got)
	}
}

func TestTransportRejectsOversizedBodyBeforeHandler(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, DefaultReadTimeout, DefaultWriteTimeout)
	policy.Add(LimitRule{Method: "POST", Path: "/big", BodyBytes: 2 << 20})
	app := newPolicyTestApp(t, policy, 100)
	called := false
	app.Post("/api/v1/auth/login", func(c fiber.Ctx) error {
		called = true
		return JSON(c, http.StatusOK, map[string]any{"ok": true})
	})
	app.Post("/big", func(c fiber.Ctx) error {
		called = true
		return JSON(c, http.StatusOK, map[string]any{"len": len(c.Body())})
	})

	baseURL := startTestServer(t, app)
	status, raw := rawPostHeadersOnly(t, baseURL, "/api/v1/auth/login", DefaultBodyLimit+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("auth oversized status = %d body=%s", status, raw)
	}
	if called {
		t.Fatal("handler ran for oversized auth request")
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("oversized response is not envelope: %q", raw)
	}
	if _, ok := doc["error"]; !ok {
		t.Fatalf("oversized response missing error envelope: %q", raw)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	// 路由级更高上限：1.5MiB 小于 /big 的 2MiB，必须进入业务。
	below := bytes.Repeat([]byte("a"), 1536*1024)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/big", bytes.NewReader(below))
	if err != nil {
		t.Fatalf("new big request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("big below limit: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "1572864") {
		t.Fatalf("big below limit = %d %s", resp.StatusCode, raw)
	}
	// 刚刚超过 /big 的 2MiB 在框架层拒绝。
	status, raw = rawPostHeadersOnly(t, baseURL, "/big", (2<<20)+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("big over limit status = %d body=%s", status, raw)
	}
}

func httptestRequest(method, target string, body []byte) *http.Request {
	req, _ := http.NewRequestWithContext(context.Background(), method, target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestHeaderCountLimit(t *testing.T) {
	app := newPolicyTestApp(t, DefaultRouteLimitPolicy(), 20)
	app.Get("/ping", func(c fiber.Ctx) error { return JSON(c, http.StatusOK, map[string]any{"ok": true}) })
	req := httptestRequest(http.MethodGet, "/ping", nil)
	for i := range 30 {
		req.Header.Set("X-Extra-"+strings.Repeat("a", i%7+1)+"-"+string(rune('a'+i)), "1")
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("header count test: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("header count status = %d body=%s", resp.StatusCode, raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc["error"] == nil {
		t.Fatalf("header count response is not envelope: %q", raw)
	}
}

func TestHeaderSizeLimit(t *testing.T) {
	app := fiber.New(fiber.Config{
		ErrorHandler:   ErrorHandler,
		BodyLimit:      DefaultRouteLimitPolicy().MaxBodyBytes(),
		ReadBufferSize: 1024,
		ReadTimeout:    5 * time.Second,
	})
	Install(app, Deps{RouteLimits: DefaultRouteLimitPolicy(), MaxHeaderCount: 100})
	var handled atomic.Bool
	app.Get("/ping", func(c fiber.Ctx) error {
		handled.Store(true)
		return JSON(c, http.StatusOK, map[string]any{"ok": true})
	})

	baseURL := startTestServer(t, app)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/ping", nil)
	req.Header.Set("X-Big", strings.Repeat("a", 8192))
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		// 超限头部在解析阶段被拒；Windows 上服务端立即断开时客户端可能只看到
		// 连接被重置/关闭，而不是 431 响应。关键是业务 handler 绝不能执行。
		if handled.Load() {
			t.Fatalf("oversized header reached handler: %v", err)
		}
		if !strings.Contains(err.Error(), "forcibly closed") && !strings.Contains(err.Error(), "connection reset") {
			t.Fatalf("header size request: %v", err)
		}
		return
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if handled.Load() {
		t.Fatal("oversized header reached handler")
	}
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("header size status = %d body=%s", resp.StatusCode, raw)
	}
}
