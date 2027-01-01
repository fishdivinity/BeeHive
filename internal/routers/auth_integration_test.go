package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

type authTestEnv struct {
	app   *fiber.App
	auth  *Auth
	store *store.Store
	now   func() time.Time
}

func newAuthTestEnv(t *testing.T, mutate func(*config.Config), opts func(*AuthOptions)) *authTestEnv {
	t.Helper()
	return newAuthTestEnvImpl(t, mutate, opts, false)
}

// newProxyAuthTestEnv 用 X-Forwarded-For 模拟不同客户端 IP。app.Test 的连接对端固定为
// 0.0.0.0，无法走生产只信任回环的配置，因此这里单独信任该对端并校验 IP；
// 生产配置的 client IP 行为由 client_ip_test.go 覆盖。
func newProxyAuthTestEnv(t *testing.T, mutate func(*config.Config), opts func(*AuthOptions)) *authTestEnv {
	t.Helper()
	return newAuthTestEnvImpl(t, mutate, opts, true)
}

func newAuthTestEnvImpl(t *testing.T, mutate func(*config.Config), opts func(*AuthOptions), trustForwardedFor bool) *authTestEnv {
	t.Helper()
	cfg := &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "development",
		APIPrefix:                 "/api/v1",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:              "HS256",
		AccessTokenExpireMinutes:  60,
		RefreshTokenExpireDays:    30,
		RateLimitWindowSeconds:    60,
		RateLimitMaxRequests:      30,
		AllowAppRWScopes:          true,
		RegistrationEnabled:       true,
		TOTPIssuerName:            "BeeCount",
		AIPrivateNetworkAllowlist: "127.0.0.1/32,::1/128",
	}
	if mutate != nil {
		mutate(cfg)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "beehive.db"))
	if err != nil {
		t.Fatalf("打开存储：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	current := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return current }
	authOpts := AuthOptions{Now: now}
	if opts != nil {
		opts(&authOpts)
	}
	authSvc, err := NewAuth(cfg, st, authOpts)
	if err != nil {
		t.Fatalf("NewAuth：%v", err)
	}
	probes := Probes{Config: cfg, VersionPolicy: VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}}
	var app *fiber.App
	if !trustForwardedFor {
		app, _, err = Build(Options{Config: cfg, Auth: authSvc, Probes: probes})
		if err != nil {
			t.Fatalf("Build：%v", err)
		}
	} else {
		app = fiber.New(fiber.Config{
			AppName:            cfg.AppName,
			ErrorHandler:       httpx.ErrorHandler,
			ProxyHeader:        "X-Forwarded-For",
			TrustProxy:         true,
			EnableIPValidation: true,
			TrustProxyConfig: fiber.TrustProxyConfig{
				Proxies: []string{"0.0.0.0"},
			},
		})
		httpx.Install(app, httpx.Deps{})
		registrar, regErr := NewRegistrar(app, cfg.APIPrefixOrDefault(), false)
		if regErr != nil {
			t.Fatalf("NewRegistrar：%v", regErr)
		}
		registrar.MustHandle("GET /healthz", probes.Healthz)
		registrar.MustHandle("GET /ready", probes.ReadyHandler)
		registrar.MustHandle("GET /metrics", probes.MetricsText)
		registrar.MustHandle("GET /api/v1/version", probes.VersionHandler)
		registrar.MustHandle("GET /api/v1/web-config", probes.WebConfig)
		registrar.MustHandle("GET /.well-known/oauth-protected-resource", probes.OAuthProtectedResource)
		registrar.MustHandle("GET /.well-known/oauth-protected-resource/{path:path}", probes.OAuthProtectedResource)
		if regErr := authSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册认证端点：%v", regErr)
		}
		syncSvc, syncErr := NewSync(authSvc, nil)
		if syncErr != nil {
			t.Fatalf("NewSync：%v", syncErr)
		}
		if regErr := syncSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册同步端点：%v", regErr)
		}
		readRouter, readErr := NewRead(authSvc, read.New(st))
		if readErr != nil {
			t.Fatalf("NewRead：%v", readErr)
		}
		if regErr := readRouter.Register(registrar); regErr != nil {
			t.Fatalf("注册读路径端点：%v", regErr)
		}
		writeSvc, writeErr := NewWrite(authSvc, nil)
		if writeErr != nil {
			t.Fatalf("NewWrite：%v", writeErr)
		}
		if regErr := writeSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册写路径端点：%v", regErr)
		}
		sharedSvc, sharedErr := NewShared(authSvc, nil)
		if sharedErr != nil {
			t.Fatalf("NewShared：%v", sharedErr)
		}
		if regErr := sharedSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册共享账本端点：%v", regErr)
		}
		attachmentsSvc, attErr := NewAttachments(authSvc, nil, cfg)
		if attErr != nil {
			t.Fatalf("NewAttachments：%v", attErr)
		}
		if regErr := attachmentsSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册附件端点：%v", regErr)
		}
		aiSvc := NewAIService(authSvc, cfg, nil, writeSvc.ImageCache(), nil)
		aiRouter, aiErr := NewAI(authSvc, nil, aiSvc)
		if aiErr != nil {
			t.Fatalf("NewAI：%v", aiErr)
		}
		if regErr := aiRouter.Register(registrar); regErr != nil {
			t.Fatalf("注册 AI 端点：%v", regErr)
		}
		importSvc, impErr := NewImport(authSvc, nil, writeSvc.engine)
		if impErr != nil {
			t.Fatalf("NewImport：%v", impErr)
		}
		if regErr := importSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册导入端点：%v", regErr)
		}
		profileSvc, profErr := NewProfile(authSvc, nil, cfg)
		if profErr != nil {
			t.Fatalf("NewProfile：%v", profErr)
		}
		if regErr := profileSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册资料端点：%v", regErr)
		}
		registerNotificationsForTest(t, authSvc, registrar, nil)
		adminSvc, adminErr := NewAdmin(authSvc, nil)
		if adminErr != nil {
			t.Fatalf("NewAdmin：%v", adminErr)
		}
		if regErr := adminSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册管理端点：%v", regErr)
		}
		mcpSvc, mcpErr := NewMCP(MCPDeps{Auth: authSvc, Config: cfg, WriteEngine: writeSvc.engine, Read: read.New(st), Attachments: attachmentsSvc.svc, AI: aiSvc})
		if mcpErr != nil {
			t.Fatalf("NewMCP：%v", mcpErr)
		}
		if regErr := mcpSvc.Register(registrar); regErr != nil {
			t.Fatalf("注册 MCP 端点：%v", regErr)
		}
		if regErr := registrar.Finish(); regErr != nil {
			t.Fatalf("路由自检：%v", regErr)
		}
		if regErr := registrar.RegisterNotFound(func(c fiber.Ctx) error {
			return httpx.NewError(http.StatusNotFound, "Not Found")
		}); regErr != nil {
			t.Fatalf("注册 404：%v", regErr)
		}
	}
	return &authTestEnv{app: app, auth: authSvc, store: st, now: now}
}

func authRequest(t *testing.T, app *fiber.App, method, path string, body any, headers map[string]string) (int, map[string]any, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求：%v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s：%v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体：%v", err)
	}
	var parsed map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, raw
}

func authRequestFromRemote(t *testing.T, app *fiber.App, remoteIP, method, path string, body any, headers map[string]string) (int, map[string]any, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求：%v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	req.RemoteAddr = remoteIP + ":1234"
	req.Header.Set("X-Forwarded-For", remoteIP)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s：%v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体：%v", err)
	}
	var parsed map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, raw
}

func authRequestNoFatal(app *fiber.App, method, path string, body any, headers map[string]string) (int, map[string]any, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	var parsed map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, raw, nil
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func registerUser(t *testing.T, app *fiber.App, email, clientType string) map[string]any {
	t.Helper()
	body := map[string]any{
		"email": email, "password": "pw123456", "client_type": clientType,
		"device_name": "dev-" + clientType, "platform": clientType, "app_version": "4.1.0",
	}
	status, parsed, raw := authRequest(t, app, http.MethodPost, "/api/v1/auth/register", body, nil)
	if status != http.StatusOK {
		t.Fatalf("注册 %s 状态 %d：%s", email, status, raw)
	}
	return parsed
}

func TestAuthRegisterLoginRefreshLogoutContract(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	registered := registerUser(t, env.app, " User@Example.com ", "web")
	if registered["access_token"] == "" || registered["refresh_token"] == "" {
		t.Fatalf("注册缺少 token：%v", registered)
	}
	user := registered["user"].(map[string]any)
	if user["email"] != "user@example.com" || user["is_admin"] != false {
		t.Fatalf("用户字段不对：%v", user)
	}
	scopes := registered["scopes"].([]any)
	if len(scopes) != 3 || scopes[0] != "web_read" || scopes[1] != "web_write" || scopes[2] != "ops_write" {
		t.Fatalf("web scopes = %v", scopes)
	}
	if registered["expires_in"].(float64) != 3600 {
		t.Fatalf("expires_in = %v", registered["expires_in"])
	}

	// 重复邮箱 -> 409 AUTH_EMAIL_EXISTS
	status, parsed, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "user@example.com", "password": "pw123456"}, nil)
	if status != http.StatusConflict || parsed["error"].(map[string]any)["code"] != "AUTH_EMAIL_EXISTS" {
		t.Fatalf("重复邮箱 = %d %v", status, parsed)
	}
	// 注册关闭
	envClosed := newAuthTestEnv(t, func(c *config.Config) { c.RegistrationEnabled = false }, nil)
	status, parsed, _ = authRequest(t, envClosed.app, http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "x@example.com", "password": "pw123456"}, nil)
	if status != http.StatusForbidden || parsed["detail"] != "Registration disabled" {
		t.Fatalf("注册关闭 = %d %v", status, parsed)
	}
	// 非法邮箱与短密码 -> 422 VALIDATION_ERROR
	for _, body := range []map[string]any{
		{"email": "not-an-email", "password": "pw123456"},
		{"email": "a@b", "password": "pw123456"},
		{"email": "ok@example.com", "password": "12345"},
	} {
		status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/register", body, nil)
		if status != http.StatusUnprocessableEntity || parsed["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
			t.Fatalf("校验失败 = %d %v", status, parsed)
		}
	}

	// 登录错误凭据 -> 401 AUTH_INVALID_CREDENTIALS
	status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "user@example.com", "password": "wrong"}, nil)
	if status != http.StatusUnauthorized || parsed["error"].(map[string]any)["code"] != "AUTH_INVALID_CREDENTIALS" {
		t.Fatalf("错密码 = %d %v", status, parsed)
	}
	status, login, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "USER@example.com", "password": "pw123456", "client_type": "web"}, nil)
	if status != http.StatusOK || login["requires_2fa"] != false || login["access_token"] == "" {
		t.Fatalf("登录 = %d %v", status, login)
	}
	if _, ok := login["available_methods"].([]any); !ok || len(login["available_methods"].([]any)) != 0 {
		t.Fatalf("available_methods 应为 []：%v", login["available_methods"])
	}

	// refresh 轮换 + 旧 refresh 重放失败
	firstRefresh := login["refresh_token"].(string)
	status, refreshed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": firstRefresh}, nil)
	if status != http.StatusOK || refreshed["refresh_token"] == firstRefresh {
		t.Fatalf("refresh = %d %s", status, raw)
	}
	status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": firstRefresh}, nil)
	if status != http.StatusUnauthorized || parsed["error"].(map[string]any)["code"] != "AUTH_REFRESH_EXPIRED" {
		t.Fatalf("refresh 重放 = %d %v", status, parsed)
	}

	// logout 幂等，撤销后刷新令牌不可用
	newRefresh := refreshed["refresh_token"].(string)
	access := refreshed["access_token"].(string)
	for i := range 2 {
		status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/logout",
			map[string]any{"refresh_token": newRefresh}, bearer(access))
		if status != http.StatusOK || parsed["ok"] != true {
			t.Fatalf("logout #%d = %d %v", i, status, parsed)
		}
	}
	status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": newRefresh}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("登出后 refresh = %d %v", status, parsed)
	}
	// 未认证 logout -> 401
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/logout", map[string]any{}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("未认证 logout = %d", status)
	}
}

func TestTwoFactorFullLifecycleAndVerifyRateLimit(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "2fa@example.com", "web")
	access := reg["access_token"].(string)

	status, setup, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/setup", nil, bearer(access))
	if status != http.StatusOK || setup["expires_in"].(float64) != 300 || !strings.HasPrefix(setup["qr_code_uri"].(string), "otpauth://totp/") {
		t.Fatalf("2fa setup = %d %s", status, raw)
	}
	secret := setup["secret"].(string)
	code, err := security.GenerateTOTPCodeAt(secret, env.now())
	if err != nil {
		t.Fatal(err)
	}
	status, confirm, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/confirm",
		map[string]any{"code": code}, bearer(access))
	if status != http.StatusOK || confirm["enabled"] != true || len(confirm["recovery_codes"].([]any)) != 10 {
		t.Fatalf("2fa confirm = %d %v", status, confirm)
	}
	recovery := confirm["recovery_codes"].([]any)[0].(string)

	status, stBody, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/auth/2fa/status", nil, bearer(access))
	if status != http.StatusOK || stBody["enabled"] != true || !strings.HasSuffix(stBody["enabled_at"].(string), "+00:00") {
		t.Fatalf("2fa status = %d %v", status, stBody)
	}
	// 已启用再 setup -> 409
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/setup", nil, bearer(access))
	if status != http.StatusConflict {
		t.Fatalf("已启用 setup = %d", status)
	}

	// 登录仅返回 challenge，不发真 token
	status, login, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "2fa@example.com", "password": "pw123456", "client_type": "web"}, nil)
	if status != http.StatusOK || login["requires_2fa"] != true || login["access_token"] != nil {
		t.Fatalf("2FA 登录 = %d %s", status, raw)
	}
	challenge := login["challenge_token"].(string)

	// verify TOTP 成功
	status, okBody, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge, "method": "totp", "code": code, "client_type": "web"}, nil)
	if status != http.StatusOK || okBody["requires_2fa"] != false || okBody["access_token"] == nil {
		t.Fatalf("2FA verify totp = %d %s", status, raw)
	}

	// 新 challenge 用 recovery code：一次成功，第二次 401
	_, login2, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "2fa@example.com", "password": "pw123456"}, nil)
	challenge2 := login2["challenge_token"].(string)
	status, okBody, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge2, "method": "recovery_code", "code": recovery}, nil)
	if status != http.StatusOK || okBody["access_token"] == nil {
		t.Fatalf("2FA verify recovery = %d %s", status, raw)
	}
	_, login3, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "2fa@example.com", "password": "pw123456"}, nil)
	challenge3 := login3["challenge_token"].(string)
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge3, "method": "recovery_code", "code": recovery}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("恢复码重放 = %d", status)
	}

	// 同一 challenge 5 次/分钟限流，第 6 次即使 code 合法也要 429
	_, login4, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "2fa@example.com", "password": "pw123456"}, nil)
	challengeRate := login4["challenge_token"].(string)
	for i := range 5 {
		status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
			map[string]any{"challenge_token": challengeRate, "method": "totp", "code": "000000"}, nil)
		if status != http.StatusUnauthorized {
			t.Fatalf("verify 失败 #%d = %d", i, status)
		}
	}
	status, limited, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challengeRate, "method": "totp", "code": code}, nil)
	if status != http.StatusTooManyRequests || !strings.Contains(limited["detail"].(string), "Too many 2FA") {
		t.Fatalf("verify 限流 = %d %v", status, limited)
	}

	// 重新生成恢复码并禁用 2FA
	status, regen, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/recovery-codes/regenerate",
		map[string]any{"code": code}, bearer(access))
	if status != http.StatusOK || len(regen["recovery_codes"].([]any)) != 10 {
		t.Fatalf("regenerate = %d %s", status, raw)
	}
	status, disabled, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/disable",
		map[string]any{"password": "pw123456", "code": code}, bearer(access))
	if status != http.StatusOK || disabled["disabled"] != true {
		t.Fatalf("disable = %d %v", status, disabled)
	}
	status, stBody, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/auth/2fa/status", nil, bearer(access))
	if status != http.StatusOK || stBody["enabled"] != false || stBody["enabled_at"] != nil {
		t.Fatalf("disable 后 status = %d %v", status, stBody)
	}
}

func TestDevicesScopeIsolationAndVersionGate(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	alice := registerUser(t, env.app, "alice@example.com", "app")
	bob := registerUser(t, env.app, "bob@example.com", "app")
	aliceToken := alice["access_token"].(string)
	bobToken := bob["access_token"].(string)
	aliceDevice := alice["device_id"].(string)

	status, _, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil, bearer(aliceToken))
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil || status != http.StatusOK || len(list) != 1 {
		t.Fatalf("app 设备列表 = %d %s", status, raw)
	}
	// 跨用户撤销 -> 404
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/devices/"+aliceDevice+"/revoke", nil, bearer(bobToken))
	if status != http.StatusNotFound {
		t.Fatalf("跨用户撤销设备 = %d", status)
	}
	// 自己的设备撤销成功，并撤销其 refresh token
	status, revoked, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/devices/"+aliceDevice+"/revoke", nil, bearer(aliceToken))
	if status != http.StatusOK || revoked["ok"] != true || revoked["device_id"] != aliceDevice {
		t.Fatalf("撤销设备 = %d %v", status, revoked)
	}
	status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": alice["refresh_token"]}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("设备撤销后 refresh = %d", status)
	}

	// ALLOW_APP_RW_SCOPES=false 时收窄为仅 ops_write
	envStrict := newAuthTestEnv(t, func(c *config.Config) { c.AllowAppRWScopes = false }, nil)
	appUser := registerUser(t, envStrict.app, "strict-app@example.com", "app")
	webUser := registerUser(t, envStrict.app, "strict-web@example.com", "web")
	status, _, _ = authRequest(t, envStrict.app, http.MethodGet, "/api/v1/devices", nil, bearer(appUser["access_token"].(string)))
	if status != http.StatusForbidden {
		t.Fatalf("strict app 设备 = %d", status)
	}
	status, _, _ = authRequest(t, envStrict.app, http.MethodGet, "/api/v1/devices", nil, bearer(webUser["access_token"].(string)))
	if status != http.StatusOK {
		t.Fatalf("strict web 设备 = %d", status)
	}

	// 版本门禁：低于 4.0.0 -> 426 APP_UPGRADE_REQUIRED；web 与会话端点不误拦
	oldUser := registerUser(t, env.app, "old@example.com", "app")
	oldAccess := oldUser["access_token"].(string)
	oldDevice := oldUser["device_id"].(string)
	headers := map[string]string{"Authorization": "Bearer " + oldAccess, "X-BeeCount-App-Version": "3.9.9"}
	status, upgrade, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil, headers)
	if status != http.StatusUpgradeRequired {
		t.Fatalf("低版本请求 = %d %v", status, upgrade)
	}
	errBody := upgrade["error"].(map[string]any)
	if errBody["code"] != "APP_UPGRADE_REQUIRED" || upgrade["code"] != "app_upgrade_required" ||
		upgrade["min_app_version"] != "4.0.0" || upgrade["client_app_version"] != "3.9.9" {
		t.Fatalf("426 信封 = %v", upgrade)
	}
	// 升级后成功且 devices.app_version 被刷新（通过 X-Device-ID）
	headers["X-BeeCount-App-Version"] = "4.0.1+410"
	headers["X-Device-ID"] = oldDevice
	status, _, raw = authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil, headers)
	if status != http.StatusOK {
		t.Fatalf("升级后请求 = %d %s", status, raw)
	}
	dev, err := env.store.DeviceByID(context.Background(), oldUser["user"].(map[string]any)["id"].(string), oldDevice)
	if err != nil || dev == nil || dev.AppVersion == nil || *dev.AppVersion != "4.0.1+410" {
		t.Fatalf("设备版本未刷新：%v %v", dev, err)
	}
	// 探针免鉴权免门禁，/version 带版本策略字段
	status, versionBody, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/version", nil, map[string]string{HeaderAppVersion: "1.0.0"})
	if status != http.StatusOK || versionBody["min_app_version"] != "4.0.0" || versionBody["version"] == "" {
		t.Fatalf("/version = %d %s", status, raw)
	}
	// web 客户端不受版本门禁影响
	webReg := registerUser(t, env.app, "web-old@example.com", "web")
	status, _, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/devices",
		nil, map[string]string{"Authorization": "Bearer " + webReg["access_token"].(string), HeaderAppVersion: "1.0.0"})
	if status != http.StatusOK {
		t.Fatalf("web 版本门禁误拦 = %d", status)
	}
}

func TestPATSafetyExclusivityAndLifecycle(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	alice := registerUser(t, env.app, "pat-a@example.com", "web")
	bob := registerUser(t, env.app, "pat-b@example.com", "web")
	aliceToken := alice["access_token"].(string)
	bobToken := bob["access_token"].(string)

	status, created, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "Claude", "scopes": []string{"mcp:read"}, "expires_in_days": 30}, bearer(aliceToken))
	if status != http.StatusCreated {
		t.Fatalf("创建 PAT = %d %s", status, raw)
	}
	plain := created["token"].(string)
	if !strings.HasPrefix(plain, "bcmcp_") || len(created["prefix"].(string)) != 14 {
		t.Fatalf("PAT 格式 = %v", created)
	}
	createdAt := created["created_at"].(string)
	expiresAt := created["expires_at"].(string)
	if !strings.HasSuffix(createdAt, "+00:00") || !strings.HasSuffix(expiresAt, "+00:00") {
		t.Fatalf("PAT 时间缺 +00:00：%v %v", createdAt, expiresAt)
	}
	patID := created["id"].(string)

	// 列表不返明文，且仅本人可见
	status, _, raw = authRequest(t, env.app, http.MethodGet, "/api/v1/profile/pats", nil, bearer(aliceToken))
	if status != http.StatusOK || strings.Contains(string(raw), plain) || strings.Contains(string(raw), `"token"`) {
		t.Fatalf("PAT 列表泄露明文或失败：%d %s", status, raw)
	}
	_, _, bobListRaw := authRequest(t, env.app, http.MethodGet, "/api/v1/profile/pats", nil, bearer(bobToken))
	if strings.Contains(string(bobListRaw), patID) {
		t.Fatalf("B 看到了 A 的 PAT：%s", bobListRaw)
	}
	// 永不过期
	status, noExp, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "Forever", "expires_in_days": nil}, bearer(aliceToken))
	if status != http.StatusCreated || noExp["expires_at"] != nil {
		t.Fatalf("永不过期 PAT = %d %v", status, noExp)
	}
	// 非法 scope / 空 scope -> 422；越界天数 -> 422
	for _, body := range []map[string]any{
		{"name": "bad", "scopes": []string{"app_write"}},
		{"name": "empty", "scopes": []string{}},
		{"name": "range", "expires_in_days": 0},
		{"name": "range2", "expires_in_days": 3651},
	} {
		status, _, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats", body, bearer(aliceToken))
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("PAT 校验 %v = %d", body, status)
		}
	}
	// 编辑仅 name/scopes；跨用户 404
	status, patched, raw := authRequest(t, env.app, http.MethodPatch, "/api/v1/profile/pats/"+patID,
		map[string]any{"name": "Renamed", "scopes": []string{"mcp:read", "mcp:write"}}, bearer(aliceToken))
	if status != http.StatusOK || patched["name"] != "Renamed" || len(patched["scopes"].([]any)) != 2 {
		t.Fatalf("编辑 PAT = %d %s", status, raw)
	}
	// 上游 pats.py:157,259 用 json.dumps(list(req.scopes)) 默认参数（", " / ": "、ensure_ascii=True）。
	var scopesStored string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT scopes_json FROM personal_access_tokens WHERE id=?`, patID).Scan(&scopesStored); err != nil {
		t.Fatal(err)
	}
	if scopesStored != `["mcp:read", "mcp:write"]` {
		t.Fatalf("scopes_json = %q", scopesStored)
	}
	status, _, _ = authRequest(t, env.app, http.MethodPatch, "/api/v1/profile/pats/"+patID,
		map[string]any{"name": "Hacked"}, bearer(bobToken))
	if status != http.StatusNotFound {
		t.Fatalf("跨用户编辑 PAT = %d", status)
	}
	// PAT 不能走常规 API / 管理 PAT
	status, patDenied, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/profile/pats", nil, bearer(plain))
	if status != http.StatusForbidden || !strings.Contains(patDenied["detail"].(string), "PAT") {
		t.Fatalf("PAT 访问常规 API = %d %v", status, patDenied)
	}
	status, _, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil, bearer(plain))
	if status != http.StatusForbidden {
		t.Fatalf("PAT 访问 devices = %d", status)
	}
	status, readDenied, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/read/ledgers", nil, bearer(plain))
	if status != http.StatusForbidden || readDenied["detail"] != "PAT can only be used for MCP endpoints" {
		t.Fatalf("PAT 访问 read = %d %v", status, readDenied)
	}
	// PATCH 带 expires_at 不会改过期（忽略未知字段）
	status, patched, _ = authRequest(t, env.app, http.MethodPatch, "/api/v1/profile/pats/"+patID,
		map[string]any{"expires_at": "2099-01-01T00:00:00+00:00"}, bearer(aliceToken))
	if status != http.StatusOK || patched["expires_at"] != expiresAt {
		t.Fatalf("PATCH expires_at 被改动：[%v] vs [%v]", patched["expires_at"], expiresAt)
	}
	// DELETE 物理删除 204，再次删除 404
	status, _, raw = authRequest(t, env.app, http.MethodDelete, "/api/v1/profile/pats/"+patID, nil, bearer(aliceToken))
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("删除 PAT = %d body=%q", status, raw)
	}
	status, _, _ = authRequest(t, env.app, http.MethodDelete, "/api/v1/profile/pats/"+patID, nil, bearer(aliceToken))
	if status != http.StatusNotFound {
		t.Fatalf("重复删除 PAT = %d", status)
	}
}

func TestRegisterLoginRateLimitSharedAcrossServiceInstances(t *testing.T) {
	limiter := NewRateLimiter(nil)
	env := newAuthTestEnv(t, func(c *config.Config) {
		c.RateLimitMaxRequests = 2
		c.RateLimitWindowSeconds = 60
	}, func(o *AuthOptions) { o.Limiter = limiter })
	// 两个 handler/服务实例共享同一个 limiter：第三个请求在另一个实例上也被拒
	secondAuth, err := NewAuth(env.auth.cfg, env.store, AuthOptions{Now: env.now, Limiter: limiter})
	if err != nil {
		t.Fatal(err)
	}
	registerUser(t, env.app, "rate-one@example.com", "app")
	status, _, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "rate-two@example.com", "password": "pw123456"}, nil)
	if status != http.StatusOK {
		t.Fatalf("第二次注册应成功：%d", status)
	}
	// 直接通过第二个服务构装的 Fiber app 发第三个注册请求
	secondApp := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
	secondApp.Post("/api/v1/auth/register", secondAuth.register)
	status, body, _ := authRequest(t, secondApp, http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "rate-three@example.com", "password": "pw123456"}, nil)
	if status != http.StatusTooManyRequests || body["detail"] != "Too many requests" {
		t.Fatalf("共享限流器拒绝 = %d %v", status, body)
	}

	// 登录同样按 IP 限流
	loginEnv := newAuthTestEnv(t, func(c *config.Config) {
		c.RateLimitMaxRequests = 2
		c.RateLimitWindowSeconds = 60
	}, nil)
	registerUser(t, loginEnv.app, "limit-login@example.com", "app")
	for i := range 2 {
		status, _, _ = authRequest(t, loginEnv.app, http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "limit-login@example.com", "password": "wrong"}, nil)
		if status != http.StatusUnauthorized {
			t.Fatalf("登录失败 #%d = %d", i, status)
		}
	}
	status, body, _ = authRequest(t, loginEnv.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "limit-login@example.com", "password": "pw123456"}, nil)
	if status != http.StatusTooManyRequests || body["error"].(map[string]any)["code"] != "RATE_LIMITED" {
		t.Fatalf("登录限流 = %d %v", status, body)
	}
}

func TestVersionPolicySemverBoundaries(t *testing.T) {
	cases := []struct {
		raw  string
		want *[3]int
	}{
		{"V3.9.9", &[3]int{3, 9, 9}},
		{"v4.0.0", &[3]int{4, 0, 0}},
		{"4.0.1+410", &[3]int{4, 0, 1}},
		{"web-1.0.0", nil},
		{"dev", nil},
		{"", nil},
	}
	for _, tc := range cases {
		got := parseSemver(tc.raw)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Fatalf("parseSemver(%q) = %v，期望 %v", tc.raw, got, tc.want)
		}
	}
	if !isVersionBelow("V3.9.9", "4.0.0") {
		t.Fatal("V3.9.9 应低于 4.0.0")
	}
	if isVersionBelow("v4.0.0", "4.0.0") || isVersionBelow("v4.0.1", "4.0.0") {
		t.Fatal("v4.0.0 / v4.0.1 不应低于 4.0.0")
	}
	for _, nonSemver := range []string{"web-1.0.0", "dev", "", "4.0"} {
		if isVersionBelow(nonSemver, "4.0.0") {
			t.Fatalf("非 semver %q 不应拦截", nonSemver)
		}
	}

	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "semver@example.com", "app")
	token := reg["access_token"].(string)
	status, upgrade, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil,
		map[string]string{"Authorization": "Bearer " + token, HeaderAppVersion: "V3.9.9"})
	if status != http.StatusUpgradeRequired || upgrade["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("V3.9.9 应 426：%d %v", status, upgrade)
	}
	for _, v := range []string{"v4.0.0", "v4.0.1", "web-1.0.0", "dev"} {
		status, body, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/devices", nil,
			map[string]string{"Authorization": "Bearer " + token, HeaderAppVersion: v})
		if status != http.StatusOK {
			t.Fatalf("版本 %q 不应被拦：%d %v", v, status, body)
		}
	}
}

func TestTwoFAVerifyRequestValidationDefaultsAndNulls(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "verify-validate@example.com", "web")
	access := reg["access_token"].(string)
	status, setup, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/setup", nil, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("setup = %d %s", status, raw)
	}
	secret := setup["secret"].(string)
	code, err := security.GenerateTOTPCodeAt(secret, env.now())
	if err != nil {
		t.Fatal(err)
	}
	status, _, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/confirm",
		map[string]any{"code": code}, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("confirm = %d %s", status, raw)
	}
	_, login, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "verify-validate@example.com", "password": "pw123456"}, nil)
	challenge := login["challenge_token"].(string)

	countVerifyBuckets := func() int {
		env.auth.verifyLimiter.mu.Lock()
		defer env.auth.verifyLimiter.mu.Unlock()
		n := 0
		for key := range env.auth.verifyLimiter.buckets {
			if strings.HasPrefix(key, "2fa_verify:") {
				n++
			}
		}
		return n
	}

	// 缺失 / 显式 null 的 challenge_token -> 422
	status, body, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"method": "totp", "code": code}, nil)
	if status != http.StatusUnprocessableEntity || body["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
		t.Fatalf("缺失 challenge = %d %v", status, body)
	}
	status, body, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": nil, "method": "totp", "code": code}, nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("null challenge = %d %v", status, body)
	}
	// 空串 / 畸形 challenge -> 401，且不得创建 2FA 限流桶
	for _, bad := range []string{"", "not.a.valid.jwt", "a.b", "a.b.c!", strings.Repeat("a", 5000) + ".b.c"} {
		status, body, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
			map[string]any{"challenge_token": bad, "method": "totp", "code": code}, nil)
		if status != http.StatusUnauthorized || body["detail"] != "Invalid or expired challenge token." {
			t.Fatalf("空/畸形 challenge %q = %d %v", bad, status, body)
		}
		if countVerifyBuckets() != 0 {
			t.Fatalf("畸形 challenge %q 不应建限流桶", bad)
		}
	}
	// 显式 null / 非法 method 与 client_type -> 422，且不建桶
	for _, reqBody := range []map[string]any{
		{"challenge_token": challenge, "method": nil, "code": code},
		{"challenge_token": challenge, "method": "sms", "code": code},
		{"challenge_token": challenge, "method": "", "code": code},
		{"challenge_token": challenge, "method": "totp", "code": code, "client_type": nil},
		{"challenge_token": challenge, "method": "totp", "code": code, "client_type": "mobile"},
	} {
		status, body, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify", reqBody, nil)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("校验失败 %v = %d %v", reqBody, status, body)
		}
		if countVerifyBuckets() != 0 {
			t.Fatalf("校验失败 %v 不应建限流桶", reqBody)
		}
	}
	// method / client_type 缺省：默认 totp + app
	status, okBody, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge, "code": code}, nil)
	if status != http.StatusOK || okBody["access_token"] == nil {
		t.Fatalf("缺省 method/client_type = %d %s", status, raw)
	}
	scopes := okBody["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "app_write" {
		t.Fatalf("缺省 client_type 应授予 app_write：%v", scopes)
	}
}

func TestTwoFARecoveryCodeCASFailureRollsBack(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "cas-rollback@example.com", "app")
	access := reg["access_token"].(string)
	status, setup, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/setup", nil, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("setup = %d %s", status, raw)
	}
	secret := setup["secret"].(string)
	code, err := security.GenerateTOTPCodeAt(secret, env.now())
	if err != nil {
		t.Fatal(err)
	}
	status, confirm, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/confirm",
		map[string]any{"code": code}, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("confirm = %d %s", status, raw)
	}
	recovery := confirm["recovery_codes"].([]any)[0].(string)
	_, login, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "cas-rollback@example.com", "password": "pw123456"}, nil)
	challenge := login["challenge_token"].(string)

	called := false
	env.auth.markRecoveryCodeUsed = func(context.Context, *sql.Tx, int64, time.Time) (bool, error) {
		called = true
		return false, nil
	}
	status, body, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge, "method": "recovery_code", "code": recovery}, nil)
	if status != http.StatusUnauthorized || body["detail"] != "Invalid 2FA code." {
		t.Fatalf("CAS false 应 401 Invalid 2FA code：%d %v", status, body)
	}
	if !called {
		t.Fatal("未走到恢复码 CAS 注入点")
	}
	// 回滚后恢复码仍未使用：恢复原实现后可再次用同一恢复码成功。
	env.auth.markRecoveryCodeUsed = func(ctx context.Context, tx *sql.Tx, id int64, now time.Time) (bool, error) {
		return store.MarkRecoveryCodeUsedTx(ctx, tx, id, now)
	}
	status, okBody, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": challenge, "method": "recovery_code", "code": recovery}, nil)
	if status != http.StatusOK || okBody["access_token"] == nil {
		t.Fatalf("回滚后同一恢复码应仍可用：%d %s", status, raw)
	}
}

func TestTwoFARecoveryCodeConcurrentOnlyOneSucceeds(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "cas-concurrent@example.com", "app")
	access := reg["access_token"].(string)
	status, setup, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/setup", nil, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("setup = %d %s", status, raw)
	}
	secret := setup["secret"].(string)
	code, err := security.GenerateTOTPCodeAt(secret, env.now())
	if err != nil {
		t.Fatal(err)
	}
	status, confirm, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/2fa/confirm",
		map[string]any{"code": code}, bearer(access))
	if status != http.StatusOK {
		t.Fatalf("confirm = %d %s", status, raw)
	}
	recovery := confirm["recovery_codes"].([]any)[0].(string)

	challenges := make([]string, 2)
	for i := range challenges {
		_, login, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "cas-concurrent@example.com", "password": "pw123456"}, nil)
		challenges[i] = login["challenge_token"].(string)
	}
	type result struct {
		status int
		detail string
		err    error
	}
	results := make(chan result, len(challenges))
	var wg sync.WaitGroup
	for _, challenge := range challenges {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			status, body, _, err := authRequestNoFatal(env.app, http.MethodPost, "/api/v1/auth/2fa/verify",
				map[string]any{"challenge_token": token, "method": "recovery_code", "code": recovery}, nil)
			detail, _ := body["detail"].(string)
			results <- result{status: status, detail: detail, err: err}
		}(challenge)
	}
	wg.Wait()
	close(results)
	success, failure := 0, 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发 verify 请求错误：%v", r.err)
		}
		switch r.status {
		case http.StatusOK:
			success++
		case http.StatusUnauthorized:
			failure++
			if r.detail != "Invalid 2FA code." {
				t.Fatalf("并发失败文案 = %q", r.detail)
			}
		default:
			t.Fatalf("并发 verify 状态 = %d", r.status)
		}
	}
	if success != 1 || failure != 1 {
		t.Fatalf("并发恢复码应恰好 1 成功 1 失败，实际 success=%d failure=%d", success, failure)
	}
}

func TestRefreshConcurrentRotationOnlyOneSucceeds(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "refresh-race@example.com", "app")
	oldRefresh := reg["refresh_token"].(string)

	type result struct {
		status  int
		detail  string
		refresh string
		err     error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			status, body, _, err := authRequestNoFatal(env.app, http.MethodPost, "/api/v1/auth/refresh",
				map[string]any{"refresh_token": oldRefresh}, nil)
			detail, _ := body["detail"].(string)
			refresh, _ := body["refresh_token"].(string)
			results <- result{status: status, detail: detail, refresh: refresh, err: err}
		})
	}
	wg.Wait()
	close(results)
	success, failure := 0, 0
	var newRefresh string
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发 refresh 请求错误：%v", r.err)
		}
		switch r.status {
		case http.StatusOK:
			success++
			newRefresh = r.refresh
			if newRefresh == "" || newRefresh == oldRefresh {
				t.Fatal("并发 refresh 成功响应缺少新 refresh token")
			}
		case http.StatusUnauthorized:
			failure++
			if r.detail != "Refresh token expired" {
				t.Fatalf("并发 refresh 失败文案 = %q", r.detail)
			}
		default:
			t.Fatalf("并发 refresh 状态 = %d", r.status)
		}
	}
	if success != 1 || failure != 1 {
		t.Fatalf("并发 refresh 应恰好 1 成功 1 失败，实际 success=%d failure=%d", success, failure)
	}
	// 旧 token 重放始终失败；新 token 可继续轮换。
	status, body, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": oldRefresh}, nil)
	if status != http.StatusUnauthorized || body["detail"] != "Refresh token expired" {
		t.Fatalf("旧 refresh 重放 = %d %v", status, body)
	}
	status, body, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]any{"refresh_token": newRefresh}, nil)
	if status != http.StatusOK || body["refresh_token"] == nil {
		t.Fatalf("新 refresh 继续轮换 = %d %s", status, raw)
	}
}

func TestRateLimiterFakeClockCleanupCapReset(t *testing.T) {
	current := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return current }

	// 基础行为：滑动窗口、拒绝、Reset
	basic := NewRateLimiter(now)
	if !basic.Allow("k", 2, time.Minute) {
		t.Fatal("第一次应放行")
	}
	if !basic.Allow("k", 2, time.Minute) {
		t.Fatal("第二次应放行")
	}
	if basic.Allow("k", 2, time.Minute) {
		t.Fatal("第三次应拒绝")
	}
	current = current.Add(30 * time.Second)
	if basic.Allow("k", 2, time.Minute) {
		t.Fatal("窗口内仍应拒绝")
	}
	current = current.Add(31 * time.Second)
	if !basic.Allow("k", 2, time.Minute) {
		t.Fatal("滑出窗口后应放行")
	}
	basic.Reset()
	if basic.Len() != 0 {
		t.Fatalf("Reset 后桶数 = %d", basic.Len())
	}
	if !basic.Allow("fresh", 1, time.Minute) {
		t.Fatal("Reset 后应可重新建桶")
	}

	// 全局摊销清理：每次 Allow 都清扫（sweepEvery=1），过期键自动回收
	current = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sweeper := NewRateLimiterWithOptions(now, 100, 1)
	if !sweeper.Allow("expired", 2, 10*time.Second) || !sweeper.Allow("fresh", 2, 10*time.Second) {
		t.Fatal("建桶失败")
	}
	current = current.Add(11 * time.Second)
	if !sweeper.Allow("new", 2, 10*time.Second) {
		t.Fatal("新键应放行")
	}
	if sweeper.Len() != 1 {
		t.Fatalf("全局清理后应只剩 1 个活跃桶，实际 %d", sweeper.Len())
	}

	// 满额时新键 fail-closed，绝不淘汰活跃旧桶；已有键更新照常
	current = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	capped := NewRateLimiterWithOptions(now, 2, 1000)
	if !capped.Allow("a", 5, time.Hour) {
		t.Fatal("a 应放行")
	}
	current = current.Add(time.Second)
	if !capped.Allow("b", 5, time.Hour) {
		t.Fatal("b 应放行")
	}
	current = current.Add(time.Second)
	if capped.Allow("c", 5, time.Hour) {
		t.Fatal("满额新键 c 应 fail-closed 返回 false")
	}
	if capped.Len() != 2 {
		t.Fatalf("桶数硬上限应为 2，实际 %d", capped.Len())
	}
	capped.mu.Lock()
	_, hasA := capped.buckets["a"]
	_, hasB := capped.buckets["b"]
	_, hasC := capped.buckets["c"]
	capped.mu.Unlock()
	if !hasA || !hasB || hasC {
		t.Fatalf("满额不得淘汰活跃桶：a=%v b=%v c=%v", hasA, hasB, hasC)
	}
	// 已有键更新照常放行（不因满额被拒）
	if !capped.Allow("a", 5, time.Hour) {
		t.Fatal("满额时已有键 a 应仍可更新放行")
	}
	for i := range 50 {
		current = current.Add(time.Millisecond)
		if capped.Allow(string(rune('d'+i%20)), 5, time.Hour) {
			t.Fatalf("满额后新键 %d 不应放行", i)
		}
	}
	if capped.Len() != 2 {
		t.Fatalf("满额后桶数应保持 2，实际 %d", capped.Len())
	}
	// 时间越过窗口后，过期键被清扫，新键可重新建立
	current = current.Add(2 * time.Hour)
	if !capped.Allow("c", 5, time.Hour) {
		t.Fatal("旧桶过期后新键 c 应可建立")
	}
	if capped.Len() != 1 {
		t.Fatalf("过期清扫后应只剩新键 c，实际 %d", capped.Len())
	}
	capped.mu.Lock()
	_, hasA = capped.buckets["a"]
	_, hasB = capped.buckets["b"]
	_, hasC = capped.buckets["c"]
	capped.mu.Unlock()
	if hasA || hasB || !hasC {
		t.Fatalf("过期键应被移除，新键应保留：a=%v b=%v c=%v", hasA, hasB, hasC)
	}
}

func fakePlausibleChallenge(seed int) string {
	part := func(raw string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(raw))
	}
	unique := strings.Repeat(fmt.Sprintf("%d-%d-", seed, seed+1), 8)
	return part(fmt.Sprintf(`{"alg":"HS256","typ":"JWT","seed":%d}`, seed)) + "." +
		part(fmt.Sprintf(`{"sub":"attacker","seed":%d,"pad":"%s"}`, seed, unique)) + "." +
		part("signature-"+unique+"tail")
}

func TestVerifyFloodDoesNotDisplaceAuthRateLimit(t *testing.T) {
	env := newProxyAuthTestEnv(t, func(c *config.Config) {
		c.RateLimitMaxRequests = 2
		c.RateLimitWindowSeconds = 60
	}, func(o *AuthOptions) {
		o.AuthLimiter = NewRateLimiterWithOptions(o.Now, 10, 1)
		o.VerifyLimiter = NewRateLimiterWithOptions(o.Now, 3, 1)
	})
	// 受害用户在独立 IP 上注册
	status, _, raw := authRequestFromRemote(t, env.app, "10.0.0.1", http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "victim@example.com", "password": "pw123456", "client_type": "app"}, nil)
	if status != http.StatusOK {
		t.Fatalf("受害用户注册 = %d %s", status, raw)
	}

	// 攻击 IP 用随机合法形态 challenge 洪泛 verify，试图填满 verify 限流器
	for i := range 20 {
		status, _, _ = authRequestFromRemote(t, env.app, "10.0.0.66", http.MethodPost, "/api/v1/auth/2fa/verify",
			map[string]any{"challenge_token": fakePlausibleChallenge(i), "method": "totp", "code": "000000"}, nil)
		if status != http.StatusUnauthorized && status != http.StatusTooManyRequests {
			t.Fatalf("洪泛 #%d 状态 = %d", i, status)
		}
	}
	if env.auth.verifyLimiter.Len() != 3 {
		t.Fatalf("verify 限流器应恰好满额 3，实际 %d", env.auth.verifyLimiter.Len())
	}

	// 受害 IP 的 login 不受 verify 限流器满额影响：前 rateMax 次正常，rateMax+1 次仍被自己的 429 挡住
	for attempt := 1; attempt <= 2; attempt++ {
		status, body, raw := authRequestFromRemote(t, env.app, "10.0.0.1", http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "victim@example.com", "password": "pw123456"}, nil)
		if status != http.StatusOK {
			t.Fatalf("受害用户 login 第 %d 次 = %d %v %s", attempt, status, body, raw)
		}
	}
	status, body, _ := authRequestFromRemote(t, env.app, "10.0.0.1", http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "victim@example.com", "password": "pw123456"}, nil)
	if status != http.StatusTooManyRequests || body["error"].(map[string]any)["code"] != "RATE_LIMITED" {
		t.Fatalf("受害用户 login 第 rateMax+1 次应 429：%d %v", status, body)
	}
	// verify 满额不影响另一 IP 的 register
	status, _, raw = authRequestFromRemote(t, env.app, "10.0.0.2", http.MethodPost, "/api/v1/auth/register",
		map[string]any{"email": "other@example.com", "password": "pw123456"}, nil)
	if status != http.StatusOK {
		t.Fatalf("verify 满额时 register = %d %s", status, raw)
	}
	// 原 verify 桶与 auth 桶都保留，未被互相淘汰
	if env.auth.authLimiter.Len() != 3 {
		t.Fatalf("auth 限流器桶数 = %d，期望 register/login/register=3", env.auth.authLimiter.Len())
	}
}

func TestAuthLimiterFullDoesNotBlockVerify(t *testing.T) {
	env := newProxyAuthTestEnv(t, nil, func(o *AuthOptions) {
		o.AuthLimiter = NewRateLimiterWithOptions(o.Now, 2, 1)
		o.VerifyLimiter = NewRateLimiterWithOptions(o.Now, 10, 1)
	})
	// 两个不同 IP 的 login 各占一个 auth 桶，第三个新键 fail-closed -> 429
	for i, ip := range []string{"10.9.0.1", "10.9.0.2"} {
		status, _, _ := authRequestFromRemote(t, env.app, ip, http.MethodPost, "/api/v1/auth/login",
			map[string]any{"email": "nobody@example.com", "password": "wrong"}, nil)
		if status != http.StatusUnauthorized {
			t.Fatalf("auth 桶填充 #%d = %d", i, status)
		}
	}
	if env.auth.authLimiter.Len() != 2 {
		t.Fatalf("auth 限流器桶数 = %d，期望 2", env.auth.authLimiter.Len())
	}
	status, body, _ := authRequestFromRemote(t, env.app, "10.9.0.3", http.MethodPost, "/api/v1/auth/login",
		map[string]any{"email": "nobody@example.com", "password": "wrong"}, nil)
	if status != http.StatusTooManyRequests {
		t.Fatalf("auth 满额新键应 429：%d %v", status, body)
	}
	// verify 使用独立限流器，不受 auth 满额影响
	status, body, _ = authRequestFromRemote(t, env.app, "10.9.0.4", http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": fakePlausibleChallenge(99), "method": "totp", "code": "000000"}, nil)
	if status != http.StatusUnauthorized || body["detail"] != "Invalid or expired challenge token." {
		t.Fatalf("auth 满额不应影响 verify：%d %v", status, body)
	}
	if env.auth.verifyLimiter.Len() != 1 {
		t.Fatalf("verify 限流器桶数 = %d，期望 1", env.auth.verifyLimiter.Len())
	}
}

func TestVerifyPerIPBucketCap(t *testing.T) {
	env := newProxyAuthTestEnv(t, nil, func(o *AuthOptions) {
		o.VerifyLimiter = NewRateLimiterWithOptions(o.Now, 200, 1)
	})
	const attackerIP = "10.0.0.88"
	for i := range verifyMaxBucketsPerIP {
		status, _, _ := authRequestFromRemote(t, env.app, attackerIP, http.MethodPost, "/api/v1/auth/2fa/verify",
			map[string]any{"challenge_token": fakePlausibleChallenge(i), "method": "totp", "code": "000000"}, nil)
		if status != http.StatusUnauthorized {
			t.Fatalf("单 IP 前 %d 个 challenge 应 401，第 %d 个 = %d", verifyMaxBucketsPerIP, i+1, status)
		}
	}
	for i := range 5 {
		status, _, _ := authRequestFromRemote(t, env.app, attackerIP, http.MethodPost, "/api/v1/auth/2fa/verify",
			map[string]any{"challenge_token": fakePlausibleChallenge(1000 + i), "method": "totp", "code": "000000"}, nil)
		if status != http.StatusTooManyRequests {
			t.Fatalf("超过单 IP 桶上限后应 429，第 %d 个 = %d", i+1, status)
		}
	}
	if env.auth.verifyLimiter.Len() != verifyMaxBucketsPerIP {
		t.Fatalf("全局 verify 桶数 = %d，期望单 IP 上限 %d", env.auth.verifyLimiter.Len(), verifyMaxBucketsPerIP)
	}
	// 其他 IP 仍可正常拿到 401（不受攻击 IP 的每 IP 配额影响）
	status, body, _ := authRequestFromRemote(t, env.app, "10.0.0.89", http.MethodPost, "/api/v1/auth/2fa/verify",
		map[string]any{"challenge_token": fakePlausibleChallenge(2000), "method": "totp", "code": "000000"}, nil)
	if status != http.StatusUnauthorized || body["detail"] != "Invalid or expired challenge token." {
		t.Fatalf("其他 IP verify = %d %v", status, body)
	}
	if env.auth.verifyLimiter.Len() != verifyMaxBucketsPerIP+1 {
		t.Fatalf("其他 IP 应新增 1 个桶，实际 %d", env.auth.verifyLimiter.Len())
	}
}
