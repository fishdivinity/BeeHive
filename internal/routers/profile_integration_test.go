package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestProfileHTTPMePatchAvatarMCPCallsWS(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	tok, _, userID := env.register("profile-user@example.com", "web")
	root := env.cfg.AttachmentStorageDir

	// GET /profile/me：无行默认。
	status, body, raw := env.send(tok, http.MethodGet, "/api/v1/profile/me", nil, nil)
	requireOK(t, status, body, raw, "get empty profile")
	exactKeys(t, body, "user_id", "email", "display_name", "avatar_url", "avatar_version",
		"income_is_red", "theme_primary_color", "appearance", "ai_config", "primary_currency")
	if body["user_id"] != userID || body["email"] != "profile-user@example.com" || body["avatar_version"] != float64(0) ||
		body["avatar_url"] != nil || body["display_name"] != nil || body["appearance"] != nil || body["ai_config"] != nil {
		t.Fatalf("empty profile body = %s", raw)
	}

	// WS 连接在修改前建立，PATCH 推 profile_change（snake_case，无 ai_config）。
	addr := startWriteListener(t, env.app)
	ws := dialSharedWS(t, addr, tok)

	status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", map[string]any{
		"display_name": "  Alice  ", "income_is_red": true, "theme_primary_color": "#abcdef",
		"appearance": map[string]any{"b": 1, "a": "中"}, "ai_config": map[string]any{"providers": []any{map[string]any{"name": "p"}}},
		"primary_currency": "usd", "unknown_field": 1,
	}, nil)
	requireOK(t, status, body, raw, "patch profile")
	if body["display_name"] != "Alice" || body["income_is_red"] != true || body["theme_primary_color"] != "#ABCDEF" ||
		body["primary_currency"] != "USD" || body["avatar_version"] != float64(0) || body["avatar_url"] != nil {
		t.Fatalf("patched profile = %s", raw)
	}
	ap := body["appearance"].(map[string]any)
	if ap["a"] != "中" || ap["b"] != float64(1) {
		t.Fatalf("appearance = %v", ap)
	}
	ai := body["ai_config"].(map[string]any)
	if _, ok := ai["providers"]; !ok {
		t.Fatalf("ai_config = %v", ai)
	}
	var appJSON, aiJSON sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT appearance_json, ai_config_json FROM user_profiles WHERE user_id=?`, userID).Scan(&appJSON, &aiJSON); err != nil {
		t.Fatal(err)
	}
	if appJSON.String != `{"a": "中", "b": 1}` {
		t.Fatalf("stored appearance_json = %q", appJSON.String)
	}
	frame := readSharedFrame(t, ws, "patch profile_change")
	if frame["type"] != "profile_change" || frame["display_name"] != "Alice" || frame["income_is_red"] != true ||
		frame["theme_primary_color"] != "#ABCDEF" || frame["primary_currency"] != "USD" || frame["avatar_version"] != float64(0) {
		t.Fatalf("profile_change frame = %v", frame)
	}
	if _, ok := frame["ai_config"]; ok {
		t.Fatalf("profile_change must not include ai_config: %v", frame)
	}
	if _, ok := frame["appearance"].(map[string]any); !ok {
		t.Fatalf("profile_change appearance missing: %v", frame)
	}

	// PATCH {} 不改；显式 null 不改。
	status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", map[string]any{}, nil)
	requireOK(t, status, body, raw, "patch empty")
	if body["display_name"] != "Alice" || body["primary_currency"] != "USD" || body["appearance"] == nil {
		t.Fatalf("empty patch changed = %s", raw)
	}
	readSharedFrame(t, ws, "empty patch profile_change")
	status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", map[string]any{
		"display_name": nil, "appearance": nil, "income_is_red": nil, "theme_primary_color": nil,
	}, nil)
	requireOK(t, status, body, raw, "patch nulls")
	if body["display_name"] != "Alice" || body["appearance"] == nil || body["income_is_red"] != true {
		t.Fatalf("null patch changed = %s", raw)
	}
	readSharedFrame(t, ws, "null patch profile_change")

	// 显式 {} 清空 appearance / ai_config。
	status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", map[string]any{
		"appearance": map[string]any{}, "ai_config": map[string]any{},
	}, nil)
	requireOK(t, status, body, raw, "clear appearance")
	if body["appearance"] != nil || body["ai_config"] != nil {
		t.Fatalf("clear response = %s", raw)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT appearance_json, ai_config_json FROM user_profiles WHERE user_id=?`, userID).Scan(&appJSON, &aiJSON); err != nil {
		t.Fatal(err)
	}
	if appJSON.Valid || aiJSON.Valid {
		t.Fatalf("cleared columns = %+v %+v", appJSON, aiJSON)
	}
	readSharedFrame(t, ws, "clear patch profile_change")

	// 校验失败 422。
	badCases := []struct {
		name string
		body map[string]any
	}{
		{"blank display", map[string]any{"display_name": "   "}},
		{"long display", map[string]any{"display_name": strings.Repeat("a", 33)}},
		{"bad theme", map[string]any{"theme_primary_color": "#12345"}},
		{"bad currency", map[string]any{"primary_currency": "US"}},
		{"bad appearance", map[string]any{"appearance": []any{1}}},
		{"bad ai_config", map[string]any{"ai_config": "x"}},
		{"bad income space", map[string]any{"income_is_red": " yes "}},
		{"bad income decimal string", map[string]any{"income_is_red": "1.0"}},
		{"bad income number 2", map[string]any{"income_is_red": 2}},
		{"bad income float", map[string]any{"income_is_red": 1.5}},
		{"bad income array", map[string]any{"income_is_red": []any{}}},
	}
	for _, tc := range badCases {
		status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", tc.body, nil)
		if status != http.StatusUnprocessableEntity || body["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
			t.Fatalf("%s validation = %d %s", tc.name, status, raw)
		}
	}
	// Pydantic lax bool 正例：字符串 token 与数值 0/1 都接受；null 不改。
	for _, tc := range []struct {
		raw  any
		want bool
	}{
		{"yes", true}, {"NO", false}, {"t", true}, {"off", false}, {json.Number("1"), true}, {json.Number("0"), false},
	} {
		status, body, raw = env.send(tok, http.MethodPatch, "/api/v1/profile/me", map[string]any{"income_is_red": tc.raw}, nil)
		requireOK(t, status, body, raw, "lax income_is_red")
		if body["income_is_red"] != tc.want {
			t.Fatalf("lax income_is_red %#v = %v want %v", tc.raw, body["income_is_red"], tc.want)
		}
		readSharedFrame(t, ws, "lax income_is_red profile_change")
	}
	// 尾随非空白内容是非法 JSON body → 422（不是先截断成功）。
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPatch, "/api/v1/profile/me", strings.NewReader(`{"display_name":"X"} garbage`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("trailing patch: %v", err)
	}
	trailingRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("trailing garbage patch = %d %s", resp.StatusCode, trailingRaw)
	}

	// mcp-calls：空表；参数校验；PAT 403。
	status, body, raw = env.send(tok, http.MethodGet, "/api/v1/profile/mcp-calls", nil, nil)
	requireOK(t, status, body, raw, "mcp calls empty")
	if body["total"] != float64(0) || body["items"] == nil || len(body["items"].([]any)) != 0 {
		t.Fatalf("empty mcp calls = %s", raw)
	}
	for _, q := range []string{
		"limit=0", "limit=201", "limit=abc", "offset=-1", "offset=x", "status=bad",
		"limit=", "offset=", "status=", "limit=50.5", "offset=1e2",
	} {
		status, _, raw = env.send(tok, http.MethodGet, "/api/v1/profile/mcp-calls?"+q, nil, nil)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("mcp calls ?%s = %d %s", q, status, raw)
		}
	}
	for _, q := range []string{"limit=50.0", "offset=1_0", "limit=%2050%20", "offset=0.0", "status=ok", "status=error"} {
		status, body, raw = env.send(tok, http.MethodGet, "/api/v1/profile/mcp-calls?"+q, nil, nil)
		requireOK(t, status, body, raw, "mcp calls lax query "+q)
	}
	status, pat, raw := env.send(tok, http.MethodPost, "/api/v1/profile/pats", map[string]any{"name": "p", "scopes": []any{"mcp:read"}, "expires_in_days": 1}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create pat = %d %s", status, raw)
	}
	patToken := pat["token"].(string)
	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/profile/me"},
		{http.MethodPatch, "/api/v1/profile/me"},
		{http.MethodGet, "/api/v1/profile/mcp-calls"},
	} {
		var b any
		if req.method == http.MethodPatch {
			b = map[string]any{}
		}
		status, body, raw = env.send(patToken, req.method, req.path, b, nil)
		requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "pat "+req.path)
	}

	// 头像上传：缺 file → 422；格式优先于空；MIME/扩展名回退；1MiB 上限。
	status, _, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "", "", "", nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("avatar missing file = %d %s", status, raw)
	}
	status, body, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "file", "a.txt", "text/plain", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "PROFILE_AVATAR_FORMAT_INVALID", "Profile avatar format invalid", "avatar invalid format first")
	status, body, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "file", "a.png", "image/png", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "PROFILE_AVATAR_FILE_EMPTY", "Profile avatar file is empty", "avatar empty")
	status, body, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "file", "a.png", "image/png", make([]byte, (1<<20)+1))
	requireError(t, status, body, raw, http.StatusRequestEntityTooLarge, "PROFILE_AVATAR_UPLOAD_TOO_LARGE", "Profile avatar upload too large", "avatar too large")

	avatarData := []byte("avatar-bytes-1")
	status, body, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "file", "x.bin", "image/png", avatarData)
	requireOK(t, status, body, raw, "avatar upload")
	exactKeys(t, body, "avatar_url", "avatar_version")
	wantURL := "/api/v1/profile/avatar/" + userID + "?v=1"
	if body["avatar_url"] != wantURL || body["avatar_version"] != float64(1) {
		t.Fatalf("avatar upload body = %s", raw)
	}
	frame = readSharedFrame(t, ws, "avatar profile_change")
	if frame["type"] != "profile_change" || frame["avatar_version"] != float64(1) || frame["display_name"] != "Alice" {
		t.Fatalf("avatar ws frame = %v", frame)
	}
	if _, ok := frame["ai_config"]; ok {
		t.Fatalf("avatar profile_change must not include ai_config: %v", frame)
	}
	var avatarFileID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT avatar_file_id FROM user_profiles WHERE user_id=?`, userID).Scan(&avatarFileID); err != nil {
		t.Fatal(err)
	}
	avatarPath := filepath.Join(root, "profile-avatars", userID, avatarFileID)
	if got, err := os.ReadFile(avatarPath); err != nil || string(got) != string(avatarData) {
		t.Fatalf("stored avatar = %q err=%v", got, err)
	}
	// GET /profile/me 反映 avatar_url。
	status, body, raw = env.send(tok, http.MethodGet, "/api/v1/profile/me", nil, nil)
	requireOK(t, status, body, raw, "get profile after avatar")
	if body["avatar_url"] != wantURL || body["avatar_version"] != float64(1) {
		t.Fatalf("profile avatar fields = %s", raw)
	}

	// 头像下载公开、无鉴权、缓存头。
	status, hdr, raw := attDoRaw(t, env.app, http.MethodGet, wantURL, "")
	if status != http.StatusOK || string(raw) != string(avatarData) || hdr.Get("Content-Type") != "image/png" ||
		hdr.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("download avatar status=%d headers=%v body=%q", status, hdr, raw)
	}
	status, hdr, _ = attDoRaw(t, env.app, http.MethodGet, "/api/v1/profile/avatar/"+userID, "")
	if status != http.StatusOK || hdr.Get("Cache-Control") != "no-cache" {
		t.Fatalf("download avatar no version status=%d headers=%v", status, hdr)
	}
	status, hdr, _ = attDoRaw(t, env.app, http.MethodGet, "/api/v1/profile/avatar/"+userID+"?v=", "")
	if status != http.StatusOK || hdr.Get("Cache-Control") != "no-cache" {
		t.Fatalf("download avatar empty v status=%d headers=%v", status, hdr)
	}
	status, body, raw = env.send("", http.MethodGet, "/api/v1/profile/avatar/no-such-user", nil, nil)
	requireError(t, status, body, raw, http.StatusNotFound, "PROFILE_AVATAR_NOT_FOUND", "Profile avatar not found", "avatar missing profile")

	// 第二次上传：MIME 未知按 .jpg 扩展名回退，旧文件删除、版本递增。
	secondData := []byte("avatar-bytes-2-jpeg")
	status, body, raw = attMultipart(t, env.app, tok, "/api/v1/profile/avatar", nil, "file", "PIC.JPG", "application/octet-stream", secondData)
	requireOK(t, status, body, raw, "avatar second upload")
	if body["avatar_url"] != "/api/v1/profile/avatar/"+userID+"?v=2" || body["avatar_version"] != float64(2) {
		t.Fatalf("second avatar body = %s", raw)
	}
	readSharedFrame(t, ws, "second avatar profile_change")
	if _, err := os.Stat(avatarPath); !os.IsNotExist(err) {
		t.Fatalf("old avatar file not deleted: %v", err)
	}
	status, hdr, raw = attDoRaw(t, env.app, http.MethodGet, "/api/v1/profile/avatar/"+userID+"?v=2", "")
	if status != http.StatusOK || string(raw) != string(secondData) || hdr.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("download second avatar status=%d headers=%v body=%q", status, hdr, raw)
	}
	// 文件缺失 → 404。
	if err := os.Remove(filepath.Join(root, "profile-avatars", userID, guessAvatarName(t, env, userID))); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send("", http.MethodGet, "/api/v1/profile/avatar/"+userID, nil, nil)
	requireError(t, status, body, raw, http.StatusNotFound, "PROFILE_AVATAR_NOT_FOUND", "Profile avatar not found", "avatar file missing")

	// 写入 mcp_call_logs 数据后 HTTP 查询字段/过滤/排序/join。
	patID := pat["id"].(string)
	insertCall := func(id int, patIDArg any, tool, status string, calledAt string) {
		if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO mcp_call_logs
			(id,user_id,pat_id,pat_prefix,pat_name,tool_name,status,error_message,args_summary,duration_ms,client_ip,called_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, userID, patIDArg, "bc_a", "cached", tool, status, "err-msg", "sum", 7, "9.9.9.9", calledAt); err != nil {
			t.Fatalf("insert mcp call: %v", err)
		}
	}
	insertCall(101, patID, "add_tx", "ok", "2026-01-02 01:00:00.000000")
	insertCall(102, nil, "list_tx", "error", "2026-01-02 02:00:00.000000")
	status, body, raw = env.send(tok, http.MethodGet, "/api/v1/profile/mcp-calls?limit=1&offset=0&status=ok&tool_name=add_tx", nil, nil)
	requireOK(t, status, body, raw, "mcp calls filtered")
	if body["total"] != float64(1) {
		t.Fatalf("mcp calls filtered total = %s", raw)
	}
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("mcp calls filtered items = %s", raw)
	}
	item := items[0].(map[string]any)
	if item["id"] != float64(101) || item["tool_name"] != "add_tx" || item["status"] != "ok" ||
		item["client_label"] != "p" || item["client_active"] != true || item["called_at"] != "2026-01-02T01:00:00+00:00" ||
		item["duration_ms"] != float64(7) || item["client_ip"] != "9.9.9.9" {
		t.Fatalf("mcp call item = %s", raw)
	}
	status, body, raw = env.send(tok, http.MethodGet, "/api/v1/profile/mcp-calls", nil, nil)
	requireOK(t, status, body, raw, "mcp calls all")
	allItems := body["items"].([]any)
	if len(allItems) != 2 || allItems[0].(map[string]any)["id"] != float64(102) || allItems[0].(map[string]any)["client_label"] != "cached" || allItems[0].(map[string]any)["client_active"] != false {
		t.Fatalf("mcp calls all = %s", raw)
	}
	_ = sql.ErrNoRows
	_ = json.Valid
	_ = io.EOF
	_ = time.Now
	_ = httptest.NewRequest
}

func guessAvatarName(t *testing.T, env *writeTestEnv, userID string) string {
	t.Helper()
	var name string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT avatar_file_id FROM user_profiles WHERE user_id=?`, userID).Scan(&name); err != nil {
		t.Fatalf("read avatar_file_id: %v", err)
	}
	return name
}

var _ = store.FormatTime
