package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
)

func startLimitTestListener(t *testing.T, app *fiber.App) string {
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
	return ln.Addr().String()
}

func rawHeadStatus(t *testing.T, addr, path string, contentLength int, extraHeaders ...string) (int, []byte) {
	t.Helper()
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	head := "POST " + path + " HTTP/1.1\r\nHost: " + addr +
		"\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(contentLength) + "\r\n"
	for _, h := range extraHeaders {
		head += h + "\r\n"
	}
	head += "\r\n"
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write head: %v", err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil && len(raw) == 0 {
		t.Fatalf("read response: %v", err)
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("bad response %q", raw)
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("bad status %q: %v", statusLine, err)
	}
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return status, []byte(body)
}

func assertEnvelopeError(t *testing.T, raw []byte) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("response not JSON envelope: %q", raw)
	}
	errObj, _ := doc["error"].(map[string]any)
	if errObj == nil || errObj["code"] == nil || errObj["message"] == nil {
		t.Fatalf("response missing error envelope: %s", raw)
	}
}

func TestBuildTransportLimitsAndRouteBodyLimits(t *testing.T) {
	t.Setenv("HTTP_READ_TIMEOUT", "7s")
	t.Setenv("HTTP_WRITE_TIMEOUT", "9s")
	t.Setenv("HTTP_IDLE_TIMEOUT", "11s")
	t.Setenv("HTTP_MAX_HEADER_BYTES", "8192")
	t.Setenv("HTTP_MAX_HEADER_COUNT", "60")
	env := newWriteTestEnv(t, nil)
	cfg := env.app.Config()
	if cfg.ReadTimeout != 7*time.Second || cfg.WriteTimeout != 9*time.Second || cfg.IdleTimeout != 11*time.Second {
		t.Fatalf("fiber timeouts = read %v write %v idle %v", cfg.ReadTimeout, cfg.WriteTimeout, cfg.IdleTimeout)
	}
	if cfg.ReadBufferSize != 8192 {
		t.Fatalf("fiber ReadBufferSize = %d, want 8192", cfg.ReadBufferSize)
	}
	if cfg.BodyLimit < httpx.DefaultMCPServiceMax {
		t.Fatalf("fiber BodyLimit = %d, want >= MCP budget %d", cfg.BodyLimit, httpx.DefaultMCPServiceMax)
	}
	if got := bodyLimit(env.cfg); got != cfg.BodyLimit {
		t.Fatalf("bodyLimit(cfg) = %d, fiber BodyLimit = %d", got, cfg.BodyLimit)
	}

	addr := startLimitTestListener(t, env.app)
	// 公开认证 JSON 路由在解析前按小上限拒绝。
	status, raw := rawHeadStatus(t, addr, "/api/v1/auth/login", httpx.DefaultAuthBodyLimit+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("auth body cap status = %d body=%s", status, raw)
	}
	assertEnvelopeError(t, raw)
	// 非上传路由按 1MiB 级默认上限在读取请求体前拒绝（无需先鉴权进业务）。
	status, raw = rawHeadStatus(t, addr, "/api/v1/write/ledgers", httpx.DefaultBodyLimit+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("default body cap status = %d body=%s", status, raw)
	}
	assertEnvelopeError(t, raw)

	// 头部条数限制返回 431 统一信封。
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/version", nil)
	for i := range 80 {
		req.Header.Set("X-Limit-"+strconv.Itoa(i), "1")
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("header count request: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("header count status = %d body=%s", resp.StatusCode, raw)
	}
	assertEnvelopeError(t, raw)

	// 上传路由的独立更高上限：大于全局 1MiB 的合法附件仍进入业务并上传成功。
	userTok, _, _ := env.register("limit-upload@example.com", "app")
	status, _, raw = env.send(userTok, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": "LIMIT1", "ledger_name": "Limit", "currency": "CNY", "month_start_day": 1,
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}
	data := bytes.Repeat([]byte("a"), 1536*1024)
	status, body, raw := attMultipart(t, env.app, userTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "LIMIT1"}, "file", "big.bin", "application/octet-stream", data)
	if status != http.StatusOK {
		t.Fatalf("1.5MiB upload = %d %s", status, raw)
	}
	if body["size"] != float64(len(data)) {
		t.Fatalf("upload size = %v, want %d", body["size"], len(data))
	}
}

func TestAuthRateLimitBeforeJSONParse(t *testing.T) {
	for _, path := range []string{
		"/api/v1/auth/login",
		"/api/v1/auth/register",
		"/api/v1/auth/refresh",
		"/api/v1/auth/2fa/verify",
	} {
		t.Run(path, func(t *testing.T) {
			env := newAuthTestEnv(t, func(c *config.Config) {
				c.RateLimitMaxRequests = 1
				c.RateLimitWindowSeconds = 60
				c.AppEnv = "development"
			}, nil)
			sendInvalid := func() (int, map[string]any, []byte) {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, bytes.NewReader([]byte(`{"email":`)))
				req.Header.Set("Content-Type", "application/json")
				resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
				if err != nil {
					t.Fatalf("request %s: %v", path, err)
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				var doc map[string]any
				_ = json.Unmarshal(raw, &doc)
				return resp.StatusCode, doc, raw
			}
			status, _, raw := sendInvalid()
			if status != http.StatusUnprocessableEntity {
				t.Fatalf("first invalid JSON = %d %s, want 422 validation before limiter rejection", status, raw)
			}
			status, doc, raw := sendInvalid()
			if status != http.StatusTooManyRequests {
				t.Fatalf("second invalid JSON = %d %s, want 429 before JSON parse", status, raw)
			}
			detail, _ := doc["detail"].(string)
			if !strings.Contains(detail, "Too many") {
				t.Fatalf("429 detail = %q (%s)", detail, raw)
			}
		})
	}
}

func TestReadTimeoutClosesSlowBody(t *testing.T) {
	t.Setenv("HTTP_READ_TIMEOUT", "150ms")
	env := newWriteTestEnv(t, nil)
	addr := startLimitTestListener(t, env.app)
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	head := "POST /api/v1/auth/login HTTP/1.1\r\nHost: " + addr +
		"\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"
	start := time.Now()
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write partial request: %v", err)
	}
	raw, err := io.ReadAll(conn)
	elapsed := time.Since(start)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("client deadline hit; server read timeout not applied (raw=%q)", raw)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("slow body not rejected by read timeout: elapsed=%v raw=%q", elapsed, raw)
	}
}
