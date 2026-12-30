package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func assertMCPErrorEnvelope(t *testing.T, resp rawResponse, wantStatus int, wantMessage string) {
	t.Helper()
	if resp.status != wantStatus {
		t.Fatalf("status = %d want %d body=%s", resp.status, wantStatus, resp.text())
	}
	if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q want application/json", ct)
	}
	doc := resp.json(t)
	if len(doc) != 1 {
		t.Fatalf("envelope top-level keys = %v want only error (no detail/request_id)", doc)
	}
	errObj, ok := doc["error"].(map[string]any)
	if !ok || len(errObj) != 2 {
		t.Fatalf("error object = %#v want {code,message}", doc["error"])
	}
	if errObj["code"] != float64(wantStatus) {
		t.Fatalf("error.code = %v want %d", errObj["code"], wantStatus)
	}
	if errObj["message"] != wantMessage {
		t.Fatalf("error.message = %q want %q", errObj["message"], wantMessage)
	}
	if strings.Contains(resp.text(), `"detail"`) || strings.Contains(resp.text(), `"request_id"`) {
		t.Fatalf("MCP envelope leaked REST error fields: %s", resp.text())
	}
}

// TestPATMatrixAndEnvelope 覆盖上游 auth.py 的全部失败分支 + 错误信封 + last_used 刷新。
func TestPATMatrixAndEnvelope(t *testing.T) {
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Authenticator = nil // 使用真实 store 认证
		opts.Clock = func() time.Time { return now }
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()

	// 无 Authorization / 畸形 / 空 Bearer。
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "", rpcRequest(1, "ping", nil), nil),
		http.StatusUnauthorized, "Missing Authorization header")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "", rpcRequest(1, "ping", nil),
		map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}), http.StatusUnauthorized, "Missing Authorization header")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "", rpcRequest(1, "ping", nil),
		map[string]string{"Authorization": "Bearer    "}), http.StatusUnauthorized, "Missing Authorization header")
	// 非 PAT（JWT 形态）→ 403 专属文案，不进入协议处理。
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1MSJ9.sig",
		rpcRequest(1, "ping", nil), nil), http.StatusForbidden, "MCP endpoint requires a PAT")
	// 无效 / 撤销 / 过期 / 用户禁用。
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "bcmcp_unknown_token", rpcRequest(1, "ping", nil), nil),
		http.StatusUnauthorized, "Invalid token")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRevoked, rpcRequest(1, "ping", nil), nil),
		http.StatusUnauthorized, "Token revoked")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATExpired, rpcRequest(1, "ping", nil), nil),
		http.StatusUnauthorized, "Token expired")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATDisabled, rpcRequest(1, "ping", nil), nil),
		http.StatusForbidden, "User disabled")

	// GET / DELETE 也先过鉴权（失败不进入传输层）。
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodGet, "/mcp", "", nil, nil),
		http.StatusUnauthorized, "Missing Authorization header")
	assertMCPErrorEnvelope(t, doRaw(t, client, srv.URL, http.MethodDelete, "/mcp", "", nil, nil),
		http.StatusUnauthorized, "Missing Authorization header")

	// 通过：每次请求刷新 last_used_at / last_used_ip。
	resp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(2, "ping", nil), nil)
	if resp.status != http.StatusOK {
		t.Fatalf("valid PAT ping status = %d body=%s", resp.status, resp.text())
	}
	var lastUsedAt, lastUsedIP *string
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT last_used_at, last_used_ip FROM personal_access_tokens WHERE id='p-read'`).
		Scan(&lastUsedAt, &lastUsedIP); err != nil {
		t.Fatal(err)
	}
	if lastUsedAt == nil || *lastUsedAt != store.FormatTime(now) {
		t.Fatalf("last_used_at = %v want %s", lastUsedAt, store.FormatTime(now))
	}
	if lastUsedIP == nil || *lastUsedIP != "127.0.0.1" {
		t.Fatalf("last_used_ip = %v want 127.0.0.1", lastUsedIP)
	}
	// 小写 bearer 前缀同样接受。
	resp = doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "", rpcRequest(3, "ping", nil),
		map[string]string{"Authorization": "bearer " + testPATRead})
	if resp.status != http.StatusOK {
		t.Fatalf("lowercase bearer status = %d body=%s", resp.status, resp.text())
	}

	// scopes_json 损坏按空集处理：鉴权通过但 tool scope 校验失败。
	if _, err := env.st.DB().ExecContext(context.Background(), `UPDATE personal_access_tokens SET scopes_json='{broken' WHERE id='p-read'`); err != nil {
		t.Fatal(err)
	}
	callResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(4, "tools/call", map[string]any{
		"name": "list_ledgers", "arguments": map[string]any{},
	}), nil)
	if callResp.status != http.StatusOK {
		t.Fatalf("broken scopes call status = %d body=%s", callResp.status, callResp.text())
	}
	doc := callResp.json(t)
	result, _ := doc["result"].(map[string]any)
	if result["isError"] != true || !strings.Contains(callResp.text(), "PAT missing required scope: mcp:read") {
		t.Fatalf("broken scopes should fail scope check: %s", callResp.text())
	}
}

func TestPATAuthInjectedTouchAndGenericError(t *testing.T) {
	var mu sync.Mutex
	touched := 0
	authn := newFakeAuthenticator()
	authn.errs = map[string]error{"bcmcp_boom": errors.New("boom")}
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Authenticator = authn
		opts.TouchPAT = func(_ context.Context, a *AuthContext) error {
			mu.Lock()
			touched++
			mu.Unlock()
			if a.ClientIP == "" || a.PATID == "" {
				t.Errorf("touch got incomplete auth: %+v", a)
			}
			return errors.New("touch failed but should not block")
		}
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	resp := doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(1, "ping", nil), nil)
	if resp.status != http.StatusOK {
		t.Fatalf("touch error must not block request: %d %s", resp.status, resp.text())
	}
	mu.Lock()
	if touched != 1 {
		t.Fatalf("touch calls = %d want 1", touched)
	}
	mu.Unlock()
	// 非 AuthError 的认证失败映射为 500 MCP 信封。
	assertMCPErrorEnvelope(t, doRaw(t, srv.Client(), srv.URL, http.MethodPost, "/mcp", "bcmcp_boom", rpcRequest(2, "ping", nil), nil),
		http.StatusInternalServerError, "Internal server error")
}
