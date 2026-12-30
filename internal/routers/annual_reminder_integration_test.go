package routers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/auth"
)

func annualReminderCall(t *testing.T, env *readTestEnv, token, action string, year int) map[string]any {
	t.Helper()
	status, body, raw, headers := annualRequest(
		t, env.app, http.MethodPost, "/api/v1/profile/annual-reminder", token,
		map[string]any{"action": action, "year": year},
	)
	if status != http.StatusOK {
		t.Fatalf("annual reminder %s/%d = %d %s", action, year, status, raw)
	}
	if headers.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("annual reminder Cache-Control = %q", headers.Get("Cache-Control"))
	}
	if len(body) != 6 {
		t.Fatalf("annual reminder 字段数 = %d body=%s", len(body), raw)
	}
	for _, key := range []string{"granted", "muted", "shownYear", "shownAt", "viewedYear", "hiddenYear"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("annual reminder 缺少 %s：%s", key, raw)
		}
	}
	return body
}

func TestAnnualReminderStateMachine(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "reminder@example.org", "app")
	appToken, _ := readToken(t, owner)
	ownerID := readUserID(t, owner)
	webToken := readWebLogin(t, env.app, "reminder@example.org")
	shownAt := env.now.UnixMilli()

	status := annualReminderCall(t, env, appToken, "status", 2024)
	if status["granted"] != false || status["muted"] != false ||
		status["shownYear"] != float64(0) || status["shownAt"] != float64(0) ||
		status["viewedYear"] != float64(0) || status["hiddenYear"] != float64(0) {
		t.Fatalf("默认 status = %v", status)
	}
	var rows int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM annual_reminders WHERE user_id = ?`, ownerID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("status 不应写行：rows=%d", rows)
	}

	code, _, raw, _ := annualRequest(t, env.app, http.MethodPost, "/api/v1/profile/annual-reminder", "",
		map[string]any{"action": "claim", "year": 2024})
	if code != http.StatusUnauthorized {
		t.Fatalf("无鉴权 = %d %s", code, raw)
	}
	readOnlyToken, err := env.auth.tokens.CreateAccessToken(ownerID, []string{auth.ScopeWebRead}, auth.ClientTypeWeb, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	code, parsed, raw, _ := annualRequest(t, env.app, http.MethodPost, "/api/v1/profile/annual-reminder", readOnlyToken,
		map[string]any{"action": "claim", "year": 2024})
	if code != http.StatusForbidden || parsed["error"].(map[string]any)["code"] != "AUTH_INSUFFICIENT_SCOPE" {
		t.Fatalf("错误 scope = %d %s", code, raw)
	}

	claimed := annualReminderCall(t, env, appToken, "claim", 2024)
	if claimed["granted"] != true || claimed["muted"] != false ||
		claimed["shownYear"] != float64(2024) || claimed["shownAt"] != float64(shownAt) ||
		claimed["viewedYear"] != float64(0) || claimed["hiddenYear"] != float64(0) {
		t.Fatalf("首次 claim = %v", claimed)
	}
	repeated := annualReminderCall(t, env, webToken, "claim", 2024)
	if repeated["granted"] != false || repeated["shownYear"] != float64(2024) ||
		repeated["shownAt"] != float64(shownAt) {
		t.Fatalf("重复 claim = %v", repeated)
	}
	status = annualReminderCall(t, env, webToken, "status", 2024)
	if status["granted"] != false || status["shownYear"] != float64(2024) ||
		status["shownAt"] != float64(shownAt) {
		t.Fatalf("跨端 status = %v", status)
	}
	if muted := annualReminderCall(t, env, webToken, "mute", 2024); muted["muted"] != true {
		t.Fatalf("mute = %v", muted)
	}
	if blocked := annualReminderCall(t, env, appToken, "claim", 2025); blocked["granted"] != false ||
		blocked["shownYear"] != float64(2024) {
		t.Fatalf("muted 时 claim = %v", blocked)
	}
	if undone := annualReminderCall(t, env, appToken, "undo", 2024); undone["muted"] != false ||
		undone["hiddenYear"] != float64(0) {
		t.Fatalf("undo = %v", undone)
	}
	annualReminderCall(t, env, webToken, "mute", 2024)
	enabled := annualReminderCall(t, env, appToken, "enable", 2024)
	if enabled["muted"] != false || enabled["hiddenYear"] != float64(2024) {
		t.Fatalf("enable 抬升 hiddenYear = %v", enabled)
	}
	if notGranted := annualReminderCall(t, env, webToken, "claim", 2024); notGranted["granted"] != false {
		t.Fatalf("已展示年份 claim = %v", notGranted)
	}
	nextYear := annualReminderCall(t, env, webToken, "claim", 2025)
	if nextYear["granted"] != true || nextYear["shownYear"] != float64(2025) ||
		nextYear["shownAt"] != float64(shownAt) {
		t.Fatalf("跨年 claim = %v", nextYear)
	}
	if lower := annualReminderCall(t, env, appToken, "claim", 2024); lower["granted"] != false ||
		lower["shownYear"] != float64(2025) {
		t.Fatalf("年份回退 claim = %v", lower)
	}
	if viewed := annualReminderCall(t, env, appToken, "view", 2026); viewed["viewedYear"] != float64(2026) {
		t.Fatalf("view = %v", viewed)
	}
	if kept := annualReminderCall(t, env, webToken, "view", 2024); kept["viewedYear"] != float64(2026) {
		t.Fatalf("view 回退 = %v", kept)
	}
	if viewedBlock := annualReminderCall(t, env, webToken, "claim", 2026); viewedBlock["granted"] != false ||
		viewedBlock["shownYear"] != float64(2025) {
		t.Fatalf("viewed 后 claim = %v", viewedBlock)
	}
	if hidden := annualReminderCall(t, env, webToken, "hide", 2027); hidden["hiddenYear"] != float64(2027) {
		t.Fatalf("hide = %v", hidden)
	}
	if hiddenLower := annualReminderCall(t, env, webToken, "hide", 2026); hiddenLower["hiddenYear"] != float64(2027) {
		t.Fatalf("hide 回退 = %v", hiddenLower)
	}
	if hiddenBlock := annualReminderCall(t, env, webToken, "claim", 2027); hiddenBlock["granted"] != false ||
		hiddenBlock["shownYear"] != float64(2025) {
		t.Fatalf("hidden 后 claim = %v", hiddenBlock)
	}
	if keptHidden := annualReminderCall(t, env, appToken, "enable", 2027); keptHidden["muted"] != false ||
		keptHidden["hiddenYear"] != float64(2027) {
		t.Fatalf("enable 不回退更高的 hiddenYear = %v", keptHidden)
	}

	other := registerUser(t, env.app, "reminder-other@example.org", "app")
	otherToken, _ := readToken(t, other)
	otherClaim := annualReminderCall(t, env, otherToken, "claim", 2024)
	if otherClaim["granted"] != true || otherClaim["shownYear"] != float64(2024) {
		t.Fatalf("其他用户 claim = %v", otherClaim)
	}
}

func TestAnnualReminderValidation(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "reminder-bad@example.org", "app")
	token, _ := readToken(t, owner)
	badBodies := []map[string]any{
		{"year": 2024},
		{"action": "status"},
		{"action": "bogus", "year": 2024},
		{"action": "claim", "year": 1900},
		{"action": "claim", "year": 9998},
		{"action": "claim", "year": "abc"},
		{"action": "claim", "year": true},
		{"action": nil, "year": 2024},
		{"action": "claim", "year": nil},
	}
	for _, body := range badBodies {
		code, parsed, raw, _ := annualRequest(t, env.app, http.MethodPost,
			"/api/v1/profile/annual-reminder", token, body)
		if code != http.StatusUnprocessableEntity || parsed["detail"] != "Request validation failed" {
			t.Fatalf("非法 body %v = %d %s", body, code, raw)
		}
		validation, ok := parsed["validation"].([]any)
		if !ok || len(validation) == 0 {
			t.Fatalf("非法 body %v 缺少 validation：%s", body, raw)
		}
	}
	code, parsed, raw, _ := annualRequest(t, env.app, http.MethodPost,
		"/api/v1/profile/annual-reminder", token, []any{1})
	if code != http.StatusUnprocessableEntity || parsed["detail"] != "Request validation failed" {
		t.Fatalf("非对象 body = %d %s", code, raw)
	}
	code, parsed, raw, _ = annualRequest(t, env.app, http.MethodPost,
		"/api/v1/profile/annual-reminder", token, map[string]any{"action": "claim", "year": "2025"})
	if code != http.StatusOK || parsed["granted"] != true || parsed["shownYear"] != float64(2025) {
		t.Fatalf("字符串年份 = %d %s", code, raw)
	}
}

func TestAnnualReminderConcurrentClaims(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "reminder-race@example.org", "app")
	appToken, _ := readToken(t, owner)
	webToken := readWebLogin(t, env.app, "reminder-race@example.org")
	tokens := []string{appToken, webToken, webToken}
	results := make([]map[string]any, len(tokens))
	errs := make([]error, len(tokens))
	done := make(chan struct{}, len(tokens))
	for i, token := range tokens {
		go func(i int, token string) {
			defer func() { done <- struct{}{} }()
			status, body, raw, err := authRequestNoFatal(env.app, http.MethodPost,
				"/api/v1/profile/annual-reminder",
				map[string]any{"action": "claim", "year": 2025},
				map[string]string{"Authorization": "Bearer " + token})
			if err != nil {
				errs[i] = err
				return
			}
			if status != http.StatusOK {
				errs[i] = &annualHTTPError{status: status, body: string(raw)}
				return
			}
			results[i] = body
		}(i, token)
	}
	for range tokens {
		<-done
	}
	granted := 0
	var shownAt float64
	for i := range tokens {
		if errs[i] != nil {
			t.Fatalf("并发 claim %d: %v", i, errs[i])
		}
		if results[i]["granted"] == true {
			granted++
		}
		value, _ := results[i]["shownAt"].(float64)
		if value <= 0 {
			t.Fatalf("并发 claim %d shownAt = %v", i, results[i]["shownAt"])
		}
		if shownAt == 0 {
			shownAt = value
		} else if value != shownAt {
			t.Fatalf("并发 shownAt 不一致：%v vs %v", value, shownAt)
		}
	}
	if granted != 1 {
		t.Fatalf("并发 granted=%d results=%v", granted, results)
	}
	status := annualReminderCall(t, env, webToken, "status", 2025)
	if status["shownYear"] != float64(2025) || status["shownAt"] != shownAt {
		t.Fatalf("并发后 status = %v", status)
	}
}

type annualHTTPError struct {
	status int
	body   string
}

func (e *annualHTTPError) Error() string {
	return http.StatusText(e.status) + ": " + e.body
}
