package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

func registerNotificationsForTest(t *testing.T, authSvc *Auth, registrar *Registrar, logger *slog.Logger) {
	t.Helper()
	router, err := NewNotifications(authSvc, logger)
	if err != nil {
		t.Fatalf("new notifications: %v", err)
	}
	if err := router.Register(registrar); err != nil {
		t.Fatalf("register notifications: %v", err)
	}
}

func webLoginForTest(t *testing.T, env *writeTestEnv, email string) string {
	t.Helper()
	status, body, raw := env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "pw123456", "client_type": "web",
		"device_name": "web-notifications", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("web login %s: %d %s", email, status, raw)
	}
	token, _ := body["access_token"].(string)
	if token == "" {
		t.Fatalf("web login %s missing access token: %s", email, raw)
	}
	return token
}

func notificationsHTTP(t *testing.T, env *writeTestEnv, method, path, token string, body any) (int, http.Header, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, bytes.NewReader(raw))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header, got
}

func decodeNoticeArray(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []map[string]any{}
	}
	var out []map[string]any
	if err := json.Unmarshal(trimmed, &out); err != nil {
		t.Fatalf("decode notices %s: %v", raw, err)
	}
	return out
}

func TestNotificationsHTTPCategoryScopeValidationAndReceipts(t *testing.T) {
	env := newWriteTestEnv(t, func(cfg *config.Config) { cfg.BackupSchedulerEnabled = true })
	appToken, _, userID := env.register("notify-http-owner@example.com", "app")
	webToken := webLoginForTest(t, env, "notify-http-owner@example.com")

	status, _, _ := notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", "", nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET notifications = %d", status)
	}
	status, _, raw := notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", appToken, nil)
	if status != http.StatusForbidden {
		t.Fatalf("app token GET notifications = %d %s", status, raw)
	}
	status, header, raw := notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if status != http.StatusOK || string(bytes.TrimSpace(raw)) != "[]" || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("empty notifications = %d cache=%q body=%s", status, header.Get("Cache-Control"), raw)
	}

	// 校验：缺失/空/null/超限/超长 id 均为 422。
	for _, tc := range []struct {
		name string
		body any
	}{
		{"missing", map[string]any{}},
		{"empty", map[string]any{"ids": []string{}}},
		{"null", map[string]any{"ids": nil}},
		{"too_many", map[string]any{"ids": make([]string, 201)}},
		{"empty_item", map[string]any{"ids": []string{""}}},
		{"long_item", map[string]any{"ids": []string{strings.Repeat("x", 129)}}},
	} {
		status, _, raw := notificationsHTTP(t, env, http.MethodPost, "/api/v1/notifications/read", webToken, tc.body)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("validation %s = %d %s", tc.name, status, raw)
		}
	}
	status, _, raw = notificationsHTTP(t, env, http.MethodPost, "/api/v1/notifications/read", appToken, map[string]any{"ids": []string{"unknown"}})
	if status != http.StatusForbidden {
		t.Fatalf("app token POST read = %d %s", status, raw)
	}
	status, _, raw = notificationsHTTP(t, env, http.MethodPost, "/api/v1/notifications/read", webToken, map[string]any{"ids": []string{"unknown"}})
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("unknown id read = %d %q", status, raw)
	}

	// 分类异常通知与个人回执。
	if _, err := env.store.DB().ExecContext(t.Context(), `INSERT INTO user_category_projection
		(user_id,sync_id,name,kind,level,parent_sync_id,parent_name,source_change_id)
		VALUES (?, 'child', '用户的子分类', 'expense', 2, NULL, '旧分类', 0)`, userID); err != nil {
		t.Fatalf("seed category: %v", err)
	}
	status, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET notifications = %d %s", status, raw)
	}
	items := decodeNoticeArray(t, raw)
	if len(items) != 1 || items[0]["type"] != "category_missing_parent" || items[0]["unread"] != true ||
		items[0]["count"].(float64) != 1 {
		t.Fatalf("category notices = %s", raw)
	}
	noticeID, _ := items[0]["id"].(string)
	status, _, raw = notificationsHTTP(t, env, http.MethodPost, "/api/v1/notifications/read", webToken, map[string]any{"ids": []string{noticeID}})
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("mark read = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if items := decodeNoticeArray(t, raw); len(items) != 1 || items[0]["unread"] != false || items[0]["id"] != noticeID {
		t.Fatalf("after mark read = %s", raw)
	}
	var receiptCount int
	if err := env.store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM user_notification_reads WHERE user_id = ? AND notification_id = ?`,
		userID, noticeID).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatalf("receipt rows = %d err=%v", receiptCount, err)
	}
}

func TestNotificationsHTTPDeviceSyncHealthAndSyncFailureRecording(t *testing.T) {
	env := newWriteTestEnv(t, func(cfg *config.Config) { cfg.BackupSchedulerEnabled = false })
	const email = "notify-sync@example.com"
	appToken, deviceID, _ := env.register(email, "app")
	webToken := webLoginForTest(t, env, email)

	// 单次 push 两条均因缺账本被拒；连续两次请求（每次 rejected=1）仍不到 3 次阈值。
	badPush := func(syncID string) map[string]any {
		return map[string]any{
			"device_id": deviceID,
			"changes": []any{map[string]any{
				"entity_type": "transaction", "entity_sync_id": syncID, "action": "upsert",
				"updated_at": env.now.UTC().Format("2006-01-02T15:04:05+00:00"),
				"payload":    map[string]any{"amount": 1},
			}},
		}
	}
	status, body, raw := env.send(appToken, http.MethodPost, "/api/v1/sync/push", badPush("rejected-1"), nil)
	if status != http.StatusOK || body["rejected"].(float64) != 1 {
		t.Fatalf("bad push 1 = %d %s", status, raw)
	}
	status, body, raw = env.send(appToken, http.MethodPost, "/api/v1/sync/push", badPush("rejected-2"), nil)
	if status != http.StatusOK || body["rejected"].(float64) != 1 {
		t.Fatalf("bad push 2 = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if items := decodeNoticeArray(t, raw); len(items) != 0 {
		t.Fatalf("below threshold notices = %s", raw)
	}
	status, body, raw = env.send(appToken, http.MethodPost, "/api/v1/sync/push", badPush("rejected-3"), nil)
	if status != http.StatusOK || body["rejected"].(float64) != 1 {
		t.Fatalf("bad push 3 = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	items := decodeNoticeArray(t, raw)
	if len(items) != 1 || items[0]["type"] != "device_sync_failure" || items[0]["unread"] != true {
		t.Fatalf("device notices = %s", raw)
	}
	failures, _ := items[0]["failures"].([]any)
	if len(failures) != 1 {
		t.Fatalf("device failures = %#v", items[0]["failures"])
	}
	firstFailure := failures[0].(map[string]any)
	if firstFailure["direction"] != "push" || firstFailure["reason"] != "changes_rejected" ||
		firstFailure["count"].(float64) != 3 {
		t.Fatalf("device failure detail = %#v", firstFailure)
	}
	noticeID, _ := items[0]["id"].(string)

	// sync-health 同样要求 web_read 且只能看本人未撤销设备。
	status, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/devices/"+deviceID+"/sync-health", webToken, nil)
	if status != http.StatusOK {
		t.Fatalf("sync-health = %d %s", status, raw)
	}
	var health map[string]any
	if err := json.Unmarshal(raw, &health); err != nil || health["device_id"] != deviceID ||
		len(health["failures"].([]any)) != 1 {
		t.Fatalf("sync-health body = %s", raw)
	}
	status, _, _ = notificationsHTTP(t, env, http.MethodGet, "/api/v1/devices/"+deviceID+"/sync-health", appToken, nil)
	if status != http.StatusForbidden {
		t.Fatalf("app token sync-health = %d", status)
	}

	status, _, raw = notificationsHTTP(t, env, http.MethodPost, "/api/v1/notifications/read", webToken, map[string]any{"ids": []string{noticeID}})
	if status != http.StatusNoContent {
		t.Fatalf("mark device notice = %d %s", status, raw)
	}
	// 成功 pull 清 pull 方向，不影响 push 失败期的已读状态。
	status, _, raw = env.send(appToken, http.MethodGet, "/api/v1/sync/pull?device_id="+deviceID+"&since=0&limit=100", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("pull = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	items = decodeNoticeArray(t, raw)
	if len(items) != 1 || items[0]["id"] != noticeID || items[0]["unread"] != false {
		t.Fatalf("after pull notices = %s", raw)
	}
	// 空 push（accepted=0,rejected=0）既不清除也不新增失败。
	status, body, raw = env.send(appToken, http.MethodPost, "/api/v1/sync/push", map[string]any{"device_id": deviceID, "changes": []any{}}, nil)
	if status != http.StatusOK || body["accepted"].(float64) != 0 || body["rejected"].(float64) != 0 {
		t.Fatalf("empty push = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if items = decodeNoticeArray(t, raw); len(items) != 1 || items[0]["unread"] != false {
		t.Fatalf("after empty push = %s", raw)
	}

	// 接受一条后恢复 push；通知消失，sync-health 返回空 failures。
	goodPush := map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"entity_type": "transaction", "entity_sync_id": "good-tx", "action": "upsert",
			"ledger_id":  "demo",
			"updated_at": env.now.UTC().Format("2006-01-02T15:04:05+00:00"),
			"payload": map[string]any{
				"syncId": "good-tx", "type": "expense", "amount": 12.5,
				"happenedAt": env.now.Add(-time.Minute).UTC().Format("2006-01-02T15:04:05+00:00"),
				"note":       "lunch", "excludeFromStats": true, "excludeFromBudget": false, "attachments": []any{},
			},
		}},
	}
	status, body, raw = env.send(appToken, http.MethodPost, "/api/v1/sync/push", goodPush, nil)
	if status != http.StatusOK || body["accepted"].(float64) != 1 {
		t.Fatalf("good push = %d %s", status, raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/notifications", webToken, nil)
	if items = decodeNoticeArray(t, raw); len(items) != 0 {
		t.Fatalf("after recovery notices = %s", raw)
	}
	_, _, raw = notificationsHTTP(t, env, http.MethodGet, "/api/v1/devices/"+deviceID+"/sync-health", webToken, nil)
	if err := json.Unmarshal(raw, &health); err != nil || health["device_id"] != deviceID || len(health["failures"].([]any)) != 0 {
		t.Fatalf("sync-health after recovery = %s", raw)
	}

	// 撤销设备后 sync-health 404，其他用户 404，且不影响存储里的失败行清理语义。
	if _, err := env.store.DB().ExecContext(t.Context(), `UPDATE devices SET revoked_at = ? WHERE id = ?`,
		store.FormatTime(env.now), deviceID); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	status, _, _ = notificationsHTTP(t, env, http.MethodGet, "/api/v1/devices/"+deviceID+"/sync-health", webToken, nil)
	if status != http.StatusNotFound {
		t.Fatalf("revoked sync-health = %d", status)
	}
	var counts int
	if err := env.store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM device_sync_failures WHERE device_id = ?`, deviceID).Scan(&counts); err != nil || counts != 0 {
		t.Fatalf("leftover sync failures = %d err=%v", counts, err)
	}
}
