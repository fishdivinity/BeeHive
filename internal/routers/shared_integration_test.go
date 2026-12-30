package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/ledger"
	readsvc "github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
)

// ---- 共享账本集成测试脚手架 ----

type sharedTestEnv struct {
	t             *testing.T
	app           *fiber.App
	auth          *Auth
	store         *store.Store
	hub           *WSHub
	shared        *Shared
	metrics       *httpx.Metrics
	cfg           *config.Config
	path          string
	now           time.Time
	mcp           *MCP
	mcpBroadcasts []map[string]any
}

func sharedTestConfig(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	return &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "test",
		APIPrefix:                 "/api/v1",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:              "HS256",
		AccessTokenExpireMinutes:  1440,
		RefreshTokenExpireDays:    30,
		RateLimitWindowSeconds:    60,
		RateLimitMaxRequests:      2000,
		AllowAppRWScopes:          true,
		RegistrationEnabled:       true,
		TOTPIssuerName:            "BeeCount",
		AttachmentStorageDir:      filepath.Join(root, "attachments"),
		BackupStorageDir:          filepath.Join(root, "backups"),
		BackupStagingDir:          filepath.Join(root, "backup-staging"),
		RestoreDir:                filepath.Join(root, "restore"),
		InviteShareOrigin:         "",
		AIPrivateNetworkAllowlist: "127.0.0.1/32,::1/128",
		ExchangeRateCacheTTLHours: 12,
	}
}

func newSharedTestEnv(t *testing.T, mutate func(*config.Config), opts ...func(*ledger.Options)) *sharedTestEnv {
	t.Helper()
	cfg := sharedTestConfig(t)
	if mutate != nil {
		mutate(cfg)
	}
	path := filepath.Join(t.TempDir(), "shared.db")
	ctx := context.Background()
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	env := &sharedTestEnv{
		t: t, store: st, cfg: cfg, path: path,
		now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	t.Cleanup(func() { _ = st.Close() })
	nowFn := func() time.Time { return env.now }
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: nowFn, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	metrics := httpx.NewMetrics()
	hub := NewWSHub(metrics)
	syncSvc, err := NewSync(authSvc, hub)
	if err != nil {
		t.Fatalf("sync service: %v", err)
	}
	readService := readsvc.New(st)
	readRouter, err := NewRead(authSvc, readService)
	if err != nil {
		t.Fatalf("read router: %v", err)
	}
	writeSvc, err := NewWrite(authSvc, hub)
	if err != nil {
		t.Fatalf("write service: %v", err)
	}
	ledgerOpts := ledger.Options{
		Now:         nowFn,
		ShareOrigin: cfg.InviteShareOrigin,
		APIPrefix:   cfg.APIPrefixOrDefault(),
		Metrics:     metrics,
	}
	for _, apply := range opts {
		apply(&ledgerOpts)
	}
	sharedSvc, err := newSharedWith(authSvc, hub, ledgerOpts)
	if err != nil {
		t.Fatalf("shared service: %v", err)
	}

	app := fiber.New(fiber.Config{
		AppName:      cfg.AppName,
		ErrorHandler: httpx.ErrorHandler,
		BodyLimit:    bodyLimit(cfg),
	})
	httpx.Install(app, httpx.Deps{})
	registrar, err := NewRegistrar(app, cfg.APIPrefixOrDefault(), false)
	if err != nil {
		t.Fatalf("registrar: %v", err)
	}
	probes := Probes{Config: cfg, Metrics: metrics, VersionPolicy: policy, Ready: st.Ping}
	registrar.MustHandle("GET /healthz", probes.Healthz)
	registrar.MustHandle("GET /ready", probes.ReadyHandler)
	registrar.MustHandle("GET /metrics", probes.MetricsText)
	registrar.MustHandle("GET /api/v1/version", probes.VersionHandler)
	registrar.MustHandle("GET /api/v1/web-config", probes.WebConfig)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource", probes.OAuthProtectedResource)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource/{path:path}", probes.OAuthProtectedResource)
	if err := authSvc.Register(registrar); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	if err := syncSvc.Register(registrar); err != nil {
		t.Fatalf("register sync: %v", err)
	}
	if err := readRouter.Register(registrar); err != nil {
		t.Fatalf("register read: %v", err)
	}
	if err := writeSvc.Register(registrar); err != nil {
		t.Fatalf("register write: %v", err)
	}
	if err := sharedSvc.Register(registrar); err != nil {
		t.Fatalf("register shared: %v", err)
	}
	attachmentsSvc, err := NewAttachments(authSvc, hub, cfg)
	if err != nil {
		t.Fatalf("attachments service: %v", err)
	}
	if err := attachmentsSvc.Register(registrar); err != nil {
		t.Fatalf("register attachments: %v", err)
	}
	aiSvc := NewAIService(authSvc, cfg, nil, attach.NewImageCache(st, cfg.AttachmentStorageDir, nowFn, attach.DefaultImageCacheTTL), nil)
	aiRouter, err := NewAI(authSvc, hub, aiSvc)
	if err != nil {
		t.Fatalf("ai router: %v", err)
	}
	if err := aiRouter.Register(registrar); err != nil {
		t.Fatalf("register ai: %v", err)
	}
	importSvc, err := NewImport(authSvc, hub, writeSvc.engine)
	if err != nil {
		t.Fatalf("import service: %v", err)
	}
	if err := importSvc.Register(registrar); err != nil {
		t.Fatalf("register import: %v", err)
	}
	profileSvc, err := NewProfile(authSvc, hub, cfg)
	if err != nil {
		t.Fatalf("profile service: %v", err)
	}
	if err := profileSvc.Register(registrar); err != nil {
		t.Fatalf("register profile: %v", err)
	}
	registerNotificationsForTest(t, authSvc, registrar, nil)
	adminSvc, err := NewAdmin(authSvc, hub)
	if err != nil {
		t.Fatalf("admin service: %v", err)
	}
	if err := adminSvc.Register(registrar); err != nil {
		t.Fatalf("register admin: %v", err)
	}
	mcpSvc, err := NewMCP(MCPDeps{
		Auth: authSvc, Config: cfg, WriteEngine: writeSvc.engine, Read: readService,
		Attachments: attachmentsSvc.svc, AI: aiSvc, Hub: hub, Clock: nowFn,
		BroadcastHook: func(userID string, payload map[string]any) {
			env.mcpBroadcasts = append(env.mcpBroadcasts, payload)
		},
	})
	if err != nil {
		t.Fatalf("mcp service: %v", err)
	}
	if err := mcpSvc.Register(registrar); err != nil {
		t.Fatalf("register mcp: %v", err)
	}
	if err := registrar.Finish(); err != nil {
		t.Fatalf("registrar finish: %v", err)
	}
	if err := registrar.RegisterNotFound(func(c fiber.Ctx) error {
		return httpx.NewError(http.StatusNotFound, "Not Found")
	}); err != nil {
		t.Fatalf("register not found: %v", err)
	}
	env.app = app
	env.auth = authSvc
	env.hub = hub
	env.shared = sharedSvc
	env.metrics = metrics
	env.mcp = mcpSvc
	return env
}

func (e *sharedTestEnv) advance(d time.Duration) { e.now = e.now.Add(d) }

func (e *sharedTestEnv) send(token, method, path string, body any) (int, map[string]any, []byte) {
	e.t.Helper()
	h := map[string]string{}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return authRequest(e.t, e.app, method, path, body, h)
}

// metricsRaw 读取 /metrics 文本；测试 app 的 /metrics 与 Shared 共用同一 Metrics 实例。
func (e *sharedTestEnv) metricsRaw() string {
	e.t.Helper()
	status, _, raw := e.send("", http.MethodGet, "/metrics", nil)
	if status != http.StatusOK {
		e.t.Fatalf("GET /metrics: status=%d body=%s", status, raw)
	}
	return string(raw)
}

// metricValue 返回指定序列（不含值本身，如 `name{label="x"}` 或 `name`）当前值；不存在为 0。
func (e *sharedTestEnv) metricValue(series string) float64 {
	e.t.Helper()
	prefix := series + " "
	for line := range strings.SplitSeq(e.metricsRaw(), "\n") {
		if after, ok := strings.CutPrefix(line, prefix); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(after), 64)
			if err != nil {
				e.t.Fatalf("parse metric %q line %q: %v", series, line, err)
			}
			return value
		}
	}
	return 0
}

func sharedWantMetricLine(t *testing.T, text, series string, want float64) {
	t.Helper()
	wantLine := series + " " + strconv.FormatFloat(want, 'g', -1, 64)
	if slices.Contains(strings.Split(text, "\n"), wantLine) {
		return
	}
	t.Fatalf("missing exact metric line %q", wantLine)
}

func (e *sharedTestEnv) register(email, clientType string) (token, userID string) {
	e.t.Helper()
	status, parsed, raw := authRequest(e.t, e.app, http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": email, "password": "pw123456", "client_type": clientType,
		"device_name": "dev-" + clientType, "platform": clientType, "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		e.t.Fatalf("register %s: %d %s", email, status, raw)
	}
	token, _ = parsed["access_token"].(string)
	user, _ := parsed["user"].(map[string]any)
	userID, _ = user["id"].(string)
	if token == "" || userID == "" {
		e.t.Fatalf("register %s missing token/user: %v", email, parsed)
	}
	return token, userID
}

func (e *sharedTestEnv) login(email, clientType string) string {
	e.t.Helper()
	status, parsed, raw := authRequest(e.t, e.app, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "pw123456", "client_type": clientType,
		"device_name": "login-" + clientType, "platform": clientType, "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		e.t.Fatalf("login %s: %d %s", email, status, raw)
	}
	token, _ := parsed["access_token"].(string)
	if token == "" {
		e.t.Fatalf("login %s missing token: %v", email, parsed)
	}
	return token
}

func (e *sharedTestEnv) createLedger(token, ledgerID, name, currency string, monthStartDay int) {
	e.t.Helper()
	status, _, raw := e.send(token, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": ledgerID, "ledger_name": name, "currency": currency, "month_start_day": monthStartDay,
	})
	if status != http.StatusOK {
		e.t.Fatalf("create ledger %s: %d %s", ledgerID, status, raw)
	}
}

func (e *sharedTestEnv) createInvite(token, ledgerID string, body any) string {
	e.t.Helper()
	status, parsed, raw := e.send(token, http.MethodPost, "/api/v1/ledgers/"+ledgerID+"/invites", body)
	if status != http.StatusCreated {
		e.t.Fatalf("create invite %s: %d %s", ledgerID, status, raw)
	}
	code, _ := parsed["code"].(string)
	if code == "" {
		e.t.Fatalf("create invite %s missing code: %s", ledgerID, raw)
	}
	return code
}

func (e *sharedTestEnv) addMember(ownerToken, ledgerID, memberToken string) {
	e.t.Helper()
	code := e.createInvite(ownerToken, ledgerID, map[string]any{})
	status, _, raw := e.send(memberToken, http.MethodPost, "/api/v1/invites/"+code+"/accept", nil)
	if status != http.StatusOK {
		e.t.Fatalf("accept invite %s: %d %s", ledgerID, status, raw)
	}
}

func (e *sharedTestEnv) ledgerInternalID(ledgerID, ownerID string) string {
	e.t.Helper()
	var id string
	err := e.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(),
			`SELECT id FROM ledgers WHERE external_id = ? AND user_id = ?`, ledgerID, ownerID).Scan(&id)
	})
	if err != nil {
		e.t.Fatalf("ledger internal id %s: %v", ledgerID, err)
	}
	return id
}

func (e *sharedTestEnv) setProfile(userID string, displayName, avatarFileID *string, avatarVersion int) {
	e.t.Helper()
	var displayArg, avatarArg any
	if displayName != nil {
		displayArg = *displayName
	}
	if avatarFileID != nil {
		avatarArg = *avatarFileID
	}
	err := e.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO user_profiles(user_id, display_name, avatar_file_id, avatar_version, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(user_id) DO UPDATE SET display_name = excluded.display_name,
				avatar_file_id = excluded.avatar_file_id, avatar_version = excluded.avatar_version,
				updated_at = excluded.updated_at`,
			userID, displayArg, avatarArg, avatarVersion, store.FormatTime(e.now))
		return err
	})
	if err != nil {
		e.t.Fatalf("seed profile %s: %v", userID, err)
	}
}

func sharedWantError(t *testing.T, status int, body map[string]any, raw []byte, wantStatus int, wantMessage, what string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("%s: status=%d want=%d body=%s", what, status, wantStatus, raw)
	}
	detail, _ := body["detail"].(string)
	if detail != wantMessage {
		t.Fatalf("%s: detail=%q want=%q body=%s", what, detail, wantMessage, raw)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj == nil || errObj["message"] != wantMessage {
		t.Fatalf("%s: error envelope mismatch body=%s", what, raw)
	}
}

func sharedWantKeys(t *testing.T, m map[string]any, want ...string) {
	t.Helper()
	if len(m) != len(want) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		t.Fatalf("keys=%v want=%v", keys, want)
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %q", k)
		}
	}
}

func sharedArray(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("parse array response: %v body=%s", err, raw)
	}
	return out
}

func sharedValidInviteCode(code string) bool {
	if len(code) != ledger.InviteCodeLength {
		return false
	}
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for _, r := range code {
		if !strings.ContainsRune(alphabet, r) {
			return false
		}
	}
	return true
}

func startSharedListener(t *testing.T, app *fiber.App) string {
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

func dialSharedWS(t *testing.T, addr, token string) *wsTestClient {
	t.Helper()
	client, status := dialWS(t, addr, token)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("dial ws status=%d", status)
	}
	// ping/pong 确认连接已进入 hub（handshake 响应先于 hub.add 写出）。
	if err := client.writeFrame(wsOpText, []byte(`{"type":"ping"}`)); err != nil {
		_ = client.conn.Close()
		t.Fatalf("ws ping: %v", err)
	}
	pong, err := client.readJSON(2 * time.Second)
	if err != nil || pong["type"] != "pong" {
		_ = client.conn.Close()
		t.Fatalf("ws pong=%v err=%v", pong, err)
	}
	return client
}

func readSharedFrame(t *testing.T, client *wsTestClient, what string) map[string]any {
	t.Helper()
	frame, err := client.readJSON(2 * time.Second)
	if err != nil {
		t.Fatalf("%s: read ws frame: %v", what, err)
	}
	return frame
}

func expectNoSharedFrame(t *testing.T, client *wsTestClient, what string) {
	t.Helper()
	if _, _, err := client.readFrame(150 * time.Millisecond); err == nil {
		t.Fatalf("%s: unexpected ws frame", what)
	} else {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("%s: unexpected ws close/error: %v", what, err)
		}
	}
}

func wantMemberChange(t *testing.T, frame map[string]any, ledgerID, changeType string, extraKeys ...string) {
	t.Helper()
	if frame["type"] != "member_change" || frame["ledgerId"] != ledgerID || frame["changeType"] != changeType {
		t.Fatalf("member_change frame = %v want ledger=%s changeType=%s", frame, ledgerID, changeType)
	}
	want := append([]string{"type", "ledgerId", "changeType"}, extraKeys...)
	sharedWantKeys(t, frame, want...)
}

// ---- 邀请：创建/列表/预览/接受/撤销/过期/限额/WS ----

func TestSharedInvitesLifecycleHTTPWSAndErrors(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	editorToken, editorID := env.register("editor@example.com", "app")
	outsiderToken, outsiderID := env.register("outsider@example.com", "app")
	ownerApp := env.login("owner@example.com", "app")
	env.createLedger(ownerToken, "L01", "Family", "CNY", 1)
	env.setProfile(ownerID, new("Owner Display"), nil, 0)
	base := "/api/v1/ledgers/L01"

	// 未认证 401。
	status, body, raw := env.send("", http.MethodGet, base+"/invites", nil)
	sharedWantError(t, status, body, raw, http.StatusUnauthorized, "Not authenticated", "unauth list invites")

	// 非成员创建邀请 -> 404（不泄露账本存在性）。
	status, body, raw = env.send(outsiderToken, http.MethodPost, base+"/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "non-member create invite")

	// 请求体校验 422。
	for i, tc := range []struct {
		body any
	}{
		{map[string]any{"role": "viewer"}},
		{map[string]any{"role": nil}},
		{map[string]any{"role": 3}},
		{map[string]any{"expires_in_hours": 0}},
		{map[string]any{"expires_in_hours": 169}},
		{map[string]any{"expires_in_hours": nil}},
		{map[string]any{"expires_in_hours": 1.5}},
		{nil},
	} {
		status, _, raw = env.send(ownerToken, http.MethodPost, base+"/invites", tc.body)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("invite create validation %d: status=%d body=%s", i, status, raw)
		}
	}

	// 仅 web_read 的令牌写端点 403；PAT 一律 403。
	readOnly, err := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_read"}, "web", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(readOnly, http.MethodPost, base+"/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusForbidden, "Insufficient scope", "web_read only create invite")
	status, patBody, raw := env.send(ownerToken, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "mcp", "scopes": []string{"mcp:read"}})
	if status != http.StatusCreated {
		t.Fatalf("create pat: %d %s", status, raw)
	}
	patToken, _ := patBody["token"].(string)
	status, body, raw = env.send(patToken, http.MethodGet, base+"/members", nil)
	sharedWantError(t, status, body, raw, http.StatusForbidden, "PAT can only be used for MCP endpoints", "pat on members")

	// 创建（默认 role=editor / 24h），字段与时间 +00:00。
	t0 := env.now
	status, created1, raw := env.send(ownerToken, http.MethodPost, base+"/invites", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("create invite: %d %s", status, raw)
	}
	sharedWantKeys(t, created1, "code", "formatted_code", "target_role", "expires_at", "share_url", "created_at")
	code1, _ := created1["code"].(string)
	if !sharedValidInviteCode(code1) {
		t.Fatalf("invite code %q violates alphabet/length", code1)
	}
	if created1["formatted_code"] != code1[:3]+" "+code1[3:] {
		t.Fatalf("formatted_code = %v", created1["formatted_code"])
	}
	if created1["target_role"] != "editor" || created1["created_at"] != httpx.FormatTime(t0) ||
		created1["expires_at"] != httpx.FormatTime(t0.Add(24*time.Hour)) ||
		created1["share_url"] != "https://count.beejz.com/invite/"+code1 {
		t.Fatalf("created invite fields = %v", created1)
	}
	if !strings.HasSuffix(created1["expires_at"].(string), "+00:00") {
		t.Fatalf("expires_at must be +00:00: %v", created1["expires_at"])
	}

	// 2h 过期；app_write scope 可用。
	env.advance(time.Second)
	status, created2, raw := env.send(ownerApp, http.MethodPost, base+"/invites",
		map[string]any{"role": "editor", "expires_in_hours": 2})
	if status != http.StatusCreated {
		t.Fatalf("create invite app_write: %d %s", status, raw)
	}
	code2, _ := created2["code"].(string)
	if created2["expires_at"] != httpx.FormatTime(env.now.Add(2*time.Hour)) {
		t.Fatalf("2h expires_at = %v", created2["expires_at"])
	}
	env.advance(time.Second)
	code3 := env.createInvite(ownerToken, "L01", map[string]any{})

	// 列表只含 active，按 created_at DESC；仅 owner。
	status, _, raw = env.send(ownerToken, http.MethodGet, base+"/invites", nil)
	if status != http.StatusOK {
		t.Fatalf("list invites: %d %s", status, raw)
	}
	items := sharedArray(t, raw)
	if len(items) != 3 {
		t.Fatalf("list invites len=%d body=%s", len(items), raw)
	}
	if items[0]["code"] != code3 || items[1]["code"] != code2 || items[2]["code"] != code1 {
		t.Fatalf("invite list order = %v", items)
	}
	sharedWantKeys(t, items[0], "code", "formatted_code", "target_role", "expires_at", "created_at", "invited_by_user_id", "share_url")
	if items[0]["invited_by_user_id"] != ownerID || items[0]["share_url"] != "https://count.beejz.com/invite/"+code3 {
		t.Fatalf("invite list item = %v", items[0])
	}
	status, body, raw = env.send(editorToken, http.MethodGet, base+"/invites", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "non-owner list invites")
	status, _, raw = env.send(readOnly, http.MethodGet, base+"/invites", nil)
	if status != http.StatusOK {
		t.Fatalf("web_read list invites: %d %s", status, raw)
	}

	// 预览：输入归一化（小写+横线）、响应字段与邀请人展示名。
	variant1 := strings.ToLower(code1[:3] + "-" + code1[3:])
	status, preview, raw := env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+variant1+"/preview", nil)
	if status != http.StatusOK {
		t.Fatalf("preview invite: %d %s", status, raw)
	}
	sharedWantKeys(t, preview, "code", "ledger_external_id", "ledger_name", "ledger_currency", "invited_by_display", "target_role", "expires_at")
	if preview["code"] != code1 || preview["ledger_external_id"] != "L01" || preview["ledger_name"] != "Family" ||
		preview["ledger_currency"] != "CNY" || preview["invited_by_display"] != "Owner Display" ||
		preview["target_role"] != "editor" || preview["expires_at"] != httpx.FormatTime(t0.Add(24*time.Hour)) {
		t.Fatalf("preview body = %v", preview)
	}
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/WWWWWW/preview", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "preview unknown")

	// 接受邀请：真实 WS 观察 joined 帧（成员 + 新成员都收到）。
	addr := startSharedListener(t, env.app)
	ownerWS := dialSharedWS(t, addr, ownerToken)
	editorWS := dialSharedWS(t, addr, editorToken)
	outsiderWS := dialSharedWS(t, addr, outsiderToken)
	status, accepted, raw := env.send(editorToken, http.MethodPost, "/api/v1/invites/"+variant1+"/accept", nil)
	if status != http.StatusOK {
		t.Fatalf("accept invite: %d %s", status, raw)
	}
	sharedWantKeys(t, accepted, "ledger_external_id", "ledger_name", "ledger_currency", "role", "member_count")
	if accepted["ledger_external_id"] != "L01" || accepted["ledger_name"] != "Family" ||
		accepted["ledger_currency"] != "CNY" || accepted["role"] != "editor" || accepted["member_count"].(float64) != 2 {
		t.Fatalf("accept body = %v", accepted)
	}
	for _, client := range []struct {
		name string
		ws   *wsTestClient
	}{{"owner", ownerWS}, {"editor", editorWS}} {
		frame := readSharedFrame(t, client.ws, "joined "+client.name)
		wantMemberChange(t, frame, "L01", "joined", "userId", "displayName", "role")
		if frame["userId"] != editorID || frame["displayName"] != "editor" || frame["role"] != "editor" {
			t.Fatalf("joined frame (%s) = %v", client.name, frame)
		}
	}
	expectNoSharedFrame(t, outsiderWS, "outsider joined")
	_ = ownerWS.conn.Close()
	_ = editorWS.conn.Close()
	_ = outsiderWS.conn.Close()

	// 已用邀请：preview/accept 都 404。
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+code1+"/preview", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "preview used")
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+code1+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "accept used")

	// 已用邀请不出现在 active 列表中。
	status, _, raw = env.send(ownerToken, http.MethodGet, base+"/invites", nil)
	if status != http.StatusOK {
		t.Fatalf("list invites after accept: %d %s", status, raw)
	}
	listedAfterAccept := sharedArray(t, raw)
	foundUsed := false
	for _, item := range listedAfterAccept {
		if item["code"] == code1 {
			foundUsed = true
		}
	}
	if foundUsed {
		t.Fatalf("used invite %s must not be listed", code1)
	}

	// 已是成员 -> 409。
	code4 := env.createInvite(ownerToken, "L01", map[string]any{})
	status, body, raw = env.send(editorToken, http.MethodPost, "/api/v1/invites/"+code4+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Already a member of this ledger", "accept when member")

	// 自己的邀请 -> 409（构造 invited_by=非成员本人 的邀请）。
	internalID := env.ledgerInternalID("L01", ownerID)
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerInviteTx(context.Background(), tx, &store.SharedLedgerInvite{
			Code: "ZZZZZZ", LedgerID: internalID, InvitedBy: outsiderID, TargetRole: "editor",
			ExpiresAt: env.now.Add(time.Hour), CreatedAt: env.now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/ZZZZZZ/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Cannot accept your own invite", "accept own invite")

	// 不支持的邀请目标角色 -> 409。
	roleUser, roleUserID := env.register("u8@example.com", "app")
	_ = roleUserID
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerInviteTx(context.Background(), tx, &store.SharedLedgerInvite{
			Code: "RLX234", LedgerID: internalID, InvitedBy: ownerID, TargetRole: "viewer",
			ExpiresAt: env.now.Add(time.Hour), CreatedAt: env.now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(roleUser, http.MethodPost, "/api/v1/invites/RLX234/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Unsupported invite role: viewer", "accept unsupported role")

	// 成员上限 5（含 owner）：补满到 5 后第 6 人 accept -> 409。
	u3, _ := env.register("u3@example.com", "app")
	u4, _ := env.register("u4@example.com", "app")
	u5, _ := env.register("u5@example.com", "app")
	u6, _ := env.register("u6@example.com", "app")
	env.addMember(ownerToken, "L01", u3)
	env.addMember(ownerToken, "L01", u4)
	env.addMember(ownerToken, "L01", u5)
	limitCode := env.createInvite(ownerToken, "L01", map[string]any{})
	status, body, raw = env.send(u6, http.MethodPost, "/api/v1/invites/"+limitCode+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Ledger has reached the 5-member limit", "member limit")

	// 撤销：归一化输入、204、不物理删行、expires_at=now；已用 409；不存在 404。
	revokeVariant := strings.ToLower(code4[:3] + "-" + code4[3:])
	status, _, raw = env.send(ownerToken, http.MethodDelete, base+"/invites/"+revokeVariant, nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("revoke invite: %d body=%q", status, raw)
	}
	var usedAt sql.NullString
	var expiresText string
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(),
			`SELECT used_at, expires_at FROM ledger_invites WHERE code = ?`, code4).Scan(&usedAt, &expiresText)
	})
	if err != nil {
		t.Fatalf("revoked invite row should remain: %v", err)
	}
	expiresAt, err := store.ParseTime(expiresText)
	if err != nil || usedAt.Valid || !expiresAt.Equal(env.now) {
		t.Fatalf("revoke persisted state used=%v expires=%v err=%v", usedAt, expiresAt, err)
	}
	_, _, raw = env.send(ownerToken, http.MethodGet, base+"/invites", nil)
	var listed []map[string]any
	_ = json.Unmarshal(raw, &listed)
	for _, item := range listed {
		if item["code"] == code4 {
			t.Fatalf("revoked invite still listed: %v", item)
		}
	}
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+code4+"/preview", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "preview revoked")
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+code4+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "accept revoked")
	status, body, raw = env.send(ownerToken, http.MethodDelete, base+"/invites/"+code1, nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Invite already used", "revoke used invite")
	status, body, raw = env.send(ownerToken, http.MethodDelete, base+"/invites/WWWWWW", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invite not found", "revoke unknown")
	status, body, raw = env.send(editorToken, http.MethodDelete, base+"/invites/"+code2, nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "non-owner revoke")
	status, body, raw = env.send(readOnly, http.MethodDelete, base+"/invites/"+code2, nil)
	sharedWantError(t, status, body, raw, http.StatusForbidden, "Insufficient scope", "web_read revoke")

	// 过期：preview/accept 404，列表排除。
	code5 := env.createInvite(ownerToken, "L01", map[string]any{"expires_in_hours": 1})
	env.advance(2 * time.Hour)
	status, body, raw = env.send(outsiderToken, http.MethodPost, "/api/v1/invites/"+code5+"/preview", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "preview expired")
	u7, _ := env.register("u7@example.com", "app")
	status, body, raw = env.send(u7, http.MethodPost, "/api/v1/invites/"+code5+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "accept expired")
	_, _, raw = env.send(ownerToken, http.MethodGet, base+"/invites", nil)
	listed = nil
	_ = json.Unmarshal(raw, &listed)
	for _, item := range listed {
		if item["code"] == code5 {
			t.Fatalf("expired invite still listed: %v", item)
		}
	}

	// 同一 ledger active 上限 10。
	env.createLedger(ownerToken, "L02", "Limit", "CNY", 1)
	codes := make([]string, 0, ledger.MaxActiveInvitesPerLedger)
	for range ledger.MaxActiveInvitesPerLedger {
		codes = append(codes, env.createInvite(ownerToken, "L02", map[string]any{"expires_in_hours": 1}))
	}
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L02/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusConflict, "Too many active invites for this ledger", "active invite limit")

	// 撤销一个 active 邀请后额度释放，可再创建一个（仍回到 10 active）。
	status, _, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L02/invites/"+codes[0], nil)
	if status != http.StatusNoContent {
		t.Fatalf("revoke active invite on L02: %d %s", status, raw)
	}
	codeAfterRevoke := env.createInvite(ownerToken, "L02", map[string]any{"expires_in_hours": 1})
	if !sharedValidInviteCode(codeAfterRevoke) {
		t.Fatalf("new invite code after revoke invalid: %q", codeAfterRevoke)
	}
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L02/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusConflict, "Too many active invites for this ledger", "active invite limit after recreate")

	// 过期/已用/撤销都不占额度：推进时间让 10 条 active 全部过期后仍可创建。
	env.advance(2 * time.Hour)
	codeAfterExpire := env.createInvite(ownerToken, "L02", map[string]any{})
	lateToken, _ := env.register("late@example.com", "app")
	status, _, raw = env.send(lateToken, http.MethodPost, "/api/v1/invites/"+codeAfterExpire+"/accept", nil)
	if status != http.StatusOK {
		t.Fatalf("accept invite on L02: %d %s", status, raw)
	}
	// 使用过的邀请不占额度，可继续创建。
	codeAfterUsed := env.createInvite(ownerToken, "L02", map[string]any{})
	if !sharedValidInviteCode(codeAfterUsed) {
		t.Fatalf("new invite code after used invalid: %q", codeAfterUsed)
	}
	// 已有 1 条 active（codeAfterUsed）+ 1 条 used（codeAfterExpire）：再补 8 条 active，
	// 第 10 条 active 仍应创建成功，证明 used 不占额度。
	for range 8 {
		env.createInvite(ownerToken, "L02", map[string]any{})
	}
	if code := env.createInvite(ownerToken, "L02", map[string]any{}); !sharedValidInviteCode(code) {
		t.Fatalf("10th active invite blocked by used invite: %q", code)
	}
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L02/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusConflict, "Too many active invites for this ledger", "active invite limit with used invite")

	_ = ownerApp
}

func TestSharedInviteCollisionRetriesThen503(t *testing.T) {
	calls := 0
	env := newSharedTestEnv(t, nil, func(o *ledger.Options) {
		o.CodeGenerator = func() string {
			calls++
			return "AAAAAA"
		}
	})
	ownerToken, ownerID := env.register("collision@example.com", "web")
	env.createLedger(ownerToken, "L01", "Collision", "CNY", 1)
	internalID := env.ledgerInternalID("L01", ownerID)
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerInviteTx(context.Background(), tx, &store.SharedLedgerInvite{
			Code: "AAAAAA", LedgerID: internalID, InvitedBy: ownerID, TargetRole: "editor",
			ExpiresAt: env.now.Add(time.Hour), CreatedAt: env.now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	calls = 0
	status, body, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusServiceUnavailable,
		"Failed to allocate unique invite code; please retry", "invite collision")
	if calls != 3 {
		t.Fatalf("collision attempts = %d want 3", calls)
	}
	// 503 失败（事务回滚）不计 created 指标。
	if text := env.metricsRaw(); strings.Contains(text, "beecount_shared_ledger_invites_created_total") {
		t.Fatalf("failed invite creation must not increment created counter: %s", text)
	}
}

// ---- 成员：列表 / PATCH / DELETE / WS ----

func TestSharedMembersPatchDeleteHTTPAndWS(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	e1Token, e1ID := env.register("e1@example.com", "app")
	e2Token, e2ID := env.register("e2@example.com", "app")
	e3Token, _ := env.register("e3@example.com", "app")
	env.createLedger(ownerToken, "L01", "Team", "USD", 1)
	env.setProfile(ownerID, new("Owner Name"), nil, 0)
	env.advance(time.Minute)
	env.addMember(ownerToken, "L01", e1Token)
	env.advance(time.Minute)
	env.addMember(ownerToken, "L01", e2Token)
	env.setProfile(e1ID, new("Editor One"), new("avatar-file-1"), 3)
	base := "/api/v1/ledgers/L01"

	// 成员列表：joined_at ASC，字段齐全，is_self 按调用方。
	status, _, raw := env.send(ownerToken, http.MethodGet, base+"/members", nil)
	if status != http.StatusOK {
		t.Fatalf("list members: %d %s", status, raw)
	}
	members := sharedArray(t, raw)
	if len(members) != 3 {
		t.Fatalf("members len=%d body=%s", len(members), raw)
	}
	for _, m := range members {
		sharedWantKeys(t, m, "user_id", "email", "display_name", "role", "joined_at", "invited_by_user_id", "is_self", "avatar_url", "avatar_version")
	}
	if members[0]["user_id"] != ownerID || members[0]["email"] != "owner@example.com" ||
		members[0]["display_name"] != "Owner Name" || members[0]["role"] != "owner" ||
		members[0]["is_self"] != true || members[0]["invited_by_user_id"] != nil ||
		members[0]["avatar_url"] != nil || members[0]["avatar_version"].(float64) != 0 {
		t.Fatalf("owner member row = %v", members[0])
	}
	if members[1]["user_id"] != e1ID || members[1]["role"] != "editor" ||
		members[1]["display_name"] != "Editor One" || members[1]["invited_by_user_id"] != ownerID ||
		members[1]["is_self"] != false || members[1]["avatar_url"] != "/api/v1/profile/avatar/"+e1ID+"?v=3" ||
		members[1]["avatar_version"].(float64) != 3 {
		t.Fatalf("e1 member row = %v", members[1])
	}
	if members[2]["user_id"] != e2ID || members[2]["display_name"] != nil || members[2]["email"] != "e2@example.com" ||
		members[2]["invited_by_user_id"] != ownerID || !strings.HasSuffix(members[2]["joined_at"].(string), "+00:00") {
		t.Fatalf("e2 member row = %v", members[2])
	}
	if !strings.HasSuffix(members[0]["joined_at"].(string), "+00:00") || !strings.HasSuffix(members[1]["joined_at"].(string), "+00:00") {
		t.Fatalf("joined_at must be +00:00: %v", members)
	}
	// 非成员 404。
	status, body, raw := env.send(e3Token, http.MethodGet, base+"/members", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider list members")

	// WS：PATCH 成功推 role_changed 给全部成员，非成员收不到。
	addr := startSharedListener(t, env.app)
	ownerWS := dialSharedWS(t, addr, ownerToken)
	defer func() { _ = ownerWS.conn.Close() }()
	e1WS := dialSharedWS(t, addr, e1Token)
	defer func() { _ = e1WS.conn.Close() }()
	e2WS := dialSharedWS(t, addr, e2Token)
	defer func() { _ = e2WS.conn.Close() }()
	e3WS := dialSharedWS(t, addr, e3Token)
	defer func() { _ = e3WS.conn.Close() }()

	status, patched, raw := env.send(ownerToken, http.MethodPatch, base+"/members/"+e1ID, map[string]any{"role": "editor"})
	if status != http.StatusOK {
		t.Fatalf("patch member role: %d %s", status, raw)
	}
	sharedWantKeys(t, patched, "user_id", "email", "display_name", "role", "joined_at", "invited_by_user_id", "is_self", "avatar_url", "avatar_version")
	if patched["user_id"] != e1ID || patched["role"] != "editor" || patched["is_self"] != false {
		t.Fatalf("patched member = %v", patched)
	}
	for _, client := range []struct {
		name string
		ws   *wsTestClient
	}{{"owner", ownerWS}, {"e1", e1WS}, {"e2", e2WS}} {
		frame := readSharedFrame(t, client.ws, "role_changed "+client.name)
		wantMemberChange(t, frame, "L01", "role_changed", "userId", "newRole")
		if frame["userId"] != e1ID || frame["newRole"] != "editor" {
			t.Fatalf("role_changed frame (%s) = %v", client.name, frame)
		}
	}
	expectNoSharedFrame(t, e3WS, "outsider role_changed")

	// PATCH 错误：自改 409、目标不存在 404、非法/缺失角色 422、非 owner/非成员 404。
	status, body, raw = env.send(ownerToken, http.MethodPatch, base+"/members/"+ownerID, map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusConflict, "Owner cannot change own role; use transfer endpoint", "patch self")
	status, body, raw = env.send(ownerToken, http.MethodPatch, base+"/members/ghost-user", map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Member not found", "patch missing member")
	for i, bodyVal := range []any{
		map[string]any{"role": "viewer"},
		map[string]any{"role": "owner"},
		map[string]any{"role": nil},
		map[string]any{},
		nil,
	} {
		status, _, raw = env.send(ownerToken, http.MethodPatch, base+"/members/"+e2ID, bodyVal)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("patch validation %d: status=%d body=%s", i, status, raw)
		}
	}
	status, body, raw = env.send(e1Token, http.MethodPatch, base+"/members/"+e2ID, map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "non-owner patch")
	status, body, raw = env.send(e3Token, http.MethodPatch, base+"/members/"+e1ID, map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider patch")
	expectNoSharedFrame(t, ownerWS, "failed patch broadcast")

	// DELETE 错误：非 owner 删他人 404、owner 删自己 409、目标不存在 404、非成员 404。
	status, body, raw = env.send(e1Token, http.MethodDelete, base+"/members/"+e2ID, nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Member not found", "editor delete other")
	status, body, raw = env.send(ownerToken, http.MethodDelete, base+"/members/"+ownerID, nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Cannot remove owner; transfer ownership first", "owner delete self")
	status, body, raw = env.send(ownerToken, http.MethodDelete, base+"/members/ghost-user", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Member not found", "delete missing member")
	status, body, raw = env.send(e3Token, http.MethodDelete, base+"/members/"+e1ID, nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider delete")
	expectNoSharedFrame(t, e2WS, "failed delete broadcast")

	// 成员自删：204，剩余成员 + 被移除者都收到 removed（isSelf=true），非成员不收。
	status, _, raw = env.send(e1Token, http.MethodDelete, base+"/members/"+e1ID, nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("self delete: %d body=%q", status, raw)
	}
	for _, client := range []struct {
		name string
		ws   *wsTestClient
	}{{"owner", ownerWS}, {"e1", e1WS}, {"e2", e2WS}} {
		frame := readSharedFrame(t, client.ws, "removed self "+client.name)
		wantMemberChange(t, frame, "L01", "removed", "userId", "isSelf")
		if frame["userId"] != e1ID || frame["isSelf"] != true {
			t.Fatalf("removed self frame (%s) = %v", client.name, frame)
		}
	}
	expectNoSharedFrame(t, e3WS, "outsider self removed")

	// owner 移除他人：剩余成员 + 被移除者收到 removed（isSelf=false），已退出者与非成员不收。
	status, _, raw = env.send(ownerToken, http.MethodDelete, base+"/members/"+e2ID, nil)
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("owner delete member: %d body=%q", status, raw)
	}
	for _, client := range []struct {
		name string
		ws   *wsTestClient
	}{{"owner", ownerWS}, {"e2", e2WS}} {
		frame := readSharedFrame(t, client.ws, "removed other "+client.name)
		wantMemberChange(t, frame, "L01", "removed", "userId", "isSelf")
		if frame["userId"] != e2ID || frame["isSelf"] != false {
			t.Fatalf("removed other frame (%s) = %v", client.name, frame)
		}
	}
	expectNoSharedFrame(t, e1WS, "removed e1 should not receive")
	expectNoSharedFrame(t, e3WS, "outsider removed other")

	// 成员表只剩 owner。
	status, _, raw = env.send(ownerToken, http.MethodGet, base+"/members", nil)
	if status != http.StatusOK {
		t.Fatalf("list after removes: %d %s", status, raw)
	}
	members = sharedArray(t, raw)
	if len(members) != 1 || members[0]["user_id"] != ownerID || members[0]["role"] != "owner" {
		t.Fatalf("members after removes = %v", members)
	}
}

// ---- 转让 owner：错误 / 单事务 / 两次 role_changed / 1 owner 不变量 ----

func TestSharedTransferOwnershipHTTPWSAndErrors(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	e1Token, e1ID := env.register("e1@example.com", "app")
	e2Token, e2ID := env.register("e2@example.com", "app")
	outsiderToken, outsiderID := env.register("outsider@example.com", "app")
	env.createLedger(ownerToken, "L01", "Transfer", "CNY", 1)
	env.advance(time.Minute)
	env.addMember(ownerToken, "L01", e1Token)
	env.advance(time.Minute)
	env.addMember(ownerToken, "L01", e2Token)
	base := "/api/v1/ledgers/L01"

	// 新旧 owner 各准备一套 user-global 资源：转让后 shared-resources 必须整体切到新 owner。
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{
				`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, sort_order, icon, icon_type, icon_cloud_file_id, icon_cloud_sha256, parent_name, parent_sync_id)
			  VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				[]any{e1ID, "new-a", "NewFood", "expense", 1, 1, "icon-new", "emoji", "cloud-new", "sha-new", "NewParent", "parent-new"},
			},
			{`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, sort_order)
			  VALUES (?,?,?,?,?,?)`, []any{e1ID, "new-b", "NewTransport", "expense", 2, 2}},
			{`INSERT INTO user_category_projection(user_id, sync_id) VALUES (?,?)`, []any{e1ID, "new-c"}},
			{
				`INSERT INTO user_category_projection(user_id, sync_id, name, sort_order) VALUES (?,?,?,?)`,
				[]any{ownerID, "old-a", "OldCat", 0},
			},
			{`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, initial_balance, hidden)
			  VALUES (?,?,?,?,?,?,?)`, []any{e1ID, "new-acc", "NewWallet", "cash", "USD", 12.5, 1}},
			{
				`INSERT INTO user_account_projection(user_id, sync_id, name, hidden) VALUES (?,?,?,?)`,
				[]any{ownerID, "old-acc", "OldWallet", 0},
			},
			{
				`INSERT INTO user_tag_projection(user_id, sync_id, name, color) VALUES (?,?,?,?)`,
				[]any{e1ID, "new-tag", "NewTag", "#00ff00"},
			},
			{
				`INSERT INTO user_tag_projection(user_id, sync_id, name) VALUES (?,?,?)`,
				[]any{ownerID, "old-tag", "OldTag"},
			},
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(context.Background(), s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed transfer shared resources: %v", err)
	}

	// 转让错误（非 owner / 非成员 / 自转 / 非成员目标 / body 校验）。
	status, body, raw := env.send(e1Token, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": e2ID})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "non-owner transfer")
	status, body, raw = env.send(outsiderToken, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": e1ID})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider transfer")
	for i, bodyVal := range []any{
		nil,
		map[string]any{},
		map[string]any{"new_owner_user_id": nil},
		map[string]any{"new_owner_user_id": 3},
		map[string]any{"new_owner_user_id": ""},
	} {
		status, _, raw = env.send(ownerToken, http.MethodPost, base+"/transfer", bodyVal)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("transfer validation %d: status=%d body=%s", i, status, raw)
		}
	}
	status, body, raw = env.send(ownerToken, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": "   "})
	sharedWantError(t, status, body, raw, http.StatusBadRequest, "new_owner_user_id is required", "transfer blank target")
	status, body, raw = env.send(ownerToken, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": ownerID})
	sharedWantError(t, status, body, raw, http.StatusConflict, "Target is already the owner", "transfer to self")
	status, body, raw = env.send(ownerToken, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": outsiderID})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Target user is not a member of this ledger", "transfer to non-member")

	// WS：成功转让推两次 role_changed（先新 owner 再旧 owner）。
	addr := startSharedListener(t, env.app)
	ownerWS := dialSharedWS(t, addr, ownerToken)
	defer func() { _ = ownerWS.conn.Close() }()
	e1WS := dialSharedWS(t, addr, e1Token)
	defer func() { _ = e1WS.conn.Close() }()
	e2WS := dialSharedWS(t, addr, e2Token)
	defer func() { _ = e2WS.conn.Close() }()
	outsiderWS := dialSharedWS(t, addr, outsiderToken)
	defer func() { _ = outsiderWS.conn.Close() }()
	expectNoSharedFrame(t, ownerWS, "failed transfer broadcast")

	status, _, raw = env.send(ownerToken, http.MethodPost, base+"/transfer", map[string]any{"new_owner_user_id": e1ID})
	if status != http.StatusOK {
		t.Fatalf("transfer: %d %s", status, raw)
	}
	transferred := sharedArray(t, raw)
	if len(transferred) != 3 {
		t.Fatalf("transfer members len=%d body=%s", len(transferred), raw)
	}
	if transferred[0]["user_id"] != ownerID || transferred[1]["user_id"] != e1ID || transferred[2]["user_id"] != e2ID {
		t.Fatalf("transfer response not joined_at ASC: %v", transferred)
	}
	byID := map[string]map[string]any{}
	for _, m := range transferred {
		byID[m["user_id"].(string)] = m
	}
	if byID[e1ID]["role"] != "owner" || byID[e1ID]["is_self"] != false ||
		byID[ownerID]["role"] != "editor" || byID[ownerID]["is_self"] != true ||
		byID[e2ID]["role"] != "editor" || byID[e2ID]["is_self"] != false {
		t.Fatalf("transfer response roles = %v", transferred)
	}
	for _, client := range []struct {
		name string
		ws   *wsTestClient
	}{{"owner", ownerWS}, {"e1", e1WS}, {"e2", e2WS}} {
		first := readSharedFrame(t, client.ws, "transfer frame1 "+client.name)
		wantMemberChange(t, first, "L01", "role_changed", "userId", "newRole")
		if first["userId"] != e1ID || first["newRole"] != "owner" {
			t.Fatalf("transfer frame1 (%s) = %v", client.name, first)
		}
		second := readSharedFrame(t, client.ws, "transfer frame2 "+client.name)
		wantMemberChange(t, second, "L01", "role_changed", "userId", "newRole")
		if second["userId"] != ownerID || second["newRole"] != "editor" {
			t.Fatalf("transfer frame2 (%s) = %v", client.name, second)
		}
	}
	expectNoSharedFrame(t, outsiderWS, "outsider transfer")

	// 数据库：恰好 1 个 owner、ledgers.user_id 同步为 e1。
	var ownerCount int
	var ledgerOwner string
	var oldRole, newRole string
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM ledger_members WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L01') AND role = 'owner'`).Scan(&ownerCount); err != nil {
			return err
		}
		if err := tx.QueryRowContext(context.Background(),
			`SELECT user_id FROM ledgers WHERE external_id = 'L01'`).Scan(&ledgerOwner); err != nil {
			return err
		}
		if err := tx.QueryRowContext(context.Background(),
			`SELECT role FROM ledger_members WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L01') AND user_id = ?`, ownerID).Scan(&oldRole); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(),
			`SELECT role FROM ledger_members WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L01') AND user_id = ?`, e1ID).Scan(&newRole)
	})
	if err != nil {
		t.Fatal(err)
	}
	if ownerCount != 1 || ledgerOwner != e1ID || oldRole != "editor" || newRole != "owner" {
		t.Fatalf("transfer invariant: owners=%d ledgerOwner=%s old=%s new=%s", ownerCount, ledgerOwner, oldRole, newRole)
	}
	// shared-resources 整体切到新 owner（ledger.user_id）：新 owner 与降级后的 editor 都看到 e1 的资源。
	for _, view := range []struct {
		name  string
		token string
	}{{"new owner", e1Token}, {"old owner as editor", ownerToken}} {
		status, resources, raw := env.send(view.token, http.MethodGet, base+"/shared-resources", nil)
		if status != http.StatusOK {
			t.Fatalf("shared-resources after transfer (%s): %d %s", view.name, status, raw)
		}
		sharedWantKeys(t, resources, "owner_user_id", "categories", "accounts", "tags")
		if resources["owner_user_id"] != e1ID {
			t.Fatalf("shared-resources owner after transfer (%s) = %v want %s", view.name, resources["owner_user_id"], e1ID)
		}
		cats := resources["categories"].([]any)
		if len(cats) != 3 {
			t.Fatalf("categories after transfer (%s) = %v", view.name, cats)
		}
		wantCats := []string{"new-a", "new-b", "new-c"}
		for i, wantID := range wantCats {
			cat := cats[i].(map[string]any)
			sharedWantKeys(t, cat, "sync_id", "name", "kind", "icon", "icon_type",
				"icon_cloud_file_id", "icon_cloud_sha256", "sort_order", "level", "parent_name", "parent_sync_id")
			if cat["sync_id"] != wantID {
				t.Fatalf("category order after transfer (%s)[%d] = %v want %s", view.name, i, cat["sync_id"], wantID)
			}
		}
		firstCat := cats[0].(map[string]any)
		if firstCat["icon_cloud_file_id"] != "cloud-new" || firstCat["icon_cloud_sha256"] != "sha-new" ||
			firstCat["parent_sync_id"] != "parent-new" || firstCat["parent_name"] != "NewParent" ||
			firstCat["sort_order"].(float64) != 1 || cats[2].(map[string]any)["sort_order"] != nil {
			t.Fatalf("category fields after transfer (%s) = %v", view.name, cats)
		}
		accts := resources["accounts"].([]any)
		if len(accts) != 1 {
			t.Fatalf("accounts after transfer (%s) = %v", view.name, accts)
		}
		acct := accts[0].(map[string]any)
		sharedWantKeys(t, acct, "sync_id", "name", "account_type", "currency", "initial_balance",
			"note", "credit_limit", "billing_day", "payment_due_day", "billing_day_rule", "bank_name", "card_last_four",
			"hidden", "exclude_from_total")
		if acct["sync_id"] != "new-acc" {
			t.Fatalf("account after transfer (%s) = %v", view.name, acct)
		}
		tags := resources["tags"].([]any)
		if len(tags) != 1 {
			t.Fatalf("tags after transfer (%s) = %v", view.name, tags)
		}
		tag := tags[0].(map[string]any)
		sharedWantKeys(t, tag, "sync_id", "name", "color")
		if tag["sync_id"] != "new-tag" {
			t.Fatalf("tag after transfer (%s) = %v", view.name, tag)
		}
	}
	// 旧 owner 已降级：owner-only 操作 404；新 owner 可以。
	status, body, raw = env.send(ownerToken, http.MethodPatch, base+"/members/"+e2ID, map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "old owner patch after transfer")
	status, body, raw = env.send(ownerToken, http.MethodGet, base+"/invites", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "old owner list invites after transfer")
	status, _, raw = env.send(e1Token, http.MethodGet, base+"/invites", nil)
	if status != http.StatusOK {
		t.Fatalf("new owner list invites: %d %s", status, raw)
	}

	// 授权严格以 ledger_members 为准：删除 owner 成员行后，即使 ledgers.user_id 仍指向该用户，
	// 原 owner 调 transfer 也 404 Ledger not found，并计 access_denied{reason="role"} 一次。
	env.createLedger(ownerToken, "L03", "MissingRow", "CNY", 1)
	// 此时 ownerToken 已不是 L01 owner，但仍是自己创建的 L03 的 owner。
	env.addMember(ownerToken, "L03", e2Token)
	var l3Internal string
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'L03'`).Scan(&l3Internal); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(), `DELETE FROM ledger_members WHERE ledger_id = ? AND user_id = ?`, l3Internal, ownerID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeRoleDenied := env.metricValue(`beecount_shared_ledger_access_denied_total{reason="role"}`)
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L03/transfer", map[string]any{"new_owner_user_id": e2ID})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "owner membership row deleted")
	afterRoleDenied := env.metricValue(`beecount_shared_ledger_access_denied_total{reason="role"}`)
	if afterRoleDenied != beforeRoleDenied+1 {
		t.Fatalf("access_denied role delta = %v want 1", afterRoleDenied-beforeRoleDenied)
	}

	// 防御性错误：转移后 owner 数 != 1 -> 500 且事务回滚。
	env.createLedger(ownerToken, "L04", "TwoOwners", "CNY", 1)
	env.addMember(ownerToken, "L04", e2Token)
	env.addMember(ownerToken, "L04", e1Token)
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			UPDATE ledger_members SET role = 'owner'
			WHERE user_id = ? AND ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L04')`, e2ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L04/transfer", map[string]any{"new_owner_user_id": e1ID})
	sharedWantError(t, status, body, raw, http.StatusInternalServerError,
		"Invariant violated: ledger must have exactly one owner", "owner count invariant")
	var l4Owner string
	var l4OwnerCount int
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(context.Background(), `SELECT user_id FROM ledgers WHERE external_id = 'L04'`).Scan(&l4Owner); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM ledger_members WHERE role = 'owner' AND ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L04')`).Scan(&l4OwnerCount)
	})
	if err != nil {
		t.Fatal(err)
	}
	if l4Owner != ownerID || l4OwnerCount != 2 {
		t.Fatalf("invariant failure must roll back: owner=%s ownerCount=%d", l4Owner, l4OwnerCount)
	}
}

// ---- 共享资源 ----

func TestSharedResourcesHTTP(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	memberToken, memberID := env.register("member@example.com", "app")
	outsiderToken, _ := env.register("outsider@example.com", "app")
	env.createLedger(ownerToken, "L01", "Res", "CNY", 1)
	env.addMember(ownerToken, "L01", memberToken)
	ctx := context.Background()
	err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{
				`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, sort_order, icon, icon_type, icon_cloud_file_id, icon_cloud_sha256, parent_name, parent_sync_id)
			  VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
				[]any{ownerID, "catA", "Food", "expense", 1, 1, "icon-a", "emoji", "cloud-1", "sha-1", "Parent", "parent-x"},
			},
			{`INSERT INTO user_category_projection(user_id, sync_id, name, kind, level, sort_order)
			  VALUES (?,?,?,?,?,?)`, []any{ownerID, "catB", "Transport", "expense", 2, 2}},
			{`INSERT INTO user_category_projection(user_id, sync_id) VALUES (?,?)`, []any{ownerID, "catC"}},
			{
				`INSERT INTO user_category_projection(user_id, sync_id, name, kind, sort_order) VALUES (?,?,?,?,?)`,
				[]any{memberID, "memcat", "MemberOwn", "expense", 0},
			},
			{
				`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, initial_balance, note, credit_limit, billing_day, payment_due_day, billing_day_rule, bank_name, card_last_four, hidden)
			  VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				[]any{ownerID, "acc1", "Wallet", "cash", "CNY", 100.5, "note-1", 5000.0, 10, 20, "current_cycle", "Bank", "1234", 1},
			},
			{`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, hidden)
			  VALUES (?,?,?,?,?,?)`, []any{ownerID, "acc2", "Card", "credit", "USD", 0}},
			{
				`INSERT INTO user_account_projection(user_id, sync_id, name, hidden) VALUES (?,?,?,?)`,
				[]any{memberID, "macc", "MemberAccount", 0},
			},
			{
				`INSERT INTO user_tag_projection(user_id, sync_id, name, color) VALUES (?,?,?,?)`,
				[]any{ownerID, "tag1", "Food", "#ff0000"},
			},
			{`INSERT INTO user_tag_projection(user_id, sync_id) VALUES (?,?)`, []any{ownerID, "tag2"}},
			{
				`INSERT INTO user_tag_projection(user_id, sync_id, name) VALUES (?,?,?)`,
				[]any{memberID, "mtag", "MemberTag"},
			},
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed shared resources: %v", err)
	}

	check := func(body map[string]any, owner bool) {
		t.Helper()
		sharedWantKeys(t, body, "owner_user_id", "categories", "accounts", "tags")
		if body["owner_user_id"] != ownerID {
			t.Fatalf("owner_user_id = %v want %s", body["owner_user_id"], ownerID)
		}
		cats := body["categories"].([]any)
		if len(cats) != 3 {
			t.Fatalf("categories len = %d body=%v", len(cats), body["categories"])
		}
		first := cats[0].(map[string]any)
		sharedWantKeys(t, first, "sync_id", "name", "kind", "icon", "icon_type",
			"icon_cloud_file_id", "icon_cloud_sha256", "sort_order", "level", "parent_name", "parent_sync_id")
		if first["sync_id"] != "catA" || first["icon_cloud_file_id"] != "cloud-1" ||
			first["icon_cloud_sha256"] != "sha-1" || first["parent_sync_id"] != "parent-x" ||
			first["parent_name"] != "Parent" || first["sort_order"].(float64) != 1 || first["level"].(float64) != 1 {
			t.Fatalf("catA = %v", first)
		}
		if cats[1].(map[string]any)["sync_id"] != "catB" || cats[2].(map[string]any)["sync_id"] != "catC" {
			t.Fatalf("category order (NULLS LAST) = %v", cats)
		}
		last := cats[2].(map[string]any)
		if last["sort_order"] != nil || last["level"] != nil || last["name"] != nil {
			t.Fatalf("catC nullables = %v", last)
		}
		accts := body["accounts"].([]any)
		if len(accts) != 2 {
			t.Fatalf("accounts len = %d", len(accts))
		}
		acctByID := map[string]map[string]any{}
		for _, a := range accts {
			m := a.(map[string]any)
			sharedWantKeys(t, m, "sync_id", "name", "account_type", "currency", "initial_balance",
				"note", "credit_limit", "billing_day", "payment_due_day", "billing_day_rule", "bank_name", "card_last_four",
				"hidden", "exclude_from_total")
			acctByID[m["sync_id"].(string)] = m
		}
		full := acctByID["acc1"]
		wantInitial := 0.0
		if owner {
			wantInitial = 100.5
		}
		if full["name"] != "Wallet" || full["initial_balance"].(float64) != wantInitial ||
			full["credit_limit"].(float64) != 5000 || full["billing_day"].(float64) != 10 ||
			full["payment_due_day"].(float64) != 20 || full["billing_day_rule"] != "current_cycle" ||
			full["bank_name"] != "Bank" || full["card_last_four"] != "1234" ||
			full["hidden"] != true || full["exclude_from_total"] != false {
			t.Fatalf("acc1 = %v", full)
		}
		minimal := acctByID["acc2"]
		if owner && minimal["initial_balance"] != nil {
			t.Fatalf("acc2 owner initial_balance = %v", minimal["initial_balance"])
		}
		if !owner && minimal["initial_balance"].(float64) != 0 {
			t.Fatalf("acc2 member initial_balance = %v", minimal["initial_balance"])
		}
		if minimal["credit_limit"] != nil ||
			minimal["billing_day"] != nil || minimal["payment_due_day"] != nil {
			t.Fatalf("acc2 nullable = %v", minimal)
		}
		tags := body["tags"].([]any)
		if len(tags) != 2 {
			t.Fatalf("tags len = %d", len(tags))
		}
		for _, tg := range tags {
			sharedWantKeys(t, tg.(map[string]any), "sync_id", "name", "color")
		}
	}

	status, body, raw := env.send(ownerToken, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil)
	if status != http.StatusOK {
		t.Fatalf("shared-resources owner: %d %s", status, raw)
	}
	check(body, true)
	// 成员同样拿到 ledger.user_id 名下的资源，而不是自己名下的。
	status, body, raw = env.send(memberToken, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil)
	if status != http.StatusOK {
		t.Fatalf("shared-resources member: %d %s", status, raw)
	}
	check(body, false)

	status, body, raw = env.send(outsiderToken, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider shared-resources")
	webWrite, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_write"}, "web", time.Hour)
	status, body, raw = env.send(webWrite, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil)
	sharedWantError(t, status, body, raw, http.StatusForbidden, "Insufficient scope", "web_write shared-resources")
	webRead, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_read"}, "web", time.Hour)
	status, _, raw = env.send(webRead, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil)
	if status != http.StatusOK {
		t.Fatalf("web_read shared-resources: %d %s", status, raw)
	}
	_ = memberID
}

// ---- 成员统计 ----

func TestSharedMemberStatsHTTP(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	memberToken, memberID := env.register("member@example.com", "app")
	quietToken, quietID := env.register("quiet@example.com", "app")
	oldToken, oldID := env.register("old@example.com", "app")
	outsiderToken, _ := env.register("outsider@example.com", "app")
	_ = oldToken
	env.createLedger(ownerToken, "L01", "Stats", "USD", 10)
	env.addMember(ownerToken, "L01", memberToken)
	env.addMember(ownerToken, "L01", quietToken)
	env.setProfile(memberID, new("Mem"), new("att-avatar"), 2)
	lid := env.ledgerInternalID("L01", ownerID)
	ctx := context.Background()
	day := func(y int, m time.Month, d, h int) time.Time {
		return time.Date(y, m, d, h, 0, 0, 0, time.UTC)
	}
	err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		insert := func(syncID, creator, txType string, amount float64, native *float64, happened time.Time, exclude bool) error {
			var createdBy any = creator
			if creator == "" {
				createdBy = nil
			}
			var nativeArg any
			if native != nil {
				nativeArg = *native
			}
			excludeInt := 0
			if exclude {
				excludeInt = 1
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at,
					created_by_user_id, exclude_from_stats, native_amount)
				VALUES (?,?,?,?,?,?,?,?,?)`,
				lid, syncID, ownerID, txType, amount, store.FormatTime(happened), createdBy, excludeInt, nativeArg)
			return err
		}
		rows := []struct {
			syncID, creator, txType string
			amount                  float64
			native                  *float64
			happened                time.Time
			exclude                 bool
		}{
			{"tx1", ownerID, "expense", 999, new(float64(50)), day(2026, 1, 15, 10), false},
			{"tx2", ownerID, "income", 20, nil, day(2026, 1, 16, 10), false},
			{"tx3", ownerID, "expense", 1000, nil, day(2026, 1, 17, 10), true},
			{"tx4", ownerID, "transfer", 500, nil, day(2026, 1, 18, 10), false},
			{"tx5", ownerID, "expense", 7, nil, day(2026, 1, 19, 10), false},
			{"tx6", ownerID, "expense", 3, nil, day(2026, 1, 10, 0), false},
			{"tx7", ownerID, "expense", 11, nil, day(2026, 2, 10, 0), false},
			{"tx8", ownerID, "expense", 9, nil, day(2026, 1, 9, 20), false},
			{"mem1", memberID, "expense", 80, nil, day(2026, 1, 20, 10), false},
			{"mem2", memberID, "income", 5, nil, day(2026, 1, 21, 10), false},
			{"o1", oldID, "income", 10, nil, day(2026, 1, 22, 10), false},
			{"o2", oldID, "expense", 10, nil, day(2026, 1, 23, 10), false},
			{"q1", quietID, "transfer", 77, nil, day(2026, 1, 24, 10), false},
			{"n1", "", "expense", 100, nil, day(2026, 1, 25, 10), false},
			// 跨 month_start_day 默认周期边界：本地 now=2026-01-02 未到 10 号，默认周期为 2025-12。
			{"tx9", ownerID, "expense", 4, nil, day(2025, 12, 10, 0), false},
			{"tx10", ownerID, "expense", 6, nil, time.Date(2025, 12, 9, 23, 59, 59, 999999000, time.UTC), false},
		}
		for _, r := range rows {
			if err := insert(r.syncID, r.creator, r.txType, r.amount, r.native, r.happened, r.exclude); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed read_tx_projection: %v", err)
	}

	itemsOf := func(body map[string]any) []map[string]any {
		t.Helper()
		rawItems, ok := body["items"].([]any)
		if !ok {
			t.Fatalf("items not array: %v", body)
		}
		out := make([]map[string]any, 0, len(rawItems))
		for _, item := range rawItems {
			out = append(out, item.(map[string]any))
		}
		return out
	}
	byUID := func(items []map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, item := range items {
			out[item["user_id"].(string)] = item
		}
		return out
	}

	// 月周期（month_start_day=10, tz=0）：聚合、排除 transfer/exclude、COALESCE、零行、removed、排序。
	status, body, raw := env.send(ownerToken, http.MethodGet,
		"/api/v1/ledgers/L01/member-stats?scope=month&period=2026-01&tz_offset_minutes=0", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats month: %d %s", status, raw)
	}
	sharedWantKeys(t, body, "ledger_id", "ledger_currency", "scope", "period", "start_at", "end_at", "items")
	if body["ledger_id"] != "L01" || body["ledger_currency"] != "USD" || body["scope"] != "month" ||
		body["period"] != "2026-01" || body["start_at"] != "2026-01-10T00:00:00+00:00" ||
		body["end_at"] != "2026-02-10T00:00:00+00:00" {
		t.Fatalf("member-stats meta = %v", body)
	}
	items := itemsOf(body)
	if len(items) != 4 {
		t.Fatalf("member-stats items len=%d body=%s", len(items), raw)
	}
	wantOrder := []string{memberID, ownerID, oldID, quietID}
	for i, uid := range wantOrder {
		if items[i]["user_id"] != uid {
			t.Fatalf("member-stats order[%d]=%v want %s (items=%v)", i, items[i]["user_id"], uid, items)
		}
		sharedWantKeys(t, items[i], "user_id", "email", "display_name", "avatar_url", "avatar_version",
			"role", "income_total", "expense_total", "tx_count")
	}
	stats := byUID(items)
	mem := stats[memberID]
	if mem["email"] != "member@example.com" || mem["display_name"] != "Mem" || mem["role"] != "editor" ||
		mem["avatar_url"] != "/api/v1/profile/avatar/"+memberID+"?v=2" || mem["avatar_version"].(float64) != 2 ||
		mem["income_total"].(float64) != 5 || mem["expense_total"].(float64) != 80 || mem["tx_count"].(float64) != 2 {
		t.Fatalf("member stat = %v", mem)
	}
	own := stats[ownerID]
	if own["role"] != "owner" || own["income_total"].(float64) != 20 || own["expense_total"].(float64) != 60 ||
		own["tx_count"].(float64) != 4 || own["display_name"] != nil || own["avatar_url"] != nil {
		t.Fatalf("owner stat = %v", own)
	}
	old := stats[oldID]
	if old["role"] != "removed" || old["income_total"].(float64) != 10 || old["expense_total"].(float64) != 10 ||
		old["tx_count"].(float64) != 2 || old["email"] != "old@example.com" {
		t.Fatalf("removed member stat = %v", old)
	}
	quiet := stats[quietID]
	if quiet["role"] != "editor" || quiet["income_total"].(float64) != 0 || quiet["expense_total"].(float64) != 0 ||
		quiet["tx_count"].(float64) != 0 || quiet["email"] != "quiet@example.com" || quiet["display_name"] != nil ||
		quiet["avatar_url"] != nil || quiet["avatar_version"].(float64) != 0 {
		t.Fatalf("zero-tx member stat = %v", quiet)
	}

	// 时区：tz=480 时周期边界按本地月起点换算成 UTC（2026-01-09T16:00Z ~ 2026-02-09T16:00Z），
	// 2026-01-09 20:00 UTC 的 tx8 落入本地 1 月 10 日。
	status, body, raw = env.send(ownerToken, http.MethodGet,
		"/api/v1/ledgers/L01/member-stats?scope=month&period=2026-01&tz_offset_minutes=480", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats tz=480: %d %s", status, raw)
	}
	if body["start_at"] != "2026-01-09T16:00:00+00:00" || body["end_at"] != "2026-02-09T16:00:00+00:00" {
		t.Fatalf("tz=480 range = %v %v", body["start_at"], body["end_at"])
	}
	own = byUID(itemsOf(body))[ownerID]
	if own["expense_total"].(float64) != 69 || own["tx_count"].(float64) != 5 {
		t.Fatalf("tz=480 owner stat = %v", own)
	}
	// 宽容整数查询：480.0 与带空白的 " 480 " 等价；边界 840/-720 合法。
	for _, tz := range []string{"480.0", "%20480%20"} {
		status, body, raw = env.send(ownerToken, http.MethodGet,
			"/api/v1/ledgers/L01/member-stats?scope=month&period=2026-01&tz_offset_minutes="+tz, nil)
		if status != http.StatusOK {
			t.Fatalf("member-stats tz=%s: %d %s", tz, status, raw)
		}
		if body["start_at"] != "2026-01-09T16:00:00+00:00" || body["end_at"] != "2026-02-09T16:00:00+00:00" {
			t.Fatalf("tz=%s range = %v %v", tz, body["start_at"], body["end_at"])
		}
		own = byUID(itemsOf(body))[ownerID]
		if own["expense_total"].(float64) != 69 || own["tx_count"].(float64) != 5 {
			t.Fatalf("tz=%s owner stat = %v", tz, own)
		}
	}
	for _, tz := range []string{"4_80"} {
		status, _, raw = env.send(ownerToken, http.MethodGet,
			"/api/v1/ledgers/L01/member-stats?scope=month&period=2026-01&tz_offset_minutes="+tz, nil)
		if status != http.StatusOK {
			t.Fatalf("member-stats tz=%s: %d %s", tz, status, raw)
		}
	}
	for _, tz := range []string{"840", "-720"} {
		status, _, raw = env.send(ownerToken, http.MethodGet,
			"/api/v1/ledgers/L01/member-stats?tz_offset_minutes="+tz, nil)
		if status != http.StatusOK {
			t.Fatalf("member-stats boundary tz=%s: %d %s", tz, status, raw)
		}
	}

	// 本期无记账：仅当前成员返回 0 行，按 user_id 升序。
	status, body, raw = env.send(ownerToken, http.MethodGet,
		"/api/v1/ledgers/L01/member-stats?scope=month&period=2030-01", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats zero period: %d %s", status, raw)
	}
	items = itemsOf(body)
	if len(items) != 3 {
		t.Fatalf("zero period items len=%d raw=%s", len(items), raw)
	}
	wantZero := []string{ownerID, memberID, quietID}
	sort.Strings(wantZero)
	for i, uid := range wantZero {
		if items[i]["user_id"] != uid || items[i]["expense_total"].(float64) != 0 ||
			items[i]["income_total"].(float64) != 0 || items[i]["tx_count"].(float64) != 0 {
			t.Fatalf("zero period item[%d] = %v want uid %s", i, items[i], uid)
		}
	}
	if items[0]["role"] == "removed" {
		t.Fatalf("non-member without tx must not appear: %v", items[0])
	}

	// scope=all：period/start_at/end_at 为 null；排序支出降序、收入降序、笔数降序、user_id。
	status, body, raw = env.send(ownerToken, http.MethodGet, "/api/v1/ledgers/L01/member-stats?scope=all", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats all: %d %s", status, raw)
	}
	if body["period"] != nil || body["start_at"] != nil || body["end_at"] != nil {
		t.Fatalf("scope=all range must be null: %v", body)
	}
	items = itemsOf(body)
	if len(items) != 4 || items[0]["user_id"] != ownerID || items[1]["user_id"] != memberID ||
		items[2]["user_id"] != oldID || items[3]["user_id"] != quietID {
		t.Fatalf("scope=all order = %v", items)
	}
	own = items[0]
	if own["expense_total"].(float64) != 90 || own["income_total"].(float64) != 20 || own["tx_count"].(float64) != 8 {
		t.Fatalf("scope=all owner = %v", own)
	}

	// 年周期按 month_start_day=10 切边界。
	status, body, raw = env.send(ownerToken, http.MethodGet,
		"/api/v1/ledgers/L01/member-stats?scope=year&period=2026", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats year: %d %s", status, raw)
	}
	if body["period"] != "2026" || body["start_at"] != "2026-01-10T00:00:00+00:00" ||
		body["end_at"] != "2027-01-10T00:00:00+00:00" {
		t.Fatalf("year meta = %v", body)
	}
	items = itemsOf(body)
	if len(items) != 4 || items[0]["user_id"] != memberID || items[1]["user_id"] != ownerID {
		t.Fatalf("year order = %v", items)
	}
	own = items[1]
	if own["expense_total"].(float64) != 71 || own["income_total"].(float64) != 20 || own["tx_count"].(float64) != 5 {
		t.Fatalf("year owner = %v", own)
	}

	// 不传 scope/period/tz：默认 scope=month，按当前时间与 month_start_day 计算默认周期。
	// now=2026-01-02 未到 10 号 → 周期标签 2025-12，UTC 窗口 [2025-12-10, 2026-01-10)。
	// tx8(2026-01-09 20:00Z) 与起点 tx9(2025-12-10 00:00Z) 计入；终点 tx6(2026-01-10 00:00Z)
	// 与起点前 tx10(2025-12-09 23:59:59.999999Z) 不计入。
	status, body, raw = env.send(ownerToken, http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats default query: %d %s", status, raw)
	}
	if body["scope"] != "month" || body["period"] != "2025-12" ||
		body["start_at"] != "2025-12-10T00:00:00+00:00" || body["end_at"] != "2026-01-10T00:00:00+00:00" {
		t.Fatalf("default query meta = %v", body)
	}
	items = itemsOf(body)
	if len(items) != 3 {
		t.Fatalf("default query items len=%d want 3 (current members only): %v", len(items), items)
	}
	own = byUID(items)[ownerID]
	if own["expense_total"].(float64) != 13 || own["income_total"].(float64) != 0 || own["tx_count"].(float64) != 2 {
		t.Fatalf("default query owner stat = %v", own)
	}

	// 排序平局：expense/income 相同 → tx_count 降序；三项全同 → user_id 升序。
	tie1Token, tie1ID := env.register("tie1@example.com", "app")
	tie2Token, tie2ID := env.register("tie2@example.com", "app")
	env.addMember(ownerToken, "L01", tie1Token)
	env.addMember(ownerToken, "L01", tie2Token)
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		rows := []struct {
			syncID, creator, txType string
			amount                  float64
		}{
			{"tie1e", tie1ID, "expense", 50},
			{"tie1i", tie1ID, "income", 10},
			{"tie2e1", tie2ID, "expense", 25},
			{"tie2e2", tie2ID, "expense", 25},
			{"tie2i1", tie2ID, "income", 5},
			{"tie2i2", tie2ID, "income", 5},
		}
		happened := store.FormatTime(time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC))
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at,
					created_by_user_id, exclude_from_stats, native_amount)
				VALUES (?,?,?,?,?,?,?,0,NULL)`,
				lid, r.syncID, ownerID, r.txType, r.amount, happened, r.creator); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed tie transactions: %v", err)
	}
	status, body, raw = env.send(ownerToken, http.MethodGet,
		"/api/v1/ledgers/L01/member-stats?scope=month&period=2026-03", nil)
	if status != http.StatusOK {
		t.Fatalf("member-stats tie query: %d %s", status, raw)
	}
	items = itemsOf(body)
	if len(items) != 5 {
		t.Fatalf("tie query items len=%d want 5: %v", len(items), items)
	}
	if items[0]["user_id"] != tie2ID || items[1]["user_id"] != tie1ID {
		t.Fatalf("tie order: first=%v second=%v want %s then %s", items[0]["user_id"], items[1]["user_id"], tie2ID, tie1ID)
	}
	if items[0]["expense_total"].(float64) != 50 || items[0]["income_total"].(float64) != 10 ||
		items[0]["tx_count"].(float64) != 4 || items[1]["expense_total"].(float64) != 50 ||
		items[1]["income_total"].(float64) != 10 || items[1]["tx_count"].(float64) != 2 {
		t.Fatalf("tie totals = %v / %v", items[0], items[1])
	}
	zeroIDs := []string{ownerID, memberID, quietID}
	sort.Strings(zeroIDs)
	for i, uid := range zeroIDs {
		item := items[2+i]
		if item["user_id"] != uid || item["expense_total"].(float64) != 0 ||
			item["income_total"].(float64) != 0 || item["tx_count"].(float64) != 0 {
			t.Fatalf("equal-zero order[%d] = %v want uid %s", i, item, uid)
		}
	}

	// 查询参数校验。
	for _, path := range []string{
		"/api/v1/ledgers/L01/member-stats?scope=day",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=900",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=840.1",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=841",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=-721",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=abc",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=-720.1",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=NaN",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=1.5",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=1e2",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=24.",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=.0",
		"/api/v1/ledgers/L01/member-stats?tz_offset_minutes=",
		"/api/v1/ledgers/L01/member-stats?scope=month&period=bad",
		"/api/v1/ledgers/L01/member-stats?scope=year&period=bad",
	} {
		status, body, raw = env.send(ownerToken, http.MethodGet, path, nil)
		wantStatus := http.StatusUnprocessableEntity
		if strings.Contains(path, "period=bad") {
			wantStatus = http.StatusBadRequest
		}
		if status != wantStatus {
			t.Fatalf("member-stats invalid query %s: status=%d want=%d body=%s", path, status, wantStatus, raw)
		}
		if wantStatus == http.StatusBadRequest && body["detail"] != "Invalid analytics period" {
			t.Fatalf("invalid period detail = %v", body)
		}
	}

	// 权限：非成员 404；web_write 403；web_read/app_write 200。
	status, body, raw = env.send(outsiderToken, http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "outsider member-stats")
	webWrite, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_write"}, "web", time.Hour)
	status, body, raw = env.send(webWrite, http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil)
	sharedWantError(t, status, body, raw, http.StatusForbidden, "Insufficient scope", "web_write member-stats")
	webRead, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_read"}, "web", time.Hour)
	status, _, raw = env.send(webRead, http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil)
	if status != http.StatusOK {
		t.Fatalf("web_read member-stats: %d %s", status, raw)
	}
	status, _, raw = env.send(memberToken, http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil)
	if status != http.StatusOK {
		t.Fatalf("app_write member-stats: %d %s", status, raw)
	}
}

// ---- scope 矩阵 / PAT / 跨用户 404 ----

func TestSharedScopeMatrixPATAndCrossUser404(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	memberToken, memberID := env.register("member@example.com", "app")
	outsiderToken, _ := env.register("outsider@example.com", "app")
	env.createLedger(ownerToken, "L01", "Matrix", "CNY", 1)
	env.addMember(ownerToken, "L01", memberToken)
	webRead, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_read"}, "web", time.Hour)
	webWrite, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_write"}, "web", time.Hour)
	opsWrite, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"ops_write"}, "web", time.Hour)
	status, patBody, raw := env.send(ownerToken, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "mcp", "scopes": []string{"mcp:read"}})
	if status != http.StatusCreated {
		t.Fatalf("create pat: %d %s", status, raw)
	}
	patToken, _ := patBody["token"].(string)

	type epCase struct {
		method string
		path   string
		body   any
		class  string // 端点类别：write / auth / read
	}
	eps := []epCase{
		{http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}, "write"},
		{http.MethodGet, "/api/v1/ledgers/L01/invites", nil, "auth"},
		{http.MethodDelete, "/api/v1/ledgers/L01/invites/WWWWWW", nil, "write"},
		{http.MethodPost, "/api/v1/invites/WWWWWW/preview", nil, "auth"},
		{http.MethodPost, "/api/v1/invites/WWWWWW/accept", nil, "write"},
		{http.MethodGet, "/api/v1/ledgers/L01/members", nil, "auth"},
		{http.MethodPatch, "/api/v1/ledgers/L01/members/" + memberID, map[string]any{"role": "editor"}, "write"},
		{http.MethodDelete, "/api/v1/ledgers/L01/members/ghost", nil, "write"},
		{http.MethodPost, "/api/v1/ledgers/L01/transfer", map[string]any{"new_owner_user_id": "ghost"}, "write"},
		{http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil, "read"},
		{http.MethodGet, "/api/v1/ledgers/L01/member-stats", nil, "read"},
	}
	tokens := []struct {
		name                             string
		token                            string
		allowWrite, allowAuth, allowRead bool
		denyStatus                       int
		denyMessage                      string
	}{
		{"app_write", memberToken, true, true, true, 0, ""},
		{"web_read", webRead, false, true, true, http.StatusForbidden, "Insufficient scope"},
		{"web_write", webWrite, true, true, false, http.StatusForbidden, "Insufficient scope"},
		{"ops_write", opsWrite, false, false, false, http.StatusForbidden, "Insufficient scope"},
		{"pat", patToken, false, false, false, http.StatusForbidden, "PAT can only be used for MCP endpoints"},
		{"no_auth", "", false, false, false, http.StatusUnauthorized, "Not authenticated"},
	}
	for _, tk := range tokens {
		for _, ep := range eps {
			allowed := (ep.class == "write" && tk.allowWrite) ||
				(ep.class == "auth" && tk.allowAuth) ||
				(ep.class == "read" && tk.allowRead)
			status, body, raw := env.send(tk.token, ep.method, ep.path, ep.body)
			if allowed {
				if status == http.StatusUnauthorized || status == http.StatusForbidden || status >= 500 {
					t.Fatalf("token %s on %s %s: unexpected status %d body=%s", tk.name, ep.method, ep.path, status, raw)
				}
				continue
			}
			sharedWantError(t, status, body, raw, tk.denyStatus, tk.denyMessage,
				tk.name+" "+ep.method+" "+ep.path)
		}
	}

	// 非成员访问全部 ledger-scoped 端点：统一 404 Ledger not found（不泄露存在性）。
	for _, ep := range eps {
		if strings.Contains(ep.path, "/invites/WWWWWW/preview") || strings.Contains(ep.path, "/invites/WWWWWW/accept") {
			continue
		}
		status, body, raw := env.send(outsiderToken, ep.method, ep.path, ep.body)
		sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found",
			"outsider "+ep.method+" "+ep.path)
	}

	// editor 对 owner-only 端点也统一 404 Ledger not found。
	ownerOnly := []epCase{
		{http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}, "write"},
		{http.MethodGet, "/api/v1/ledgers/L01/invites", nil, "auth"},
		{http.MethodDelete, "/api/v1/ledgers/L01/invites/WWWWWW", nil, "write"},
		{http.MethodPatch, "/api/v1/ledgers/L01/members/" + memberID, map[string]any{"role": "editor"}, "write"},
		{http.MethodPost, "/api/v1/ledgers/L01/transfer", map[string]any{"new_owner_user_id": "ghost"}, "write"},
	}
	for _, ep := range ownerOnly {
		status, body, raw := env.send(memberToken, ep.method, ep.path, ep.body)
		sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found",
			"editor "+ep.method+" "+ep.path)
	}
}

func TestSharedAcceptInviteConcurrentSingleWinner(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("owner@example.com", "web")
	racer1, racer1ID := env.register("racer-one@example.com", "app")
	racer2, racer2ID := env.register("racer-two@example.com", "app")
	env.createLedger(ownerToken, "L01", "Race", "CNY", 1)
	code := env.createInvite(ownerToken, "L01", map[string]any{})
	_ = ownerID

	type racer struct {
		token  string
		userID string
	}
	type result struct {
		racer  racer
		status int
		body   map[string]any
		raw    []byte
		err    error
	}
	racers := []racer{{token: racer1, userID: racer1ID}, {token: racer2, userID: racer2ID}}
	results := make(chan result, len(racers))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, r := range racers {
		wg.Add(1)
		go func(r racer) {
			defer wg.Done()
			<-start
			status, body, raw, err := authRequestNoFatal(env.app, http.MethodPost,
				"/api/v1/invites/"+code+"/accept", nil, bearer(r.token))
			results <- result{racer: r, status: status, body: body, raw: raw, err: err}
		}(r)
	}
	close(start)
	wg.Wait()
	close(results)

	wins, misses := 0, 0
	winnerID := ""
	for res := range results {
		if res.err != nil {
			t.Fatalf("concurrent accept request error: %v", res.err)
		}
		switch res.status {
		case http.StatusOK:
			wins++
			winnerID = res.racer.userID
			if res.body["member_count"].(float64) != 2 || res.body["role"] != "editor" {
				t.Fatalf("winning accept body = %s", res.raw)
			}
		case http.StatusNotFound:
			misses++
			detail, _ := res.body["detail"].(string)
			if detail != "Invalid or expired invite" {
				t.Fatalf("losing accept detail = %q body=%s", detail, res.raw)
			}
		default:
			t.Fatalf("unexpected concurrent accept status=%d body=%s", res.status, res.raw)
		}
	}
	if wins != 1 || misses != 1 {
		t.Fatalf("concurrent accept wins=%d misses=%d want 1/1", wins, misses)
	}
	// 数据库：只有 1 个新成员，邀请记在使用者名下。
	var memberCount int
	var usedBy sql.NullString
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM ledger_members WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id = 'L01')`).Scan(&memberCount); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(),
			`SELECT used_by FROM ledger_invites WHERE code = ?`, code).Scan(&usedBy)
	})
	if err != nil {
		t.Fatal(err)
	}
	if memberCount != 2 || !usedBy.Valid || usedBy.String != winnerID {
		t.Fatalf("concurrent accept state members=%d usedBy=%v winner=%s", memberCount, usedBy, winnerID)
	}
	// 并发只有成功提交者计 1 次 accepted。
	if text := env.metricsRaw(); !strings.Contains(text, "beecount_shared_ledger_invites_accepted_total 1") {
		t.Fatalf("accepted counter must be exactly 1 after concurrent accept: %s", text)
	}
}

func TestSharedInviteShareOriginConfig(t *testing.T) {
	env := newSharedTestEnv(t, func(c *config.Config) {
		c.InviteShareOrigin = "https://share.example.test/"
	})
	ownerToken, _ := env.register("owner@example.com", "web")
	env.createLedger(ownerToken, "L01", "Origin", "CNY", 1)
	status, created, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("create invite with custom origin: %d %s", status, raw)
	}
	code, _ := created["code"].(string)
	want := "https://share.example.test/invite/" + code
	if created["share_url"] != want {
		t.Fatalf("share_url = %v want %s", created["share_url"], want)
	}
	status, _, raw = env.send(ownerToken, http.MethodGet, "/api/v1/ledgers/L01/invites", nil)
	if status != http.StatusOK {
		t.Fatalf("list invites custom origin: %d %s", status, raw)
	}
	items := sharedArray(t, raw)
	if len(items) != 1 || items[0]["share_url"] != want {
		t.Fatalf("list share_url = %v want %s", items, want)
	}
}

// ---- Pydantic 宽容整数 ----

func TestSharedInviteLaxIntegerParsing(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("lax@example.com", "web")
	env.createLedger(ownerToken, "L01", "Lax", "CNY", 1)
	now := env.now
	cases := []struct {
		rawJSON string
		hours   int64
	}{
		{`{"expires_in_hours":"24"}`, 24},
		{`{"expires_in_hours":"24.0"}`, 24},
		{`{"expires_in_hours":" 24 "}`, 24},
		{`{"expires_in_hours":24.0}`, 24},
		{`{"expires_in_hours":1e2}`, 100},
		{`{"expires_in_hours":true}`, 1},
		{`{"expires_in_hours":"1_0"}`, 10},
	}
	for _, tc := range cases {
		status, parsed, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", json.RawMessage(tc.rawJSON))
		if status != http.StatusCreated {
			t.Fatalf("lax invite body %s: status=%d body=%s", tc.rawJSON, status, raw)
		}
		sharedWantKeys(t, parsed, "code", "formatted_code", "target_role", "expires_at", "share_url", "created_at")
		wantExpires := httpx.FormatTime(now.Add(time.Duration(tc.hours) * time.Hour))
		if parsed["expires_at"] != wantExpires {
			t.Fatalf("lax invite body %s: expires_at=%v want %v", tc.rawJSON, parsed["expires_at"], wantExpires)
		}
		if parsed["created_at"] != httpx.FormatTime(now) {
			t.Fatalf("lax invite body %s: created_at=%v", tc.rawJSON, parsed["created_at"])
		}
	}
	invalid := []string{
		`{"expires_in_hours":false}`,
		`{"expires_in_hours":null}`,
		`{"expires_in_hours":1.5}`,
		`{"expires_in_hours":0}`,
		`{"expires_in_hours":169}`,
		`{"expires_in_hours":"abc"}`,
		`{"expires_in_hours":[]}`,
		`{"expires_in_hours":{}}`,
		`{"expires_in_hours":"NaN"}`,
		`{"expires_in_hours":"Inf"}`,
		`{"expires_in_hours":1e400}`,
		`{"expires_in_hours":"24abc"}`,
		`{"expires_in_hours":"1e2"}`,
		`{"expires_in_hours":"24."}`,
		`{"expires_in_hours":".0"}`,
		`{"expires_in_hours":""}`,
	}
	for _, rawJSON := range invalid {
		status, _, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", json.RawMessage(rawJSON))
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("invalid lax invite body %s: status=%d want 422 body=%s", rawJSON, status, raw)
		}
	}
}

// ---- 微秒时间序列化 ----

func TestSharedMicrosecondTimestamps(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	env.now = env.now.Add(123456 * time.Microsecond)
	ownerToken, _ := env.register("micro@example.com", "web")
	memberToken, _ := env.register("micro-member@example.com", "app")
	env.createLedger(ownerToken, "L01", "Micro", "CNY", 1)
	wantNow := "2026-01-02T03:04:05.123456+00:00"
	wantExpires := "2026-01-03T03:04:05.123456+00:00"

	status, created, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("create invite micro: %d %s", status, raw)
	}
	if created["created_at"] != wantNow || created["expires_at"] != wantExpires {
		t.Fatalf("invite micro timestamps = %v / %v want %s / %s",
			created["created_at"], created["expires_at"], wantNow, wantExpires)
	}
	code, _ := created["code"].(string)
	status, preview, raw := env.send(memberToken, http.MethodPost, "/api/v1/invites/"+code+"/preview", nil)
	if status != http.StatusOK || preview["expires_at"] != wantExpires {
		t.Fatalf("preview micro expires_at = %v status=%d body=%s", preview["expires_at"], status, raw)
	}
	status, _, raw = env.send(memberToken, http.MethodPost, "/api/v1/invites/"+code+"/accept", nil)
	if status != http.StatusOK {
		t.Fatalf("accept micro: %d %s", status, raw)
	}
	status, _, raw = env.send(ownerToken, http.MethodGet, "/api/v1/ledgers/L01/members", nil)
	if status != http.StatusOK {
		t.Fatalf("list members micro: %d %s", status, raw)
	}
	members := sharedArray(t, raw)
	if len(members) != 2 {
		t.Fatalf("micro members len=%d", len(members))
	}
	for _, m := range members {
		if m["joined_at"] != wantNow {
			t.Fatalf("member joined_at = %v want %s", m["joined_at"], wantNow)
		}
	}
}

// ---- pending 前缀 ----

func TestPendingPrefixInvitesRemoved(t *testing.T) {
	cases := []struct {
		id          string
		wantPending bool
	}{
		{"POST /api/v1/ledgers/{ledger_external_id}/invites", false},
		{"GET /api/v1/ledgers/{ledger_external_id}/invites", false},
		{"DELETE /api/v1/ledgers/{ledger_external_id}/invites/{code}", false},
		{"POST /api/v1/invites/{code}/preview", false},
		{"POST /api/v1/invites/{code}/accept", false},
		{"GET /api/v1/ledgers/{ledger_external_id}/members", false},
		{"PATCH /api/v1/ledgers/{ledger_external_id}/members/{user_id}", false},
		{"DELETE /api/v1/ledgers/{ledger_external_id}/members/{user_id}", false},
		{"POST /api/v1/ledgers/{ledger_external_id}/transfer", false},
		{"GET /api/v1/ledgers/{ledger_external_id}/shared-resources", false},
		{"GET /api/v1/ledgers/{ledger_external_id}/member-stats", false},
		{"POST /api/v1/attachments/upload", false},
		{"POST /api/v1/attachments/batch-exists", false},
		{"POST /api/v1/attachments/category-icons/upload", false},
		{"GET /api/v1/attachments/{file_id}", false},
		{"GET /api/v1/profile/me", false},
		{"PATCH /api/v1/profile/me", false},
		{"POST /api/v1/profile/avatar", false},
		{"GET /api/v1/profile/avatar/{user_id}", false},
		{"GET /api/v1/profile/mcp-calls", false},
		// admin 整组（含 backup）已实现，不再 pending。
		{"GET /api/v1/admin/users", false},
		{"POST /api/v1/admin/backups/upload-db", false},
		{"GET /api/v1/admin/backup/remotes", false},
		// 剩余 pending 分组仍生效。
		{"GET /api/v1/ai/docs-index/status", false},
		{"POST /api/v1/import/upload", false},
		{"GET /api/v1/mcp/tools", false},
		{"GET /api/v1/mcp", false},
		{"POST /api/v1/mcp", false},
		{"DELETE /api/v1/mcp", false},
		{"GET /api/v1/mcp/", false},
		{"POST /api/v1/mcp/", false},
		{"DELETE /api/v1/mcp/", false},
	}
	for _, tc := range cases {
		got := pendingEndpointGroup(tc.id) != ""
		if got != tc.wantPending {
			t.Fatalf("pendingEndpointGroup(%q) pending=%v want %v", tc.id, got, tc.wantPending)
		}
	}
}

// ---- 共享账本 Prometheus 指标精确行 ----

func TestSharedMetricsPrometheusHTTP(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("metric-owner@example.com", "web")
	editorToken, editorID := env.register("metric-editor@example.com", "app")
	outsiderToken, _ := env.register("metric-outsider@example.com", "app")
	env.createLedger(ownerToken, "L01", "Metrics", "CNY", 1)
	// 直接写入 editor 成员行，避免 addMember 的 invite/accept 计数干扰本测试基线。
	lid := env.ledgerInternalID("L01", ownerID)
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return store.InsertSharedLedgerMemberTx(context.Background(), tx, &store.SharedLedgerMember{
			LedgerID: lid, UserID: editorID, Role: "editor", JoinedAt: env.now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	const (
		createdMetric  = "beecount_shared_ledger_invites_created_total"
		revokedMetric  = "beecount_shared_ledger_invites_revoked_total"
		acceptedMetric = "beecount_shared_ledger_invites_accepted_total"
		removedMetric  = "beecount_shared_ledger_member_removed_total"
		deniedMetric   = "beecount_shared_ledger_access_denied_total"
		removedSelf    = removedMetric + `{self_leave="true"}`
		removedOther   = removedMetric + `{self_leave="false"}`
		roleDenied     = deniedMetric + `{reason="role"}`
		memberDenied   = deniedMetric + `{reason="not_member"}`
	)
	initial := env.metricsRaw()
	for _, name := range []string{createdMetric, revokedMetric, acceptedMetric, removedMetric, deniedMetric} {
		if strings.Contains(initial, name) {
			t.Fatalf("metric %s must not exist before any shared event: %s", name, initial)
		}
	}

	// 401 / 403 / 422 都在业务前拒绝，不计任何共享指标。
	beforeRole := env.metricValue(roleDenied)
	beforeMember := env.metricValue(memberDenied)
	if status, _, _ := env.send("", http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}); status != http.StatusUnauthorized {
		t.Fatalf("unauth create invite status=%d", status)
	}
	if status, _, _ := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{"expires_in_hours": 0}); status != http.StatusUnprocessableEntity {
		t.Fatalf("422 create invite status=%d", status)
	}
	readOnly, _ := env.auth.tokens.CreateAccessToken(ownerID, []string{"web_read"}, "web", time.Hour)
	if status, _, _ := env.send(readOnly, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}); status != http.StatusForbidden {
		t.Fatalf("403 create invite status=%d", status)
	}
	if env.metricValue(roleDenied) != beforeRole || env.metricValue(memberDenied) != beforeMember {
		t.Fatalf("401/403/422 must not increment shared metrics")
	}

	// owner-only 端点：非成员与 editor 都计 access_denied{reason="role"}，每个请求恰好 +1。
	ownerOnlyCalls := []struct {
		token, what, method, path string
		body                      any
	}{
		{outsiderToken, "outsider create invite", http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}},
		{editorToken, "editor create invite", http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}},
		{editorToken, "editor list invites", http.MethodGet, "/api/v1/ledgers/L01/invites", nil},
		{editorToken, "editor revoke invite", http.MethodDelete, "/api/v1/ledgers/L01/invites/WWWWWW", nil},
		{outsiderToken, "outsider patch member", http.MethodPatch, "/api/v1/ledgers/L01/members/" + editorID, map[string]any{"role": "editor"}},
		{editorToken, "editor patch member", http.MethodPatch, "/api/v1/ledgers/L01/members/" + editorID, map[string]any{"role": "editor"}},
		{editorToken, "editor transfer", http.MethodPost, "/api/v1/ledgers/L01/transfer", map[string]any{"new_owner_user_id": editorID}},
		{outsiderToken, "outsider transfer", http.MethodPost, "/api/v1/ledgers/L01/transfer", map[string]any{"new_owner_user_id": editorID}},
	}
	for _, tc := range ownerOnlyCalls {
		before := env.metricValue(roleDenied)
		status, body, raw := env.send(tc.token, tc.method, tc.path, tc.body)
		sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", tc.what)
		if got := env.metricValue(roleDenied); got != before+1 {
			t.Fatalf("%s: access_denied role delta = %v want 1", tc.what, got-before)
		}
	}

	// 账本不存在时不计 access_denied。
	beforeRole = env.metricValue(roleDenied)
	beforeMember = env.metricValue(memberDenied)
	status, body, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/NOPE/invites", map[string]any{})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "nonexistent ledger create invite")
	status, body, raw = env.send(outsiderToken, http.MethodGet, "/api/v1/ledgers/NOPE/members", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", "nonexistent ledger list members")
	if env.metricValue(roleDenied) != beforeRole || env.metricValue(memberDenied) != beforeMember {
		t.Fatalf("nonexistent ledger must not increment access_denied")
	}

	// 成员端点：非成员且账本存在计 access_denied{reason="not_member"}，每个请求恰好 +1。
	memberCalls := []struct {
		what, method, path string
	}{
		{"outsider list members", http.MethodGet, "/api/v1/ledgers/L01/members"},
		{"outsider delete member", http.MethodDelete, "/api/v1/ledgers/L01/members/" + editorID},
		{"outsider shared-resources", http.MethodGet, "/api/v1/ledgers/L01/shared-resources"},
		{"outsider member-stats", http.MethodGet, "/api/v1/ledgers/L01/member-stats"},
	}
	for _, tc := range memberCalls {
		before := env.metricValue(memberDenied)
		status, body, raw := env.send(outsiderToken, tc.method, tc.path, nil)
		sharedWantError(t, status, body, raw, http.StatusNotFound, "Ledger not found", tc.what)
		if got := env.metricValue(memberDenied); got != before+1 {
			t.Fatalf("%s: access_denied not_member delta = %v want 1", tc.what, got-before)
		}
	}

	// Member not found / Invite not found / 目标非成员 404 不计 access_denied。
	beforeRole = env.metricValue(roleDenied)
	beforeMember = env.metricValue(memberDenied)
	status, body, raw = env.send(ownerToken, http.MethodPatch, "/api/v1/ledgers/L01/members/ghost", map[string]any{"role": "editor"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Member not found", "owner patch missing member")
	status, body, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L01/invites/WWWWWW", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invite not found", "owner revoke unknown invite")
	status, body, raw = env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/transfer", map[string]any{"new_owner_user_id": "ghost"})
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Target user is not a member of this ledger", "owner transfer non-member")
	if env.metricValue(roleDenied) != beforeRole || env.metricValue(memberDenied) != beforeMember {
		t.Fatalf("target/Invite not found 404 must not increment access_denied")
	}

	// 成功计数：create → +1/次。
	beforeCreated := env.metricValue(createdMetric)
	status, created1, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("metrics create invite: %d %s", status, raw)
	}
	code1, _ := created1["code"].(string)
	if got := env.metricValue(createdMetric); got != beforeCreated+1 {
		t.Fatalf("created metric = %v want %v", got, beforeCreated+1)
	}
	// 已是成员 accept 409 不计 accepted。
	beforeAccepted := env.metricValue(acceptedMetric)
	status, body, raw = env.send(editorToken, http.MethodPost, "/api/v1/invites/"+code1+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Already a member of this ledger", "accept already member")
	if env.metricValue(acceptedMetric) != beforeAccepted {
		t.Fatalf("failed accept must not increment accepted metric")
	}
	// accept 成功 → accepted +1；重复 accept 404 不再计。
	joinerToken, joinerID := env.register("metric-joiner@example.com", "app")
	status, _, raw = env.send(joinerToken, http.MethodPost, "/api/v1/invites/"+code1+"/accept", nil)
	if status != http.StatusOK {
		t.Fatalf("metrics accept: %d %s", status, raw)
	}
	if got := env.metricValue(acceptedMetric); got != beforeAccepted+1 {
		t.Fatalf("accepted metric = %v want %v", got, beforeAccepted+1)
	}
	status, body, raw = env.send(joinerToken, http.MethodPost, "/api/v1/invites/"+code1+"/accept", nil)
	sharedWantError(t, status, body, raw, http.StatusNotFound, "Invalid or expired invite", "accept used invite")
	if env.metricValue(acceptedMetric) != beforeAccepted+1 {
		t.Fatalf("used accept must not increment accepted metric")
	}
	// 第二次 create → created=2；revoke 成功 → revoked +1；used revoke 409 不增。
	status, created2, raw := env.send(ownerToken, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("metrics create invite 2: %d %s", status, raw)
	}
	code2, _ := created2["code"].(string)
	if got := env.metricValue(createdMetric); got != 2 {
		t.Fatalf("created metric after 2 creates = %v want 2", got)
	}
	beforeRevoked := env.metricValue(revokedMetric)
	status, _, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L01/invites/"+code2, nil)
	if status != http.StatusNoContent {
		t.Fatalf("metrics revoke: %d %s", status, raw)
	}
	if got := env.metricValue(revokedMetric); got != beforeRevoked+1 {
		t.Fatalf("revoked metric = %v want %v", got, beforeRevoked+1)
	}
	status, body, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L01/invites/"+code1, nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Invite already used", "revoke used invite")
	if env.metricValue(revokedMetric) != beforeRevoked+1 {
		t.Fatalf("failed revoke must not increment revoked metric")
	}
	// 移除：自退 → self_leave=true；移除他人 → self_leave=false；失败 409 不增。
	beforeSelf := env.metricValue(removedSelf)
	beforeOther := env.metricValue(removedOther)
	status, body, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L01/members/"+ownerID, nil)
	sharedWantError(t, status, body, raw, http.StatusConflict, "Cannot remove owner; transfer ownership first", "owner remove self")
	status, _, raw = env.send(joinerToken, http.MethodDelete, "/api/v1/ledgers/L01/members/"+joinerID, nil)
	if status != http.StatusNoContent {
		t.Fatalf("metrics self leave: %d %s", status, raw)
	}
	if got := env.metricValue(removedSelf); got != beforeSelf+1 {
		t.Fatalf("member_removed self_leave=true = %v want %v", got, beforeSelf+1)
	}
	if env.metricValue(removedOther) != beforeOther {
		t.Fatalf("self leave must not increment self_leave=false")
	}
	status, _, raw = env.send(ownerToken, http.MethodDelete, "/api/v1/ledgers/L01/members/"+editorID, nil)
	if status != http.StatusNoContent {
		t.Fatalf("metrics remove other: %d %s", status, raw)
	}
	if got := env.metricValue(removedOther); got != beforeOther+1 {
		t.Fatalf("member_removed self_leave=false = %v want %v", got, beforeOther+1)
	}
	if env.metricValue(removedSelf) != beforeSelf+1 {
		t.Fatalf("remove other must not increment self_leave=true")
	}

	// 最终精确行断言：5 个指标名、标签展开与计数。
	text := env.metricsRaw()
	for _, name := range []string{createdMetric, revokedMetric, acceptedMetric, removedMetric, deniedMetric} {
		if !strings.Contains(text, "# TYPE "+name+" counter") {
			t.Fatalf("missing # TYPE %s counter in metrics: %s", name, text)
		}
	}
	sharedWantMetricLine(t, text, createdMetric, 2)
	sharedWantMetricLine(t, text, revokedMetric, 1)
	sharedWantMetricLine(t, text, acceptedMetric, 1)
	sharedWantMetricLine(t, text, removedSelf, 1)
	sharedWantMetricLine(t, text, removedOther, 1)
	sharedWantMetricLine(t, text, roleDenied, 8)
	sharedWantMetricLine(t, text, memberDenied, 4)
}

// TestBuildWiresSharedMetrics 验证 router.Build 把 opts.Deps.Metrics 传给 Shared，
// 与 /metrics 探针使用同一实例。
func TestBuildWiresSharedMetrics(t *testing.T) {
	cfg := sharedTestConfig(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "build.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: func() time.Time { return now }, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	metrics := httpx.NewMetrics()
	app, _, err := Build(Options{
		Config: cfg,
		Deps:   httpx.Deps{Metrics: metrics},
		Probes: Probes{Config: cfg, Metrics: metrics, VersionPolicy: policy, Ready: st.Ping},
		Auth:   authSvc,
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	token, _ := syncRegister(t, app, "build-metrics@example.com", "web")
	status, _, raw := authRequest(t, app, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Build", "currency": "CNY", "month_start_day": 1}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	status, _, raw = authRequest(t, app, http.MethodPost, "/api/v1/ledgers/L01/invites", map[string]any{}, bearer(token))
	if status != http.StatusCreated {
		t.Fatalf("create invite: %d %s", status, raw)
	}
	status, _, raw = authRequest(t, app, http.MethodGet, "/metrics", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics: %d %s", status, raw)
	}
	sharedWantMetricLine(t, string(raw), "beecount_shared_ledger_invites_created_total", 1)
}
