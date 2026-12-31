package profile

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"testing"
)

func sampleGitHubCommunity(token string) map[string]any {
	return map[string]any{
		"version":      1,
		"token":        token,
		"tokenInvalid": false,
		"updatedAt":    "2026-12-29T12:00:00Z",
		"profile": map[string]any{
			"login":     "beecount-fan",
			"avatarUrl": "https://avatars.githubusercontent.com/u/12345?v=4",
			"starredRepos": []any{
				"TNT-Likely/BeeCount",
				"TNT-Likely/BeeCount-Cloud",
			},
			"contributions": map[string]any{
				"prsMerged":    3,
				"issuesOpened": 5,
			},
			"badges": []any{"stargazer", "contributor"},
			"tier":   "core_supporter",
		},
		"prefs": map[string]any{
			"showOnProfile":     true,
			"showBadgeInHeader": true,
			"highlightStyle":    "gold",
		},
	}
}

func mustJSONString(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %#v: %v", value, err)
	}
	return string(encoded)
}

func TestGitHubCommunityGetPatchPartialClearAndAvatar(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	email := "u1@example.com"
	token := "github_pat_secret_test_token_12345"
	payload := sampleGitHubCommunity(token)

	p, err := e.svc.Get(ctx, uid, email)
	if err != nil {
		t.Fatalf("get empty profile: %v", err)
	}
	if got, ok := p.Out()["github_community"]; !ok || got != nil {
		t.Fatalf("empty profile github_community = %#v (present=%v), want present null", got, ok)
	}

	in, verr := BuildPatch(map[string]any{
		"display_name":     "Bee",
		"github_community": payload,
	})
	if verr != nil || in.GitHubCommunity == nil {
		t.Fatalf("build github_community patch = %+v verr=%v", in, verr)
	}
	p, err = e.svc.Update(ctx, uid, email, in)
	if err != nil {
		t.Fatalf("update github_community: %v", err)
	}
	if got, want := mustJSONString(t, p.Out()["github_community"]), mustJSONString(t, payload); got != want {
		t.Fatalf("github_community out = %s want %s", got, want)
	}
	got, err := e.svc.Get(ctx, uid, email)
	if err != nil {
		t.Fatalf("get after patch: %v", err)
	}
	if gotJSON, wantJSON := mustJSONString(t, got.Out()["github_community"]), mustJSONString(t, payload); gotJSON != wantJSON {
		t.Fatalf("github_community get = %s want %s", gotJSON, wantJSON)
	}
	var stored sql.NullString
	if err := e.st.DB().QueryRowContext(ctx, `SELECT github_community_json FROM user_profiles WHERE user_id=?`, uid).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !stored.Valid || stored.String == "" || !json.Valid([]byte(stored.String)) || !strings.Contains(stored.String, token) {
		t.Fatalf("stored github_community_json = %q, want valid JSON containing token", stored.String)
	}

	// 单独改其它字段或显式 null 都不改变 github_community。
	in, verr = BuildPatch(map[string]any{"display_name": "Bee-2"})
	if verr != nil {
		t.Fatal(verr)
	}
	p, err = e.svc.Update(ctx, uid, email, in)
	if err != nil {
		t.Fatalf("partial display_name patch: %v", err)
	}
	if gotJSON, wantJSON := mustJSONString(t, p.Out()["github_community"]), mustJSONString(t, payload); gotJSON != wantJSON {
		t.Fatalf("github_community after display_name patch = %s want %s", gotJSON, wantJSON)
	}
	in, verr = BuildPatch(map[string]any{"github_community": nil, "appearance": nil})
	if verr != nil {
		t.Fatal(verr)
	}
	p, err = e.svc.Update(ctx, uid, email, in)
	if err != nil {
		t.Fatalf("null github_community patch: %v", err)
	}
	if gotJSON, wantJSON := mustJSONString(t, p.Out()["github_community"]), mustJSONString(t, payload); gotJSON != wantJSON {
		t.Fatalf("github_community after null patch = %s want %s", gotJSON, wantJSON)
	}

	// 显式 {} 清空为 NULL，但保留其它字段。
	in, verr = BuildPatch(map[string]any{"github_community": map[string]any{}})
	if verr != nil || in.GitHubCommunity == nil {
		t.Fatalf("build empty github_community patch = %+v verr=%v", in, verr)
	}
	p, err = e.svc.Update(ctx, uid, email, in)
	if err != nil {
		t.Fatalf("clear github_community: %v", err)
	}
	if p.Out()["github_community"] != nil || p.Out()["display_name"] != "Bee-2" {
		t.Fatalf("cleared profile = %#v", p.Out())
	}
	if err := e.st.DB().QueryRowContext(ctx, `SELECT github_community_json FROM user_profiles WHERE user_id=?`, uid).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored.Valid {
		t.Fatalf("cleared github_community_json = %q, want NULL", stored.String)
	}

	// 头像上传只改头像列，保存后的资料和返回视图都保留 github_community。
	in, verr = BuildPatch(map[string]any{"github_community": payload})
	if verr != nil {
		t.Fatal(verr)
	}
	if _, err := e.svc.Update(ctx, uid, email, in); err != nil {
		t.Fatalf("restore github_community: %v", err)
	}
	_, updated, err := e.svc.UploadAvatar(ctx, uid, "a.png", "image/png", []byte("avatar-bytes"))
	if err != nil {
		t.Fatalf("upload avatar: %v", err)
	}
	if gotJSON, wantJSON := mustJSONString(t, updated.Out()["github_community"]), mustJSONString(t, payload); gotJSON != wantJSON {
		t.Fatalf("github_community after avatar upload = %s want %s", gotJSON, wantJSON)
	}
	got, err = e.svc.Get(ctx, uid, email)
	if err != nil {
		t.Fatalf("get after avatar upload: %v", err)
	}
	if gotJSON, wantJSON := mustJSONString(t, got.Out()["github_community"]), mustJSONString(t, payload); gotJSON != wantJSON {
		t.Fatalf("get github_community after avatar upload = %s want %s", gotJSON, wantJSON)
	}

	// WS 负载不含 github_community 对象或 Token，只按 PATCH 是否携带决定是否加标记。
	withoutFlag := updated.PatchBroadcast(false)
	if _, ok := withoutFlag["github_community_updated"]; ok {
		t.Fatalf("PatchBroadcast(false) unexpectedly has flag: %v", withoutFlag)
	}
	if _, ok := withoutFlag["github_community"]; ok {
		t.Fatalf("PatchBroadcast exposes github_community: %v", withoutFlag)
	}
	if strings.Contains(mustJSONString(t, withoutFlag), token) {
		t.Fatalf("PatchBroadcast leaked token: %v", withoutFlag)
	}
	withFlag := updated.PatchBroadcast(true)
	if withFlag["github_community_updated"] != true {
		t.Fatalf("PatchBroadcast(true) flag = %#v", withFlag["github_community_updated"])
	}
	if _, ok := withFlag["github_community"]; ok || strings.Contains(mustJSONString(t, withFlag), token) {
		t.Fatalf("PatchBroadcast(true) leaked github_community: %v", withFlag)
	}
	avatarBroadcast := updated.AvatarBroadcast()
	if _, ok := avatarBroadcast["github_community"]; ok {
		t.Fatalf("AvatarBroadcast exposes github_community: %v", avatarBroadcast)
	}
	if _, ok := avatarBroadcast["github_community_updated"]; ok {
		t.Fatalf("AvatarBroadcast unexpectedly has github_community_updated: %v", avatarBroadcast)
	}
	if strings.Contains(mustJSONString(t, avatarBroadcast), token) {
		t.Fatalf("AvatarBroadcast leaked token: %v", avatarBroadcast)
	}
}

func TestGitHubCommunityBadJSONLogsLengthOnly(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	email := "u1@example.com"
	token := "github_pat_secret_test_token_12345"

	var logs bytes.Buffer
	e.svc.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, err := e.svc.Update(ctx, uid, email, &PatchInput{}); err != nil {
		t.Fatalf("create empty profile: %v", err)
	}

	cases := []string{
		`{"token":"` + token + `"`,
		`{"token":"` + token + `"} trailing`,
		`["` + token + `"]`,
	}
	for _, raw := range cases {
		if _, err := e.st.DB().ExecContext(ctx, `UPDATE user_profiles SET github_community_json=? WHERE user_id=?`, raw, uid); err != nil {
			t.Fatal(err)
		}
		logs.Reset()
		p, err := e.svc.Get(ctx, uid, email)
		if err != nil || p.Out()["github_community"] != nil {
			t.Fatalf("get invalid github_community = %#v err=%v, want null", p.Out()["github_community"], err)
		}
		output := logs.String()
		if strings.Contains(output, token) {
			t.Fatalf("bad JSON log leaked token: %s", output)
		}
		if !strings.Contains(output, "github_community_json") ||
			!strings.Contains(output, "len="+strconv.Itoa(len(raw))) {
			t.Fatalf("bad JSON log missing field/length: %s", output)
		}
	}

	// 空对象和空串在接口层都视为未设置。
	for _, raw := range []string{`{}`, "   "} {
		if _, err := e.st.DB().ExecContext(ctx, `UPDATE user_profiles SET github_community_json=? WHERE user_id=?`, raw, uid); err != nil {
			t.Fatal(err)
		}
		p, err := e.svc.Get(ctx, uid, email)
		if err != nil || p.Out()["github_community"] != nil {
			t.Fatalf("get github_community %q = %#v err=%v, want null", raw, p.Out()["github_community"], err)
		}
	}
}

func TestAIConfigLargeRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid := e.users["u1"]
	email := "u1@example.com"
	aiConfig := map[string]any{
		"providers": []any{map[string]any{
			"id":          "provider-1",
			"savedModels": []any{map[string]any{"id": "model-1", "name": strings.Repeat("x", 96<<10)}},
			"protocol":    "standardChat",
		}},
		"binding": map[string]any{
			"chatProviderId": "provider-1",
			"chatModelId":    "model-1",
			"textProviderId": "provider-1",
			"textModelId":    "model-1",
		},
		"thinking": map[string]any{
			"thinkingMode":            "followModel",
			"thinkingEffort":          "high",
			"bookkeepingThinkingMode": "off",
		},
	}
	encoded, err := json.Marshal(aiConfig)
	if err != nil || len(encoded) <= 64<<10 || len(encoded) >= maxProfileJSONBytes {
		t.Fatalf("large ai_config size = %d err=%v", len(encoded), err)
	}

	in, verr := BuildPatch(map[string]any{"ai_config": aiConfig})
	if verr != nil {
		t.Fatalf("build large ai_config patch: %+v", verr)
	}
	if _, err := e.svc.Update(ctx, uid, email, in); err != nil {
		t.Fatalf("update large ai_config: %v", err)
	}
	p, err := e.svc.Get(ctx, uid, email)
	if err != nil {
		t.Fatalf("get large ai_config: %v", err)
	}
	if got, want := mustJSONString(t, p.Out()["ai_config"]), mustJSONString(t, aiConfig); got != want {
		t.Fatalf("large ai_config roundtrip size = %d/%d, want equal content", len(got), len(want))
	}
}
