package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/store"
)

func TestAdminLogsAndDiagnosticsBoundaries(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("admin-log-admin@example.com", "web")
	env.promoteAdmin(adminID)

	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:01+00:00", Level: "CRITICAL", Logger: "src.routers.sync", Message: "fatal one"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:02+00:00", Level: "ERROR", Logger: "src.routers.read", Message: "error not fatal"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:03+00:00", Level: "INFO", Logger: "src.routers.admin", Message: "中文日志 admin"})
	env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:00:04+00:00", Level: "INFO", Logger: "src.routers.auth", Message: "auth entry"})
	// 上游日志面板不含 beecount.http（HTTP 访问来源是 beecount.access）。
	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?level=FATAL", nil)
	requireOK(t, status, body, raw, "logs level FATAL")
	items := body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["message"] != "fatal one" {
		t.Fatalf("FATAL filter = %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?source=beecount.http", nil)
	requireOK(t, status, body, raw, "logs beecount.http")
	if len(body["items"].([]any)) != 0 {
		t.Fatalf("beecount.http should not match entries: %s", raw)
	}
	// source 逗号拆分保留原 token（不 trim）；空格 token 不命中；中文 source 不命中。
	for _, q := range []string{"source=%20", "source=%20,%20", "source=src.routers.admin,%20", "source=%E4%B8%AD%E6%96%87"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?"+q, nil)
		requireOK(t, status, body, raw, "logs source boundary "+q)
		got := len(body["items"].([]any))
		want := 4 // 纯空白 token 被过滤后 sources=nil（不过滤），与上游 `if s.strip()] or None` 一致
		switch q {
		case "source=src.routers.admin,%20":
			want = 1
		case "source=%E4%B8%AD%E6%96%87":
			want = 0
		}
		if got != want {
			t.Fatalf("logs %s len=%d want %d raw=%s", q, got, want, raw)
		}
	}
	// q 命中 logger 子串与中文 message。
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?q=src.routers.auth", nil)
	requireOK(t, status, body, raw, "logs q logger")
	if got := body["items"].([]any); len(got) != 1 || got[0].(map[string]any)["logger"] != "src.routers.auth" {
		t.Fatalf("q logger match = %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?q=%E4%B8%AD%E6%96%87", nil)
	requireOK(t, status, body, raw, "logs q chinese")
	if got := body["items"].([]any); len(got) != 1 || got[0].(map[string]any)["logger"] != "src.routers.admin" {
		t.Fatalf("q chinese match = %s", raw)
	}
	// limit > capacity 截断到最后 capacity 条。
	for range 120 {
		env.ring.Append(loggingring.Entry{TS: "2026-03-04T05:01:00+00:00", Level: "INFO", Logger: "src.routers.sync", Message: "bulk item"})
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/logs?q=bulk%20item&limit=1000", nil)
	requireOK(t, status, body, raw, "logs limit clamp")
	if len(body["items"].([]any)) != 100 || body["capacity"].(float64) != 100 {
		t.Fatalf("logs clamp len=%d capacity=%v", len(body["items"].([]any)), body["capacity"])
	}

	// sync/errors：上限 200（按 id DESC），坏 metadata 折叠 null，对象 metadata 保留。
	for i := range 205 {
		meta := `{"n":` + itoaTest(i) + `}`
		if i == 204 {
			meta = `{bad`
		}
		if i == 203 {
			meta = `"just-string"`
		}
		env.exec(`INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES (?, 'sync_error', ?, ?)`,
			adminID, meta, store.FormatTime(env.now))
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/sync/errors", nil)
	requireOK(t, status, body, raw, "sync errors cap")
	if body["count"] != float64(200) || len(body["items"].([]any)) != 200 {
		t.Fatalf("sync errors count=%v len=%d", body["count"], len(body["items"].([]any)))
	}
	first := body["items"].([]any)[0].(map[string]any)
	if first["metadata"] != nil {
		t.Fatalf("bad metadata should be null: %v", first)
	}
	second := body["items"].([]any)[1].(map[string]any)
	if second["metadata"] != "just-string" {
		t.Fatalf("string metadata = %v", second)
	}
	third := body["items"].([]any)[2].(map[string]any)
	if third["metadata"].(map[string]any)["n"] != float64(202) {
		t.Fatalf("third metadata = %v", third)
	}
	if got := env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE user_id=? AND action='sync_error'`, adminID); got != 205 {
		t.Fatalf("seeded sync errors = %d", got)
	}

	// health 在线数来自 hub 去重用户数（同用户两个连接只算 1）。
	c1 := &wsConn{userID: "online-u1"}
	c2 := &wsConn{userID: "online-u1"}
	c3 := &wsConn{userID: "online-u2"}
	env.hub.add(c1)
	env.hub.add(c2)
	env.hub.add(c3)
	defer env.hub.remove(c1)
	defer env.hub.remove(c2)
	defer env.hub.remove(c3)
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/health", nil)
	requireOK(t, status, body, raw, "health online")
	if body["online_ws_users"] != float64(2) || body["status"] != "ok" || body["db"] != "connected" {
		t.Fatalf("health online = %s", raw)
	}

	// 无 ring：logs 返回 0 值（items=[], capacity=0, latest_seq=0）。
	oldGlobal := loggingring.Get()
	loggingring.SetGlobal(nil)
	defer loggingring.SetGlobal(oldGlobal)
	envNoRing := newAdminTestEnv(t, nil, WithAdminRing(nil))
	tok2, _, id2 := envNoRing.register("admin-noring-admin@example.com", "web")
	envNoRing.promoteAdmin(id2)
	status, body, raw = envNoRing.send(tok2, http.MethodGet, "/api/v1/admin/logs", nil)
	requireOK(t, status, body, raw, "logs without ring")
	if len(body["items"].([]any)) != 0 || body["capacity"] != float64(0) || body["latest_seq"] != float64(0) {
		t.Fatalf("logs without ring = %s", raw)
	}
}

func TestAdminDevicesUsersBoundaries(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("admin-users-admin@example.com", "web")
	env.promoteAdmin(adminID)
	u1Tok, _, u1ID := env.register("admin-user1@example.com", "web")
	u2Tok, _, u2ID := env.register("admin-user2@example.com", "web")
	_ = u1Tok
	_ = u2Tok
	nowText := store.FormatTime(env.now)
	// 30 天前窗口外的旧设备；email 与 platform 查询。
	env.exec(`INSERT INTO devices(id, user_id, name, platform, created_at, last_seen_at)
		VALUES ('dev-ancient', ?, 'ancient-device', 'symbian', ?, ?)`,
		u1ID, store.FormatTime(env.now.Add(-40*24*time.Hour)), store.FormatTime(env.now.Add(-31*24*time.Hour)))
	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/devices", nil)
	requireOK(t, status, body, raw, "devices default window")
	if body["total"] != float64(3) { // admin + u1 + u2 的注册设备；不含 31 天前的 ancient
		t.Fatalf("devices default total = %v raw=%s", body["total"], raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?active_within_days=0", nil)
	requireOK(t, status, body, raw, "devices active 0")
	if body["total"] != float64(4) {
		t.Fatalf("devices active 0 total = %v", body["total"])
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?active_within_days=3650", nil)
	requireOK(t, status, body, raw, "devices active 3650")
	if body["total"] != float64(4) {
		t.Fatalf("devices active 3650 total = %v", body["total"])
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?q=ADMIN-USER1%40EXAMPLE.COM", nil)
	requireOK(t, status, body, raw, "devices q email")
	if body["total"] != float64(1) { // 默认 30 天窗口内只含 u1 的注册设备；ancient 在窗口外
		t.Fatalf("devices q email total = %v raw=%s", body["total"], raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?active_within_days=0&q=SYMBIAN", nil)
	requireOK(t, status, body, raw, "devices q platform")
	if body["total"] != float64(1) || body["items"].([]any)[0].(map[string]any)["id"] != "dev-ancient" {
		t.Fatalf("devices q platform = %s", raw)
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?user_id=no-such-user", nil)
	requireOK(t, status, body, raw, "devices unknown user")
	if body["total"] != float64(0) {
		t.Fatalf("devices unknown user total = %v", body["total"])
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/devices?user_id=", nil)
	requireOK(t, status, body, raw, "devices empty user_id all")
	if body["total"] != float64(3) {
		t.Fatalf("devices empty user_id total = %v (should equal unfiltered 3)", body["total"])
	}

	// users 分页真实生效（limit=1, offset=0/1 不同条目）。
	status, page0, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/users?limit=1&offset=0", nil)
	requireOK(t, status, page0, raw, "users page 0")
	status, page1, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/users?limit=1&offset=1", nil)
	requireOK(t, status, page1, raw, "users page 1")
	if page0["total"].(float64) < 3 || len(page0["items"].([]any)) != 1 || len(page1["items"].([]any)) != 1 ||
		page0["items"].([]any)[0].(map[string]any)["id"] == page1["items"].([]any)[0].(map[string]any)["id"] {
		t.Fatalf("users pagination page0=%s page1=%s", raw, page1)
	}

	// PATCH 顺序：同时改冲突邮箱 + 禁用，先 409 且不产生任何写入/审计。
	beforePatchAudits := env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`)
	status, body, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+u1ID, map[string]any{
		"email": "admin-user2@example.com", "is_enabled": false,
	})
	requireError(t, status, body, raw, http.StatusConflict, "", "Email already in use", "patch conflict before disable")
	if env.scalarInt(`SELECT is_enabled FROM users WHERE id=?`, u1ID) != 1 ||
		env.scalarInt(`SELECT COUNT(*) FROM audit_logs WHERE action='admin_user_patch'`) != beforePatchAudits {
		t.Fatal("conflicting PATCH partially applied or audited")
	}

	// 改密隔离：只撤销目标 refresh token；另一用户 refresh 仍有效且可登录。
	status, body, raw = env.send(adminTok, http.MethodPost, "/api/v1/admin/users/"+u1ID+"/password", map[string]any{
		"admin_password": "pw123456", "new_password": "newpw123",
	})
	requireOK(t, status, body, raw, "change u1 password")
	if env.scalarInt(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id=? AND revoked_at IS NULL`, u1ID) != 0 {
		t.Fatal("u1 refresh tokens not revoked")
	}
	if env.scalarInt(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id=? AND revoked_at IS NULL`, u2ID) == 0 {
		t.Fatal("u2 refresh tokens wrongly revoked")
	}
	login := func(email, password string) (int, map[string]any, []byte) {
		return env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
			"email": email, "password": password, "client_type": "web",
			"device_name": "web-login", "platform": "web", "app_version": "4.1.0",
		})
	}
	status, body, raw = login("admin-user2@example.com", "pw123456")
	requireOK(t, status, body, raw, "u2 login after u1 password change")
	status, body, raw = login("admin-user1@example.com", "pw123456")
	requireError(t, status, body, raw, http.StatusUnauthorized, "AUTH_INVALID_CREDENTIALS", "Invalid credentials", "u1 old password")
	status, body, raw = login("admin-user1@example.com", "newpw123")
	requireOK(t, status, body, raw, "u1 new password login")

	// 创建禁用用户：DB 标记 false，登录 403 User disabled。
	status, created, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/users", map[string]any{
		"email": "admin-disabled@example.com", "password": "secret1", "is_enabled": false,
	})
	if status != http.StatusCreated || created["is_enabled"] != false {
		t.Fatalf("create disabled user = %d %s", status, raw)
	}
	if got := env.scalarInt(`SELECT is_enabled FROM users WHERE email='admin-disabled@example.com'`); got != 0 {
		t.Fatalf("disabled user flag = %d", got)
	}
	status, body, raw = login("admin-disabled@example.com", "secret1")
	requireError(t, status, body, raw, http.StatusForbidden, "", "User disabled", "disabled user login")
	_ = nowText
}

func TestAdminScopeMatrixAllEndpoints(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("admin-scope-admin@example.com", "web")
	env.promoteAdmin(adminID)
	_ = adminTok
	appOnlyTok, err := env.auth.tokens.CreateAccessToken(adminID, []string{"app_write"}, "web", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// 全部需要 ops_write（或 all(admin,ops_write)）的 admin 端点；app_write-only 必须 Insufficient scope。
	guarded := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/admin/users", nil},
		{http.MethodPost, "/api/v1/admin/users", map[string]any{"email": "x@example.com", "password": "123456"}},
		{http.MethodPatch, "/api/v1/admin/users/not-exist", map[string]any{}},
		{http.MethodPost, "/api/v1/admin/users/not-exist/password", map[string]any{}},
		{http.MethodDelete, "/api/v1/admin/users/not-exist", nil},
		{http.MethodGet, "/api/v1/admin/overview", nil},
		{http.MethodGet, "/api/v1/admin/data-cleanup/scan", nil},
		{http.MethodPost, "/api/v1/admin/data-cleanup/clean", map[string]any{"records": []any{}}},
		{http.MethodGet, "/api/v1/admin/health", nil},
		{http.MethodGet, "/api/v1/admin/rag/status", nil},
		{http.MethodPost, "/api/v1/admin/rag/refresh", nil},
		{http.MethodGet, "/api/v1/admin/devices/online", nil},
		{http.MethodGet, "/api/v1/admin/devices", nil},
		{http.MethodGet, "/api/v1/admin/sync/errors", nil},
		{http.MethodGet, "/api/v1/admin/logs", nil},
		{http.MethodGet, "/api/v1/admin/debug/snapshot/NO-SUCH", nil},
		{http.MethodPost, "/api/v1/admin/backups/create", map[string]any{"ledger_id": "nope"}},
		{http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "nope"}},
	}
	for _, rt := range guarded {
		status, body, raw := env.send(appOnlyTok, rt.method, rt.path, rt.body)
		requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "Insufficient scope",
			"app_write-only guard "+rt.method+" "+rt.path)
	}
}

func TestAdminDebugSnapshotExtended(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("admin-debug-admin@example.com", "web")
	env.promoteAdmin(adminID)
	nowText := store.FormatTime(env.now)
	seq := int64(3000)
	insertLedger := func(id, ext string) {
		env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
			VALUES (?, ?, ?, 'Debug', 'CNY', 1, ?)`, id, adminID, ext, nowText)
		env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'owner', ?)`, id, adminID, nowText)
	}
	insertSnapshot := func(ledgerID, content string, metadata map[string]any) {
		seq++
		payloadBytes, _ := json.Marshal(map[string]any{"content": content, "metadata": metadata})
		env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
			VALUES (?, 'ledger', ?, ?, ?, 'ledger_snapshot', 'ledger_snapshot', 'upsert', ?, ?, 'dev-dbg', ?)`,
			seq, ledgerID, ledgerID, adminID, string(payloadBytes), nowText, nowText)
	}
	// 非法 content JSON / 非对象 / 空串：snapshot 存在但 content 视为空对象。
	badCases := []string{"{bad", `[1,2]`, "", "   "}
	for i, content := range badCases {
		id := "l-bad-" + itoaTest(i)
		ext := "EXT-BAD-" + itoaTest(i)
		insertLedger(id, ext)
		insertSnapshot(id, content, map[string]any{"source": "bad-case"})
		status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/"+ext, nil)
		requireOK(t, status, body, raw, "debug bad content "+itoaTest(i))
		snap := body["snapshot"].(map[string]any)
		if snap["exists"] != true || snap["source"] != "bad-case" {
			t.Fatalf("debug bad snapshot %d = %s", i, raw)
		}
		counts := snap["entity_counts"].(map[string]any)
		for _, k := range []string{"accounts", "categories", "tags", "items"} {
			if counts[k] != float64(0) {
				t.Fatalf("debug bad content counts %d %v", i, counts)
			}
		}
	}
	// raw_preview 500 字符截断（中文按 rune/码点，不切坏 UTF-8）。
	insertLedger("l-long", "EXT-LONG")
	longSource := strings.Repeat("中文长文本", 180) // 900 个 rune
	insertSnapshot("l-long", "{}", map[string]any{"source": longSource})
	status, body, raw := env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-LONG", nil)
	requireOK(t, status, body, raw, "debug raw preview long")
	preview := body["snapshot"].(map[string]any)["raw_preview"].(string)
	if utf8.RuneCountInString(preview) != 500 || !utf8.ValidString(preview) || !strings.Contains(preview, "中文长文本") {
		t.Fatalf("raw_preview runes=%d valid=%v", utf8.RuneCountInString(preview), utf8.ValidString(preview))
	}
	// recent_changes 边界：0/101/abc 422；100 合法；缺省 20；多类型分布/排序。
	insertLedger("l-many", "EXT-MANY")
	baseSeq := seq
	for i := range 25 {
		seq++
		entity := "transaction"
		syncID := "tx-" + itoaTest(i)
		if i%2 == 1 {
			entity = "account"
			syncID = "acc-" + itoaTest(i)
		}
		env.exec(`INSERT INTO change_log(seq, scope, scope_key, ledger_id, user_id, entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, created_at)
			VALUES (?, 'ledger', 'l-many', 'l-many', ?, ?, ?, 'upsert', '{}', ?, 'dev-many', ?)`,
			seq, adminID, entity, syncID, nowText, nowText)
	}
	env.exec(`UPDATE seq_counter SET value = ? WHERE name = 'change_log'`, seq)
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-MANY", nil)
	requireOK(t, status, body, raw, "debug default recent")
	recent := body["recent_changes"].(map[string]any)
	if recent["count"] != float64(20) || len(recent["items"].([]any)) != 20 {
		t.Fatalf("default recent count = %v len=%d", recent["count"], len(recent["items"].([]any)))
	}
	dist := recent["entity_type_distribution"].(map[string]any)
	if dist["transaction"] != float64(10) || dist["account"] != float64(10) {
		t.Fatalf("default recent distribution = %v", dist)
	}
	items := recent["items"].([]any)
	if items[0].(map[string]any)["change_id"] != float64(baseSeq+25) ||
		items[19].(map[string]any)["change_id"] != float64(baseSeq+6) {
		t.Fatalf("recent ordering = %v .. %v", items[0], items[19])
	}
	status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-MANY?recent_changes=100", nil)
	requireOK(t, status, body, raw, "debug recent 100")
	recent = body["recent_changes"].(map[string]any)
	dist = recent["entity_type_distribution"].(map[string]any)
	if recent["count"] != float64(25) || dist["transaction"] != float64(13) || dist["account"] != float64(12) {
		t.Fatalf("recent 100 = %v dist=%v", recent["count"], dist)
	}
	for _, q := range []string{"0", "101", "abc", "-1"} {
		status, body, raw = env.send(adminTok, http.MethodGet, "/api/v1/admin/debug/snapshot/EXT-MANY?recent_changes="+q, nil)
		requireError(t, status, body, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "debug recent bound "+q)
	}
}

func TestAdminBackupBoundariesAndOwnerRestore(t *testing.T) {
	env := newAdminTestEnv(t, func(cfg *config.Config) { cfg.BackupMaxUploadBytes = 512 })
	adminTok, _, adminID := env.register("admin-backup-admin@example.com", "web")
	env.promoteAdmin(adminID)
	memberTok, _, memberID := env.register("admin-backup-member@example.com", "web")
	nowText := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-admin-bk', ?, 'EXT-ADMIN-BK', 'AdminBK', 'CNY', 1, ?)`, adminID, nowText)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-admin-bk', ?, 'owner', ?)`, adminID, nowText)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-admin-member', ?, 'EXT-ADMIN-MEMBER', 'AdminMember', 'CNY', 1, ?)`, memberID, nowText)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-admin-member', ?, 'owner', ?)`, memberID, nowText)

	// upload-db 恰好 512 接受、513 拒绝。
	exact := bytes.Repeat([]byte("A"), 512)
	status, body, raw := attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-ADMIN-BK"}, "file", "exact512.bin", "application/octet-stream", exact)
	if status != http.StatusOK || body["size"] != float64(512) {
		t.Fatalf("upload-db exact 512 = %d %s", status, raw)
	}
	over := bytes.Repeat([]byte("A"), 513)
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-ADMIN-BK"}, "file", "over513.bin", "application/octet-stream", over)
	requireError(t, status, body, raw, http.StatusRequestEntityTooLarge, "", "Backup upload too large", "upload-db 513")

	// metadata.note 非字符串：artifact note 保持 nil，metadata 里也不残留 note。
	status, body, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-ADMIN-BK", "metadata": `{"note":123,"x":"y"}`},
		"file", "notenonstr.bin", "application/octet-stream", []byte("x"))
	requireOK(t, status, body, raw, "upload-db non-string note")
	if body["note"] != nil {
		t.Fatalf("non-string metadata note leaked: %s", raw)
	}
	if meta := body["metadata"].(map[string]any); meta["x"] != "y" || meta["note"] != nil {
		t.Fatalf("metadata after non-string note = %v", meta)
	}

	// upload-snapshot：请求 metadata 覆盖 payload.metadata 同名键，保留旧键；note 空串/null 不入 note。
	for i, noteVal := range []any{"", nil} {
		status, snap, raw := env.send(adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
			"ledger_id": "EXT-ADMIN-BK",
			"payload": map[string]any{
				"content":  `{"items":[]}`,
				"metadata": map[string]any{"k": "old", "keep": "old"},
			},
			"metadata": map[string]any{"k": "new"},
			"note":     noteVal,
		})
		if status != http.StatusOK || snap["note"] != nil {
			t.Fatalf("upload-snapshot merge note=%v = %d %s", noteVal, status, raw)
		}
		artifactID := snap["id"].(string)
		path := env.scalarString(`SELECT storage_path FROM backup_artifacts WHERE id=?`, artifactID)
		fileRaw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read snapshot %d: %v", i, err)
		}
		var fileBody map[string]any
		if err := json.Unmarshal(fileRaw, &fileBody); err != nil {
			t.Fatalf("snapshot %d json: %v", i, err)
		}
		fileMeta := fileBody["metadata"].(map[string]any)
		if fileMeta["k"] != "new" || fileMeta["keep"] != "old" || fileMeta["note"] != nil {
			t.Fatalf("snapshot %d merged metadata = %v", i, fileMeta)
		}
	}

	// 非 admin 账本 owner 持 ops_write（web 注册 token）可 upload-snapshot + restore；无 WS 连接成功。
	status, snap1, raw := env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-ADMIN-MEMBER", "payload": map[string]any{"content": `{"items":[]}`},
	})
	if status != http.StatusOK {
		t.Fatalf("member upload-snapshot = %d %s", status, raw)
	}
	snapID1 := snap1["snapshot_id"].(string)
	// 记录上传动作自身不写 change_log；restore 前 change_log 行数作为基线。
	beforeChanges := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE ledger_id='l-admin-member'`)
	status, restored, raw := env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{
		"snapshot_id": snapID1,
	})
	if status != http.StatusOK || restored["restored"] != true || restored["ledger_id"] != "EXT-ADMIN-MEMBER" {
		t.Fatalf("member owner restore = %d %s", status, raw)
	}
	if env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE ledger_id='l-admin-member'`) != beforeChanges+1 {
		t.Fatal("restore did not append exactly one change")
	}
	var deviceStored sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_device_id FROM change_log WHERE ledger_id='l-admin-member'
		AND entity_type='ledger_snapshot' ORDER BY seq DESC LIMIT 1`).Scan(&deviceStored); err != nil {
		t.Fatal(err)
	}
	// 缺失 device_id 按上游语义落 NULL（不是空串），并记录真实操作者。
	if deviceStored.Valid {
		t.Fatalf("missing device_id stored %q, want NULL", deviceStored.String)
	}
	var actorStored sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_user_id FROM change_log WHERE ledger_id='l-admin-member'
		AND entity_type='ledger_snapshot' ORDER BY seq DESC LIMIT 1`).Scan(&actorStored); err != nil {
		t.Fatal(err)
	}
	if !actorStored.Valid || actorStored.String == "" {
		t.Fatalf("restore updated_by_user_id = %v, want acting user", actorStored)
	}
	actorID := actorStored.String
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_user_id FROM change_log WHERE ledger_id='l-admin-member'
		AND entity_type='ledger_snapshot' ORDER BY seq DESC LIMIT 1`).Scan(&actorStored); err != nil || actorStored.String != actorID {
		t.Fatalf("actor not stable: %v %v", actorStored, err)
	}
	// device_id 显式 null 同样写 NULL；提供字符串则落该值。
	status, snap2, raw := env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", map[string]any{
		"ledger_id": "EXT-ADMIN-MEMBER", "payload": map[string]any{"content": `{"items":[]}`},
	})
	if status != http.StatusOK {
		t.Fatalf("member upload-snapshot2 = %d %s", status, raw)
	}
	snapID2 := snap2["snapshot_id"].(string)
	status, restored, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{
		"snapshot_id": snapID2, "device_id": nil,
	})
	if status != http.StatusOK || restored["restored"] != true {
		t.Fatalf("owner restore device null = %d %s", status, raw)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_device_id FROM change_log WHERE ledger_id='l-admin-member'
		AND entity_type='ledger_snapshot' ORDER BY seq DESC LIMIT 1`).Scan(&deviceStored); err != nil || deviceStored.Valid {
		t.Fatalf("null device_id stored %v err=%v", deviceStored, err)
	}
	status, restored, raw = env.send(memberTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{
		"snapshot_id": snapID2, "device_id": "dev-restore-1",
	})
	if status != http.StatusOK || restored["restored"] != true {
		t.Fatalf("owner restore device string = %d %s", status, raw)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_device_id FROM change_log WHERE ledger_id='l-admin-member'
		AND entity_type='ledger_snapshot' ORDER BY seq DESC LIMIT 1`).Scan(&deviceStored); err != nil || !deviceStored.Valid || deviceStored.String != "dev-restore-1" {
		t.Fatalf("string device_id stored %v err=%v", deviceStored, err)
	}
	// 非 owner 非 admin（另一普通用户）不能 restore 该 snapshot。
	otherTok, _, _ := env.register("admin-backup-other@example.com", "web")
	status, body, raw = env.send(otherTok, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": snapID1})
	requireError(t, status, body, raw, http.StatusNotFound, "", "Ledger not found", "non-owner restore")
}
