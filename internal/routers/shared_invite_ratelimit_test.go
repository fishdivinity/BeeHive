package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
)

// sharedInviteRequest 走完整 Fiber 栈，并允许指定直连对端 IP（对齐上游 request.client.host）。
func sharedInviteRequest(
	t *testing.T, env *sharedTestEnv, token, remoteIP, method, path string,
) (int, http.Header, map[string]any, []byte) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	req.RemoteAddr = remoteIP + ":43210"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var parsed map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, resp.Header, parsed, raw
}

func sharedInviteWantError(t *testing.T, status int, headers http.Header, body map[string]any, raw []byte, wantStatus int, wantDetail, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d want %d body=%s", status, wantStatus, raw)
	}
	if got, _ := body["detail"].(string); got != wantDetail {
		t.Fatalf("detail = %q want %q body=%s", got, wantDetail, raw)
	}
	errObj, _ := body["error"].(map[string]any)
	if got, _ := errObj["code"].(string); got != wantCode {
		t.Fatalf("error.code = %q want %q body=%s", got, wantCode, raw)
	}
	if headers.Get("Retry-After") == "" {
		t.Fatalf("missing Retry-After header; headers=%v", headers)
	}
	if _, err := strconv.Atoi(headers.Get("Retry-After")); err != nil {
		t.Fatalf("Retry-After not integer: %q", headers.Get("Retry-After"))
	}
}

func TestSharedInviteBruteForceLockoutSharedAndInviteUnconsumed(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("owner-lock@test.local", "web")
	env.createLedger(ownerToken, "lock-ledger", "Lock", "CNY", 1)
	validCode := env.createInvite(ownerToken, "lock-ledger", map[string]any{})
	attackerToken, _ := env.register("attacker-lock@test.local", "web")
	legitToken, _ := env.register("legit-lock@test.local", "web")

	badCodes := []string{"---", "AB", "000000", "IIIIII", "1234567", "O0I1O0", "AAAAAA", "BBBBBB", "CCCCCC", "DDDDDD"}
	for i, c := range badCodes {
		if c == validCode {
			badCodes[i] = "MMMMMM"
		}
	}
	attackerIP := "198.51.100.10"
	for i, bad := range badCodes {
		endpoint := "accept"
		if i%2 == 0 {
			endpoint = "preview"
		}
		status, _, body, raw := sharedInviteRequest(t, env, attackerToken, attackerIP,
			http.MethodPost, "/api/v1/invites/"+bad+"/"+endpoint)
		if status != http.StatusNotFound {
			t.Fatalf("bad code %d (%q) status = %d body=%s", i, bad, status, raw)
		}
		if got, _ := body["detail"].(string); got != "Invalid or expired invite" {
			t.Fatalf("bad code %d detail = %q", i, got)
		}
	}

	// 第 11 次即使换一个 IP 且提交有效码，也按 user_id 命中 900s 锁定。
	status, headers, body, raw := sharedInviteRequest(t, env, attackerToken, "203.0.113.88",
		http.MethodPost, "/api/v1/invites/"+validCode+"/accept")
	wantLockout := "Too many failed invite attempts. Please try again later."
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests, wantLockout, "RATE_LIMITED")
	if headers.Get("Retry-After") != "900" {
		t.Fatalf("Retry-After = %q want 900", headers.Get("Retry-After"))
	}
	status, headers, body, raw = sharedInviteRequest(t, env, attackerToken, "203.0.113.89",
		http.MethodPost, "/api/v1/invites/"+validCode+"/preview")
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests, wantLockout, "RATE_LIMITED")

	// 有效邀请未被锁定者消费：另一用户可以正常 preview + accept。
	status, _, body, raw = sharedInviteRequest(t, env, legitToken, "198.51.100.11",
		http.MethodPost, "/api/v1/invites/"+validCode+"/preview")
	if status != http.StatusOK {
		t.Fatalf("legit preview status = %d body=%s", status, raw)
	}
	if body["ledger_external_id"] != "lock-ledger" {
		t.Fatalf("legit preview ledger = %v", body["ledger_external_id"])
	}
	status, _, body, raw = sharedInviteRequest(t, env, legitToken, "198.51.100.11",
		http.MethodPost, "/api/v1/invites/"+validCode+"/accept")
	if status != http.StatusOK {
		t.Fatalf("legit accept status = %d body=%s", status, raw)
	}
	if body["role"] != "editor" || body["member_count"] != float64(2) {
		t.Fatalf("legit accept body = %s", raw)
	}
}

func TestSharedInviteRequestRateLimitWindowAndRecovery(t *testing.T) {
	env := newSharedTestEnv(t, func(c *config.Config) {
		c.InviteRateLimitWindowSeconds = 60
		c.InviteRateLimitMaxRequests = 2
		c.InviteIPRateLimitMaxRequests = 100
	})
	ownerToken, _ := env.register("owner-win@test.local", "web")
	env.createLedger(ownerToken, "window-ledger", "Window", "CNY", 1)
	validCode := env.createInvite(ownerToken, "window-ledger", map[string]any{})
	viewerToken, _ := env.register("viewer-win@test.local", "web")

	for i := range 2 {
		status, _, _, raw := sharedInviteRequest(t, env, viewerToken, "198.51.100.20",
			http.MethodPost, "/api/v1/invites/"+validCode+"/preview")
		if status != http.StatusOK {
			t.Fatalf("preview %d status = %d body=%s", i, status, raw)
		}
	}
	wantRate := "Too many invite requests. Please try again later."
	status, headers, body, raw := sharedInviteRequest(t, env, viewerToken, "198.51.100.20",
		http.MethodPost, "/api/v1/invites/"+validCode+"/preview")
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests, wantRate, "RATE_LIMITED")
	// preview 与 accept 共享同一请求窗口。
	status, headers, body, raw = sharedInviteRequest(t, env, viewerToken, "198.51.100.20",
		http.MethodPost, "/api/v1/invites/"+validCode+"/accept")
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests, wantRate, "RATE_LIMITED")

	env.advance(60 * time.Second)
	status, _, body, raw = sharedInviteRequest(t, env, viewerToken, "198.51.100.20",
		http.MethodPost, "/api/v1/invites/"+validCode+"/accept")
	if status != http.StatusOK {
		t.Fatalf("accept after window status = %d body=%s", status, raw)
	}
	if body["role"] != "editor" || body["member_count"] != float64(2) {
		t.Fatalf("accept after window body = %s", raw)
	}
}

func TestSharedInviteSuccessDoesNotResetFailureCounter(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("victim-owner@test.local", "web")
	env.createLedger(ownerToken, "victim-ledger", "Victim", "CNY", 1)
	victimCode := env.createInvite(ownerToken, "victim-ledger", map[string]any{})
	accompliceToken, _ := env.register("accomplice@test.local", "web")
	env.createLedger(accompliceToken, "dummy-ledger", "Dummy", "CNY", 1)
	dummyCode := env.createInvite(accompliceToken, "dummy-ledger", map[string]any{})
	attackerToken, _ := env.register("attacker-bypass@test.local", "web")
	legitToken, _ := env.register("legit-bypass@test.local", "web")

	attackerIP := "198.51.100.30"
	badCode := "ZZZZZZ"
	if badCode == victimCode || badCode == dummyCode {
		badCode = "YYYYYY"
	}
	for i := range 9 {
		status, _, _, raw := sharedInviteRequest(t, env, attackerToken, attackerIP,
			http.MethodPost, "/api/v1/invites/"+badCode+"/accept")
		if status != http.StatusNotFound {
			t.Fatalf("failure %d status = %d body=%s", i, status, raw)
		}
	}
	status, _, _, raw := sharedInviteRequest(t, env, attackerToken, attackerIP,
		http.MethodPost, "/api/v1/invites/"+dummyCode+"/accept")
	if status != http.StatusOK {
		t.Fatalf("dummy accept status = %d body=%s", status, raw)
	}

	env.advance(61 * time.Second)
	status, _, _, raw = sharedInviteRequest(t, env, attackerToken, attackerIP,
		http.MethodPost, "/api/v1/invites/"+badCode+"/accept")
	if status != http.StatusNotFound {
		t.Fatalf("10th failure status = %d body=%s", status, raw)
	}
	wantLockout := "Too many failed invite attempts. Please try again later."
	status, headers, body, raw := sharedInviteRequest(t, env, attackerToken, attackerIP,
		http.MethodPost, "/api/v1/invites/"+victimCode+"/accept")
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests, wantLockout, "RATE_LIMITED")
	if headers.Get("Retry-After") != "900" {
		t.Fatalf("Retry-After = %q want 900", headers.Get("Retry-After"))
	}

	status, _, _, raw = sharedInviteRequest(t, env, legitToken, "198.51.100.31",
		http.MethodPost, "/api/v1/invites/"+victimCode+"/accept")
	if status != http.StatusOK {
		t.Fatalf("victim invite should stay unconsumed, legit accept = %d body=%s", status, raw)
	}
}

func TestSharedInviteIPLockoutAcrossAccounts(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("owner-ip@test.local", "web")
	env.createLedger(ownerToken, "ipcap-ledger", "IPCap", "CNY", 1)
	validCode := env.createInvite(ownerToken, "ipcap-ledger", map[string]any{})
	attackerIP := "203.0.113.50"
	badCode := "ZZZZZZ"
	if badCode == validCode {
		badCode = "YYYYYY"
	}
	for acct := range 3 {
		token, _ := env.register(fmt.Sprintf("bot-%d@test.local", acct), "web")
		for i := range 10 {
			status, _, _, raw := sharedInviteRequest(t, env, token, attackerIP,
				http.MethodPost, "/api/v1/invites/"+badCode+"/accept")
			if status != http.StatusNotFound {
				t.Fatalf("bot %d failure %d status = %d body=%s", acct, i, status, raw)
			}
		}
	}
	freshToken, _ := env.register("fresh-4th@test.local", "web")
	status, headers, body, raw := sharedInviteRequest(t, env, freshToken, attackerIP,
		http.MethodPost, "/api/v1/invites/"+validCode+"/accept")
	// app.Test 的连接对端 IP 固定，无法在同一测试 app 内切换；这里验证全新账号
	// （自身无失败计数）被 IP 维度锁定。按 IP 切换后恢复见 ledger 包单测。
	sharedInviteWantError(t, status, headers, body, raw, http.StatusTooManyRequests,
		"Too many failed invite attempts. Please try again later.", "RATE_LIMITED")
}
