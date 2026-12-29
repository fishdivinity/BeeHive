package httpx

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestRequestPathNormalizesLikeFiber(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"/api/v1/auth/login", "/api/v1/auth/login"},
		{"/api/v1/./auth/login", "/api/v1/auth/login"},
		{"/api/v1/foo/../auth/login", "/api/v1/auth/login"},
		{"/api/v1/%61uth/login", "/api/v1/auth/login"},
		{"/api/v1/auth/%6cogin", "/api/v1/auth/login"},
		{"/api/v1/%2e/auth/login", "/api/v1/auth/login"},
		{"/api/v1/foo/%2e%2e/auth/login", "/api/v1/auth/login"},
		{"/api/v1/auth/login/", "/api/v1/auth/login"},
		{"/api/v1/auth/login///", "/api/v1/auth/login"},
		{"/API/V1/AUTH/LOGIN", "/api/v1/auth/login"},
		{"/api/v1//auth/login", "/api/v1//auth/login"},
		{"/api/v1/auth/login?next=/api/v1/mcp", "/api/v1/auth/login"},
		{"/api/v1/auth/login#frag", "/api/v1/auth/login"},
		{"http://example.com/api/v1/./auth/login?x=1", "/api/v1/auth/login"},
		{"HTTPS://example.com/api/v1/%61uth/login", "/api/v1/auth/login"},
		{"http://example.com", "/"},
		{"http://example.com?x=1", "/"},
		{"*", "/*"},
	}
	for _, tc := range cases {
		if got := requestPath([]byte(tc.raw)); got != tc.want {
			t.Errorf("requestPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestResolveNormalizesRoutesForAllRuleKinds(t *testing.T) {
	policy := DefaultRouteLimitPolicy()
	cases := []struct {
		method       string
		canonical    string
		nonCanonical string
	}{
		{"POST", "/api/v1/auth/login", "/api/v1/./auth/login"},
		{"POST", "/api/v1/auth/login", "/api/v1/%61uth/login"},
		{"POST", "/api/v1/auth/login", "/api/v1/x/../auth/login"},
		{"POST", "/api/v1/mcp", "/api/v1/./mcp"},
		{"POST", "/api/v1/mcp", "/api/v1/%6dcp"},
		{"POST", "/api/v1/attachments/upload", "/api/v1/./attachments/upload"},
		{"POST", "/api/v1/attachments/upload", "/api/v1/%61ttachments/upload"},
		{"GET", "/api/v1/attachments/x/thumbnail", "/api/v1/./attachments/x/thumbnail"},
		{"GET", "/api/v1/read/ledgers", "/api/v1/./read/ledgers"},
		{"POST", "/api/v1/sync/push", "/api/v1/%73ync/push"},
		{"POST", "/api/v1/import/upload", "/api/v1/import/./upload"},
		{"POST", "/api/v1/ai/parse-tx-image", "/api/v1/./ai/parse-tx-image"},
		{"POST", "/api/v1/admin/backups/upload-db", "/api/v1/x/../admin/backups/upload-db"},
		{"POST", "/api/v1/profile/me", "/api/v1/./profile/me"},
	}
	for _, tc := range cases {
		want := policy.Resolve(tc.method, tc.canonical)
		got := policy.Resolve(tc.method, tc.nonCanonical)
		if got != want {
			t.Errorf("Resolve(%s, %s) = %+v, want canonical %s = %+v",
				tc.method, tc.nonCanonical, got, tc.canonical, want)
		}
	}
	for _, tc := range []struct{ method, path, canonical string }{
		{"POST", "/API/V1/./AUTH/LOGIN", "/api/v1/auth/login"},
		{"POST", "/api/v1/./mcp/", "/api/v1/mcp"},
		{"POST", "/api/v1/./attachments/upload/", "/api/v1/attachments/upload"},
		{"POST", "/api/v1/x/../%61uth/login", "/api/v1/auth/login"},
	} {
		got := policy.Resolve(tc.method, tc.path)
		want := policy.Resolve(tc.method, tc.canonical)
		if got != want {
			t.Errorf("Resolve(%s, %s) = %+v, want %+v (canonical %s)", tc.method, tc.path, got, want, tc.canonical)
		}
	}
	// 保留转义 %2F 在 Fiber 默认 UnescapePath=false 下不等同于路径分隔符。
	if got := policy.Resolve("POST", "/api/v1/attachments%2Fupload"); got.BodyBytes != DefaultBodyLimit {
		t.Errorf("encoded slash matched upload rule: body limit = %d, want default %d", got.BodyBytes, DefaultBodyLimit)
	}
	// Add 时也规范化规则自身的大小写、点段与尾斜杠。
	custom := NewRouteLimitPolicy(DefaultBodyLimit, DefaultReadTimeout, DefaultWriteTimeout)
	custom.Add(LimitRule{Method: "POST", Path: "/API/V1/./Custom/", BodyBytes: 12345})
	if got := custom.Resolve("POST", "/api/v1/custom").BodyBytes; got != 12345 {
		t.Errorf("normalized rule path did not match: body limit = %d", got)
	}
}

func TestNormalizedLimitPolicyMatchesFiberRouteMatching(t *testing.T) {
	policy := DefaultRouteLimitPolicy()
	paths := []string{
		"/api/v1/auth/login",
		"/api/v1/./auth/login",
		"/api/v1/foo/../auth/login",
		"/api/v1/%61uth/login",
		"/api/v1/auth/%6cogin",
		"/api/v1/auth/login/",
		"/api/v1/auth/login///",
		"/API/V1/AUTH/LOGIN",
		"/api/v1//auth/login",
		"/api/v1/auth%2flogin",
		"/api/v1/foo/%2e%2e/auth/login",
		"/api/v1/login",
	}
	for _, path := range paths {
		want := fiber.RoutePatternMatch(path, "/api/v1/auth/login")
		got := policy.Resolve("POST", path).BodyBytes == DefaultAuthBodyLimit
		if got != want {
			t.Errorf("path %q: auth limit applied=%v, Fiber route match=%v", path, got, want)
		}
	}
}

func rawHTTPPost(t *testing.T, addr, target string, body []byte) (int, []byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	head := "POST " + target + " HTTP/1.1\r\nHost: " + addr +
		"\r\nContent-Type: application/octet-stream\r\nContent-Length: " + strconv.Itoa(len(body)) +
		"\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write head: %v", err)
	}
	_, writeErr := conn.Write(body)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response for %s: %v (body write error: %v)", target, err, writeErr)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body for %s: %v", target, err)
	}
	return resp.StatusCode, raw
}

func TestTransportLimitsFollowNormalizedFiberPaths(t *testing.T) {
	policy := DefaultRouteLimitPolicy()
	app := newPolicyTestApp(t, policy, 100)
	echoLen := func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	}
	app.Post("/api/v1/auth/login", echoLen)
	app.Post("/api/v1/mcp", echoLen)
	app.Post("/api/v1/attachments/upload", echoLen)
	app.Post("/api/v1/sync/push", echoLen)
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	// Auth 64KiB limit applies after Fiber normalizes dot segments and
	// percent-encoded unreserved characters.
	authPaths := []string{
		"/api/v1/auth/login",
		"/api/v1/./auth/login",
		"/api/v1/%61uth/login",
		"/api/v1/x/../auth/login",
		"/api/v1/foo/%2e%2e/auth/login",
	}
	for _, target := range authPaths {
		status, raw := rawPostHeadersOnly(t, baseURL, target, DefaultAuthBodyLimit+1)
		if status != http.StatusRequestEntityTooLarge {
			t.Errorf("auth path %q with %d Content-Length = %d %s, want 413",
				target, DefaultAuthBodyLimit+1, status, raw)
		}
	}

	// Large upload/MCP budgets must still be found through non-canonical
	// targets; a 1MiB+ body exceeds the default route budget.
	bigBody := bytes.Repeat([]byte("b"), (1<<20)+512)
	wantBody := strconv.Itoa(len(bigBody))
	largeTargets := []string{
		"/api/v1/mcp",
		"/api/v1/./mcp",
		"/api/v1/%6dcp",
		"/api/v1/x/../mcp",
		"/api/v1/./mcp/",
		"/api/v1/attachments/upload",
		"/api/v1/./attachments/upload",
		"/api/v1/%61ttachments/upload",
		"/api/v1/x/../attachments/upload",
		"/api/v1/sync/push",
		"/api/v1/./sync/push",
		"/api/v1/%73ync/push",
		"/api/v1/x/../sync/push",
		"/api/v1/sync/push/",
	}
	for _, target := range largeTargets {
		status, raw := rawHTTPPost(t, addr, target, bigBody)
		if status != http.StatusOK || string(raw) != wantBody {
			t.Errorf("large-rule path %q = %d %q, want 200 with body %s", target, status, raw, wantBody)
		}
	}

	// A non-route non-canonical path keeps the default small budget.
	status, raw := rawPostHeadersOnly(t, baseURL, "/api/v1/./nope", DefaultBodyLimit+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("non-route normalized path = %d %s, want 413 at default body limit", status, raw)
	}

	// 精确 POST /sync/push 规则之外的路径仍使用默认 1MiB 预算。
	for _, target := range []string{
		"/api/v1/./sync/push/extra",
		"/api/v1/./sync/pushx",
		"/api/v1/./sync/pull",
	} {
		status, raw := rawPostHeadersOnly(t, baseURL, target, DefaultBodyLimit+1)
		if status != http.StatusRequestEntityTooLarge {
			t.Errorf("non-push path %q = %d %s, want 413 at default body limit", target, status, raw)
		}
	}
}
