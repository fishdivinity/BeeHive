package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

type preReadRawResult struct {
	status  int
	body    []byte
	elapsed time.Duration
	err     error
}

func startPreReadListener(t *testing.T, app *fiber.App) string {
	t.Helper()
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := app.ShutdownWithContext(ctx); err != nil {
			t.Logf("shutdown listener: %v", err)
		}
		if err := <-served; err != nil {
			t.Logf("listener exit: %v", err)
		}
	})
	return ln.Addr().String()
}

func preReadDoRawHead(addr, method, path, authorization, contentType string, contentLength int64, chunked bool, extra map[string]string) (preReadRawResult, error) {
	start := time.Now()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return preReadRawResult{err: err}, err
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(8 * time.Second)
	if err := conn.SetDeadline(deadline); err != nil {
		return preReadRawResult{err: err}, err
	}
	var head strings.Builder
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nConnection: close\r\n", method, path, addr, contentType)
	if chunked {
		head.WriteString("Transfer-Encoding: chunked\r\n")
	} else {
		fmt.Fprintf(&head, "Content-Length: %d\r\n", contentLength)
	}
	if authorization != "" {
		fmt.Fprintf(&head, "Authorization: %s\r\n", authorization)
	}
	for key, value := range extra {
		fmt.Fprintf(&head, "%s: %s\r\n", key, value)
	}
	head.WriteString("\r\n")
	if _, err := conn.Write([]byte(head.String())); err != nil {
		return preReadRawResult{err: err}, err
	}
	raw, readErr := io.ReadAll(conn)
	elapsed := time.Since(start)
	if readErr != nil && len(raw) == 0 {
		return preReadRawResult{elapsed: elapsed, err: readErr}, readErr
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return preReadRawResult{elapsed: elapsed, body: raw, err: fmt.Errorf("malformed response %q", raw)}, fmt.Errorf("malformed response %q", raw)
	}
	var status int
	if _, err := fmt.Sscanf(fields[1], "%d", &status); err != nil {
		return preReadRawResult{elapsed: elapsed, body: raw, err: err}, err
	}
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return preReadRawResult{status: status, body: []byte(body), elapsed: elapsed}, nil
}

func preReadOpenHead(addr, method, path, authorization, contentType string, contentLength int64) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var head strings.Builder
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n",
		method, path, addr, contentType, contentLength)
	if authorization != "" {
		fmt.Fprintf(&head, "Authorization: %s\r\n", authorization)
	}
	head.WriteString("\r\n")
	if _, err := conn.Write([]byte(head.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func preReadChunkedWithBody(addr, path, authorization, body string) (preReadRawResult, error) {
	start := time.Now()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return preReadRawResult{err: err}, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return preReadRawResult{err: err}, err
	}
	var request strings.Builder
	fmt.Fprintf(&request, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n",
		path, addr)
	if authorization != "" {
		fmt.Fprintf(&request, "Authorization: %s\r\n", authorization)
	}
	request.WriteString("\r\n")
	request.WriteString(body)
	if _, err := conn.Write([]byte(request.String())); err != nil {
		return preReadRawResult{elapsed: time.Since(start), err: err}, err
	}
	raw, readErr := io.ReadAll(conn)
	elapsed := time.Since(start)
	if readErr != nil && len(raw) == 0 {
		return preReadRawResult{elapsed: elapsed, err: readErr}, readErr
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return preReadRawResult{elapsed: elapsed, body: raw, err: fmt.Errorf("malformed response %q", raw)}, fmt.Errorf("malformed response %q", raw)
	}
	var status int
	if _, err := fmt.Sscanf(fields[1], "%d", &status); err != nil {
		return preReadRawResult{elapsed: elapsed, body: raw, err: err}, err
	}
	_, respBody, _ := strings.Cut(rest, "\r\n\r\n")
	return preReadRawResult{status: status, body: []byte(respBody), elapsed: elapsed}, nil
}

func preReadErrorBody(raw []byte, wantMessage string) bool {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	errObj, _ := doc["error"].(map[string]any)
	if errObj == nil || errObj["code"] == nil || errObj["message"] != wantMessage {
		return false
	}
	return true
}

func preReadCompareEnvelope(t *testing.T, want map[string]any, gotRaw []byte) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(gotRaw, &got); err != nil {
		t.Fatalf("pre-read response not JSON: %v raw=%s", err, gotRaw)
	}
	wantErr, _ := want["error"].(map[string]any)
	gotErr, _ := got["error"].(map[string]any)
	if wantErr == nil || gotErr == nil {
		t.Fatalf("missing error object: want=%v got=%v", want, got)
	}
	if gotErr["code"] != wantErr["code"] || gotErr["message"] != wantErr["message"] {
		t.Fatalf("pre-read error = %v, want normal auth error = %v", gotErr, wantErr)
	}
	if wantDetail, ok := want["detail"]; ok {
		if got["detail"] != wantDetail {
			t.Fatalf("pre-read detail = %v, want %v (body=%s)", got["detail"], wantDetail, gotRaw)
		}
	} else if _, exists := got["detail"]; exists {
		t.Fatalf("pre-read envelope unexpectedly has detail: %s", gotRaw)
	}
	if _, wantsRequestID := wantErr["request_id"]; wantsRequestID {
		if gotErr["request_id"] == nil {
			t.Fatalf("pre-read error missing request_id: %v", gotErr)
		}
	} else if _, exists := gotErr["request_id"]; exists {
		t.Fatalf("pre-read MCP envelope unexpectedly has request_id: %v", gotErr)
	}
}

func preReadMCPEnvelope(raw []byte, status int, message string) bool {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		return false
	}
	errObj, _ := doc["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(status) || errObj["message"] != message {
		return false
	}
	_, hasRequestID := errObj["request_id"]
	return !hasRequestID
}

func preReadPostBody(t *testing.T, addr, path, token string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new push request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read %s response: %v", path, readErr)
	}
	return resp.StatusCode, raw
}

func preReadMultipartBody(t *testing.T, ledgerID, filename string, data []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("ledger_id", ledgerID); err != nil {
		t.Fatalf("write multipart ledger_id: %v", err)
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write multipart data: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return writer.FormDataContentType(), buf.Bytes()
}

func TestPreReadRejectsUnauthenticatedLargeRoutesBeforeBody(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	normalMCPStatus, normalMCPParsed, normalMCPRaw := env.send("", http.MethodPost, "/api/v1/mcp", map[string]any{}, nil)
	if normalMCPStatus != http.StatusUnauthorized {
		t.Fatalf("normal unauthenticated MCP = %d %s", normalMCPStatus, normalMCPRaw)
	}
	normalSyncStatus, normalSyncParsed, normalSyncRaw := env.send("", http.MethodPost, "/api/v1/sync/push",
		map[string]any{"device_id": "x", "changes": []any{}}, nil)
	if normalSyncStatus != http.StatusUnauthorized {
		t.Fatalf("normal unauthenticated sync push = %d %s", normalSyncStatus, normalSyncRaw)
	}

	cases := []struct {
		name        string
		path        string
		auth        string
		contentType string
		contentLen  int64
		wantStatus  int
		wantMessage string
	}{
		{"mcp missing PAT", "/api/v1/mcp", "", "application/json", 80 << 20, http.StatusUnauthorized, "Missing Authorization header"},
		{"mcp non PAT", "/api/v1/mcp", "Bearer not-a-pat", "application/json", 80 << 20, http.StatusForbidden, "MCP endpoint requires a PAT"},
		{"mcp fake PAT", "/api/v1/mcp", "Bearer bcmcp_fake_token", "application/json", 80 << 20, http.StatusUnauthorized, "Invalid token"},
		{"attachments no auth", "/api/v1/attachments/upload", "", "multipart/form-data; boundary=x", 60 << 20, http.StatusUnauthorized, "Not authenticated"},
		{"backup upload db no auth", "/api/v1/admin/backups/upload-db", "", "multipart/form-data; boundary=x", 60 << 20, http.StatusUnauthorized, "Not authenticated"},
		{"backup snapshot no auth", "/api/v1/admin/backups/upload-snapshot", "", "application/json", 60 << 20, http.StatusUnauthorized, "Not authenticated"},
		{"import no auth", "/api/v1/import/upload", "", "multipart/form-data; boundary=x", 8 << 20, http.StatusUnauthorized, "Not authenticated"},
		{"sync push no auth", "/api/v1/sync/push", "", "application/json", 60 << 20, http.StatusUnauthorized, "Not authenticated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := preReadDoRawHead(addr, http.MethodPost, tc.path, tc.auth, tc.contentType, tc.contentLen, false, nil)
			if err != nil {
				t.Fatalf("raw head: %v", err)
			}
			if res.status != tc.wantStatus || res.elapsed > 2*time.Second {
				t.Fatalf("header-only %s = %d in %v body=%s, want %d quickly", tc.path, res.status, res.elapsed, res.body, tc.wantStatus)
			}
			if !preReadErrorBody(res.body, tc.wantMessage) {
				t.Fatalf("error envelope = %s, want message %q", res.body, tc.wantMessage)
			}
			switch tc.name {
			case "mcp missing PAT":
				preReadCompareEnvelope(t, normalMCPParsed, res.body)
			case "sync push no auth":
				preReadCompareEnvelope(t, normalSyncParsed, res.body)
			}
		})
	}

	t.Run("chunked unknown length", func(t *testing.T) {
		res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "", "application/json", 0, true, nil)
		if err != nil {
			t.Fatalf("raw chunked head: %v", err)
		}
		if res.status != http.StatusUnauthorized || res.elapsed > 2*time.Second ||
			!preReadErrorBody(res.body, "Missing Authorization header") {
			t.Fatalf("header-only chunked mcp = %d in %v body=%s", res.status, res.elapsed, res.body)
		}
	})

	t.Run("chunked with body sent", func(t *testing.T) {
		res, err := preReadChunkedWithBody(addr, "/api/v1/mcp", "", "4\r\nabcd\r\n0\r\n\r\n")
		if err != nil {
			t.Fatalf("raw chunked body request: %v", err)
		}
		if res.status != http.StatusUnauthorized || res.elapsed > 2*time.Second ||
			!preReadErrorBody(res.body, "Missing Authorization header") {
			t.Fatalf("chunked with body mcp = %d in %v body=%s", res.status, res.elapsed, res.body)
		}
	})

	t.Run("12 concurrent unauthenticated MCP heads", func(t *testing.T) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		const attackers = 12
		results := make(chan preReadRawResult, attackers)
		var wg sync.WaitGroup
		start := time.Now()
		for range attackers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "", "application/json", 80<<20, false, nil)
				if err != nil {
					res.err = err
				}
				results <- res
			}()
		}
		wg.Wait()
		close(results)
		for res := range results {
			if res.err != nil {
				t.Fatalf("concurrent raw head: %v", res.err)
			}
			if res.status != http.StatusUnauthorized || !preReadErrorBody(res.body, "Missing Authorization header") {
				t.Fatalf("concurrent unauth mcp = %d body=%s", res.status, res.body)
			}
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("12 unauth MCP heads took %v, want early 401s", elapsed)
		}
		runtime.ReadMemStats(&after)
		const maxGrowth = uint64(64 << 20)
		if after.TotalAlloc > before.TotalAlloc && after.TotalAlloc-before.TotalAlloc > maxGrowth {
			t.Fatalf("12 unauth 80MiB heads allocated %d bytes, want < %d (bodies must not be buffered)",
				after.TotalAlloc-before.TotalAlloc, maxGrowth)
		}
	})
}

func TestPreReadRejectsExpiredDisabledAndInsufficientScope(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)

	_, _, userID := env.register("pre-read-jwt@example.com", "app")
	expiredManager, err := auth.NewTokenManager(env.cfg.JWTSecret, auth.WithClock(func() time.Time { return env.now.Add(-2 * time.Hour) }))
	if err != nil {
		t.Fatalf("expired token manager: %v", err)
	}
	expired, err := expiredManager.CreateAccessToken(userID, []string{auth.ScopeAppWrite}, "app", time.Hour)
	if err != nil {
		t.Fatalf("create expired token: %v", err)
	}
	res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/sync/push", "Bearer "+expired, "application/json", 60<<20, false, nil)
	if err != nil {
		t.Fatalf("expired token head: %v", err)
	}
	if res.status != http.StatusUnauthorized || !preReadErrorBody(res.body, "Invalid token") {
		t.Fatalf("expired JWT large head = %d %s", res.status, res.body)
	}

	lowScope, err := env.auth.tokens.CreateAccessToken(userID, []string{auth.ScopeWebRead}, "web", time.Hour)
	if err != nil {
		t.Fatalf("create low-scope token: %v", err)
	}
	res, err = preReadDoRawHead(addr, http.MethodPost, "/api/v1/sync/push", "Bearer "+lowScope, "application/json", 60<<20, false, nil)
	if err != nil {
		t.Fatalf("low-scope token head: %v", err)
	}
	if res.status != http.StatusForbidden || !preReadErrorBody(res.body, "Insufficient scope") {
		t.Fatalf("low-scope JWT large head = %d %s", res.status, res.body)
	}
	normalLowStatus, normalLowParsed, normalLowRaw := env.send(lowScope, http.MethodPost, "/api/v1/sync/push",
		map[string]any{"device_id": "x", "changes": []any{}}, nil)
	if normalLowStatus != http.StatusForbidden {
		t.Fatalf("normal low-scope sync push = %d %s", normalLowStatus, normalLowRaw)
	}
	preReadCompareEnvelope(t, normalLowParsed, res.body)

	disabledToken, _, disabledUserID := env.register("pre-read-disabled@example.com", "app")
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_enabled = 0 WHERE id = ?`, disabledUserID); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	res, err = preReadDoRawHead(addr, http.MethodPost, "/api/v1/attachments/upload", "Bearer "+disabledToken,
		"multipart/form-data; boundary=x", 60<<20, false, nil)
	if err != nil {
		t.Fatalf("disabled user head: %v", err)
	}
	if res.status != http.StatusForbidden || !preReadErrorBody(res.body, "User disabled") {
		t.Fatalf("disabled JWT large head = %d %s", res.status, res.body)
	}
	normalDisabledStatus, normalDisabledParsed, normalDisabledRaw := env.send(disabledToken, http.MethodPost,
		"/api/v1/attachments/upload", map[string]any{}, nil)
	if normalDisabledStatus != http.StatusForbidden {
		t.Fatalf("normal disabled user request = %d %s", normalDisabledStatus, normalDisabledRaw)
	}
	preReadCompareEnvelope(t, normalDisabledParsed, res.body)

	patOwnerToken, _, patOwnerID := env.register("pre-read-pat@example.com", "web")
	status, parsed, raw := env.send(patOwnerToken, http.MethodPost, "/api/v1/profile/pats", map[string]any{
		"name": "pre-read-pat", "scopes": []string{"mcp:read"},
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create PAT = %d %s", status, raw)
	}
	pat, _ := parsed["token"].(string)
	if pat == "" {
		t.Fatalf("create PAT missing token: %s", raw)
	}
	expiredAt := store.FormatTime(env.now.Add(-time.Hour))
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE personal_access_tokens SET expires_at = ? WHERE user_id = ?`, expiredAt, patOwnerID); err != nil {
		t.Fatalf("expire PAT: %v", err)
	}
	res, err = preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "Bearer "+pat, "application/json", 80<<20, false, nil)
	if err != nil {
		t.Fatalf("expired PAT head: %v", err)
	}
	if res.status != http.StatusUnauthorized || !preReadErrorBody(res.body, "Token expired") {
		t.Fatalf("expired PAT large head = %d %s", res.status, res.body)
	}
	normalExpiredStatus, normalExpiredParsed, normalExpiredRaw := env.send(pat, http.MethodPost, "/api/v1/mcp", map[string]any{}, nil)
	if normalExpiredStatus != http.StatusUnauthorized {
		t.Fatalf("normal expired PAT request = %d %s", normalExpiredStatus, normalExpiredRaw)
	}
	preReadCompareEnvelope(t, normalExpiredParsed, res.body)

	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE personal_access_tokens SET expires_at = NULL WHERE user_id = ?`, patOwnerID); err != nil {
		t.Fatalf("clear PAT expiry: %v", err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_enabled = 0 WHERE id = ?`, patOwnerID); err != nil {
		t.Fatalf("disable PAT owner: %v", err)
	}
	res, err = preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "Bearer "+pat, "application/json", 80<<20, false, nil)
	if err != nil {
		t.Fatalf("disabled PAT head: %v", err)
	}
	if res.status != http.StatusForbidden || !preReadErrorBody(res.body, "User disabled") {
		t.Fatalf("disabled PAT large head = %d %s", res.status, res.body)
	}
	normalDisabledPatStatus, normalDisabledPatParsed, normalDisabledPatRaw := env.send(pat, http.MethodPost, "/api/v1/mcp", map[string]any{}, nil)
	if normalDisabledPatStatus != http.StatusForbidden {
		t.Fatalf("normal disabled PAT request = %d %s", normalDisabledPatStatus, normalDisabledPatRaw)
	}
	preReadCompareEnvelope(t, normalDisabledPatParsed, res.body)

	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_enabled = 1 WHERE id = ?`, patOwnerID); err != nil {
		t.Fatalf("re-enable PAT owner: %v", err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE personal_access_tokens SET revoked_at = ? WHERE user_id = ?`,
		store.FormatTime(env.now), patOwnerID); err != nil {
		t.Fatalf("revoke PAT: %v", err)
	}
	res, err = preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "Bearer "+pat, "application/json", 80<<20, false, nil)
	if err != nil {
		t.Fatalf("revoked PAT head: %v", err)
	}
	if res.status != http.StatusUnauthorized || !preReadErrorBody(res.body, "Token revoked") {
		t.Fatalf("revoked PAT large head = %d %s", res.status, res.body)
	}
	normalRevokedStatus, normalRevokedParsed, normalRevokedRaw := env.send(pat, http.MethodPost, "/api/v1/mcp", map[string]any{}, nil)
	if normalRevokedStatus != http.StatusUnauthorized {
		t.Fatalf("normal revoked PAT request = %d %s", normalRevokedStatus, normalRevokedRaw)
	}
	preReadCompareEnvelope(t, normalRevokedParsed, res.body)
}

func TestPreReadAdmissionCapsBackupSnapshotConcurrency(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	token, _, _ := env.register("pre-read-admission@example.com", "app")

	first, err := preReadOpenHead(addr, http.MethodPost, "/api/v1/admin/backups/upload-snapshot",
		"Bearer "+token, "application/json", 60<<20)
	if err != nil {
		t.Fatalf("open first snapshot head: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/admin/backups/upload-snapshot",
		"Bearer "+token, "application/json", 60<<20, false, nil)
	if err != nil {
		_ = first.Close()
		t.Fatalf("second snapshot head: %v", err)
	}
	if res.status != http.StatusTooManyRequests || res.elapsed > 2*time.Second ||
		!preReadErrorBody(res.body, "Too many large requests in progress") {
		_ = first.Close()
		t.Fatalf("second snapshot head = %d in %v body=%s, want fast 429", res.status, res.elapsed, res.body)
	}
	_ = first.Close()
}

func TestPreReadAdmissionCapsSyncPushConcurrency(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	token, _, _ := env.register("pre-read-sync-limit@example.com", "app")

	first, err := preReadOpenHead(addr, http.MethodPost, "/api/v1/sync/push",
		"Bearer "+token, "application/json", 60<<20)
	if err != nil {
		t.Fatalf("open first sync push head: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/sync/push",
		"Bearer "+token, "application/json", 60<<20, false, nil)
	if err != nil {
		_ = first.Close()
		t.Fatalf("second sync push head: %v", err)
	}
	if res.status != http.StatusTooManyRequests || res.elapsed > 2*time.Second ||
		!preReadErrorBody(res.body, "Too many large requests in progress") {
		_ = first.Close()
		t.Fatalf("second sync push head = %d in %v body=%s, want fast 429", res.status, res.elapsed, res.body)
	}
	_ = first.Close()
}

func TestPreReadUpperAPIPrefixMCPAuthAndAdmission(t *testing.T) {
	env := newWriteTestEnv(t, func(cfg *config.Config) { cfg.APIPrefix = "/API/V1" })
	addr := startPreReadListener(t, env.app)

	res, err := preReadDoRawHead(addr, http.MethodPost, "/API/V1/mcp", "", "application/json", 80<<20, false, nil)
	if err != nil {
		t.Fatalf("upper-prefix unauthenticated MCP head: %v", err)
	}
	if res.status != http.StatusUnauthorized || res.elapsed > 2*time.Second ||
		!preReadMCPEnvelope(res.body, http.StatusUnauthorized, "Missing Authorization header") {
		t.Fatalf("upper-prefix unauthenticated MCP = %d in %v body=%s", res.status, res.elapsed, res.body)
	}

	status, registered, raw := authRequest(t, env.app, http.MethodPost, "/API/V1/auth/register", map[string]any{
		"email": "pre-read-upper@example.com", "password": "pw123456", "client_type": "web",
		"device_name": "dev-web", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("upper-prefix register = %d %s", status, raw)
	}
	userToken, _ := registered["access_token"].(string)
	if userToken == "" {
		t.Fatalf("upper-prefix register missing token: %s", raw)
	}
	status, patResp, raw := env.send(userToken, http.MethodPost, "/API/V1/profile/pats", map[string]any{
		"name": "pre-read-upper-pat", "scopes": []string{"mcp:read"},
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("upper-prefix create PAT = %d %s", status, raw)
	}
	pat, _ := patResp["token"].(string)
	if pat == "" {
		t.Fatalf("upper-prefix create PAT missing token: %s", raw)
	}

	first, err := preReadOpenHead(addr, http.MethodPost, "/API/V1/mcp", "Bearer "+pat, "application/json", 50<<20)
	if err != nil {
		t.Fatalf("open upper-prefix valid PAT MCP head: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	res, err = preReadDoRawHead(addr, http.MethodPost, "/API/V1/mcp", "Bearer "+pat, "application/json", 50<<20, false, nil)
	if err != nil {
		_ = first.Close()
		t.Fatalf("second upper-prefix valid PAT MCP head: %v", err)
	}
	if res.status != http.StatusTooManyRequests || res.elapsed > 2*time.Second ||
		!preReadMCPEnvelope(res.body, http.StatusTooManyRequests, "Too many large requests in progress") {
		_ = first.Close()
		t.Fatalf("upper-prefix valid PAT admission denial = %d in %v body=%s", res.status, res.elapsed, res.body)
	}
	_ = first.Close()
}

func TestPreReadAdmissionPerSubjectFairnessAcrossUsers(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	tokenA, _ := syncRegister(t, env.app, "pre-read-fair-a@example.com", "app")
	tokenB, _ := syncRegister(t, env.app, "pre-read-fair-b@example.com", "app")

	held, err := preReadOpenHead(addr, http.MethodPost, "/api/v1/admin/backups/upload-snapshot",
		"Bearer "+tokenA, "application/json", 2<<20)
	if err != nil {
		t.Fatalf("open user A header-only snapshot upload: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/admin/backups/upload-snapshot",
		"Bearer "+tokenA, "application/json", 2<<20, false, nil)
	if err != nil {
		_ = held.Close()
		t.Fatalf("same-user second header-only snapshot upload: %v", err)
	}
	if res.status != http.StatusTooManyRequests || res.elapsed > 2*time.Second ||
		!preReadErrorBody(res.body, "Too many large requests in progress") {
		_ = held.Close()
		t.Fatalf("same-user second header-only snapshot upload = %d in %v body=%s, want fast 429",
			res.status, res.elapsed, res.body)
	}

	body := bytes.Repeat([]byte("x"), 2<<20)
	status, raw := preReadPostBody(t, addr, "/api/v1/admin/backups/upload-snapshot", tokenB, body)
	if status != http.StatusUnprocessableEntity {
		_ = held.Close()
		t.Fatalf("user B large invalid snapshot while user A holds lease = %d %.200s, want 422", status, raw)
	}
	_ = held.Close()
}

func TestPreReadAllowsFourConcurrentAppAttachmentUploadsSameUser(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	token, _, _ := env.register("pre-read-four-uploads@example.com", "app")
	status, _, raw := env.send(token, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": "PRE4", "ledger_name": "Pre Read Four", "currency": "CNY",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}

	const uploads = 4
	const payloadSize = 2 << 20
	type uploadSpec struct {
		contentType string
		body        []byte
	}
	specs := make([]uploadSpec, uploads)
	for i := range specs {
		data := bytes.Repeat([]byte{byte('A' + i)}, payloadSize)
		contentType, body := preReadMultipartBody(t, "PRE4", fmt.Sprintf("large-%d.bin", i), data)
		if len(body) <= 1<<20 {
			t.Fatalf("multipart body %d = %d bytes, want >1MiB", i, len(body))
		}
		specs[i] = uploadSpec{contentType: contentType, body: body}
	}

	type uploadResult struct {
		index  int
		status int
		body   []byte
		err    error
	}
	results := make(chan uploadResult, uploads)
	start := make(chan struct{})
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 60 * time.Second}
	for i, spec := range specs {
		wg.Add(1)
		go func(index int, spec uploadSpec) {
			defer wg.Done()
			<-start
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost,
				"http://"+addr+"/api/v1/attachments/upload", bytes.NewReader(spec.body))
			if reqErr != nil {
				results <- uploadResult{index: index, err: reqErr}
				return
			}
			req.Header.Set("Content-Type", spec.contentType)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, respErr := client.Do(req)
			if respErr != nil {
				results <- uploadResult{index: index, err: respErr}
				return
			}
			respBody, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			results <- uploadResult{index: index, status: resp.StatusCode, body: respBody, err: readErr}
		}(i, spec)
	}
	close(start)
	wg.Wait()
	close(results)

	for result := range results {
		if result.err != nil {
			t.Errorf("upload %d: %v", result.index, result.err)
			continue
		}
		if result.status != http.StatusOK {
			t.Errorf("upload %d = %d %.200s, want 200", result.index, result.status, result.body)
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(result.body, &doc); err != nil {
			t.Errorf("upload %d response: %v (%.200s)", result.index, err, result.body)
			continue
		}
		if size, _ := doc["size"].(float64); int(size) != payloadSize {
			t.Errorf("upload %d size = %v, want %d", result.index, doc["size"], payloadSize)
		}
		if fileID, _ := doc["file_id"].(string); fileID == "" {
			t.Errorf("upload %d missing file_id: %.200s", result.index, result.body)
		}
	}
}

func TestPreReadAllowsFourConcurrentSameUserSyncPushes(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	token, deviceID := syncRegister(t, env.app, "pre-read-four-push@example.com", "app")

	const pushes = 4
	type pushResult struct {
		index  int
		status int
		body   []byte
		err    error
	}
	results := make(chan pushResult, pushes)
	start := make(chan struct{})
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 60 * time.Second}
	for i := 0; i < pushes; i++ {
		body, err := json.Marshal(map[string]any{
			"device_id": deviceID,
			"changes":   []any{},
			"padding":   strings.Repeat("x", 2<<20),
		})
		if err != nil {
			t.Fatalf("marshal push %d: %v", i, err)
		}
		if len(body) <= 1<<20 {
			t.Fatalf("push %d body = %d bytes, want >1MiB", i, len(body))
		}
		wg.Add(1)
		go func(index int, body []byte) {
			defer wg.Done()
			<-start
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost,
				"http://"+addr+"/api/v1/sync/push", bytes.NewReader(body))
			if reqErr != nil {
				results <- pushResult{index: index, err: reqErr}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, respErr := client.Do(req)
			if respErr != nil {
				results <- pushResult{index: index, err: respErr}
				return
			}
			respBody, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			results <- pushResult{index: index, status: resp.StatusCode, body: respBody, err: readErr}
		}(i, body)
	}
	close(start)
	wg.Wait()
	close(results)

	for result := range results {
		if result.err != nil {
			t.Errorf("push %d: %v", result.index, result.err)
			continue
		}
		if result.status != http.StatusOK {
			t.Errorf("push %d = %d %.200s, want 200", result.index, result.status, result.body)
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(result.body, &doc); err != nil {
			t.Errorf("push %d response: %v (%.200s)", result.index, err, result.body)
			continue
		}
		if accepted, _ := doc["accepted"].(float64); accepted != 0 {
			t.Errorf("push %d accepted = %v, want 0", result.index, doc["accepted"])
		}
	}
}

func TestPreReadMCPSubjectQuotaIsOne(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	addr := startPreReadListener(t, env.app)
	userToken, _, _ := env.register("pre-read-mcp-quota@example.com", "web")
	status, patResp, raw := env.send(userToken, http.MethodPost, "/api/v1/profile/pats", map[string]any{
		"name": "pre-read-mcp-quota-pat", "scopes": []string{"mcp:read"},
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create PAT = %d %s", status, raw)
	}
	pat, _ := patResp["token"].(string)
	if pat == "" {
		t.Fatalf("create PAT missing token: %s", raw)
	}

	held, err := preReadOpenHead(addr, http.MethodPost, "/api/v1/mcp", "Bearer "+pat, "application/json", 2<<20)
	if err != nil {
		t.Fatalf("open MCP head: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	res, err := preReadDoRawHead(addr, http.MethodPost, "/api/v1/mcp", "Bearer "+pat, "application/json", 2<<20, false, nil)
	if err != nil {
		_ = held.Close()
		t.Fatalf("second same-PAT MCP head: %v", err)
	}
	if res.status != http.StatusTooManyRequests || res.elapsed > 2*time.Second ||
		!preReadMCPEnvelope(res.body, http.StatusTooManyRequests, "Too many large requests in progress") {
		_ = held.Close()
		t.Fatalf("second same-PAT MCP head = %d in %v body=%s, want fast 429", res.status, res.elapsed, res.body)
	}
	_ = held.Close()
}
