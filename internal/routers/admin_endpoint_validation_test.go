package routers

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

func TestAdminQueryLaxAndBodyValidation(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("admin-query-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, memberID := env.register("admin-query-member@example.com", "web")
	_ = memberTok
	_ = memberID

	// status 以是否出现为准。
	for _, q := range []string{"status=", "status", "status=%20all", "status=all%20", "status=ALL", "status=bogus"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/users?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "users bad status "+q)
	}
	for _, q := range []string{"", "status=enabled", "status=disabled", "status=all", "limit=100.0&offset=1_0", "limit=+1&offset=0.0", "offset=1073741825"} {
		path := "/api/v1/admin/users"
		if q != "" {
			path += "?" + q
		}
		status, body, raw := env.send(adminTok, http.MethodGet, path, nil)
		requireOK(t, status, body, raw, "users good query "+q)
		if _, ok := body["total"].(float64); !ok {
			t.Fatalf("users response shape for %q: %s", q, raw)
		}
	}
	// query int 宽松解析（接受空白/1_0/1.0；继续拒绝 1e2/50.5/50./空串）与 offset 无上限。
	for _, q := range []string{"limit=1e2", "limit=50.", "limit=50.5", "limit=", "offset=", "limit=abc", "offset=1e2"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/users?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "users bad int "+q)
	}
	for _, q := range []string{"active_within_days=30.0&limit=100.0&offset=1_0", "active_within_days=%2030%20", "online_only=TRUE", "online_only=yes", "online_only=0"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?"+q, nil)
		requireOK(t, status, body, raw, "devices good query "+q)
	}
	for _, q := range []string{"online_only=%20true%20", "online_only=maybe", "online_only=2", "online_only=", "active_within_days=30.5", "limit=1e2", "offset=-1"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "devices bad query "+q)
	}
	// admin devices 的 user_id 过滤按 raw 值（不 trim）：单个空格非空但匹配 0 行。
	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?user_id=%20", nil)
	requireOK(t, status, body, raw, "devices user_id space")
	if body["total"] != float64(0) {
		t.Fatalf("devices user_id whitespace filter total = %v, want 0: %s", body["total"], raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?user_id=", nil)
	requireOK(t, status, body, raw, "devices user_id empty")
	if body["total"].(float64) < 0 {
		t.Fatalf("devices empty user_id = %s", raw)
	}
	for _, q := range []string{"limit=200.0&since_seq=1_0", "since_seq=%201%20"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?"+q, nil)
		requireOK(t, status, body, raw, "logs good query "+q)
	}
	for _, q := range []string{"limit=1e2", "since_seq=", "since_seq=-1", "since_seq=abc", "limit=0", "limit=1001"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?"+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "logs bad query "+q)
	}
	// rag 的 query bool 不 trim；yes 合法。
	for _, q := range []string{"%20true%20", "maybe", "", "2"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status?check_latest="+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "rag bad check_latest "+q)
	}
	for _, q := range []string{"true", "yes", "1", "false", "no"} {
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status?check_latest="+q, nil)
		requireOK(t, status, body, raw, "rag good check_latest "+q)
	}
	// debug snapshot 的 query int 也是 lax；不存在账本走业务 404（不是 422）。
	st, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/NO-SUCH?recent_changes=20.0", nil)
	requireError(t, st, body, raw, http.StatusNotFound, "", "Ledger not found", "debug snapshot lax int reaches service")
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/NO-SUCH?recent_changes=1e2", nil)
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "debug snapshot bad query")

	// body bool：create user 显式 null 422；字符串 token 不 trim；数值仅 0/1。
	invalidCreates := []map[string]any{
		{"email": "bad1@example.com", "password": "secret1", "is_admin": nil},
		{"email": "bad2@example.com", "password": "secret1", "is_enabled": nil},
		{"email": "bad3@example.com", "password": "secret1", "is_admin": " true "},
		{"email": "bad4@example.com", "password": "secret1", "is_admin": 2},
		{"email": "bad5@example.com", "password": "secret1", "is_admin": 1.5},
		{"email": "bad6@example.com", "password": "secret1", "is_enabled": []any{}},
		{"email": "bad7@example.com", "password": "secret1", "is_enabled": "maybe"},
	}
	for i, payload := range invalidCreates {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users", payload)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "invalid create #"+itoaTest(i))
	}
	status, created, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "lax1@example.com", "password": "secret1", "is_admin": "false", "is_enabled": 0,
	})
	if status != http.StatusCreated || created["is_admin"] != false || created["is_enabled"] != false {
		t.Fatalf("lax create user = %d %s", status, raw)
	}
	createdID := created["id"].(string)
	if got := env.scalarInt(`SELECT is_admin FROM users WHERE id=?`, createdID); got != 0 {
		t.Fatalf("created is_admin = %d", got)
	}
	if got := env.scalarInt(`SELECT is_enabled FROM users WHERE id=?`, createdID); got != 0 {
		t.Fatalf("created is_enabled = %d", got)
	}
	meta, _, _ := env.auditMetadata("admin_user_create")
	if meta["isAdmin"] != false || meta["isEnabled"] != false || meta["requestedIsAdmin"] != false {
		t.Fatalf("create audit metadata = %v", meta)
	}
	// 再创建：yes / "0" 等宽松 token 生效。
	status, created2, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "lax2@example.com", "password": "secret1", "is_admin": "yes", "is_enabled": "NO",
	})
	// 创建用户始终为非 admin（上游语义）；宽松解析体现在 audit requestedIsAdmin 与 isEnabled。
	if status != http.StatusCreated || created2["is_admin"] != false || created2["is_enabled"] != false {
		t.Fatalf("lax create user2 = %d %s", status, raw)
	}
	meta, _, _ = env.auditMetadata("admin_user_create")
	if meta["requestedIsAdmin"] != true || meta["isEnabled"] != false || meta["isAdmin"] != false {
		t.Fatalf("lax create user2 audit = %v", meta)
	}
	// PATCH bool lax；null 不改。
	status, patched, raw := env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"is_enabled": "yes"})
	requireOK(t, status, patched, raw, "patch enabled yes")
	if patched["is_enabled"] != true {
		t.Fatalf("patch enabled = %s", raw)
	}
	auditsBefore := env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`)
	status, patched, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"is_enabled": nil})
	requireOK(t, status, patched, raw, "patch enabled null")
	if patched["is_enabled"] != true || env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`) != auditsBefore {
		t.Fatalf("null patch changed or audited: %s", raw)
	}
	for _, bad := range []any{" yes ", 2, 1.5, []any{}} {
		status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+createdID, map[string]any{"is_enabled": bad})
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "patch bad bool")
	}

	// clean records：can_clean 非 Optional（null 422）走 lax bool；size_bytes Optional int 走 lax；
	// extra null 合法。合法类型集用未知 orphan type 让业务层返回 400 证明已通过 Pydantic 校验。
	for _, rec := range []map[string]any{
		{"type": "lax_type", "title": "t", "subtitle": "s", "size_bytes": "5.0", "can_clean": "no", "extra": nil},
		{"type": "lax_type", "title": "t", "subtitle": "s", "size_bytes": true, "can_clean": 0},
		{"type": "lax_type", "title": "t", "subtitle": "s", "size_bytes": nil, "can_clean": nil},
	} {
		if rec["can_clean"] == nil {
			status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{"records": []any{rec}})
			requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "clean can_clean null")
			continue
		}
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{"records": []any{rec}})
		requireError(t, status, body, raw, http.StatusBadRequest, "", "unknown orphan type: lax_type", "clean lax record reaches service")
	}
	for _, rec := range []map[string]any{
		{"type": "lax_type", "title": "t", "subtitle": "s", "size_bytes": "1e2"},
		{"type": "lax_type", "title": "t", "subtitle": "s", "size_bytes": 1.5},
		{"type": "lax_type", "title": "t", "subtitle": "s", "can_clean": " yes "},
		{"type": "lax_type", "title": "t", "subtitle": "s", "can_clean": 2},
		{"type": "lax_type", "title": "t", "subtitle": "s", "extra": []any{}},
	} {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{"records": []any{rec}})
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "clean bad record")
	}

	// upload-snapshot：metadata 非 Optional dict → 显式 null 422；缺省合法。
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-admin-snap', ?, 'EXT-ADMIN-SNAP', 'AdminSnap', 'CNY', 1, ?)`, adminID, store.FormatTime(env.now))
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-admin-snap', ?, 'owner', ?)`, adminID, store.FormatTime(env.now))
	for i, payload := range []map[string]any{
		{"ledger_id": "EXT-ADMIN-SNAP", "payload": map[string]any{"content": "{}"}, "metadata": nil},
		{"ledger_id": "EXT-ADMIN-SNAP", "payload": nil},
		{"ledger_id": nil, "payload": map[string]any{"content": "{}"}},
		{"ledger_id": "EXT-ADMIN-SNAP", "payload": map[string]any{"content": "{}"}, "metadata": []any{}},
	} {
		status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", payload)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload snapshot null #"+itoaTest(i))
	}
	status, snap, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-ADMIN-SNAP", "payload": map[string]any{"content": `{"items":[]}`}, "note": nil,
	})
	if status != http.StatusOK {
		t.Fatalf("upload snapshot omitted metadata/note = %d %s", status, raw)
	}
	if snap["note"] != nil || snap["metadata"] == nil {
		t.Fatalf("snapshot response note/meta = %s", raw)
	}

	// upload-db：ledger_id 缺失 422；存在空串透传业务层 → 404 Ledger not found（先于空文件）。
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{}, "file", "a.sqlite3", "application/octet-stream", []byte("X"))
	requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "upload-db missing ledger_id")
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": ""}, "file", "a.sqlite3", "application/octet-stream", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "upload-db empty ledger_id before empty file")
}

func TestAdminRAGDefaultRealServiceHTTP(t *testing.T) {
	ragCache := filepath.Join(t.TempDir(), "rag-cache")
	env := newAdminTestEnv(t, func(cfg *config.Config) {
		cfg.RAGIndexCacheDir = ragCache
		cfg.RAGIndexSourceURL = ""
	}, func(o *AdminOptions) { o.RAG = nil })
	adminTok, _, adminID := env.register("rag-real-admin@example.com", "web")
	env.promoteAdmin(adminID)

	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status", nil)
	requireOK(t, status, body, raw, "real rag status")
	wantKeys := []string{"source", "corpus_hash", "embedding_model", "languages", "last_checked_at", "last_updated_at", "last_error", "remote_corpus_hash", "is_latest"}
	exactKeys(t, body, wantKeys...)
	if body["source"] != "bundled-image" || body["corpus_hash"] != nil || body["embedding_model"] != "BAAI/bge-m3" ||
		body["last_error"] != nil || body["is_latest"] != nil {
		t.Fatalf("real rag status = %s", raw)
	}
	langs := body["languages"].(map[string]any)
	if len(langs) != 2 {
		t.Fatalf("languages = %v", langs)
	}
	for _, lang := range []string{"zh", "en"} {
		m, ok := langs[lang].(map[string]any)
		if !ok || len(m) != 3 {
			t.Fatalf("language %s = %v", lang, langs[lang])
		}
		if _, ok := m["build_time"]; !ok {
			t.Fatalf("language %s missing build_time", lang)
		}
		if _, ok := m["chunk_count"]; !ok {
			t.Fatalf("language %s missing chunk_count", lang)
		}
		if _, ok := m["dim"]; !ok {
			t.Fatalf("language %s missing dim", lang)
		}
	}
	// refresh 走真实服务：源 URL 为空 → 200 + 真实 last_error（不是“不可用占位”）。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/rag/refresh", nil)
	requireOK(t, status, body, raw, "real rag refresh")
	if body["source"] != "bundled-image" || body["last_error"] == nil ||
		!strings.Contains(body["last_error"].(string), "RAG_INDEX_SOURCE_URL is empty") ||
		strings.Contains(body["last_error"].(string), "not available in this build") {
		t.Fatalf("real rag refresh = %s", raw)
	}
	if body["last_checked_at"] == nil || body["remote_corpus_hash"] != nil || body["is_latest"] != nil {
		t.Fatalf("real rag refresh timestamps = %s", raw)
	}
	// check_latest 同样真实执行并得到错误状态（200）。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/rag/status?check_latest=yes", nil)
	requireOK(t, status, body, raw, "real rag check_latest")
	if body["last_error"] == nil || !strings.Contains(body["last_error"].(string), "RAG_INDEX_SOURCE_URL is empty") {
		t.Fatalf("real rag check_latest = %s", raw)
	}
}

func TestAdminLogsRealSlogRingPipeline(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{
		AppName: "BeeCount Cloud", AppEnv: "test", APIPrefix: "/api/v1",
		JWTSecret: "test-secret-at-least-32-bytes-long!!", JWTAlgorithm: "HS256",
		AccessTokenExpireMinutes: 60, RefreshTokenExpireDays: 30,
		RateLimitWindowSeconds: 60, RateLimitMaxRequests: 10000, AllowAppRWScopes: true,
		RegistrationEnabled: true, TOTPIssuerName: "BeeCount",
		AttachmentStorageDir: filepath.Join(root, "attachments"), BackupStorageDir: filepath.Join(root, "backups"),
		BackupStagingDir: filepath.Join(root, "backup-staging"), RestoreDir: filepath.Join(root, "restore"),
		RcloneConfigPath: filepath.Join(root, "rclone.conf"), RcloneBinary: "rclone",
		BackupMaxUploadBytes: 1 << 20, DeviceOnlineWindowMinutes: 10, EmbeddingModel: "BAAI/bge-m3",
		RAGIndexCacheDir: filepath.Join(root, "rag"), SchedulerTimezone: "UTC",
	}
	_ = os.MkdirAll(cfg.AttachmentStorageDir, 0o755)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(root, "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	nowFn := func() time.Time { return now }
	ring := loggingring.New(500)
	base := slog.New(loggingring.NewHandler(nil, ring))
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Logger: loggingring.Named(base, loggingring.NameAuth), Now: nowFn, VersionPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	hub := NewWSHub(httpx.NewMetrics())
	ragStub := &stubAdminRAG{status: admin.RAGStatus{
		Source: "bundled-image", EmbeddingModel: new("BAAI/bge-m3"),
	}}
	adminSvc, err := NewAdmin(authSvc, hub,
		WithAdminClock(nowFn), WithAdminRing(ring), WithAdminRAG(ragStub),
		WithAdminLogger(loggingring.Named(base, loggingring.NameAdmin)))
	if err != nil {
		t.Fatal(err)
	}
	app, _, err := Build(Options{
		Config: cfg, Auth: authSvc, Admin: adminSvc, WSHub: hub,
		Deps: httpx.Deps{
			Logger:       base,
			AccessLogger: loggingring.Named(base, loggingring.NameAccess),
			ErrorLogger:  loggingring.Named(base, loggingring.NameErrors),
			Metrics:      httpx.NewMetrics(),
		},
		Probes: Probes{Config: cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := syncRegister(t, app, "logs-admin@example.com", "web")
	user, err := st.UserByEmail(ctx, "logs-admin@example.com")
	if err != nil || user == nil {
		t.Fatal("missing registered user")
	}
	if _, err := st.DB().ExecContext(context.Background(), `UPDATE users SET is_admin = 1 WHERE id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	// 业务写一个 admin 日志（Info），以及一条无 attr 的 root 日志。
	status, _, raw := authRequest(t, app, http.MethodPost, "/api/v1/admin/users",
		map[string]any{"email": "logs-created@example.com", "password": "secret1"},
		map[string]string{"Authorization": "Bearer " + tok})
	if status != http.StatusCreated {
		t.Fatalf("create user logs fixture = %d %s", status, raw)
	}
	base.Info("root boot message")
	// HTTP 读实际 ring：source/q 必须匹配真实 slog 写入的 logger 名。
	cases := []struct {
		query string
		want  string
	}{
		{"source=src.routers.auth&q=%E8%AE%A4%E8%AF%81%E6%B3%A8%E5%86%8C", loggingring.NameAuth},
		{"source=beecount.access&q=http", loggingring.NameAccess},
		{"source=src.routers.admin&q=admin.user.create", loggingring.NameAdmin},
		{"source=root&q=root%20boot", "root"},
	}
	for _, tc := range cases {
		status, body, raw := authRequest(t, app, http.MethodGet, "/api/v1/admin/logs?limit=500&"+tc.query, nil,
			map[string]string{"Authorization": "Bearer " + tok})
		if status != http.StatusOK {
			t.Fatalf("logs %s = %d %s", tc.query, status, raw)
		}
		items, _ := body["items"].([]any)
		if len(items) == 0 {
			t.Fatalf("logs %s empty (ring entries=%d raw=%s)", tc.query, len(ring.Snapshot(loggingring.Query{Limit: 500})), raw)
		}
		found := false
		for _, rawItem := range items {
			it := rawItem.(map[string]any)
			if it["logger"] == tc.want {
				found = true
			}
			if tc.want == "root" && (it["logger"] != "root" || !strings.Contains(it["message"].(string), "root boot")) {
				t.Fatalf("root filter item = %v", it)
			}
		}
		if !found {
			t.Fatalf("logs %s did not contain logger %s: %s", tc.query, tc.want, raw)
		}
	}
	// ring 中所有 logger 都非空。
	for _, ent := range ring.Snapshot(loggingring.Query{Limit: 500}) {
		if ent.Logger == "" {
			t.Fatalf("ring contains empty logger: %+v", ent)
		}
	}
}

func TestAdminRegistryFinishAndPendingGroups(t *testing.T) {
	// 所有 admin（39 条）与 backup（18 条）端点均已实现且不在任何未实现分组中。
	adminCount := 0
	for _, ep := range contract.Endpoints {
		isAdmin := false
		for _, prefix := range []string{
			"GET /api/v1/admin", "POST /api/v1/admin", "PATCH /api/v1/admin", "DELETE /api/v1/admin",
		} {
			if strings.HasPrefix(ep.ID, prefix) {
				isAdmin = true
				break
			}
		}
		if !isAdmin {
			continue
		}
		adminCount++
		if group := pendingEndpointGroup(ep.ID); group != "" {
			t.Fatalf("implemented admin endpoint %s still in pending group %s", ep.ID, group)
		}
		for _, g := range pendingGroups {
			if g.covers(ep.ID) {
				t.Fatalf("pending prefix group %+v still covers admin endpoint %s", g, ep.ID)
			}
		}
	}
	if adminCount != 39 {
		t.Fatalf("admin endpoint count = %d, want 39", adminCount)
	}
	// 剩余未实现分组的覆盖仍有效（避免“整组都实现却没删登记”误报）。
	if pendingEndpointGroup("GET /api/v1/ai/docs-index/status") != "" ||
		pendingEndpointGroup("POST /api/v1/import/upload") != "" ||
		pendingEndpointGroup("GET /api/v1/mcp/tools") != "" {
		t.Fatal("non-admin pending groups unexpectedly changed")
	}

	// Finish() 漏注册检查：把除 pending 以外的端点都标成 mounted，再逐个撤销 39 条 admin
	// 端点，必须报出该 ID（宽前缀掩盖已被清除）。
	reg, err := NewRegistrar(fiber.New(), "/api/v1", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range contract.Endpoints {
		if ep.ID == spaRootID || ep.ID == spaFallbackID {
			continue
		}
		if pendingEndpointGroup(ep.ID) != "" {
			continue
		}
		reg.mounted[ep.ID] = true
	}
	if err := reg.Finish(); err != nil {
		t.Fatalf("baseline Finish failed: %v", err)
	}
	targets := make([]string, 0)
	for _, ep := range contract.Endpoints {
		if strings.HasPrefix(ep.ID, "GET /api/v1/admin") || strings.HasPrefix(ep.ID, "POST /api/v1/admin") ||
			strings.HasPrefix(ep.ID, "PATCH /api/v1/admin") || strings.HasPrefix(ep.ID, "DELETE /api/v1/admin") {
			targets = append(targets, ep.ID)
		}
	}
	if len(targets) != 39 {
		t.Fatalf("targets = %d", len(targets))
	}
	for _, target := range targets {
		delete(reg.mounted, target)
		err := reg.Finish()
		if err == nil || !strings.Contains(err.Error(), target) {
			t.Fatalf("Finish with %s unmounted = %v, want error mentioning it", target, err)
		}
		reg.mounted[target] = true
	}
	if err := reg.Finish(); err != nil {
		t.Fatalf("restored Finish failed: %v", err)
	}
}

func TestAdminDebugSnapshotHTTPAndRemainingScope(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("dbg-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, _ := env.register("dbg-member@example.com", "web")
	appOnlyTok, err := env.auth.tokens.CreateAccessToken(adminID, []string{"app_write"}, "web", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	nowText := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-dbg', ?, 'EXT-DBG', 'Debug', 'CNY', 1, ?)`, adminID, nowText)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-dbg', ?, 'owner', ?)`, adminID, nowText)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-dbg-empty', ?, 'EXT-DBG-EMPTY', 'Empty', 'CNY', 1, ?)`, adminID, nowText)
	payload := `{"content":"{\"accounts\":[{\"syncId\":\"a1\"}],\"items\":[{\"syncId\":\"t1\"},{\"syncId\":\"t2\"}],\"categories\":[],\"tags\":[]}","metadata":{"source":"test"}}`
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (901, 'ledger', 'l-dbg', 'l-dbg', ?, 'ledger_snapshot', 'ledger_snapshot', 'upsert', ?, ?, 'dev-dbg', ?)`,
		adminID, payload, nowText, nowText)
	env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
		VALUES (902, 'ledger', 'l-dbg', 'l-dbg', ?, 'transaction', 'tx-dbg', 'upsert', '{}', ?, 'dev-dbg', ?)`,
		adminID, nowText, nowText)
	env.exec(`UPDATE seq_counter SET value = 902 WHERE name = 'change_log'`)

	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-DBG?recent_changes=1", nil)
	requireOK(t, status, body, raw, "debug snapshot success")
	if body["ledger_id"] != "EXT-DBG" || body["ledger_internal_id"] != "l-dbg" {
		t.Fatalf("debug snapshot identity = %s", raw)
	}
	snapshot := body["snapshot"].(map[string]any)
	if snapshot["exists"] != true || snapshot["change_id"] != float64(901) ||
		snapshot["updated_at"] != "2026-03-04T05:06:07+00:00" || snapshot["source"] != "test" {
		t.Fatalf("debug snapshot info = %v", snapshot)
	}
	counts := snapshot["entity_counts"].(map[string]any)
	if counts["accounts"] != float64(1) || counts["items"] != float64(2) || counts["categories"] != float64(0) || counts["tags"] != float64(0) {
		t.Fatalf("debug snapshot counts = %v", counts)
	}
	// Python oracle: json.dumps(payload, ensure_ascii=False)（键序来自存储的 payload）。
	wantPreview := `{"content": "{\"accounts\":[{\"syncId\":\"a1\"}],\"items\":[{\"syncId\":\"t1\"},{\"syncId\":\"t2\"}],\"categories\":[],\"tags\":[]}", "metadata": {"source": "test"}}`
	if preview, _ := snapshot["raw_preview"].(string); preview != wantPreview {
		t.Fatalf("debug snapshot raw_preview = %q want %q", preview, wantPreview)
	}
	recent := body["recent_changes"].(map[string]any)
	if recent["count"] != float64(1) || recent["entity_type_distribution"].(map[string]any)["transaction"] != float64(1) {
		t.Fatalf("debug recent summary = %v", recent)
	}
	recentItem := recent["items"].([]any)[0].(map[string]any)
	exactKeys(t, recentItem, "change_id", "entity_type", "entity_sync_id", "action", "updated_at", "updated_by_device_id")
	if recentItem["change_id"] != float64(902) || recentItem["entity_type"] != "transaction" ||
		recentItem["entity_sync_id"] != "tx-dbg" || recentItem["action"] != "upsert" ||
		recentItem["updated_at"] != "2026-03-04T05:06:07+00:00" || recentItem["updated_by_device_id"] != "dev-dbg" {
		t.Fatalf("debug recent item = %v", recentItem)
	}
	// 无快照账本：snapshot 仅 exists:false；recent_changes 空。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-DBG-EMPTY", nil)
	requireOK(t, status, body, raw, "debug snapshot empty")
	if emptySnap := body["snapshot"].(map[string]any); len(emptySnap) != 1 || emptySnap["exists"] != false {
		t.Fatalf("debug empty snapshot = %v", emptySnap)
	}
	if recent := body["recent_changes"].(map[string]any); recent["count"] != float64(0) || len(recent["items"].([]any)) != 0 {
		t.Fatalf("debug empty recent = %v", recent)
	}

	// 覆盖 all(admin,ops_write) 端点的非 admin 与 scope 不足矩阵。
	routes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPatch, "/api/v1/admin/users/not-exist", map[string]any{}},
		{http.MethodPost, "/api/v1/admin/users/not-exist/password", map[string]any{}},
		{http.MethodDelete, "/api/v1/admin/users/not-exist", nil},
		{http.MethodGet, "/api/v1/admin/data-cleanup/scan", nil},
		{http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{"records": []any{}}},
		{http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-DBG", nil},
	}
	for _, rt := range routes {
		status, body, raw = env.send(memberTok, rt.method, rt.path, rt.body)
		requireError(t, status, body, raw, http.StatusForbidden, "", "Admin required", "non-admin "+rt.method+" "+rt.path)
		status, body, raw = env.send(appOnlyTok, rt.method, rt.path, rt.body)
		requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "Insufficient scope", "app_write "+rt.method+" "+rt.path)
	}
}
