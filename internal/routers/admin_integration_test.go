package routers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

type stubAdminRAG struct {
	status    admin.RAGStatus
	checks    int
	refreshes int
}

func (s *stubAdminRAG) Status(context.Context) (admin.RAGStatus, error) {
	return s.status, nil
}

func (s *stubAdminRAG) CheckLatest(context.Context) (admin.RAGStatus, error) {
	s.checks++
	return s.status, nil
}

func (s *stubAdminRAG) Refresh(context.Context) (admin.RAGStatus, error) {
	s.refreshes++
	return s.status, nil
}

type adminTestEnv struct {
	t       *testing.T
	app     *fiber.App
	auth    *Auth
	store   *store.Store
	hub     *WSHub
	cfg     *config.Config
	ring    *loggingring.Ring
	rag     *stubAdminRAG
	now     time.Time
	admin   *Admin
	rootDir string
}

func newAdminTestEnv(t *testing.T, mutate func(*config.Config), adminOpts ...AdminOption) *adminTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "test",
		APIPrefix:                 "/api/v1",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:              "HS256",
		AccessTokenExpireMinutes:  60,
		RefreshTokenExpireDays:    30,
		RateLimitWindowSeconds:    60,
		RateLimitMaxRequests:      10000,
		AllowAppRWScopes:          true,
		RegistrationEnabled:       true,
		TOTPIssuerName:            "BeeCount",
		AttachmentStorageDir:      filepath.Join(root, "attachments"),
		BackupStorageDir:          filepath.Join(root, "backups"),
		BackupStagingDir:          filepath.Join(root, "backup-staging"),
		RestoreDir:                filepath.Join(root, "restore"),
		RcloneConfigPath:          filepath.Join(root, "rclone.conf"),
		RcloneBinary:              "rclone",
		BackupSchedulerEnabled:    false,
		SchedulerTimezone:         "UTC",
		BackupMaxUploadBytes:      1 << 20,
		DeviceOnlineWindowMinutes: 10,
		EmbeddingModel:            "BAAI/bge-m3",
	}
	if mutate != nil {
		mutate(cfg)
	}
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir attachments: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(root, "admin-http.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	nowFn := func() time.Time { return now }
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: nowFn, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	hub := NewWSHub(httpx.NewMetrics())
	ring := loggingring.New(100)
	rag := &stubAdminRAG{status: admin.RAGStatus{
		Source: "runtime-cache", CorpusHash: new("abc"), EmbeddingModel: new("BAAI/bge-m3"),
		IsLatest: nil,
	}}
	opts := []AdminOption{WithAdminClock(nowFn), WithAdminRing(ring), WithAdminRAG(rag)}
	opts = append(opts, adminOpts...)
	adminSvc, err := NewAdmin(authSvc, hub, opts...)
	if err != nil {
		t.Fatalf("admin service: %v", err)
	}
	app, _, err := Build(Options{
		Config: cfg, Auth: authSvc, Admin: adminSvc, WSHub: hub,
		Probes: Probes{Config: cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	env := &adminTestEnv{
		t: t, app: app, auth: authSvc, store: st, hub: hub, cfg: cfg, ring: ring, rag: rag,
		now: now, admin: adminSvc, rootDir: root,
	}
	t.Cleanup(func() { _ = st.Close() })
	return env
}

// register 注册并返回 access token、注册时创建的 device_id、user_id。
func (e *adminTestEnv) register(email, clientType string) (token, deviceID, userID string) {
	e.t.Helper()
	token, deviceID = syncRegister(e.t, e.app, email, clientType)
	u, err := e.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", email, err)
	}
	return token, deviceID, u.ID
}

func (e *adminTestEnv) promoteAdmin(userID string) {
	e.t.Helper()
	e.exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, userID)
}

func (e *adminTestEnv) send(token, method, path string, body any) (int, map[string]any, []byte) {
	e.t.Helper()
	h := map[string]string{}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return authRequest(e.t, e.app, method, path, body, h)
}

func (e *adminTestEnv) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.store.DB().ExecContext(context.Background(), query, args...); err != nil {
		e.t.Fatalf("exec %q: %v", query, err)
	}
}

func (e *adminTestEnv) scalarInt(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.DB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		e.t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func (e *adminTestEnv) scalarString(query string, args ...any) string {
	e.t.Helper()
	var v sql.NullString
	if err := e.store.DB().QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		e.t.Fatalf("query %q: %v", query, err)
	}
	return v.String
}

func (e *adminTestEnv) auditMetadata(action string) (map[string]any, string, sql.NullString) {
	e.t.Helper()
	var (
		userID, ledgerID sql.NullString
		raw              string
	)
	err := e.store.DB().QueryRowContext(context.Background(), `SELECT user_id, ledger_id, metadata_json FROM audit_logs
		WHERE action = ? ORDER BY id DESC LIMIT 1`, action).Scan(&userID, &ledgerID, &raw)
	if err != nil {
		e.t.Fatalf("audit %s: %v", action, err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		e.t.Fatalf("audit metadata %s: %v raw=%s", action, err, raw)
	}
	return meta, userID.String, ledgerID
}

func (e *adminTestEnv) sendArray(token, method, path string, body any) (int, []map[string]any, []byte) {
	e.t.Helper()
	h := map[string]string{"Authorization": "Bearer " + token}
	status, _, raw := authRequest(e.t, e.app, method, path, body, h)
	var out []map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			e.t.Fatalf("%s %s: response is not array: %v raw=%s", method, path, err, raw)
		}
	}
	return status, out, raw
}

func TestAdminScopeMatrix(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("matrix-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, memberID := env.register("matrix-member@example.com", "web")
	appTok, _, appID := env.register("matrix-app@example.com", "app")
	_ = appID

	// 未认证与 PAT 都在认证层拒绝。
	status, body, raw := env.send("", http.MethodGet, "/api/v1/admin/health", nil)
	if status != http.StatusUnauthorized || errorMessage(body) != "Not authenticated" {
		t.Fatalf("no auth: %d %s", status, raw)
	}
	status, body, raw = env.send("bcmcp_anytoken", http.MethodGet, "/api/v1/admin/health", nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "PAT on admin")

	// all(admin, ops_write)：scope 满足但非 admin → Admin required。
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/admin/users", nil},
		{http.MethodPost, "/api/v1/admin/users", map[string]any{"email": "x@example.com", "password": "123456"}},
		{http.MethodGet, "/api/v1/admin/overview", nil},
		{http.MethodPost, "/api/v1/admin/rag/refresh", nil},
		{http.MethodGet, "/api/v1/admin/logs", nil},
	} {
		status, body, raw = env.send(memberTok, tc.method, tc.path, tc.body)
		requireError(t, status, body, raw, http.StatusForbidden, "", "Admin required", "ops_write non-admin "+tc.path)
	}

	// ops_write 单原子：非 admin 也放行。
	for _, path := range []string{
		"/api/v1/admin/health", "/api/v1/admin/rag/status", "/api/v1/admin/devices/online",
		"/api/v1/admin/devices", "/api/v1/admin/sync/errors",
	} {
		status, _, raw = env.send(memberTok, http.MethodGet, path, nil)
		if status != http.StatusOK {
			t.Fatalf("member %s = %d %s", path, status, raw)
		}
	}

	// any(ops_write, app_write)：非 admin 也可，不做 admin 检查。
	status, _, raw = env.send(memberTok, http.MethodGet, "/api/v1/admin/backups/artifacts", nil)
	if status != http.StatusOK {
		t.Fatalf("member artifacts = %d %s", status, raw)
	}
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "nope"})
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "member create not-admin")
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "nope"})
	requireError(t, status, body, raw, http.StatusNotFound, "", "Snapshot not found", "member restore not-admin")

	// app token 只有 app_write：all(...)/ops_write 拒绝，any(ops_write, app_write) 放行。
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/admin/users", nil},
		{http.MethodGet, "/api/v1/admin/health", nil},
		{http.MethodGet, "/api/v1/admin/logs", nil},
		{http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "nope"}},
		{http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "nope"}},
	} {
		status, body, raw = env.send(appTok, tc.method, tc.path, tc.body)
		requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "Insufficient scope", "app_write "+tc.path)
	}
	status, _, raw = env.send(appTok, http.MethodGet, "/api/v1/admin/backups/artifacts", nil)
	if status != http.StatusOK {
		t.Fatalf("app artifacts = %d %s", status, raw)
	}
	status, _, raw = env.send(appTok, http.MethodPost, "/api/v1/admin/backups/upload-db", map[string]any{})
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("app upload-db should pass guard and fail validation: %d %s", status, raw)
	}

	// 管理员持只有 app_write 的 token：scope 不足仍然是 Insufficient scope。
	adminAppTok, err := env.auth.tokens.CreateAccessToken(adminID, []string{"app_write"}, "web", time.Hour)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	status, body, raw = env.send(adminAppTok, http.MethodGet, "/api/v1/admin/users", nil)
	requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "Insufficient scope", "admin app_only users")
	status, body, raw = env.send(adminAppTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "nope"})
	requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "Insufficient scope", "admin app_only create")
	status, _, raw = env.send(adminAppTok, http.MethodGet, "/api/v1/admin/backups/artifacts", nil)
	if status != http.StatusOK {
		t.Fatalf("admin app_only artifacts = %d %s", status, raw)
	}

	// 只有 ops_write 的非 admin：需要 admin 的拒绝，不需要的放行；管理员同样可用。
	opsMemberTok, err := env.auth.tokens.CreateAccessToken(memberID, []string{"ops_write"}, "web", time.Hour)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	status, body, raw = env.send(opsMemberTok, http.MethodGet, "/api/v1/admin/users", nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "Admin required", "ops_only non-admin users")
	status, _, raw = env.send(opsMemberTok, http.MethodGet, "/api/v1/admin/health", nil)
	if status != http.StatusOK {
		t.Fatalf("ops_only non-admin health = %d %s", status, raw)
	}
	opsAdminTok, err := env.auth.tokens.CreateAccessToken(adminID, []string{"ops_write"}, "web", time.Hour)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	status, _, raw = env.send(opsAdminTok, http.MethodGet, "/api/v1/admin/users", nil)
	if status != http.StatusOK {
		t.Fatalf("ops_only admin users = %d %s", status, raw)
	}
	status, _, raw = env.send(opsAdminTok, http.MethodPost, "/api/v1/admin/rag/refresh", nil)
	if status != http.StatusOK || env.rag.refreshes != 1 {
		t.Fatalf("ops_only admin rag refresh = %d %s refreshes=%d", status, raw, env.rag.refreshes)
	}
	status, _, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users", nil)
	if status != http.StatusOK {
		t.Fatalf("admin users = %d %s", status, raw)
	}
}

func errorMessage(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	msg, _ := e["message"].(string)
	return msg
}

func TestAdminUsersLifecycle(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("lifecycle-admin@example.com", "web")
	env.promoteAdmin(adminID)

	// 创建用户：is_admin 硬锁 false，请求值仅进审计；邮箱 lower+trim。
	status, body, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "  NewUser@Example.COM ", "password": "secret1", "is_admin": true, "is_enabled": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("create user = %d %s", status, raw)
	}
	createdID, _ := body["id"].(string)
	if createdID == "" || body["email"] != "newuser@example.com" || body["is_admin"] != false ||
		body["is_enabled"] != true || body["created_at"] != "2026-03-04T05:06:07+00:00" ||
		body["display_name"] != nil || body["avatar_url"] != nil || body["avatar_version"].(float64) != 0 {
		t.Fatalf("create user body = %s", raw)
	}
	meta, actor, ledgerID := env.auditMetadata("admin_user_create")
	if actor != adminID || ledgerID.Valid ||
		meta["targetUserId"] != createdID || meta["targetEmail"] != "newuser@example.com" ||
		meta["isAdmin"] != false || meta["isEnabled"] != true || meta["requestedIsAdmin"] != true {
		t.Fatalf("create audit meta=%v actor=%s ledger=%v", meta, actor, ledgerID)
	}
	var isAdmin, isEnabled int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT is_admin, is_enabled FROM users WHERE id=?`, createdID).Scan(&isAdmin, &isEnabled); err != nil {
		t.Fatal(err)
	}
	if isAdmin != 0 || isEnabled != 1 {
		t.Fatalf("created row is_admin=%d is_enabled=%d", isAdmin, isEnabled)
	}

	// 校验与冲突。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "NEWUSER@example.com", "password": "secret1",
	})
	requireError(t, status, body, raw, http.StatusConflict, "USER_EMAIL_EXISTS", "User email exists", "duplicate create")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "bad-email", "password": "secret1",
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "bad email create")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "short@example.com", "password": "12345",
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "short password create")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "missing@example.com",
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "missing password create")

	// 新用户可登录（旧密码）。
	login := func(email, password string) (int, map[string]any, []byte) {
		t.Helper()
		return env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email": email, "password": password, "client_type": "web",
			"device_name": "web-login", "platform": "web", "app_version": "4.1.0",
		})
	}
	status, loginBody, raw := login("newuser@example.com", "secret1")
	if status != http.StatusOK {
		t.Fatalf("created user login = %d %s", status, raw)
	}
	if _, ok := loginBody["refresh_token"].(string); !ok {
		t.Fatalf("login missing refresh token: %s", raw)
	}

	// 列表：默认 enabled；q 大小写不敏感匹配 email/id；status=all/disabled。
	status, list, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/users", nil)
	if status != http.StatusOK {
		t.Fatalf("list users = %d %s", status, raw)
	}
	total := int(list["total"].(float64))
	items := list["items"].([]any)
	if total != 2 || len(items) != 2 {
		t.Fatalf("default list total=%d items=%d raw=%s", total, len(items), raw)
	}
	for _, it := range items {
		if it.(map[string]any)["is_enabled"] != true {
			t.Fatalf("default list contains disabled: %s", raw)
		}
	}
	prevTime, prevID := "", ""
	for _, it := range items {
		row := it.(map[string]any)
		created := row["created_at"].(string)
		id := row["id"].(string)
		if created < prevTime || (created == prevTime && id > prevID) {
			t.Fatalf("users not ordered created_at DESC,id DESC: %s", raw)
		}
		prevTime, prevID = created, id
	}
	status, list, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users?q=NEWUSER", nil)
	if status != http.StatusOK || int(list["total"].(float64)) != 1 ||
		list["items"].([]any)[0].(map[string]any)["id"] != createdID {
		t.Fatalf("list q = %d %s", status, raw)
	}
	status, list, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users?q="+createdID[:8], nil)
	if status != http.StatusOK || int(list["total"].(float64)) != 1 {
		t.Fatalf("list q by id = %d %s", status, raw)
	}
	for _, q := range []string{"status=bogus", "limit=0", "limit=501", "offset=-1"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "list validation "+q)
	}

	// PATCH：改邮箱、禁用、无变化跳过审计、冲突/校验/管理员不可禁用/404。
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"email": "changed@example.com"})
	if status != http.StatusOK || body["email"] != "changed@example.com" {
		t.Fatalf("patch email = %d %s", status, raw)
	}
	meta, _, _ = env.auditMetadata("admin_user_patch")
	if meta["targetUserId"] != createdID || meta["email"] != "changed@example.com" {
		t.Fatalf("patch audit meta=%v", meta)
	}
	patchAudits := env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`)
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"email": "  CHANGED@example.com "})
	if status != http.StatusOK || body["email"] != "changed@example.com" {
		t.Fatalf("patch email noop = %d %s", status, raw)
	}
	if got := env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`); got != patchAudits {
		t.Fatalf("no-op patch wrote audit: %d -> %d", patchAudits, got)
	}
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"is_enabled": false})
	if status != http.StatusOK || body["is_enabled"] != false {
		t.Fatalf("patch disable = %d %s", status, raw)
	}
	meta, _, _ = env.auditMetadata("admin_user_patch")
	if meta["isEnabled"] != false || meta["targetUserId"] != createdID {
		t.Fatalf("patch disable audit meta=%v", meta)
	}
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"email": "lifecycle-admin@example.com"})
	requireError(t, status, body, raw, http.StatusConflict, "", "Email already in use", "patch email clash")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"email": "bad"})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "patch bad email")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/nope", map[string]any{"is_enabled": true})
	requireError(t, status, body, raw, http.StatusNotFound, "", "User not found", "patch missing user")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+adminID, map[string]any{"is_enabled": false})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Cannot disable an admin user", "disable admin")
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"is_enabled": true})
	if status != http.StatusOK || body["is_enabled"] != true {
		t.Fatalf("patch re-enable = %d %s", status, raw)
	}

	// 修改密码：先校验操作者密码，成功后撤销目标全部 refresh token。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users/"+createdID+"/password", map[string]any{
		"admin_password": "wrong-password", "new_password": "newpass1",
	})
	requireError(t, status, body, raw, http.StatusUnauthorized, "", "Admin password mismatch", "password wrong admin pw")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users/"+createdID+"/password", map[string]any{
		"admin_password": "pw123456", "new_password": "newpass1",
	})
	if status != http.StatusOK || body["id"] != createdID {
		t.Fatalf("change password = %d %s", status, raw)
	}
	if active := env.scalarInt(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id=? AND revoked_at IS NULL`, createdID); active != 0 {
		t.Fatalf("refresh tokens not revoked: active=%d", active)
	}
	meta, _, _ = env.auditMetadata("admin_user_password_change")
	if meta["targetUserId"] != createdID || meta["revokedRefreshTokens"].(float64) < 1 {
		t.Fatalf("password audit meta=%v", meta)
	}
	status, body, raw = login("changed@example.com", "secret1")
	requireError(t, status, body, raw, http.StatusUnauthorized, "AUTH_INVALID_CREDENTIALS", "Invalid credentials", "old password login")
	status, _, raw = login("changed@example.com", "newpass1")
	if status != http.StatusOK {
		t.Fatalf("new password login = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users/nope/password", map[string]any{
		"admin_password": "pw123456", "new_password": "newpass1",
	})
	requireError(t, status, body, raw, http.StatusNotFound, "", "User not found", "password missing user")
	for _, bodyCase := range []map[string]any{
		{"admin_password": "pw123456"},
		{"admin_password": "pw123456", "new_password": "12345"},
		{"admin_password": "", "new_password": "newpass1"},
	} {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users/"+createdID+"/password", bodyCase)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "password validation")
	}

	// 删除：自己/其他 admin/不存在拒绝；普通用户软删 + 撤销 refresh/device + 审计。
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/users/"+adminID, nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Cannot delete current admin user", "delete self")
	status, _, admin2Tok, _ := func() (int, map[string]any, string, string) {
		_, _, id := env.register("lifecycle-admin2@example.com", "web")
		env.promoteAdmin(id)
		// 重新登录拿一个 token 不必要；直接用 adminTok。
		return 0, nil, "", id
	}()
	_ = status
	_ = admin2Tok
	admin2ID := env.scalarString(`SELECT id FROM users WHERE email = 'lifecycle-admin2@example.com'`)
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/users/"+admin2ID, nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Cannot delete an admin user", "delete other admin")
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/users/nope", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "", "User not found", "delete missing")
	activeDevicesBefore := env.scalarInt(`SELECT COUNT(*) FROM devices WHERE user_id=? AND revoked_at IS NULL`, createdID)
	if activeDevicesBefore < 1 {
		t.Fatalf("expected active device before delete, got %d", activeDevicesBefore)
	}
	status, body, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/users/"+createdID, nil)
	if status != http.StatusOK || body["is_enabled"] != false || body["is_admin"] != false {
		t.Fatalf("delete user = %d %s", status, raw)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM devices WHERE user_id=? AND revoked_at IS NULL`, createdID); n != 0 {
		t.Fatalf("devices not revoked: %d", n)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id=? AND revoked_at IS NULL`, createdID); n != 0 {
		t.Fatalf("tokens not revoked: %d", n)
	}
	meta, _, _ = env.auditMetadata("admin_user_soft_delete")
	if meta["targetUserId"] != createdID || meta["targetEmail"] != "changed@example.com" ||
		meta["revokedRefreshTokens"].(float64) < 1 || meta["revokedDevices"].(float64) != float64(activeDevicesBefore) {
		t.Fatalf("delete audit meta=%v devicesBefore=%d", meta, activeDevicesBefore)
	}
	status, body, raw = login("changed@example.com", "newpass1")
	requireError(t, status, body, raw, http.StatusForbidden, "", "User disabled", "deleted user login")
	status, list, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users", nil)
	if status != http.StatusOK {
		t.Fatalf("list after delete = %d %s", status, raw)
	}
	for _, it := range list["items"].([]any) {
		if it.(map[string]any)["id"] == createdID {
			t.Fatalf("deleted user in default list: %s", raw)
		}
	}
	status, list, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users?status=disabled", nil)
	if status != http.StatusOK || int(list["total"].(float64)) != 1 ||
		list["items"].([]any)[0].(map[string]any)["id"] != createdID {
		t.Fatalf("disabled list = %d %s", status, raw)
	}
	status, list, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/users?status=all", nil)
	if status != http.StatusOK || int(list["total"].(float64)) != 3 {
		t.Fatalf("all list = %d %s", status, raw)
	}
}

func TestAdminDiagnosticsAndLogs(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, adminDeviceID, adminID := env.register("diag-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, memberDeviceID, memberID := env.register("diag-member@example.com", "web")
	_, appDeviceID, appID := env.register("diag-app@example.com", "web")
	// 禁用第三个用户，供 overview 计数。
	env.exec(`UPDATE users SET is_enabled = 0 WHERE id = ?`, appID)

	// overview 直接数 projection 表。
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-ov', ?, 'OV1', 'Overview', 'CNY', 1, ?)`, adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-ov', ?, 'owner', ?)`, adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES (?, 'acc-ov', 'Cash')`, adminID)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level) VALUES (?, 'cat-a', 'Food', 'expense', 1)`, adminID)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, parent_sync_id) VALUES (?, 'cat-b', 'Lunch', 'expense', 2, 'cat-a')`, adminID)
	env.exec(`INSERT INTO user_tag_projection(user_id, sync_id, name) VALUES (?, 'tag-ov', 'work')`, adminID)
	for i, id := range []string{"tx-ov1", "tx-ov2"} {
		env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at)
			VALUES ('l-ov', ?, ?, 'expense', ?, ?)`, id, adminID, float64(i+1), store.FormatTime(env.now))
	}
	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/overview", nil)
	if status != http.StatusOK {
		t.Fatalf("overview = %d %s", status, raw)
	}
	want := map[string]float64{
		"users_total": 3, "users_enabled_total": 2, "ledgers_total": 1, "transactions_total": 2,
		"accounts_total": 1, "categories_total": 2, "tags_total": 1,
	}
	for k, v := range want {
		if body[k].(float64) != v {
			t.Fatalf("overview %s = %v want %v body=%s", k, body[k], v, raw)
		}
	}

	// health：DB 连通、在线 WS 用户数、UTC +00:00 时间。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/health", nil)
	if status != http.StatusOK || body["status"] != "ok" || body["db"] != "connected" ||
		body["online_ws_users"].(float64) != 0 ||
		!regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\+00:00$`).MatchString(body["time"].(string)) {
		t.Fatalf("health = %d %s", status, raw)
	}

	// RAG status/refresh：直接返回注入服务状态与调用计数。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status", nil)
	if status != http.StatusOK || body["source"] != "runtime-cache" || body["corpus_hash"] != "abc" || env.rag.checks != 0 {
		t.Fatalf("rag status = %d %s checks=%d", status, raw, env.rag.checks)
	}
	status, _, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status?check_latest=true", nil)
	if status != http.StatusOK || env.rag.checks != 1 {
		t.Fatalf("rag check = %d %s checks=%d", status, raw, env.rag.checks)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status?check_latest=notbool", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "rag bad bool")

	// devices：窗口/撤销/非 admin 过滤/排序/候选过滤。
	oldSeen := env.now.Add(-11 * time.Minute)
	freshSeen := env.now.Add(-1 * time.Minute)
	env.exec(`INSERT INTO devices(id, user_id, name, platform, app_version, os_version, device_model, last_ip,
		created_at, last_seen_at) VALUES ('dev-old-admin', ?, 'old-admin', 'android', '4.0.0', 'Android 15', 'Pixel', '10.0.0.1', ?, ?)`,
		adminID, store.FormatTime(env.now.Add(-48*time.Hour)), store.FormatTime(oldSeen))
	env.exec(`INSERT INTO devices(id, user_id, name, platform, app_version, os_version, device_model, last_ip,
		created_at, last_seen_at) VALUES ('dev-fresh-member', ?, 'fresh-member', 'ios', '4.1.0', 'iOS 18', 'iPhone', '10.0.0.2', ?, ?)`,
		memberID, store.FormatTime(env.now.Add(-24*time.Hour)), store.FormatTime(freshSeen))
	env.exec(`INSERT INTO devices(id, user_id, name, platform, created_at, last_seen_at, revoked_at)
		VALUES ('dev-revoked-member', ?, 'revoked-member', 'ios', ?, ?, ?)`,
		memberID, store.FormatTime(env.now), store.FormatTime(env.now), store.FormatTime(env.now))

	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices/online", nil)
	if status != http.StatusOK || body["count"].(float64) != 1 {
		t.Fatalf("online devices = %d %s", status, raw)
	}
	onlineItems := body["devices"].([]any)
	online0 := onlineItems[0].(map[string]any)
	exactKeys(t, online0, "id", "name", "platform", "lastSeenAt")
	if online0["id"] != adminDeviceID || online0["lastSeenAt"] != "2026-03-04T05:06:07+00:00" {
		t.Fatalf("online device item = %v", online0)
	}
	status, body, raw = env.send(memberTok, http.MethodGet, "/api/v1/admin/devices/online", nil)
	if status != http.StatusOK || body["count"].(float64) != 2 {
		t.Fatalf("member online devices = %d %s", status, raw)
	}
	_ = appDeviceID

	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 5 {
		t.Fatalf("admin devices = %d %s", status, raw)
	}
	adminItems := body["items"].([]any)
	if len(adminItems) != 5 {
		t.Fatalf("admin devices items len=%d", len(adminItems))
	}
	prevSeen := ""
	for i, it := range adminItems {
		row := it.(map[string]any)
		exactKeys(t, row, "id", "name", "platform", "app_version", "os_version", "device_model",
			"last_ip", "created_at", "last_seen_at", "is_online", "user_id", "user_email")
		seen := row["last_seen_at"].(string)
		if i > 0 && seen > prevSeen {
			t.Fatalf("devices not last_seen_at DESC: %s", raw)
		}
		prevSeen = seen
	}
	byID := func(items []any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, it := range items {
			row := it.(map[string]any)
			out[row["id"].(string)] = row
		}
		return out
	}
	adminByID := byID(adminItems)
	if adminByID["dev-old-admin"]["is_online"] != false || adminByID["dev-old-admin"]["user_email"] != "diag-admin@example.com" ||
		adminByID["dev-fresh-member"]["is_online"] != true || adminByID["dev-fresh-member"]["user_email"] != "diag-member@example.com" ||
		adminByID["dev-old-admin"]["app_version"] != "4.0.0" || adminByID[adminDeviceID]["is_online"] != true {
		t.Fatalf("admin devices mapping = %s", raw)
	}
	if _, exists := adminByID["dev-revoked-member"]; exists {
		t.Fatalf("revoked device listed: %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?q=OLD-ADMIN", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 1 ||
		body["items"].([]any)[0].(map[string]any)["id"] != "dev-old-admin" {
		t.Fatalf("devices q = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?user_id="+memberID, nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 2 {
		t.Fatalf("devices user filter = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?online_only=true", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 4 {
		t.Fatalf("devices online_only = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?active_within_days=0", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 5 {
		t.Fatalf("devices active_within_days=0 = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?limit=1&offset=1", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 5 || len(body["items"].([]any)) != 1 {
		t.Fatalf("devices page = %d %s", status, raw)
	}
	for _, q := range []string{"active_within_days=-1", "active_within_days=3651", "limit=0", "limit=501", "offset=-1", "online_only=maybe"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "devices "+q)
	}
	status, body, raw = env.send(memberTok, http.MethodGet, "/api/v1/admin/devices", nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 2 {
		t.Fatalf("member devices = %d %s", status, raw)
	}
	for _, it := range body["items"].([]any) {
		row := it.(map[string]any)
		if row["user_email"] != "diag-member@example.com" || row["user_id"] != memberID {
			t.Fatalf("member sees foreign device: %v", row)
		}
	}
	status, body, raw = env.send(memberTok, http.MethodGet, "/api/v1/admin/devices?user_id="+adminID, nil)
	if status != http.StatusOK || int(body["total"].(float64)) != 2 {
		t.Fatalf("member devices ignores user_id filter = %d %s", status, raw)
	}
	_ = memberDeviceID

	// sync/errors：只读自己的 sync_error/sync_conflict，id DESC 上限 200，camelCase。
	env.exec(`INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES (?, 'sync_error', '{"n":1}', ?)`,
		adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES (?, 'sync_conflict', '{"n":2}', ?)`,
		adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES (?, 'other', '{"n":3}', ?)`,
		adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES (?, 'sync_error', '{"n":4}', ?)`,
		memberID, store.FormatTime(env.now))
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/sync/errors", nil)
	if status != http.StatusOK || body["count"].(float64) != 2 {
		t.Fatalf("sync errors = %d %s", status, raw)
	}
	errItems := body["items"].([]any)
	first := errItems[0].(map[string]any)
	exactKeys(t, first, "id", "action", "metadata", "createdAt")
	if first["action"] != "sync_conflict" || first["metadata"].(map[string]any)["n"].(float64) != 2 ||
		first["createdAt"] != "2026-03-04T05:06:07+00:00" || errItems[1].(map[string]any)["action"] != "sync_error" {
		t.Fatalf("sync errors body = %s", raw)
	}
	status, body, raw = env.send(memberTok, http.MethodGet, "/api/v1/admin/sync/errors", nil)
	if status != http.StatusOK || body["count"].(float64) != 1 ||
		body["items"].([]any)[0].(map[string]any)["metadata"].(map[string]any)["n"].(float64) != 4 {
		t.Fatalf("member sync errors = %d %s", status, raw)
	}

	// logs：ring 过滤、字段形状、参数校验。
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:01+00:00", Level: "INFO", Logger: "src.routers.sync", Message: "hello sync", LedgerID: "l1"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:02+00:00", Level: "ERROR", Logger: "src.routers.read", Message: "boom read", UserID: "u1", DeviceID: "d1"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:03+00:00", Level: "DEBUG", Logger: "uvicorn.access", Message: "GET /health"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:04+00:00", Level: "WARN", Logger: "src.routers.sync", Message: "warning sync"})

	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?limit=2", nil)
	if status != http.StatusOK || body["capacity"].(float64) != 100 || body["latest_seq"].(float64) != 4 ||
		len(body["items"].([]any)) != 2 {
		t.Fatalf("logs default = %d %s", status, raw)
	}
	logItems := body["items"].([]any)
	if logItems[0].(map[string]any)["seq"].(float64) != 3 || logItems[1].(map[string]any)["seq"].(float64) != 4 {
		t.Fatalf("logs last two = %s", raw)
	}
	// 可选字段缺失显式为 null；不输出 schema 外字段。
	exactKeys(t, logItems[0].(map[string]any), "seq", "ts", "level", "logger", "message", "ledger_id", "user_id", "device_id")
	if logItems[0].(map[string]any)["ledger_id"] != nil || logItems[1].(map[string]any)["device_id"] != nil {
		t.Fatalf("logs optional fields not null: %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?level=ERROR", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 1 || body["items"].([]any)[0].(map[string]any)["seq"].(float64) != 2 {
		t.Fatalf("logs level ERROR = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?level=WARNING", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 2 {
		t.Fatalf("logs level WARNING = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?level=bogus", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 4 {
		t.Fatalf("logs invalid level ignored = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?q=SYNC", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 2 {
		t.Fatalf("logs q = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?source=uvicorn", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 1 || body["items"].([]any)[0].(map[string]any)["seq"].(float64) != 3 {
		t.Fatalf("logs source = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?source=src.routers.sync,uvicorn", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 3 {
		t.Fatalf("logs source OR = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?since_seq=2", nil)
	if status != http.StatusOK || len(body["items"].([]any)) != 2 || body["latest_seq"].(float64) != 4 {
		t.Fatalf("logs since_seq = %d %s", status, raw)
	}
	for _, q := range []string{"limit=0", "limit=1001", "since_seq=-1", "since_seq=abc"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "logs "+q)
	}
}

func TestAdminCleanupHTTPAndCompaction(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("clean-admin@example.com", "web")
	env.promoteAdmin(adminID)
	nowStr := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-cl', ?, 'CL1', 'Cleanup', 'CNY', 1, ?)`, adminID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-cl', ?, 'owner', ?)`, adminID, nowStr)
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, category_sync_id, category_name)
		VALUES ('l-cl', 'tx-cl', ?, 'expense', 12.5, ?, 'ghost-cat', 'Ghost')`, adminID, nowStr)
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, attachments_json)
		VALUES ('l-cl', 'tx-broken', ?, 'expense', 2, ?, '[{"cloudFileId":"ghost-file"},{"cloudFileId":"ghost-2"}]')`, adminID, nowStr)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, parent_name, parent_sync_id, source_change_id)
		VALUES (?, 'child-1', 'Child', 'expense', 2, 'Gone', 'gone-parent', 1)`, adminID)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (40, 'user', ?, NULL, ?, 'category', 'child-1', 'upsert', '{}', ?, 'd', ?)`, adminID, adminID, nowStr, nowStr)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (50, 'user', ?, NULL, ?, 'category', 'gone-parent', 'delete', '{}', ?, 'd', ?)`, adminID, adminID, nowStr, nowStr)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (900, 'ledger', 'l-cl', 'l-cl', ?, 'transaction', 'ghost-tx', 'upsert', '{}', ?, 'd', ?)`, adminID, nowStr, nowStr)
	env.exec(`INSERT INTO seq_counter(name, value) VALUES ('change_log', 900)
		ON CONFLICT(name) DO UPDATE SET value = 900`)

	status, scan, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/data-cleanup/scan", nil)
	if status != http.StatusOK {
		t.Fatalf("scan = %d %s", status, raw)
	}
	dbOrphans := scan["db_orphans"].([]any)
	fileOrphans := scan["file_orphans"].([]any)
	syncOrphans := scan["sync_orphans"].([]any)
	findOrphan := func(list []any, typ, rowID string) map[string]any {
		for _, it := range list {
			row := it.(map[string]any)
			if row["type"] == typ && row["row_id"] == rowID {
				return row
			}
		}
		return nil
	}
	txCat := findOrphan(dbOrphans, "tx_missing_category", "l-cl:tx-cl")
	catOrphan := findOrphan(dbOrphans, "category_missing_parent", adminID+":child-1")
	broken := findOrphan(fileOrphans, "tx_ref_broken_attachment", "l-cl:tx-broken")
	syncOrphan := findOrphan(syncOrphans, "sync_change_missing_entity", "900")
	if txCat == nil || catOrphan == nil || broken == nil || syncOrphan == nil {
		t.Fatalf("scan missing orphans: %s", raw)
	}
	if txCat["user_id"] != adminID || txCat["sync_id"] != "tx-cl" ||
		catOrphan["can_clean"] != true || !strings.Contains(catOrphan["subtitle"].(string), "已确认父分类删除") ||
		broken["size_bytes"] != nil ||
		syncOrphan["extra"].(map[string]any)["entity_type"] != "transaction" {
		t.Fatalf("scan orphan shapes: txCat=%v cat=%v broken=%v sync=%v", txCat, catOrphan, broken, syncOrphan)
	}
	if int(scan["total_count"].(float64)) != len(dbOrphans)+len(fileOrphans)+len(syncOrphans) {
		t.Fatalf("scan total_count = %v", scan["total_count"])
	}

	// 未知 type、缺字段、校验错误。
	status, body, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{map[string]any{"type": "bogus", "title": "t", "subtitle": "s"}},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "unknown orphan type: bogus", "clean unknown type")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "clean missing records")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{map[string]any{"type": "tx_missing_category", "subtitle": "s"}},
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "clean missing title")

	// 缺 extra 的单条失败不影响其余（失败项 key 与错误文本）。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{
			map[string]any{
				"type": "tx_missing_category", "title": "t", "subtitle": "s",
				"row_id": "l-cl:tx-cl", "sync_id": "tx-cl", "can_clean": true,
			},
			map[string]any{
				"type": "tx_missing_category", "title": "t", "subtitle": "s",
				"row_id": "l-cl:tx-cl", "sync_id": "tx-cl", "can_clean": true,
				"extra": map[string]any{"ledger_id": "l-cl", "sync_id": "tx-cl"},
			},
		},
	})
	if status != http.StatusOK || body["success_count"].(float64) != 1 {
		t.Fatalf("clean mixed = %d %s", status, raw)
	}
	failures := body["failures"].([]any)
	if len(failures) != 1 || failures[0].(map[string]any)["record_key"] != "tx_missing_category:l-cl:tx-cl" ||
		!strings.Contains(failures[0].(map[string]any)["error"].(string), "缺 ledger_id/sync_id") {
		t.Fatalf("clean failures = %s", raw)
	}
	if env.scalarString(`SELECT category_sync_id FROM read_tx_projection WHERE sync_id='tx-cl'`) != "" ||
		env.scalarString(`SELECT category_name FROM read_tx_projection WHERE sync_id='tx-cl'`) != "" {
		t.Fatalf("tx category fields not cleared")
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id='l-cl'`); n != 2 {
		t.Fatalf("tx bodies not preserved: %d", n)
	}

	// 清理分类孤儿：删除投影行 + 追加 delete 事件 + 压缩历史 upsert 事件。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{catOrphan},
	})
	if status != http.StatusOK || body["success_count"].(float64) != 1 || len(body["failures"].([]any)) != 0 {
		t.Fatalf("clean category = %d %s", status, raw)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM user_category_projection WHERE user_id=? AND sync_id='child-1'`, adminID); n != 0 {
		t.Fatalf("orphan category not deleted")
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE user_id=? AND entity_type='category'
		AND entity_sync_id='child-1' AND action != 'delete'`, adminID); n != 0 {
		t.Fatalf("upsert events not compacted: %d", n)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE user_id=? AND entity_type='category'
		AND entity_sync_id='child-1' AND action='delete' AND updated_by_device_id='admin-data-cleanup' AND seq > 50`, adminID); n != 1 {
		t.Fatalf("delete event missing: %d", n)
	}

	// 清理 tx 断链附件与 sync_change 孤儿。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{broken, syncOrphan},
	})
	if status != http.StatusOK || body["success_count"].(float64) != 2 {
		t.Fatalf("clean broken+sync = %d %s", status, raw)
	}
	if v := env.scalarString(`SELECT attachments_json FROM read_tx_projection WHERE sync_id='tx-broken'`); v != "" {
		t.Fatalf("broken attachments not stripped: %q", v)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE seq=900`); n != 0 {
		t.Fatalf("sync orphan change_log row not deleted")
	}
	// 已清理的记录再清理一次：分类不存在按成功幂等返回。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{
		"records": []any{catOrphan},
	})
	if status != http.StatusOK || body["success_count"].(float64) != 1 || len(body["failures"].([]any)) != 0 {
		t.Fatalf("clean already deleted category = %d %s", status, raw)
	}
}

// useStored 避免 io 未使用（其余测试文件已引入 helper 时仍保留独立导入）。
var _ = io.EOF

func TestAdminBackupsUploadListCreate(t *testing.T) {
	env := newAdminTestEnv(t, func(cfg *config.Config) {
		cfg.BackupMaxUploadBytes = 512
	})
	adminTok, _, adminID := env.register("bk-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, memberID := env.register("bk-member@example.com", "web")
	nowStr := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-bk', ?, 'EXT-BK', 'Backup', 'CNY', 1, ?)`, adminID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-bk', ?, 'owner', ?)`, adminID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-bk', ?, 'editor', ?)`, memberID, nowStr)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-member', ?, 'EXT-MEMBER', 'Member', 'CNY', 1, ?)`, memberID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-member', ?, 'owner', ?)`, memberID, nowStr)

	// upload-db：路径净化、metadata/note 拆分、审计、物理文件。
	status, body, raw := attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK", "note": "hello", "metadata": `{"foo":"bar","n":1}`},
		"file", `weird/na:me?.sqlite3`, "application/octet-stream", []byte("SQLDATA"))
	if status != http.StatusOK {
		t.Fatalf("upload-db = %d %s", status, raw)
	}
	exactKeys(t, body, "id", "ledger_id", "kind", "file_name", "content_type", "checksum", "size",
		"created_at", "created_by", "note", "metadata", "snapshot_id")
	sum := sha256.Sum256([]byte("SQLDATA"))
	if body["ledger_id"] != "EXT-BK" || body["kind"] != "db" || body["file_name"] != "na_me_.sqlite3" ||
		body["content_type"] != "application/octet-stream" || body["checksum"] != hex.EncodeToString(sum[:]) ||
		body["size"].(float64) != 7 || body["created_by"] != adminID || body["note"] != "hello" ||
		body["snapshot_id"] != nil || body["created_at"] != "2026-03-04T05:06:07+00:00" {
		t.Fatalf("upload-db body = %s", raw)
	}
	metaObj := body["metadata"].(map[string]any)
	if len(metaObj) != 2 || metaObj["foo"] != "bar" || metaObj["n"].(float64) != 1 {
		t.Fatalf("upload-db metadata = %v", metaObj)
	}
	dbArtifactID := body["id"].(string)
	storedPath := env.scalarString(`SELECT storage_path FROM backup_artifacts WHERE id=?`, dbArtifactID)
	wantPath := filepath.Join(env.cfg.BackupStorageDir, "EXT-BK", "db", dbArtifactID+"_na_me_.sqlite3")
	if storedPath != wantPath {
		t.Fatalf("stored path = %q want %q", storedPath, wantPath)
	}
	if data, err := os.ReadFile(wantPath); err != nil || string(data) != "SQLDATA" {
		t.Fatalf("stored db file = %q err=%v", data, err)
	}
	meta, actor, ledgerID := env.auditMetadata("backup_upload_db")
	if actor != adminID || !ledgerID.Valid || ledgerID.String != "l-bk" ||
		meta["ledgerId"] != "EXT-BK" || meta["artifactId"] != dbArtifactID || meta["size"].(float64) != 7 {
		t.Fatalf("upload-db audit meta=%v actor=%s ledger=%v", meta, actor, ledgerID)
	}

	// upload-db 错误顺序与文案。
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-NOPE"}, "file", "a.sqlite3", "application/octet-stream", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "upload-db unknown ledger before empty")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK"}, "file", "a.sqlite3", "application/octet-stream", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Backup file is empty", "upload-db empty")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK"}, "file", "a.sqlite3", "application/octet-stream", []byte(strings.Repeat("x", 513)))
	requireError(t, status, body, raw, http.StatusRequestEntityTooLarge, "", "Backup upload too large", "upload-db oversize")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK", "metadata": "{bad"}, "file", "a.sqlite3", "application/octet-stream", []byte("x"))
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Backup metadata must be valid JSON", "upload-db bad metadata json")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK", "metadata": "[1,2]"}, "file", "a.sqlite3", "application/octet-stream", []byte("x"))
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Backup metadata must be a JSON object", "upload-db metadata non-object")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK"}, "", "", "", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-db missing file")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{}, "file", "a.sqlite3", "application/octet-stream", []byte("x"))
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-db missing ledger_id")

	// 成员编辑器（非 owner）可以上传到可访问账本；但 artifacts 列表按 owner 维度过滤。
	status, body, raw = attMultipart(t, env.app, memberTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK"}, "file", "member.bin", "application/octet-stream", []byte("M"))
	if status != http.StatusOK || body["created_by"] != memberID || body["file_name"] != "member.bin" {
		t.Fatalf("member upload-db = %d %s", status, raw)
	}
	// app 用户（非成员，有 app_write）：认证/scope 通过，但账本不可访问 → 404。
	appTok, _, _ := env.register("bk-app@example.com", "app")
	status, body, raw = attMultipart(t, env.app, appTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-BK"}, "file", "app.bin", "application/octet-stream", []byte("A"))
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "app non-member upload-db")

	// upload-snapshot：content 原样保留 + metadata 合并 + 写备份快照表 + 文件校验。
	contentJSON := `{"items":[{"syncId":"t1"}],"accounts":[],"categories":[],"tags":[],"budgets":[]}`
	snapBody := map[string]any{
		"ledger_id": "EXT-BK",
		"payload":   map[string]any{"content": contentJSON, "extra": "x"},
		"note":      "snap note",
		"metadata":  map[string]any{"m": "v"},
	}
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", snapBody)
	if status != http.StatusOK {
		t.Fatalf("upload-snapshot = %d %s", status, raw)
	}
	snapshotID, _ := body["snapshot_id"].(string)
	snapArtifactID, _ := body["id"].(string)
	snapFile := env.scalarString(`SELECT storage_path FROM backup_artifacts WHERE id=?`, snapArtifactID)
	fileBytes, err := os.ReadFile(snapFile)
	if err != nil {
		t.Fatalf("read snapshot artifact: %v", err)
	}
	sum = sha256.Sum256(fileBytes)
	// Python 3.13.17 基准结果：
	// json.dumps(normalized, ensure_ascii=False, sort_keys=True) / sha256 / len。
	wantUploadSnapshot := `{"content": "{\"items\":[{\"syncId\":\"t1\"}],\"accounts\":[],\"categories\":[],\"tags\":[],\"budgets\":[]}", "extra": "x", "metadata": {"m": "v", "note": "snap note"}}`
	if string(fileBytes) != wantUploadSnapshot {
		t.Fatalf("upload snapshot file bytes = %q want %q", fileBytes, wantUploadSnapshot)
	}
	if hex.EncodeToString(sum[:]) != "458b34c0fcf7b0fb75d4ab4d3f2c49afbe353ceaac7e225ed18f8bb1439318df" || len(fileBytes) != 168 {
		t.Fatalf("upload snapshot checksum/size = %s/%d", hex.EncodeToString(sum[:]), len(fileBytes))
	}
	if snapshotID == "" || body["kind"] != "snapshot" || body["file_name"] != "EXT-BK-"+snapArtifactID+".json" ||
		body["content_type"] != "application/json" || body["checksum"] != hex.EncodeToString(sum[:]) ||
		int(body["size"].(float64)) != len(fileBytes) || body["note"] != "snap note" ||
		body["metadata"].(map[string]any)["m"] != "v" || len(body["metadata"].(map[string]any)) != 1 {
		t.Fatalf("upload-snapshot body = %s", raw)
	}
	var filePayload map[string]any
	if err := json.Unmarshal(fileBytes, &filePayload); err != nil {
		t.Fatalf("snapshot file json: %v", err)
	}
	if filePayload["content"] != contentJSON || filePayload["extra"] != "x" ||
		filePayload["metadata"].(map[string]any)["m"] != "v" ||
		filePayload["metadata"].(map[string]any)["note"] != "snap note" {
		t.Fatalf("snapshot file payload = %s", fileBytes)
	}
	var snapNote sql.NullString
	var snapStored string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT snapshot_json, note FROM backup_snapshots WHERE id=?`, snapshotID).Scan(&snapStored, &snapNote); err != nil {
		t.Fatalf("snapshot row: %v", err)
	}
	if snapStored != string(fileBytes) || snapNote.String != "snap note" {
		t.Fatalf("snapshot row json=%q note=%v file=%q", snapStored, snapNote, fileBytes)
	}
	meta, actor, ledgerID = env.auditMetadata("backup_upload_snapshot")
	if actor != adminID || ledgerID.String != "l-bk" || meta["snapshotId"] != snapshotID ||
		meta["artifactId"] != snapArtifactID || meta["ledgerId"] != "EXT-BK" {
		t.Fatalf("upload-snapshot audit meta=%v actor=%s ledger=%v", meta, actor, ledgerID)
	}

	// payload 无 content：自动包成 {"content": json.dumps(payload)}；metadata 合并 note。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{"a": 1}, "note": "n2", "metadata": map[string]any{"m": 2},
	})
	if status != http.StatusOK {
		t.Fatalf("upload-snapshot wrap = %d %s", status, raw)
	}
	wrappedFile := env.scalarString(`SELECT storage_path FROM backup_artifacts WHERE id=?`, body["id"].(string))
	wrappedRaw, _ := os.ReadFile(wrappedFile)
	// Python 3.13.17 oracle（ensure_ascii=False, sort_keys=True + int 保留）：
	// {"a":1} 包装进 content，metadata 为 {"m":2} 合并 note 后追加。
	wantWrapped := `{"content": "{\"a\": 1}", "metadata": {"m": 2, "note": "n2"}}`
	wantSum := sha256.Sum256([]byte(wantWrapped))
	wantChecksum := hex.EncodeToString(wantSum[:])
	if string(wrappedRaw) != wantWrapped {
		t.Fatalf("wrapped snapshot raw bytes = %q want %q", wrappedRaw, wantWrapped)
	}
	if wantChecksum != "958f4cc3bb4894b9fe6f3557f1cdb6ba58975dcfe5e6fb57321e47db6e1d5dee" || len(wrappedRaw) != 61 {
		t.Fatalf("wrapped oracle checksum/size drift: %s/%d", wantChecksum, len(wrappedRaw))
	}
	if body["checksum"] != wantChecksum || body["note"] != "n2" || body["metadata"].(map[string]any)["note"] != nil {
		t.Fatalf("wrapped response checksum/note = %s", raw)
	}
	// 响应原始 JSON 的数字类型：metadata.m 必须是整数 2（不是 2.0）。
	respDoc := parityDecodeNumber(t, raw).(map[string]any)
	if respDoc["metadata"].(map[string]any)["m"].(json.Number).String() != "2" || respDoc["size"].(json.Number).String() != "61" {
		t.Fatalf("wrapped response numeric tokens = %s", raw)
	}
	// 原始 TEXT 列逐字节核对（snapshot_json / metadata_json），不再 json.Unmarshal 自证。
	var storedSnap, storedMeta string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT snapshot_json FROM backup_snapshots WHERE id=?`, body["snapshot_id"].(string)).Scan(&storedSnap); err != nil {
		t.Fatalf("read wrapped snapshot_json: %v", err)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT metadata_json FROM backup_artifacts WHERE id=?`, body["id"].(string)).Scan(&storedMeta); err != nil {
		t.Fatalf("read wrapped metadata_json: %v", err)
	}
	if storedSnap != wantWrapped {
		t.Fatalf("backup_snapshots.snapshot_json raw = %q want %q", storedSnap, wantWrapped)
	}
	if storedMeta != `{"m": 2, "note": "n2"}` {
		t.Fatalf("backup_artifacts.metadata_json raw = %q", storedMeta)
	}

	// upload-snapshot 错误与边界。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-NOPE", "payload": map[string]any{},
	})
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "upload-snapshot unknown ledger")
	status, body, raw = env.send(appTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{},
	})
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "upload-snapshot app non-member")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{"content": "not-json"},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Snapshot content is not valid JSON", "upload-snapshot invalid content")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{"content": "[1,2]"},
	})
	requireError(t, status, body, raw, http.StatusBadRequest, "", "Snapshot content must be a JSON object", "upload-snapshot non-object content")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{"content": `{"pad":"` + strings.Repeat("x", 600) + `"}`},
	})
	requireError(t, status, body, raw, http.StatusRequestEntityTooLarge, "", "Backup upload too large", "upload-snapshot oversize")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK",
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-snapshot missing payload")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": "notdict",
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-snapshot payload non-dict")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-BK", "payload": map[string]any{}, "metadata": []any{1},
	})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-snapshot metadata non-dict")
	_ = snapshotID

	// 成员在自己账本上传快照；admin 看不到（owner 维度）。
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-MEMBER", "payload": map[string]any{"content": `{"items":[]}`},
	})
	if status != http.StatusOK {
		t.Fatalf("member upload snapshot own = %d %s", status, raw)
	}
	memberSnapArtifactID := body["id"].(string)

	// artifacts 列表：owner 维度、过滤与校验。
	status, artifacts, raw := env.sendArray(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts", nil)
	if status != http.StatusOK {
		t.Fatalf("artifacts = %d %s", status, raw)
	}
	// admin 的 EXT-BK：db1 + member-db + snapshot1 + wrapped snapshot = 4；不含 member 自有账本的产物。
	if len(artifacts) != 4 {
		t.Fatalf("artifacts len=%d raw=%s", len(artifacts), raw)
	}
	for _, art := range artifacts {
		if art["id"] == memberSnapArtifactID {
			t.Fatalf("owner-dimension violated: admin sees member ledger artifact")
		}
	}
	// 按筛选过滤。
	status, dbArtifacts, raw := env.sendArray(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?ledger_id=EXT-BK&kind=db", nil)
	if status != http.StatusOK || len(dbArtifacts) != 2 {
		t.Fatalf("artifacts db filter = %d %s", status, raw)
	}
	for _, art := range dbArtifacts {
		if art["kind"] != "db" || art["ledger_id"] != "EXT-BK" {
			t.Fatalf("artifacts db item = %v", art)
		}
	}
	status, snapArtifacts, raw := env.sendArray(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?ledger_id=EXT-BK&kind=snapshot", nil)
	if status != http.StatusOK || len(snapArtifacts) != 2 {
		t.Fatalf("artifacts snapshot filter = %d %s", status, raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?kind=", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "artifacts kind empty")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?kind=bogus", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "artifacts kind bogus")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?limit=0", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "artifacts limit 0")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/backups/artifacts?ledger_id=NOPE", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "artifacts unknown ledger")
	// member 列表只看自己拥有的账本（EXT-MEMBER 的 1 条），看不到自己上传到 EXT-BK 的产物。
	status, memberArtifacts, raw := env.sendArray(memberTok, http.MethodGet, "/api/v1/admin/backups/artifacts", nil)
	if status != http.StatusOK || len(memberArtifacts) != 1 ||
		memberArtifacts[0]["ledger_id"] != "EXT-MEMBER" {
		t.Fatalf("member artifacts = %d %s", status, raw)
	}
	// member 有 l-bk 的成员身份，ledger_id=EXT-BK 可访问，但 owner 维度过滤后为空。
	status, memberFiltered, raw := env.sendArray(memberTok, http.MethodGet, "/api/v1/admin/backups/artifacts?ledger_id=EXT-BK", nil)
	if status != http.StatusOK || len(memberFiltered) != 0 {
		t.Fatalf("member artifacts owner filter = %d %s", status, raw)
	}

	// create：无快照 404、取最新 upsert ledger_snapshot（忽略 delete）。
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "EXT-MEMBER"})
	requireError(t, status, body, raw, http.StatusNotFound, "", "No snapshot for ledger", "create no snapshot")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "EXT-NOPE"})
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "create unknown ledger")
	payload700 := `{"content":"{\"items\":[]}","v":700}`
	payload701 := `{"content":"{\"items\":[]}","v":701}`
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (700, 'ledger', 'l-bk', 'l-bk', ?, 'ledger_snapshot', 's700', 'upsert', ?, ?, 'd', ?)`, adminID, payload700, nowStr, nowStr)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (701, 'ledger', 'l-bk', 'l-bk', ?, 'ledger_snapshot', 's701', 'upsert', ?, ?, 'd', ?)`, adminID, payload701, nowStr, nowStr)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (702, 'ledger', 'l-bk', 'l-bk', ?, 'ledger_snapshot', 's702', 'delete', '{}', ?, 'd', ?)`, adminID, nowStr, nowStr)
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{
		"ledger_id": "EXT-BK", "note": "bk note",
	})
	if status != http.StatusOK {
		t.Fatalf("create backup = %d %s", status, raw)
	}
	exactKeys(t, body, "snapshot_id", "ledger_id", "created_at")
	createdSnapID := body["snapshot_id"].(string)
	if createdSnapID == "" || body["ledger_id"] != "EXT-BK" || body["created_at"] != "2026-03-04T05:06:07+00:00" {
		t.Fatalf("create backup body = %s", raw)
	}
	var createdSnapJSON, createdNote string
	var createdUser, createdLedger string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT snapshot_json, note, user_id, ledger_id FROM backup_snapshots WHERE id=?`, createdSnapID).
		Scan(&createdSnapJSON, &createdNote, &createdUser, &createdLedger); err != nil {
		t.Fatalf("created snapshot row: %v", err)
	}
	var parsedCreated map[string]any
	if err := json.Unmarshal([]byte(createdSnapJSON), &parsedCreated); err != nil || parsedCreated["v"].(float64) != 701 {
		t.Fatalf("created snapshot json = %s err=%v", createdSnapJSON, err)
	}
	if createdNote != "bk note" || createdUser != adminID || createdLedger != "l-bk" {
		t.Fatalf("created snapshot row note=%q user=%s ledger=%s", createdNote, createdUser, createdLedger)
	}
	meta, actor, ledgerID = env.auditMetadata("backup_create")
	if actor != adminID || ledgerID.String != "l-bk" || meta["ledgerId"] != "EXT-BK" || meta["snapshotId"] != createdSnapID {
		t.Fatalf("create backup audit meta=%v", meta)
	}
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/create", map[string]any{})
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "create missing ledger_id")
}

// 在不同 build tags 下消除未使用辅助项的告警
var (
	_ = sql.ErrNoRows
	_ = net.IPv4len
)

func startAdminListener(t *testing.T, app *fiber.App) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})
	return ln.Addr().String()
}

func (e *adminTestEnv) waitOnlineUsers(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.hub.OnlineUsers() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("online ws users = %d, want %d", e.hub.OnlineUsers(), want)
}

func (e *adminTestEnv) row(query string, args ...any) map[string]any {
	e.t.Helper()
	rows, err := e.store.DB().QueryContext(context.Background(), query, args...)
	if err != nil {
		e.t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		e.t.Fatalf("columns: %v", err)
	}
	if !rows.Next() {
		e.t.Fatalf("query %q returned no rows (err=%v)", query, rows.Err())
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		e.t.Fatalf("scan %q: %v", query, err)
	}
	out := make(map[string]any, len(cols))
	for i, col := range cols {
		out[col] = vals[i]
	}
	return out
}

func expectRow(t *testing.T, row map[string]any, want map[string]any, what string) {
	t.Helper()
	for k, v := range want {
		got, exists := row[k]
		if !exists {
			t.Fatalf("%s: missing column %s in %v", what, k, row)
		}
		if v == nil {
			if got != nil {
				t.Fatalf("%s: %s = %#v, want NULL", what, k, got)
			}
			continue
		}
		if got == nil || fmt.Sprintf("%v", got) != fmt.Sprintf("%v", v) {
			t.Fatalf("%s: %s = %#v, want %#v", what, k, got, v)
		}
	}
}

func TestAdminRestoreProjectionAndWS(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("restore-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, memberID := env.register("restore-member@example.com", "web")
	nowStr := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-r', ?, 'EXT-R', 'Restore', 'CNY', 1, ?)`, adminID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-r', ?, 'owner', ?)`, adminID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-r', ?, 'editor', ?)`, memberID, nowStr)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-o', ?, 'EXT-O', 'Other', 'CNY', 1, ?)`, memberID, nowStr)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-o', ?, 'owner', ?)`, memberID, nowStr)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-untouched', ?, 'EXT-U', 'Untouched', 'CNY', 1, ?)`, adminID, nowStr)

	// 预先存在的投影：t1/stale-bud 会被清零重建；a1/extra-acc/extra-cat/extra-tag 是 user-global 快照未列出的保留项；
	// c-child 旧图标用于验证重建时 GC 旧 attachment。
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, initial_balance, hidden)
		VALUES (?, 'a1', 'Cash', 'bank', 1, 0)`, adminID)
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES (?, 'extra-acc', 'Keep')`, adminID)
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES (?, 'dup-old1', 'Dup')`, adminID)
	env.exec(`INSERT INTO user_account_projection(user_id, sync_id, name) VALUES (?, 'dup-old2', 'Dup')`, adminID)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, icon_cloud_file_id)
		VALUES (?, 'c-child', 'Lunch', 'expense', 2, 'ico-old')`, adminID)
	env.exec(`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level) VALUES (?, 'extra-cat', 'KeepCat', 'expense', 1)`, adminID)
	env.exec(`INSERT INTO user_tag_projection(user_id, sync_id, name) VALUES (?, 'extra-tag', 'keep')`, adminID)
	env.exec(`INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, file_name, storage_path, attachment_kind, created_at)
		VALUES ('ico-old', NULL, ?, 'sha-old', 4, 'old.png', ?, 'category_icon', ?)`,
		adminID, filepath.Join(env.cfg.AttachmentStorageDir, "ico-old.png"), nowStr)
	if err := os.WriteFile(filepath.Join(env.cfg.AttachmentStorageDir, "ico-old.png"), []byte("old!"), 0o600); err != nil {
		t.Fatalf("write old icon: %v", err)
	}
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, attachments_json)
		VALUES ('l-r', 't1', ?, 'expense', 1, ?, 'old', '[{"cloudFileId":"ico-old"}]')`, adminID, nowStr)
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at)
		VALUES ('l-r', 'stale-tx', ?, 'expense', 1, ?)`, adminID, nowStr)
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at)
		VALUES ('l-untouched', 'keep-tx', ?, 'expense', 9, ?)`, adminID, nowStr)
	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, amount)
		VALUES ('l-r', 'stale-bud', ?, 'total', 1)`, adminID)
	env.exec(`INSERT INTO read_budget_projection(ledger_id, sync_id, user_id, budget_type, amount)
		VALUES ('l-untouched', 'keep-bud', ?, 'total', 9)`, adminID)

	snapshot := map[string]any{
		"accounts": []any{
			map[string]any{
				"syncId": "a1", "name": "Cash", "type": "cash", "currency": "CNY",
				"initialBalance": 100, "note": "  n  ", "creditLimit": "50.5", "billingDay": "12",
				"paymentDueDay": 20, "bankName": "Bank", "cardLastFour": "1234", "hidden": true,
			},
			map[string]any{
				"syncId": "a2", "name": "Card", "type": "credit", "currency": "USD",
				"initialBalance": 0, "hidden": false,
			},
			map[string]any{"syncId": "a3", "name": "Dup", "type": "cash", "currency": "CNY"},
			map[string]any{"syncId": "a4", "name": "Dup", "type": "cash", "currency": "CNY"},
		},
		"categories": []any{
			map[string]any{
				"syncId": "c-parent", "name": "Food", "kind": "expense", "level": 1,
				"sortOrder": 1, "icon": "x", "iconType": "emoji",
			},
			map[string]any{
				"syncId": "c-child", "name": "Lunch", "kind": "expense", "level": 2,
				"parentName": "Food", "sortOrder": 2,
			},
			map[string]any{
				"syncId": "c-orph", "name": "Loose", "kind": "expense", "level": 2,
				"parentSyncId": "missing-parent-keep",
			},
		},
		"tags": []any{
			map[string]any{"syncId": "tag1", "name": "work", "color": "#ff0000"},
		},
		"budgets": []any{
			map[string]any{
				"syncId": "b1", "type": "category", "categoryId": "c-child", "amount": "300",
				"period": "monthly", "startDay": 5, "enabled": false,
			},
			map[string]any{"syncId": "b2", "type": "total", "amount": 1000, "enabled": true},
		},
		"items": []any{
			map[string]any{
				"syncId": "t1", "type": "expense", "amount": "12.5",
				"happenedAt": "2026-01-02T03:04:05Z", "note": "  lunch  ", "categoryId": "c-child",
				"categoryName": "Lunch", "categoryKind": "expense", "accountName": "Cash",
				"tags": []any{"work", " food "}, "tagIds": []any{"tag1"},
				"attachments": []any{map[string]any{"cloudFileId": "f-new", "fileName": "a.png"}},
				"txIndex":     3, "createdByUserId": "u-creator", "excludeFromStats": true,
				"excludeFromBudget": true, "currencyCode": "USD", "nativeAmount": "2.5",
			},
			map[string]any{
				"syncId": "t2", "type": "transfer", "txType": "income", "amount": 20,
				"happenedAt": "2026-01-03 04:05:06", "fromAccountName": "Cash", "toAccountId": "a2",
				"note": "", "tags": []any{},
			},
			// t3: 精确 transfer → 清残留 accountId/accountName；保留 from/to 并做名称唯一回退。
			map[string]any{
				"syncId": "t3", "txType": "transfer", "amount": 5,
				"happenedAt": "2026-01-04T00:00:00Z", "accountId": "a2", "accountName": "Card",
				"fromAccountName": "Cash", "toAccountId": "a2",
			},
			// t4: txType 优先于 type（income≠transfer）→ 清 from/to；account 按唯一名 Card 回退。
			map[string]any{
				"syncId": "t4", "type": "transfer", "txType": "income", "amount": 7,
				"happenedAt": "2026-01-05T00:00:00Z", "accountName": "Card",
				"fromAccountName": "Cash", "toAccountId": "a2",
			},
			// t5: 空 txType 落空 → tx_type=transfer；清 account 残留，保留 from/to id。
			map[string]any{
				"syncId": "t5", "txType": "", "tx_type": "transfer", "type": "income", "amount": 8,
				"happenedAt": "2026-01-06T00:00:00Z", "accountId": "a2", "accountName": "Card",
				"fromAccountId": "a1", "toAccountId": "a2",
			},
			// t6: 非 transfer 清 from/to；重名 Dup 两个账户不唯一 → 不回退补 id。
			map[string]any{
				"syncId": "t6", "type": "expense", "amount": 9,
				"happenedAt": "2026-01-07T00:00:00Z", "accountName": "Dup", "fromAccountName": "Cash",
			},
			// t7: txType=" " 在 raw truthy 下为真（非 transfer）→ 清 from/to；但 _as_str trim 后
			// tx_type 列回落到 type="transfer"；两者含义不同。
			map[string]any{
				"syncId": "t7", "type": "transfer", "txType": " ", "amount": 10,
				"happenedAt": "2026-01-08T00:00:00Z", "accountId": "a2", "fromAccountId": "a1", "toAccountId": "a2",
			},
		},
	}
	contentBytes, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	status, body, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-R",
		"payload":   map[string]any{"content": string(contentBytes), "metadata": map[string]any{"source": "test"}},
	})
	if status != http.StatusOK {
		t.Fatalf("upload restore snapshot = %d %s", status, raw)
	}
	snapshotID := body["snapshot_id"].(string)
	// restore 前再插入一条投影，确认 truncate 清掉。
	env.exec(`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at)
		VALUES ('l-r', 'post-upload-tx', ?, 'expense', 1, ?)`, adminID, nowStr)

	// 权限：编辑成员（非 owner、非 admin）restore 404；未知快照 404。
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": snapshotID})
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "editor restore forbidden")
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "missing"})
	requireError(t, status, body, raw, http.StatusNotFound, "", "Snapshot not found", "restore missing snapshot")

	addr := startAdminListener(t, env.app)
	wsConn, wsStatus := dialWS(t, addr, adminTok)
	if wsStatus != http.StatusSwitchingProtocols {
		t.Fatalf("admin ws handshake = %d", wsStatus)
	}
	defer func() { _ = wsConn.conn.Close() }()
	env.waitOnlineUsers(t, 1)

	// 执行 restore。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{
		"snapshot_id": snapshotID, "device_id": "dev-restore",
	})
	if status != http.StatusOK || body["restored"] != true || body["ledger_id"] != "EXT-R" {
		t.Fatalf("restore = %d %s", status, raw)
	}
	exactKeys(t, body, "restored", "ledger_id", "change_id")
	changeID := int64(body["change_id"].(float64))
	if changeID <= 0 {
		t.Fatalf("restore change_id = %d", changeID)
	}
	// WS：只推给 owner；字段仅 type/serverCursor/serverTimestamp。
	frame, err := wsConn.readJSON(2 * time.Second)
	if err != nil {
		t.Fatalf("read restore ws frame: %v", err)
	}
	exactKeys(t, frame, "type", "serverCursor", "serverTimestamp")
	if frame["type"] != "backup_restore" || int64(frame["serverCursor"].(float64)) != changeID ||
		frame["serverTimestamp"] != "2026-03-04T05:06:07+00:00" {
		t.Fatalf("restore ws frame = %v", frame)
	}

	// change_log 行与投影 source_change_id。
	restoreChange := env.row(`SELECT seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id,
		action, payload, updated_by_device_id FROM change_log WHERE seq=?`, changeID)
	expectRow(t, restoreChange, map[string]any{
		"seq": changeID, "scope": "ledger", "scope_key": "l-r", "ledger_id": "l-r", "user_id": adminID,
		"entity_type": "ledger_snapshot", "entity_sync_id": "ledger_snapshot_restore", "action": "upsert",
		"updated_by_device_id": "dev-restore",
	}, "restore change_log")
	var storedPayload map[string]any
	if err := json.Unmarshal([]byte(restoreChange["payload"].(string)), &storedPayload); err != nil {
		t.Fatalf("restore payload json: %v raw=%v", err, restoreChange["payload"])
	}
	if storedPayload["content"] != string(contentBytes) || storedPayload["metadata"].(map[string]any)["source"] != "test" {
		t.Fatalf("restore payload = %v", storedPayload)
	}
	meta, actor, ledgerID := env.auditMetadata("backup_restore")
	if actor != adminID || !ledgerID.Valid || ledgerID.String != "l-r" || meta["snapshotId"] != snapshotID {
		t.Fatalf("restore audit meta=%v actor=%s ledger=%v", meta, actor, ledgerID)
	}

	// 交易投影：按快照重建，旧行/无用行清零。
	if n := env.scalarInt(`SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id='l-r'`); n != 7 {
		t.Fatalf("restored tx count = %d", n)
	}
	t1 := env.row(`SELECT user_id, tx_type, amount, happened_at, note, category_sync_id, category_name,
		category_kind, account_sync_id, account_name, from_account_sync_id, from_account_name,
		to_account_sync_id, to_account_name, tags_csv, tag_sync_ids_json, attachments_json, tx_index,
		created_by_user_id, last_edited_by_user_id, exclude_from_stats, exclude_from_budget,
		currency_code, native_amount, source_change_id
		FROM read_tx_projection WHERE ledger_id='l-r' AND sync_id='t1'`)
	expectRow(t, t1, map[string]any{
		"user_id": adminID, "tx_type": "expense", "amount": 12.5,
		"happened_at": "2026-01-02 03:04:05.000000", "note": "lunch",
		"category_sync_id": "c-child", "category_name": "Lunch", "category_kind": "expense",
		"account_sync_id": "a1", "account_name": "Cash",
		"from_account_sync_id": nil, "from_account_name": nil,
		"to_account_sync_id": nil, "to_account_name": nil,
		"tags_csv": "work,food", "tag_sync_ids_json": `["tag1"]`,
		"attachments_json": `[{"cloudFileId": "f-new", "fileName": "a.png"}]`,
		"tx_index":         3, "created_by_user_id": "u-creator", "last_edited_by_user_id": "u-creator",
		"exclude_from_stats": 1, "exclude_from_budget": 1,
		"currency_code": "USD", "native_amount": 2.5, "source_change_id": changeID,
	}, "restored t1")
	t2 := env.row(`SELECT user_id, tx_type, amount, happened_at, note, account_sync_id,
		from_account_sync_id, from_account_name, to_account_sync_id, to_account_name,
		tags_csv, tag_sync_ids_json, attachments_json, tx_index, created_by_user_id,
		last_edited_by_user_id, exclude_from_stats, exclude_from_budget, currency_code,
		native_amount FROM read_tx_projection WHERE ledger_id='l-r' AND sync_id='t2'`)
	expectRow(t, t2, map[string]any{
		"user_id": adminID, "tx_type": "income", "amount": 20,
		"happened_at": "2026-01-03 04:05:06.000000", "note": nil,
		"account_sync_id": nil, "from_account_sync_id": nil, "from_account_name": nil,
		"to_account_sync_id": nil, "to_account_name": nil,
		"tags_csv": nil, "tag_sync_ids_json": nil, "attachments_json": nil,
		"tx_index": 0, "created_by_user_id": nil, "last_edited_by_user_id": nil,
		"exclude_from_stats": 0, "exclude_from_budget": 0,
		"currency_code": nil, "native_amount": nil,
	}, "restored t2")
	assertTxAccounts := func(syncID string, want map[string]any) {
		t.Helper()
		row := env.row(`SELECT tx_type, account_sync_id, account_name, from_account_sync_id,
			from_account_name, to_account_sync_id, to_account_name
			FROM read_tx_projection WHERE ledger_id='l-r' AND sync_id=?`, syncID)
		expectRow(t, row, want, "restored "+syncID)
	}
	assertTxAccounts("t3", map[string]any{
		"tx_type": "transfer", "account_sync_id": nil, "account_name": nil,
		"from_account_sync_id": "a1", "from_account_name": "Cash",
		"to_account_sync_id": "a2", "to_account_name": nil,
	})
	assertTxAccounts("t4", map[string]any{
		"tx_type": "income", "account_sync_id": nil, "account_name": "Card",
		"from_account_sync_id": nil, "from_account_name": nil,
		"to_account_sync_id": nil, "to_account_name": nil,
	})
	assertTxAccounts("t5", map[string]any{
		"tx_type": "transfer", "account_sync_id": nil, "account_name": nil,
		"from_account_sync_id": "a1", "from_account_name": nil,
		"to_account_sync_id": "a2", "to_account_name": nil,
	})
	assertTxAccounts("t6", map[string]any{
		"tx_type": "expense", "account_sync_id": nil, "account_name": "Dup",
		"from_account_sync_id": nil, "from_account_name": nil,
		"to_account_sync_id": nil, "to_account_name": nil,
	})
	assertTxAccounts("t7", map[string]any{
		"tx_type": "transfer", "account_sync_id": "a2", "account_name": nil,
		"from_account_sync_id": nil, "from_account_name": nil,
		"to_account_sync_id": nil, "to_account_name": nil,
	})

	// 预算投影：ledger-scoped 重建。
	b1 := env.row(`SELECT user_id, budget_type, category_sync_id, amount, period, start_day, enabled, source_change_id
		FROM read_budget_projection WHERE ledger_id='l-r' AND sync_id='b1'`)
	expectRow(t, b1, map[string]any{
		"user_id": adminID, "budget_type": "category", "category_sync_id": "c-child",
		"amount": 300, "period": "monthly", "start_day": 5, "enabled": 0, "source_change_id": changeID,
	}, "restored b1")
	b2 := env.row(`SELECT budget_type, category_sync_id, amount, period, start_day, enabled
		FROM read_budget_projection WHERE ledger_id='l-r' AND sync_id='b2'`)
	expectRow(t, b2, map[string]any{
		"budget_type": "total", "category_sync_id": nil, "amount": 1000,
		"period": nil, "start_day": nil, "enabled": 1,
	}, "restored b2")

	// user-global 投影 upsert：字段归一化/类型转换/父子解析。
	a1 := env.row(`SELECT name, account_type, currency, initial_balance, note, credit_limit,
		billing_day, payment_due_day, bank_name, card_last_four, hidden, source_change_id
		FROM user_account_projection WHERE user_id=? AND sync_id='a1'`, adminID)
	expectRow(t, a1, map[string]any{
		"name": "Cash", "account_type": "cash", "currency": "CNY", "initial_balance": 100,
		"note": "n", "credit_limit": 50.5, "billing_day": 12, "payment_due_day": 20,
		"bank_name": "Bank", "card_last_four": "1234", "hidden": 1, "source_change_id": changeID,
	}, "restored a1")
	a2 := env.row(`SELECT name, account_type, currency, initial_balance, hidden, credit_limit
		FROM user_account_projection WHERE user_id=? AND sync_id='a2'`, adminID)
	expectRow(t, a2, map[string]any{
		"name": "Card", "account_type": "credit", "currency": "USD",
		"initial_balance": 0, "hidden": 0, "credit_limit": nil,
	}, "restored a2")
	if n := env.scalarInt(`SELECT COUNT(*) FROM user_account_projection WHERE user_id=?`, adminID); n != 7 {
		t.Fatalf("user accounts count = %d, want a1+a2+a3+a4+extra-acc+dup-old1+dup-old2", n)
	}
	cParent := env.row(`SELECT name, kind, level, sort_order, icon, icon_type, source_change_id
		FROM user_category_projection WHERE user_id=? AND sync_id='c-parent'`, adminID)
	expectRow(t, cParent, map[string]any{
		"name": "Food", "kind": "expense", "level": 1, "sort_order": 1,
		"icon": "x", "icon_type": "emoji", "source_change_id": changeID,
	}, "restored c-parent")
	cChild := env.row(`SELECT name, kind, level, sort_order, parent_name, parent_sync_id,
		icon_cloud_file_id FROM user_category_projection WHERE user_id=? AND sync_id='c-child'`, adminID)
	expectRow(t, cChild, map[string]any{
		"name": "Lunch", "kind": "expense", "level": 2, "sort_order": 2,
		"parent_name": "Food", "parent_sync_id": "c-parent", "icon_cloud_file_id": nil,
	}, "restored c-child")
	cOrph := env.row(`SELECT name, parent_name, parent_sync_id FROM user_category_projection
		WHERE user_id=? AND sync_id='c-orph'`, adminID)
	expectRow(t, cOrph, map[string]any{
		"name": "Loose", "parent_name": nil, "parent_sync_id": "missing-parent-keep",
	}, "restored c-orph")
	if n := env.scalarInt(`SELECT COUNT(*) FROM user_category_projection WHERE user_id=?`, adminID); n != 4 {
		t.Fatalf("user categories count = %d, want c-parent+c-child+c-orph+extra-cat", n)
	}
	tagRow := env.row(`SELECT name, color, source_change_id FROM user_tag_projection WHERE user_id=? AND sync_id='tag1'`, adminID)
	expectRow(t, tagRow, map[string]any{"name": "work", "color": "#ff0000", "source_change_id": changeID}, "restored tag1")
	if n := env.scalarInt(`SELECT COUNT(*) FROM user_tag_projection WHERE user_id=?`, adminID); n != 2 {
		t.Fatalf("user tags count = %d", n)
	}

	// 重建时旧分类图标附件被 GC（行与物理文件都清理），旧投影附件引用也随之消失。
	if n := env.scalarInt(`SELECT COUNT(*) FROM attachment_files WHERE id='ico-old'`); n != 0 {
		t.Fatalf("old category icon attachment not GC'd: %d", n)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.AttachmentStorageDir, "ico-old.png")); !os.IsNotExist(err) {
		t.Fatalf("old category icon file not removed: %v", err)
	}

	// 其它账本投影不受影响。
	keepTx := env.row(`SELECT amount, source_change_id FROM read_tx_projection WHERE ledger_id='l-untouched' AND sync_id='keep-tx'`)
	expectRow(t, keepTx, map[string]any{"amount": 9, "source_change_id": 0}, "untouched tx")
	keepBud := env.row(`SELECT amount, source_change_id FROM read_budget_projection WHERE ledger_id='l-untouched' AND sync_id='keep-bud'`)
	expectRow(t, keepBud, map[string]any{"amount": 9, "source_change_id": 0}, "untouched budget")

	// admin 可 restore 他人账本：重建行 user_id 用 ledger owner；WS 通知 owner（不是 operator）。
	status, body, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-O",
		"payload":   map[string]any{"content": `{"items":[{"syncId":"o-tx","type":"expense","amount":5,"happenedAt":"2026-02-01T00:00:00Z"}]}`},
	})
	if status != http.StatusOK {
		t.Fatalf("upload EXT-O snapshot = %d %s", status, raw)
	}
	otherSnapshotID := body["snapshot_id"].(string)
	memberWS, memberStatus := dialWS(t, addr, memberTok)
	if memberStatus != http.StatusSwitchingProtocols {
		t.Fatalf("member ws handshake = %d", memberStatus)
	}
	defer func() { _ = memberWS.conn.Close() }()
	env.waitOnlineUsers(t, 2)
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{
		"snapshot_id": otherSnapshotID,
	})
	if status != http.StatusOK || body["ledger_id"] != "EXT-O" {
		t.Fatalf("admin restore other ledger = %d %s", status, raw)
	}
	otherChangeID := int64(body["change_id"].(float64))
	otherFrame, err := memberWS.readJSON(2 * time.Second)
	if err != nil {
		t.Fatalf("member read restore ws frame: %v", err)
	}
	if otherFrame["type"] != "backup_restore" || int64(otherFrame["serverCursor"].(float64)) != otherChangeID {
		t.Fatalf("member restore frame = %v", otherFrame)
	}
	otherTx := env.row(`SELECT user_id, tx_type, amount, happened_at, source_change_id FROM read_tx_projection
		WHERE ledger_id='l-o' AND sync_id='o-tx'`)
	expectRow(t, otherTx, map[string]any{
		"user_id": memberID, "tx_type": "expense", "amount": 5,
		"happened_at": "2026-02-01 00:00:00.000000", "source_change_id": otherChangeID,
	}, "restored o-tx owner projection")
}
