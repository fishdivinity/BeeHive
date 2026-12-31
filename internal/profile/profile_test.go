package profile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type testEnv struct {
	t     *testing.T
	st    *store.Store
	root  string
	now   time.Time
	svc   *Service
	users map[string]string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "profile.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e := &testEnv{
		t:     t,
		st:    st,
		root:  t.TempDir(),
		now:   time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		users: map[string]string{},
	}
	e.svc = New(st,
		WithRoot(e.root),
		WithPrefix("/api/v1"),
		WithClock(func() time.Time { return e.now }))
	for _, name := range []string{"u1", "u2"} {
		id := "user-" + name
		e.users[name] = id
		if _, err := st.DB().ExecContext(context.Background(), `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES (?, ?, 'x', 0, 1, ?)`, id, name+"@example.com", store.FormatTime(e.now)); err != nil {
			t.Fatalf("insert user: %v", err)
		}
	}
	return e
}

func TestProfileGetDefaultsPatchAndValidation(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	email := "u1@example.com"

	p, err := e.svc.Get(ctx, uid, email)
	if err != nil {
		t.Fatalf("get empty profile: %v", err)
	}
	out := p.Out()
	for _, k := range []string{
		"user_id", "email", "display_name", "avatar_url", "avatar_version",
		"income_is_red", "theme_primary_color", "appearance", "ai_config", "primary_currency",
		"github_community",
	} {
		if _, ok := out[k]; !ok {
			t.Fatalf("profile out missing %q: %v", k, out)
		}
	}
	if len(out) != 11 || out["user_id"] != uid || out["email"] != email || out["avatar_version"] != int64(0) ||
		out["avatar_url"] != nil || out["display_name"] != nil || out["appearance"] != nil || out["ai_config"] != nil ||
		out["github_community"] != nil {
		t.Fatalf("empty profile out = %v", out)
	}

	// BuildPatch 校验顺序与文案。
	if _, verr := BuildPatch(map[string]any{"display_name": "   "}); verr == nil || verr.Field != "display_name" || !strings.Contains(verr.Message, "Display name cannot be empty") {
		t.Fatalf("blank display_name verr = %+v", verr)
	}
	if _, verr := BuildPatch(map[string]any{"display_name": strings.Repeat("a", 33)}); verr == nil || !strings.Contains(verr.Message, "Display name too long") {
		t.Fatalf("long display_name verr = %+v", verr)
	}
	if in, verr := BuildPatch(map[string]any{"display_name": "  " + strings.Repeat("a", 32) + " "}); verr != nil || *in.DisplayName != strings.Repeat("a", 32) {
		t.Fatalf("32 display_name = %+v verr=%v", in, verr)
	}
	if in, verr := BuildPatch(map[string]any{"theme_primary_color": " #abcdef "}); verr != nil || *in.ThemePrimaryColor != "#ABCDEF" {
		t.Fatalf("theme normalize = %+v verr=%v", in, verr)
	}
	if _, verr := BuildPatch(map[string]any{"theme_primary_color": "#12345"}); verr == nil || verr.Field != "theme_primary_color" {
		t.Fatalf("bad theme verr = %+v", verr)
	}
	if in, verr := BuildPatch(map[string]any{"primary_currency": "usd"}); verr != nil || *in.PrimaryCurrency != "USD" {
		t.Fatalf("currency normalize = %+v verr=%v", in, verr)
	}
	for _, bad := range []any{"US", "US D", "USDT123456", 123, "   usd"} {
		if _, verr := BuildPatch(map[string]any{"primary_currency": bad}); verr == nil || verr.Field != "primary_currency" {
			t.Fatalf("bad currency %v verr = %+v", bad, verr)
		}
	}
	if _, verr := BuildPatch(map[string]any{"appearance": []any{}}); verr == nil || verr.Field != "appearance" {
		t.Fatalf("non-object appearance verr = %+v", verr)
	}
	if _, verr := BuildPatch(map[string]any{"ai_config": "x"}); verr == nil || verr.Field != "ai_config" {
		t.Fatalf("non-object ai_config verr = %+v", verr)
	}
	if _, verr := BuildPatch(map[string]any{"github_community": []any{}}); verr == nil || verr.Field != "github_community" ||
		verr.Type != "dict_type" || verr.Message != "Input should be a valid dictionary" {
		t.Fatalf("non-object github_community verr = %+v", verr)
	}
	// Pydantic v2 lax bool：字符串大小写不敏感精确匹配（不 trim）；数值恰好 0/1。
	for raw, want := range map[any]bool{
		true: true, false: false,
		"yes": true, "YES": true, "on": true, "t": true, "true": true, "y": true, "1": true,
		"no": false, "NO": false, "off": false, "f": false, "false": false, "n": false, "0": false,
	} {
		in, verr := BuildPatch(map[string]any{"income_is_red": raw})
		if verr != nil || in.IncomeIsRed == nil || *in.IncomeIsRed != want {
			t.Fatalf("income_is_red %#v = %+v verr=%v want %v", raw, in, verr, want)
		}
	}
	for _, raw := range []any{
		json.Number("1"), json.Number("0"), json.Number("1.0"), json.Number("0.0"),
		json.Number("-0.0"), json.Number("1e0"), json.Number("1.00"),
		float64(1), float64(0), int(1), int(0),
	} {
		want := fmt.Sprintf("%v", raw) == "1" || fmt.Sprintf("%v", raw) == "1.0" ||
			fmt.Sprintf("%v", raw) == "1e0" || fmt.Sprintf("%v", raw) == "1.00"
		if _, verr := BuildPatch(map[string]any{"income_is_red": raw}); verr != nil {
			t.Fatalf("lax bool numeric %#v rejected: %+v", raw, verr)
		}
		in, _ := BuildPatch(map[string]any{"income_is_red": raw})
		if in.IncomeIsRed == nil || *in.IncomeIsRed != want {
			t.Fatalf("lax bool numeric %#v = %v want %v", raw, in.IncomeIsRed, want)
		}
	}
	for _, raw := range []any{
		" yes ", "on ", "1.0", "0.0", "", "2", "1_0", " maybe ",
		json.Number("2"), json.Number("-1"), json.Number("1.5"), json.Number("2.0"), json.Number("1e2"),
		float64(2), float64(-1), float64(1.5), int(2), int(-1),
		[]any{},
		map[string]any{},
	} {
		if _, verr := BuildPatch(map[string]any{"income_is_red": raw}); verr == nil || verr.Field != "income_is_red" {
			t.Fatalf("bad income_is_red %#v verr = %+v", raw, verr)
		}
	}

	// 无行时 PATCH 创建；appearance/ai_config 落库是 Python json.dumps 形态。
	appearance := map[string]any{
		"b": "中文", "a": []any{1, 2}, "compact_amount": true, "nested": map[string]any{"z": nil, "x": "q\"t"},
	}
	aiCfg := map[string]any{"providers": []any{map[string]any{"name": "p", "order": 1}}}
	red := true
	in, verr := BuildPatch(map[string]any{
		"display_name": "  Bob  ", "income_is_red": true, "theme_primary_color": "#a1b2c3",
		"appearance": appearance, "ai_config": aiCfg, "primary_currency": "cny", "unknown": "ignored",
	})
	if verr != nil {
		t.Fatalf("build patch: %+v", verr)
	}
	if *in.IncomeIsRed != red {
		t.Fatalf("income_is_red parse")
	}
	p, err = e.svc.Update(ctx, uid, email, in)
	if err != nil {
		t.Fatalf("update create: %v", err)
	}
	out = p.Out()
	if out["display_name"] != "Bob" || out["income_is_red"] != true || out["theme_primary_color"] != "#A1B2C3" ||
		out["primary_currency"] != "CNY" || out["avatar_version"] != int64(0) || out["avatar_url"] != nil {
		t.Fatalf("updated out = %v", out)
	}
	apOut, _ := out["appearance"].(map[string]any)
	if apOut == nil || apOut["b"] != "中文" {
		t.Fatalf("appearance out = %#v", out["appearance"])
	}
	var appRaw, aiRaw sql.NullString
	var avatarVer int64
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT appearance_json, ai_config_json, avatar_version FROM user_profiles WHERE user_id=?`, uid).Scan(&appRaw, &aiRaw, &avatarVer); err != nil {
		t.Fatalf("read stored profile: %v", err)
	}
	wantApp := `{"a": [1, 2], "b": "中文", "compact_amount": true, "nested": {"x": "q\"t", "z": null}}`
	if !appRaw.Valid || appRaw.String != wantApp {
		t.Fatalf("appearance_json = %q want %q", appRaw.String, wantApp)
	}
	wantAI := `{"providers": [{"name": "p", "order": 1}]}`
	if !aiRaw.Valid || aiRaw.String != wantAI {
		t.Fatalf("ai_config_json = %q want %q", aiRaw.String, wantAI)
	}
	if avatarVer != 0 {
		t.Fatalf("avatar_version = %d", avatarVer)
	}

	// PATCH {} 保留所有字段；显式 null 也不改。
	p, err = e.svc.Update(ctx, uid, email, &PatchInput{})
	if err != nil {
		t.Fatalf("update empty: %v", err)
	}
	if p.Out()["display_name"] != "Bob" || p.Out()["primary_currency"] != "CNY" || p.Out()["appearance"] == nil {
		t.Fatalf("empty patch changed fields: %v", p.Out())
	}
	inNull, _ := BuildPatch(map[string]any{"display_name": nil, "appearance": nil, "income_is_red": nil})
	p, err = e.svc.Update(ctx, uid, email, inNull)
	if err != nil || p.Out()["display_name"] != "Bob" || p.Out()["appearance"] == nil {
		t.Fatalf("null patch changed fields: %v err=%v", p.Out(), err)
	}

	// 显式 {} 清空 appearance / ai_config 为 NULL。
	inClear, verr := BuildPatch(map[string]any{"appearance": map[string]any{}, "ai_config": map[string]any{}})
	if verr != nil {
		t.Fatalf("build clear: %+v", verr)
	}
	p, err = e.svc.Update(ctx, uid, email, inClear)
	if err != nil {
		t.Fatalf("clear update: %v", err)
	}
	if p.Out()["appearance"] != nil || p.Out()["ai_config"] != nil {
		t.Fatalf("clear response = %v", p.Out())
	}
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT appearance_json, ai_config_json FROM user_profiles WHERE user_id=?`, uid).Scan(&appRaw, &aiRaw); err != nil {
		t.Fatalf("read cleared: %v", err)
	}
	if appRaw.Valid || aiRaw.Valid {
		t.Fatalf("cleared columns = %+v %+v want NULL", appRaw, aiRaw)
	}

	// 非法 JSON / 非对象 JSON 读取时降级为 nil。
	for _, raw := range []string{"not-json", "[1,2]", `"str"`, "123"} {
		if _, err := e.st.DB().ExecContext(context.Background(), `UPDATE user_profiles SET appearance_json=? WHERE user_id=?`, raw, uid); err != nil {
			t.Fatal(err)
		}
		p, err := e.svc.Get(ctx, uid, email)
		if err != nil || p.Out()["appearance"] != nil {
			t.Fatalf("invalid stored appearance %q -> %#v err=%v", raw, p.Out()["appearance"], err)
		}
	}
	// 空对象字符串按对象解析。
	if _, err := e.st.DB().ExecContext(context.Background(), `UPDATE user_profiles SET appearance_json='{}' WHERE user_id=?`, uid); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.svc.Get(ctx, uid, email); p.Out()["appearance"] == nil {
		t.Fatalf("stored {} should parse as empty object: %#v", p.Out()["appearance"])
	}

	// PATCH {} 在无行用户上创建全空行。
	u2 := e.users["u2"]
	p2, err := e.svc.Update(ctx, u2, "u2@example.com", &PatchInput{})
	if err != nil {
		t.Fatalf("create empty profile: %v", err)
	}
	var cnt int
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM user_profiles WHERE user_id=?`, u2).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("empty patch insert row count=%d err=%v", cnt, err)
	}
	if p2.Out()["avatar_version"] != int64(0) || p2.Out()["display_name"] != nil || p2.Out()["appearance"] != nil {
		t.Fatalf("empty created profile = %v", p2.Out())
	}
}

func TestAvatarLifecycleAndCacheHeaders(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]

	// 格式校验先于空文件校验。
	if _, _, err := e.svc.UploadAvatar(ctx, uid, "x.txt", "text/plain", nil); !errors.Is(err, ErrAvatarFormatInvalid) {
		t.Fatalf("invalid format empty data err = %v", err)
	}
	if _, _, err := e.svc.UploadAvatar(ctx, uid, "x.png", "image/png", nil); !errors.Is(err, ErrAvatarFileEmpty) {
		t.Fatalf("empty err = %v", err)
	}
	if _, _, err := e.svc.UploadAvatar(ctx, uid, "x.png", "image/png", make([]byte, (1<<20)+1)); !errors.Is(err, ErrAvatarTooLarge) {
		t.Fatalf("too large err = %v", err)
	}
	avatarDir := filepath.Join(e.root, "profile-avatars", uid)
	if entries, err := os.ReadDir(avatarDir); err == nil && len(entries) != 0 {
		t.Fatalf("failed uploads left files: %v", entries)
	}

	data1 := []byte("jpeg-data-1")
	out, p, err := e.svc.UploadAvatar(ctx, uid, "no-extension", "image/jpeg", data1)
	if err != nil {
		t.Fatalf("upload jpeg: %v", err)
	}
	if out.AvatarVersion != 1 || out.AvatarURL != "/api/v1/profile/avatar/"+uid+"?v=1" {
		t.Fatalf("upload out = %+v", out)
	}
	if p.AvatarBroadcast()["avatar_version"] != int64(1) || p.Email != "" {
		t.Fatalf("avatar profile = %+v", p)
	}
	entries, err := os.ReadDir(avatarDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("avatar dir entries = %v err=%v", entries, err)
	}
	name1 := entries[0].Name()
	if !regexp.MustCompile(`^avatar_[0-9a-f]{32}\.jpg$`).MatchString(name1) {
		t.Fatalf("avatar filename = %q", name1)
	}
	if got, _ := os.ReadFile(filepath.Join(avatarDir, name1)); string(got) != string(data1) {
		t.Fatalf("avatar content mismatch")
	}
	p, err = e.svc.Get(ctx, uid, "u1@example.com")
	if err != nil || p.Out()["avatar_url"] != out.AvatarURL || p.Out()["avatar_version"] != int64(1) {
		t.Fatalf("get after avatar = %v err=%v", p.Out(), err)
	}
	dl, err := e.svc.DownloadAvatar(ctx, uid)
	if err != nil || string(dl.Data) != string(data1) || dl.MimeType != "image/jpeg" || dl.FileName != name1 {
		t.Fatalf("download avatar = %+v err=%v", dl, err)
	}

	// 上传第二个：MIME 未知时按扩展名回退到 .PNG，旧文件被删、版本递增。
	e.now = e.now.Add(time.Minute)
	data2 := []byte("png-data-2")
	out2, _, err := e.svc.UploadAvatar(ctx, uid, "PIC.PNG", "application/octet-stream", data2)
	if err != nil {
		t.Fatalf("upload png fallback: %v", err)
	}
	if out2.AvatarVersion != 2 || out2.AvatarURL != "/api/v1/profile/avatar/"+uid+"?v=2" {
		t.Fatalf("second upload out = %+v", out2)
	}
	if _, err := os.Stat(filepath.Join(avatarDir, name1)); !os.IsNotExist(err) {
		t.Fatalf("old avatar not deleted: %v", err)
	}
	entries, _ = os.ReadDir(avatarDir)
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".png") {
		t.Fatalf("second avatar files = %v", entries)
	}
	dl2, err := e.svc.DownloadAvatar(ctx, uid)
	if err != nil || string(dl2.Data) != string(data2) || dl2.MimeType != "image/png" {
		t.Fatalf("download second avatar = %+v err=%v", dl2, err)
	}

	// 扩展名回退映射。
	for _, c := range []struct{ name, ct, want string }{
		{"a.jpeg", "", "jpg"}, {"a.webp", "", "webp"}, {"a.png", "image/png", "png"},
	} {
		ext, err := ResolveAvatarExtension(c.name, c.ct)
		if err != nil || ext != c.want {
			t.Fatalf("ext(%q,%q) = %q err=%v want %q", c.name, c.ct, ext, err, c.want)
		}
	}
	if _, err := ResolveAvatarExtension("a.gif", "image/gif"); !errors.Is(err, ErrAvatarFormatInvalid) {
		t.Fatalf("gif ext err = %v", err)
	}

	// 404：无资料行、文件缺失。
	if _, err := e.svc.DownloadAvatar(ctx, e.users["u2"]); !errors.Is(err, ErrAvatarNotFound) {
		t.Fatalf("missing profile download err = %v", err)
	}
	if err := os.Remove(filepath.Join(avatarDir, entries[0].Name())); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DownloadAvatar(ctx, uid); !errors.Is(err, ErrAvatarNotFound) {
		t.Fatalf("missing file download err = %v", err)
	}

	if AvatarCacheControl(true) != "public, max-age=31536000, immutable" {
		t.Fatalf("cache control versioned = %q", AvatarCacheControl(true))
	}
	if AvatarCacheControl(false) != "no-cache" {
		t.Fatalf("cache control plain = %q", AvatarCacheControl(false))
	}
}

func TestMCPCallsEmptyFiltersJoinAndPagination(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	u1, u2 := e.users["u1"], e.users["u2"]

	out, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 50})
	if err != nil || out.Total != 0 || out.Items == nil || len(out.Items) != 0 {
		t.Fatalf("empty mcp calls = %+v err=%v", out, err)
	}

	patT := store.FormatTime(e.now)
	if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO personal_access_tokens
		(id,user_id,name,token_hash,prefix,scopes_json,created_at)
		VALUES ('pat-1', ?, 'Current Name', 'hash1', 'bc_pat_aaaa', '["mcp:read"]', ?)`, u1, patT); err != nil {
		t.Fatalf("insert pat: %v", err)
	}
	insertCall := func(id int, userID string, patID, patPrefix, patName any, tool, status string, errMsg, summary any, dur int, ip any, calledAt string) {
		if _, err := e.st.DB().ExecContext(context.Background(), `INSERT INTO mcp_call_logs
			(id,user_id,pat_id,pat_prefix,pat_name,tool_name,status,error_message,args_summary,duration_ms,client_ip,called_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, userID, patID, patPrefix, patName, tool, status, errMsg, summary, dur, ip, calledAt); err != nil {
			t.Fatalf("insert call %d: %v", id, err)
		}
	}
	// 不同 called_at 便于断言倒序；一行当前 PAT 改名后应以 live name 为准。
	insertCall(1, u1, "pat-1", "bc_pat_aaaa", "Old Name", "add_tx", "ok", nil, "q=1", 12, "1.1.1.1", "2026-06-01 10:00:00.000000")
	insertCall(2, u1, "pat-1", "bc_pat_aaaa", "Old Name", "list_tx", "error", "boom", nil, 34, "1.1.1.2", "2026-06-01 11:00:00.000000")
	// PAT 已删：pat_id 置 NULL，保留前缀与缓存名；client_active=false。
	insertCall(3, u1, nil, "bc_pat_bbbb", "Cached Name", "add_tx", "ok", nil, "q=2", 56, nil, "2026-06-01 12:00:00.000000")
	// 无 pat_name/prefix：label 为 null。
	insertCall(4, u1, nil, nil, nil, "noop", "ok", nil, nil, 0, nil, "2026-06-01 09:00:00.000000")
	insertCall(5, u2, "pat-1", "bc_pat_aaaa", "Old Name", "add_tx", "ok", nil, nil, 1, nil, "2026-06-01 13:00:00.000000")

	all, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 50})
	if err != nil || all.Total != 4 || len(all.Items) != 4 {
		t.Fatalf("list all = %+v err=%v", all, err)
	}
	if all.Items[0].ID != 3 || all.Items[1].ID != 2 || all.Items[2].ID != 1 || all.Items[3].ID != 4 {
		t.Fatalf("order = %d,%d,%d,%d", all.Items[0].ID, all.Items[1].ID, all.Items[2].ID, all.Items[3].ID)
	}
	first := all.Items[1]
	if first.ClientLabel == nil || *first.ClientLabel != "Current Name" || !first.ClientActive {
		t.Fatalf("live pat label = %+v", first)
	}
	if first.PatID == nil || *first.PatID != "pat-1" || first.PatPrefix == nil || *first.PatPrefix != "bc_pat_aaaa" {
		t.Fatalf("pat fields = %+v", first)
	}
	if first.ErrorMessage == nil || *first.ErrorMessage != "boom" || first.ArgsSummary != nil || first.DurationMS != 34 {
		t.Fatalf("call fields = %+v", first)
	}
	if first.CalledAt != "2026-06-01T11:00:00+00:00" {
		t.Fatalf("called_at = %q", first.CalledAt)
	}
	if first.ClientIP == nil || *first.ClientIP != "1.1.1.2" {
		t.Fatalf("ip = %v", first.ClientIP)
	}
	deleted := all.Items[0]
	if deleted.ClientLabel == nil || *deleted.ClientLabel != "Cached Name" || deleted.ClientActive || deleted.PatID != nil {
		t.Fatalf("deleted pat item = %+v", deleted)
	}
	if all.Items[3].ClientLabel != nil || all.Items[3].ClientActive {
		t.Fatalf("no-pat item = %+v", all.Items[3])
	}

	// 过滤：tool_name、status、pat_id，total 反映过滤后数量。
	byTool, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 50, ToolName: "add_tx"})
	if err != nil || byTool.Total != 2 || len(byTool.Items) != 2 {
		t.Fatalf("by tool = %+v err=%v", byTool, err)
	}
	byStatus, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 50, Status: "error"})
	if err != nil || byStatus.Total != 1 || byStatus.Items[0].ID != 2 {
		t.Fatalf("by status = %+v err=%v", byStatus, err)
	}
	byPat, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 50, PatID: "pat-1"})
	if err != nil || byPat.Total != 2 || len(byPat.Items) != 2 {
		t.Fatalf("by pat = %+v err=%v", byPat, err)
	}
	// 分页。
	page, err := e.svc.ListMCPCalls(ctx, u1, MCPCallFilter{Limit: 2, Offset: 1})
	if err != nil || page.Total != 4 || len(page.Items) != 2 || page.Items[0].ID != 2 || page.Items[1].ID != 1 {
		t.Fatalf("page = %+v err=%v", page, err)
	}
	// 另一用户隔离。
	u2Out, err := e.svc.ListMCPCalls(ctx, u2, MCPCallFilter{Limit: 50})
	if err != nil || u2Out.Total != 1 || u2Out.Items[0].ID != 5 {
		t.Fatalf("u2 calls = %+v err=%v", u2Out, err)
	}
}

func TestPythonJSONFormatAndBuildPatchNumbers(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	dec := json.NewDecoder(strings.NewReader(`{"appearance": {"z": 1.0, "a": [true, null, "é"]}}`))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatal(err)
	}
	in, verr := BuildPatch(obj)
	if verr != nil {
		t.Fatal(verr)
	}
	if _, err := e.svc.Update(ctx, uid, "u1@example.com", in); err != nil {
		t.Fatal(err)
	}
	var raw sql.NullString
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT appearance_json FROM user_profiles WHERE user_id=?`, uid).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	want := `{"a": [true, null, "é"], "z": 1.0}`
	if !raw.Valid || raw.String != want {
		t.Fatalf("appearance_json = %q want %q", raw.String, want)
	}
	_ = e.root
}

// 期望输出由本机 Python 3.13.17 生成：
// json.dumps(json.loads('{"a": [1e2, 1.50, 1E-2, 1e16, 1e15, 1e-05, 0.0001, 9007199254740993, -0, -0.0]}'),
//
//	ensure_ascii=False, sort_keys=True)。
func TestAppearanceJSONMatchesPythonOracle(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	raw := `{"appearance": {"a": [1e2, 1.50, 1E-2, 1e16, 1e15, 1e-05, 0.0001, 9007199254740993, -0, -0.0]}}`
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatal(err)
	}
	in, verr := BuildPatch(obj)
	if verr != nil {
		t.Fatal(verr)
	}
	if _, err := e.svc.Update(ctx, uid, "u1@example.com", in); err != nil {
		t.Fatal(err)
	}
	var stored sql.NullString
	if err := e.st.DB().QueryRowContext(context.Background(), `SELECT appearance_json FROM user_profiles WHERE user_id=?`, uid).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	want := `{"a": [100.0, 1.5, 0.01, 1e+16, 1000000000000000.0, 1e-05, 0.0001, 9007199254740993, 0, -0.0]}`
	if !stored.Valid || stored.String != want {
		t.Fatalf("appearance_json = %q want %q", stored.String, want)
	}
}

func TestParseAppearanceJSONRejectsTrailingGarbage(t *testing.T) {
	if got := parseAppearanceJSON(sql.NullString{String: `{"a": 1} garbage`, Valid: true}); got != nil {
		t.Fatalf("trailing garbage parsed as %#v", got)
	}
	if got := parseAppearanceJSON(sql.NullString{String: `{"a": 1}{"b": 2}`, Valid: true}); got != nil {
		t.Fatalf("two values parsed as %#v", got)
	}
	got := parseAppearanceJSON(sql.NullString{String: `{"a": 1}`, Valid: true})
	m, ok := got.(map[string]any)
	if !ok || len(m) != 1 {
		t.Fatalf("valid object parsed as %#v", got)
	}
}
