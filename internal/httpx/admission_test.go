package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

func TestLargeRequestAdmissionLimitsAndRelease(t *testing.T) {
	admission := NewLargeRequestAdmissionWithOptions(LargeRequestAdmissionOptions{
		MaxInFlight:         2,
		MaxBytes:            100,
		MaxPerPath:          map[string]int{"/A/": 1},
		DefaultSubjectLimit: 1,
	})
	id1, ok := admission.TryAcquire("/a", "user-1", 60)
	if !ok {
		t.Fatal("first acquire failed")
	}
	if _, ok := admission.TryAcquire("/a/", "user-2", 1); ok {
		t.Fatal("per-path limit did not match normalized path")
	}
	if _, ok := admission.TryAcquire("/a", "user-1", 1); ok {
		t.Fatal("per-subject limit not enforced")
	}
	id2, ok := admission.TryAcquire("/b", "user-2", 40)
	if !ok {
		t.Fatal("second acquire failed")
	}
	if _, ok := admission.TryAcquire("/c", "user-3", 1); ok {
		t.Fatal("concurrency limit not enforced")
	}
	admission.Release(id1)
	admission.Release(id1)
	id3, ok := admission.TryAcquire("/a", "user-3", 30)
	if !ok {
		t.Fatal("acquire after release failed")
	}
	if _, ok := admission.TryAcquire("/b", "user-4", 31); ok {
		t.Fatal("byte budget not enforced")
	}
	admission.Release(id2)
	admission.Release(id3)
	admission.Release(999)
	id4, ok := admission.TryAcquire("/a", "user-5", 100)
	if !ok {
		t.Fatal("exact full budget acquire failed")
	}
	if _, ok := admission.TryAcquire("/b", "user-6", 1); ok {
		t.Fatal("acquire beyond full byte budget succeeded")
	}
	admission.Release(id4)
	if _, ok := admission.TryAcquire("/b", "user-7", 101); ok {
		t.Fatal("single request larger than budget succeeded")
	}
}

func TestPreReadGuardRejectsBeforeBodyAndIgnoresForgedMarkers(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	policy.Add(LimitRule{Method: http.MethodPost, Path: "/api/v1/mcp", BodyBytes: 64 << 20, ReadTimeout: 5 * time.Second})
	admission := NewLargeRequestAdmission(2, 64<<20, nil)
	var handled atomic.Int32
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		switch auth {
		case "Bearer good":
			return "user:good", nil
		case "Bearer low":
			return "", &PreReadRejection{Status: http.StatusForbidden, Message: "Insufficient scope"}
		case "Bearer expired":
			return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Invalid token"}
		default:
			return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
		}
	}, func(_, path string) PreReadErrorStyle {
		if path == "/api/v1/mcp" {
			return PreReadErrorMCP
		}
		return PreReadErrorAPI
	})
	app.Post("/api/v1/mcp", func(c fiber.Ctx) error {
		handled.Add(1)
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	status, raw, elapsed := admissionRawHead(t, addr, "/api/v1/mcp", "", 10<<20, nil)
	if status != http.StatusUnauthorized || elapsed > 2*time.Second {
		t.Fatalf("unauthenticated large head = %d in %v body=%s, want fast 401", status, elapsed, raw)
	}
	if !admissionErrorEnvelope(raw, "Not authenticated") {
		t.Fatalf("unauthenticated response envelope = %s", raw)
	}
	if handled.Load() != 0 || admissionInFlight(admission) != 0 {
		t.Fatalf("unauthenticated request reached handler/leased: handled=%d inFlight=%d", handled.Load(), admissionInFlight(admission))
	}

	status, raw, _ = admissionRawHead(t, addr, "/api/v1/mcp", "Bearer expired", 10<<20, nil)
	if status != http.StatusUnauthorized || !admissionErrorEnvelope(raw, "Invalid token") {
		t.Fatalf("expired token large head = %d %s", status, raw)
	}
	status, raw, _ = admissionRawHead(t, addr, "/api/v1/mcp", "Bearer low", 10<<20, nil)
	if status != http.StatusForbidden || !admissionErrorEnvelope(raw, "Insufficient scope") {
		t.Fatalf("insufficient scope large head = %d %s", status, raw)
	}
	if handled.Load() != 0 {
		t.Fatal("rejected large requests reached handler")
	}

	// chunked 未声明长度：同样在读取 body 前按未知长度拒绝。
	status, raw, elapsed = admissionRawChunkedHead(t, addr, "/api/v1/mcp", "")
	if status != http.StatusUnauthorized || elapsed > 2*time.Second || !admissionErrorEnvelope(raw, "Not authenticated") {
		t.Fatalf("unauthenticated chunked head = %d in %v body=%s", status, elapsed, raw)
	}

	manualID, ok := admission.TryAcquire("/manual", "manual", 1)
	if !ok {
		t.Fatal("manual lease failed")
	}
	forged := map[string]string{
		"X-BeeHive-Pre-Read-Deny":      "forged|401|forged",
		"X-BeeHive-Pre-Read-Admission": fmt.Sprintf("forged|%d", manualID),
	}
	small := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	status, raw = admissionPostBody(t, addr, "/api/v1/mcp", "Bearer good", small, forged, false)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(small)) {
		t.Fatalf("small authenticated request with forged markers = %d %s", status, raw)
	}
	if !admissionHasLease(admission, manualID) {
		t.Fatal("forged admission header released an unrelated lease")
	}
	admission.Release(manualID)
	if handled.Load() != 1 {
		t.Fatalf("small authenticated request handled=%d, want 1", handled.Load())
	}

	body := bytes.Repeat([]byte("x"), 2<<20)
	status, raw = admissionPostBody(t, addr, "/api/v1/mcp", "Bearer good", body, nil, false)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(body)) {
		t.Fatalf("authenticated 2MiB body = %d %.200s", status, raw)
	}
	if handled.Load() != 2 || admissionInFlight(admission) != 0 {
		t.Fatalf("after authenticated request: handled=%d inFlight=%d", handled.Load(), admissionInFlight(admission))
	}

	// 已鉴权 chunked/未知长度小请求可用；未知长度不再按路由上限预约，而是限制在默认 1MiB。
	smallChunked := []byte(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	status, raw = admissionPostBody(t, addr, "/api/v1/mcp", "Bearer good", smallChunked, nil, true)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(smallChunked)) {
		t.Fatalf("authenticated small chunked body = %d %s", status, raw)
	}
	if handled.Load() != 3 {
		t.Fatalf("small chunked authenticated request handled=%d, want 3", handled.Load())
	}
	if inFlight, bytes := admissionUsage(admission); inFlight != 0 || bytes != 0 {
		t.Fatalf("after small chunked request: inFlight=%d bytes=%d", inFlight, bytes)
	}
	if got := admissionHeaderBodyLimit(t, app, http.MethodPost, "/api/v1/mcp", "Bearer good", true); got != DefaultBodyLimit {
		t.Fatalf("authenticated chunked route body limit = %d, want default %d", got, DefaultBodyLimit)
	}
	if inFlight, bytes := admissionUsage(admission); inFlight != 0 || bytes != 0 {
		t.Fatalf("after chunked header check: inFlight=%d bytes=%d", inFlight, bytes)
	}

	full, ok := admission.TryAcquire("/manual", "manual-full", 64<<20)
	if !ok {
		t.Fatal("failed to reserve full budget for MCP 429 check")
	}
	status, raw, elapsed = admissionRawHead(t, addr, "/api/v1/mcp", "Bearer good", 10<<20, nil)
	admission.Release(full)
	if status != http.StatusTooManyRequests || elapsed > 2*time.Second {
		t.Fatalf("MCP admission denied = %d in %v body=%s, want fast 429", status, elapsed, raw)
	}
	var mcpDenied map[string]any
	if err := json.Unmarshal(raw, &mcpDenied); err != nil {
		t.Fatalf("MCP 429 not JSON: %v raw=%s", err, raw)
	}
	errObj, _ := mcpDenied["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(http.StatusTooManyRequests) || errObj["message"] != "Too many large requests in progress" {
		t.Fatalf("MCP 429 envelope = %s", raw)
	}
	if _, hasDetail := mcpDenied["detail"]; hasDetail {
		t.Fatalf("MCP 429 envelope unexpectedly has detail: %s", raw)
	}
}

func TestPreReadAdmissionRejectsAndReleasesOnCancelAndPanic(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	for _, path := range []string{"/api/v1/big", "/api/v1/panic"} {
		policy.Add(LimitRule{Method: http.MethodPost, Path: path, BodyBytes: 8 << 20, ReadTimeout: 5 * time.Second})
	}
	admission := NewLargeRequestAdmission(1, 8<<20, nil)
	var handled atomic.Int32
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		if auth == "Bearer good" {
			return "user:good", nil
		}
		return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
	}, nil)
	app.Post("/api/v1/big", func(c fiber.Ctx) error {
		handled.Add(1)
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	app.Post("/api/v1/panic", func(c fiber.Ctx) error {
		handled.Add(1)
		panic("boom")
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	blocked := admissionOpenHead(t, addr, "/api/v1/big", "Bearer good", 2<<20, nil)
	admissionWaitInFlight(t, admission, 1, 3*time.Second)
	status, raw, elapsed := admissionRawHead(t, addr, "/api/v1/big", "Bearer good", 2<<20, nil)
	if status != http.StatusTooManyRequests || elapsed > 2*time.Second ||
		!admissionErrorEnvelope(raw, "Too many large requests in progress") {
		t.Fatalf("second large request while slot busy = %d in %v body=%s, want fast 429", status, elapsed, raw)
	}
	if handled.Load() != 0 {
		t.Fatal("admission rejection reached handler")
	}
	_ = blocked.Close()
	admissionWaitInFlight(t, admission, 0, 4*time.Second)

	body := bytes.Repeat([]byte("y"), 2<<20)
	status, raw = admissionPostBody(t, addr, "/api/v1/big", "Bearer good", body, nil, false)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(body)) || handled.Load() != 1 {
		t.Fatalf("normal large request after cancellation = %d %.200s handled=%d", status, raw, handled.Load())
	}
	admissionWaitInFlight(t, admission, 0, 2*time.Second)

	status, _ = admissionPostBody(t, addr, "/api/v1/panic", "Bearer good", body, nil, false)
	if status != http.StatusInternalServerError {
		t.Fatalf("panicking large request status = %d, want 500", status)
	}
	admissionWaitInFlight(t, admission, 0, 2*time.Second)
}

func TestPreReadAdmissionReleasesOnReadTimeout(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        "/api/v1/slow",
		BodyBytes:   8 << 20,
		ReadTimeout: 150 * time.Millisecond,
	})
	admission := NewLargeRequestAdmission(1, 8<<20, nil)
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		if auth == "Bearer good" {
			return "user:good", nil
		}
		return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
	}, nil)
	app.Post("/api/v1/slow", func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	conn := admissionOpenHead(t, addr, "/api/v1/slow", "Bearer good", 2<<20, nil)
	defer func() { _ = conn.Close() }()
	admissionWaitInFlight(t, admission, 1, 2*time.Second)
	admissionWaitInFlight(t, admission, 0, 3*time.Second)
}

func TestPreReadChunkedUnknownLengthIsDefaultBoundedWithoutAdmissionLease(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        "/api/v1/chunked",
		BodyBytes:   8 << 20,
		ReadTimeout: 5 * time.Second,
	})
	admission := NewLargeRequestAdmission(1, 8<<20, nil)
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	var handled atomic.Int32
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		if auth == "Bearer good" {
			return "user:good", nil
		}
		return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
	}, nil)
	app.Post("/api/v1/chunked", func(c fiber.Ctx) error {
		handled.Add(1)
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	small := bytes.Repeat([]byte("s"), 1024)
	status, raw := admissionPostBody(t, addr, "/api/v1/chunked", "Bearer good", small, nil, true)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(small)) {
		t.Fatalf("small authenticated chunked body = %d %s", status, raw)
	}
	if handled.Load() != 1 {
		t.Fatalf("small chunked handled=%d, want 1", handled.Load())
	}
	if inFlight, bytesReserved := admissionUsage(admission); inFlight != 0 || bytesReserved != 0 {
		t.Fatalf("small chunked acquired admission lease: inFlight=%d bytes=%d", inFlight, bytesReserved)
	}

	exact := bytes.Repeat([]byte("e"), DefaultBodyLimit)
	status, raw = admissionPostBody(t, addr, "/api/v1/chunked", "Bearer good", exact, nil, true)
	if status != http.StatusOK || string(raw) != strconv.Itoa(len(exact)) {
		t.Fatalf("exact 1MiB authenticated chunked body = %d %.200s", status, raw)
	}
	if handled.Load() != 2 {
		t.Fatalf("exact 1MiB chunked handled=%d, want 2", handled.Load())
	}
	if inFlight, bytesReserved := admissionUsage(admission); inFlight != 0 || bytesReserved != 0 {
		t.Fatalf("exact chunked acquired admission lease: inFlight=%d bytes=%d", inFlight, bytesReserved)
	}

	// 大上传需使用 Content-Length；chunked 超过默认 1MiB 时传输层按 1MiB 上限拒绝
	// （早期关闭可能表现为 413 或连接关闭），这里直接校验 HeaderReceived 返回的上限。
	if got := admissionHeaderBodyLimit(t, app, http.MethodPost, "/api/v1/chunked", "Bearer good", true); got != DefaultBodyLimit {
		t.Fatalf("authenticated chunked body limit = %d, want default %d", got, DefaultBodyLimit)
	}
	if inFlight, bytesReserved := admissionUsage(admission); inFlight != 0 || bytesReserved != 0 {
		t.Fatalf("chunked header acquired admission lease: inFlight=%d bytes=%d", inFlight, bytesReserved)
	}
}

func TestPreReadAuthenticatedOversizeChunkedActualOutcome(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        "/api/v1/chunked",
		BodyBytes:   8 << 20,
		ReadTimeout: 5 * time.Second,
	})
	admission := NewLargeRequestAdmission(1, 8<<20, nil)
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	var handled atomic.Int32
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		if auth == "Bearer good" {
			return "user:good", nil
		}
		return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
	}, nil)
	app.Post("/api/v1/chunked", func(c fiber.Ctx) error {
		handled.Add(1)
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	data := bytes.Repeat([]byte("z"), DefaultBodyLimit+1)
	var payload bytes.Buffer
	fmt.Fprintf(&payload, "POST /api/v1/chunked HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: close\r\nAuthorization: Bearer good\r\n\r\n", addr)
	fmt.Fprintf(&payload, "%x\r\n", len(data))
	payload.Write(data)
	payload.WriteString("\r\n0\r\n\r\n")
	_, writeErr := conn.Write(payload.Bytes())
	raw, readErr := io.ReadAll(conn)
	_ = conn.Close()

	status := 0
	statusLine, _, _ := strings.Cut(string(raw), "\r\n")
	if fields := strings.Fields(statusLine); len(fields) >= 2 {
		status, _ = strconv.Atoi(fields[1])
	}
	t.Logf("authenticated >1MiB chunked client outcome: write_err=%v read_err=%v status=%d response_bytes=%d", writeErr, readErr, status, len(raw))
	if len(raw) > 0 && status != http.StatusRequestEntityTooLarge {
		t.Fatalf("authenticated >1MiB chunked response = %q, want 413 or connection close", raw)
	}
	if len(raw) == 0 {
		var netErr net.Error
		if writeErr == nil && errors.As(readErr, &netErr) && netErr.Timeout() {
			t.Fatalf("authenticated >1MiB chunked request timed out without 413 or connection close: %v", readErr)
		}
	}
	if handled.Load() != 0 {
		t.Fatalf("oversize chunked request reached handler %d time(s)", handled.Load())
	}
	if inFlight, bytesReserved := admissionUsage(admission); inFlight != 0 || bytesReserved != 0 {
		t.Fatalf("oversize chunked request leaked admission lease: inFlight=%d bytes=%d", inFlight, bytesReserved)
	}
}

func TestPreReadAdmissionAllowsSingleSixtyFourMiBRequest(t *testing.T) {
	const bodySize = int64(64<<20) + (64 << 10)
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        "/api/v1/big",
		BodyBytes:   int(bodySize),
		ReadTimeout: 5 * time.Second,
	})
	admission := NewLargeRequestAdmission(DefaultLargeRequestConcurrency, DefaultLargeRequestBudgetBytes,
		map[string]int{"/api/v1/big": 1})
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		if auth == "Bearer good" {
			return "user:good", nil
		}
		return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
	}, nil)
	app.Post("/api/v1/big", func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")

	first := admissionOpenHead(t, addr, "/api/v1/big", "Bearer good", bodySize, nil)
	defer func() { _ = first.Close() }()
	admissionWaitInFlight(t, admission, 1, 2*time.Second)
	if inFlight, bytesReserved := admissionUsage(admission); inFlight != 1 || bytesReserved != bodySize {
		t.Fatalf("single 64MiB request reservation inFlight=%d bytes=%d, want 1/%d", inFlight, bytesReserved, bodySize)
	}
	status, raw, elapsed := admissionRawHead(t, addr, "/api/v1/big", "Bearer good", bodySize, nil)
	if status != http.StatusTooManyRequests || elapsed > 2*time.Second {
		t.Fatalf("second 64MiB request = %d in %v body=%s, want fast 429", status, elapsed, raw)
	}
	_ = first.Close()
	admissionWaitInFlight(t, admission, 0, 3*time.Second)
}

func TestPreReadAdmissionPerSubjectQuotaAndHeadersOnlyFairness(t *testing.T) {
	policy := NewRouteLimitPolicy(DefaultBodyLimit, 5*time.Second, 5*time.Second)
	for _, path := range []string{"/api/v1/shared", "/api/v1/mcp"} {
		policy.Add(LimitRule{
			Method:      http.MethodPost,
			Path:        path,
			BodyBytes:   8 << 20,
			ReadTimeout: 5 * time.Second,
		})
	}
	admission := NewLargeRequestAdmissionWithOptions(LargeRequestAdmissionOptions{
		MaxInFlight:         8,
		MaxBytes:            96 << 20,
		DefaultSubjectLimit: 4,
		SubjectLimitsByPath: map[string]int{"/api/v1/mcp": 1},
	})
	app := fiber.New(fiber.Config{
		ErrorHandler: ErrorHandler,
		BodyLimit:    policy.MaxBodyBytes(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
	})
	Install(app, Deps{RouteLimits: policy, Admission: admission})
	InstallPreReadGuard(app, policy, admission, func(_ context.Context, _, _, auth string) (string, *PreReadRejection) {
		switch auth {
		case "Bearer ua":
			return "user:a", nil
		case "Bearer ub":
			return "user:b", nil
		case "Bearer uc":
			return "user:c", nil
		default:
			return "", &PreReadRejection{Status: http.StatusUnauthorized, Message: "Not authenticated"}
		}
	}, nil)
	app.Post("/api/v1/shared", func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	app.Post("/api/v1/mcp", func(c fiber.Ctx) error {
		return c.SendString(strconv.Itoa(len(c.Body())))
	})
	baseURL := startTestServer(t, app)
	addr := strings.TrimPrefix(baseURL, "http://")
	var opened []net.Conn
	defer func() {
		for _, conn := range opened {
			_ = conn.Close()
		}
	}()
	open := func(path, auth string) net.Conn {
		conn := admissionOpenHead(t, addr, path, auth, 2<<20, nil)
		opened = append(opened, conn)
		return conn
	}

	// 默认类别允许同一主体最多 4 路（对齐 App 附件并发），第 5 路才被主体配额拒绝。
	for range 4 {
		open("/api/v1/shared", "Bearer ua")
	}
	admissionWaitInFlight(t, admission, 4, 2*time.Second)
	status, raw, elapsed := admissionRawHead(t, addr, "/api/v1/shared", "Bearer ua", 2<<20, nil)
	if status != http.StatusTooManyRequests || elapsed > 2*time.Second ||
		!admissionErrorEnvelope(raw, "Too many large requests in progress") {
		t.Fatalf("fifth request from same subject = %d in %v body=%s, want fast 429", status, elapsed, raw)
	}
	// 其他主体仍可使用全局剩余并发与预算。
	open("/api/v1/shared", "Bearer ub")
	admissionWaitInFlight(t, admission, 5, 2*time.Second)

	for _, conn := range opened {
		_ = conn.Close()
	}
	admissionWaitInFlight(t, admission, 0, 4*time.Second)
	opened = opened[:0]

	// /mcp 通过路由类别覆盖收紧为 1；其他主体不受该主体占用影响。
	open("/api/v1/mcp", "Bearer ua")
	admissionWaitInFlight(t, admission, 1, 2*time.Second)
	status, raw, elapsed = admissionRawHead(t, addr, "/api/v1/mcp", "Bearer ua", 2<<20, nil)
	if status != http.StatusTooManyRequests || elapsed > 2*time.Second ||
		!admissionErrorEnvelope(raw, "Too many large requests in progress") {
		t.Fatalf("second same-subject MCP request = %d in %v body=%s, want fast 429", status, elapsed, raw)
	}
	open("/api/v1/mcp", "Bearer ub")
	admissionWaitInFlight(t, admission, 2, 2*time.Second)
	for _, conn := range opened {
		_ = conn.Close()
	}
	admissionWaitInFlight(t, admission, 0, 4*time.Second)
}

func admissionInFlight(a *LargeRequestAdmission) int {
	inFlight, _ := admissionUsage(a)
	return inFlight
}

func admissionUsage(a *LargeRequestAdmission) (int, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inFlight, a.bytes
}

func admissionHasLease(a *LargeRequestAdmission, id uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.active[id]
	return ok
}

func admissionWaitInFlight(t *testing.T, a *LargeRequestAdmission, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		inFlight, bytes := admissionUsage(a)
		if inFlight == want && (want != 0 || bytes == 0) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission in-flight=%d bytes=%d, want inFlight=%d bytes=0 after %v", inFlight, bytes, want, timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func admissionErrorEnvelope(raw []byte, message string) bool {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	errObj, _ := doc["error"].(map[string]any)
	return errObj != nil && errObj["code"] != nil && errObj["message"] == message
}

func admissionOpenHead(t *testing.T, addr, path, auth string, contentLength int64, extra map[string]string) net.Conn {
	t.Helper()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var sb strings.Builder
	fmt.Fprintf(&sb, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n",
		path, addr, contentLength)
	if auth != "" {
		fmt.Fprintf(&sb, "Authorization: %s\r\n", auth)
	}
	for key, value := range extra {
		fmt.Fprintf(&sb, "%s: %s\r\n", key, value)
	}
	sb.WriteString("\r\n")
	if _, err := conn.Write([]byte(sb.String())); err != nil {
		_ = conn.Close()
		t.Fatalf("write head: %v", err)
	}
	return conn
}

func admissionReadResponse(t *testing.T, conn net.Conn) (int, []byte) {
	t.Helper()
	raw, err := io.ReadAll(conn)
	if err != nil && len(raw) == 0 {
		t.Fatalf("read response: %v", err)
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("malformed response: %q", raw)
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("bad status %q: %v", statusLine, err)
	}
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return status, []byte(body)
}

func admissionRawHead(t *testing.T, addr, path, auth string, contentLength int64, extra map[string]string) (int, []byte, time.Duration) {
	t.Helper()
	start := time.Now()
	conn := admissionOpenHead(t, addr, path, auth, contentLength, extra)
	defer func() { _ = conn.Close() }()
	status, body := admissionReadResponse(t, conn)
	return status, body, time.Since(start)
}

func admissionRawChunkedHead(t *testing.T, addr, path, auth string) (int, []byte, time.Duration) {
	t.Helper()
	start := time.Now()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var sb strings.Builder
	fmt.Fprintf(&sb, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n",
		path, addr)
	if auth != "" {
		fmt.Fprintf(&sb, "Authorization: %s\r\n", auth)
	}
	sb.WriteString("\r\n")
	if _, err := conn.Write([]byte(sb.String())); err != nil {
		t.Fatalf("write chunked head: %v", err)
	}
	status, body := admissionReadResponse(t, conn)
	return status, body, time.Since(start)
}

func admissionHeaderBodyLimit(t *testing.T, app *fiber.App, method, path, auth string, chunked bool) int {
	t.Helper()
	var h fasthttp.RequestHeader
	h.SetMethod(method)
	h.SetRequestURI(path)
	h.Set("Content-Type", "application/json")
	if auth != "" {
		h.Set("Authorization", auth)
	}
	if chunked {
		h.SetContentLength(-1)
	} else {
		h.SetContentLength(10 << 20)
	}
	cfg := app.Server().HeaderReceived(&h)
	return cfg.MaxRequestBodySize
}

func admissionPostBody(t *testing.T, addr, path, auth string, body []byte, extra map[string]string, chunked bool) (int, []byte) {
	t.Helper()
	var reader io.Reader = bytes.NewReader(body)
	if chunked {
		reader = io.NopCloser(bytes.NewReader(body))
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if chunked {
		req.ContentLength = -1
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for key, value := range extra {
		req.Header.Set(key, value)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s response: %v", path, err)
	}
	return resp.StatusCode, raw
}
