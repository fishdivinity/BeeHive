package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
)

type readTestEnv struct {
	app   *fiber.App
	auth  *Auth
	store *store.Store
	svc   *read.Service
	now   time.Time
}

func newReadTestEnv(t *testing.T) *readTestEnv {
	return newReadTestEnvWith(t, nil, nil)
}

func newReadTestEnvWith(
	t *testing.T, mutate func(*config.Config), authOpts func(*AuthOptions),
) *readTestEnv {
	t.Helper()
	cfg := &config.Config{
		AppName:                  "BeeCount Cloud",
		AppEnv:                   "test",
		APIPrefix:                "/api/v1",
		JWTSecret:                "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:             "HS256",
		AccessTokenExpireMinutes: 60,
		RefreshTokenExpireDays:   30,
		RateLimitWindowSeconds:   60,
		RateLimitMaxRequests:     30,
		AllowAppRWScopes:         true,
		RegistrationEnabled:      true,
		TOTPIssuerName:           "BeeCount",
	}
	if mutate != nil {
		mutate(cfg)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "read-http.db"))
	if err != nil {
		t.Fatalf("打开存储：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	options := AuthOptions{Now: nowFn, VersionPolicy: policy}
	if authOpts != nil {
		authOpts(&options)
	}
	authSvc, err := NewAuth(cfg, st, options)
	if err != nil {
		t.Fatalf("NewAuth：%v", err)
	}
	svc := read.New(st, read.WithClock(nowFn))
	app, _, err := Build(Options{
		Config: cfg,
		Auth:   authSvc,
		Read:   svc,
		Probes: Probes{Config: cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatalf("Build：%v", err)
	}
	return &readTestEnv{app: app, auth: authSvc, store: st, svc: svc, now: now}
}

func readJSON(t *testing.T, app *fiber.App, path string, headers map[string]string) (int, map[string]any, []byte) {
	t.Helper()
	return authRequest(t, app, http.MethodGet, path, nil, headers)
}

func readJSONArray(t *testing.T, app *fiber.App, path string, headers map[string]string) (int, []any, []byte) {
	t.Helper()
	status, parsed, raw := authRequest(t, app, http.MethodGet, path, nil, headers)
	if status != http.StatusOK {
		return status, nil, raw
	}
	if parsed != nil {
		return status, nil, raw
	}
	var arr []any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("解析数组 %s：%v %s", path, err, raw)
	}
	return status, arr, raw
}

func readStringField(m map[string]any, key string) string {
	value, _ := m[key].(string)
	return value
}

func readUserID(t *testing.T, registered map[string]any) string {
	t.Helper()
	user, _ := registered["user"].(map[string]any)
	id := readStringField(user, "id")
	if id == "" {
		t.Fatalf("注册响应缺少用户 id：%v", registered)
	}
	return id
}

func readToken(t *testing.T, registered map[string]any) (token, deviceID string) {
	t.Helper()
	token = readStringField(registered, "access_token")
	deviceID = readStringField(registered, "device_id")
	if token == "" || deviceID == "" {
		t.Fatalf("注册响应缺少 token/device：%v", registered)
	}
	return token, deviceID
}

func readWebLogin(t *testing.T, app *fiber.App, email string) string {
	t.Helper()
	status, parsed, raw := authRequest(t, app, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "pw123456", "client_type": "web",
		"device_name": "web-console", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("web 登录 %s：%d %s", email, status, raw)
	}
	token := readStringField(parsed, "access_token")
	if token == "" {
		t.Fatalf("web 登录缺少 token：%v", parsed)
	}
	return token
}

func readPush(t *testing.T, env *readTestEnv, token, deviceID string, changes []map[string]any) {
	t.Helper()
	for _, change := range changes {
		if _, ok := change["updated_at"]; !ok {
			change["updated_at"] = env.now.UTC().Format(time.RFC3339)
		}
	}
	status, parsed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "changes": changes, "return_results": true,
	}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("同步推送失败：%d %s", status, raw)
	}
	if rejected, _ := parsed["rejected"].(float64); rejected != 0 {
		t.Fatalf("同步推送被拒：%v", parsed)
	}
}

func readChange(ledgerID any, entityType, syncID, action string, payload map[string]any) map[string]any {
	return map[string]any{
		"ledger_id": ledgerID, "entity_type": entityType, "entity_sync_id": syncID,
		"action": action, "payload": payload,
	}
}

func seedReadHTTPData(t *testing.T, env *readTestEnv) (ownerID, editorID, editorToken string) {
	t.Helper()
	owner := registerUser(t, env.app, "owner@example.com", "app")
	ownerID = readUserID(t, owner)
	ownerToken, ownerDevice := readToken(t, owner)
	readPush(t, env, ownerToken, ownerDevice, []map[string]any{
		readChange("lg1", "ledger", "lg1", "upsert", map[string]any{
			"syncId": "lg1", "ledgerName": "个人账本", "currency": "CNY", "monthStartDay": 10,
		}),
		readChange(nil, "account", "acc-cash", "upsert", map[string]any{
			"syncId": "acc-cash", "name": "现金", "type": "cash", "currency": "CNY", "initialBalance": 1000.0,
		}),
		readChange(nil, "category", "cat-food", "upsert", map[string]any{
			"syncId": "cat-food", "name": "餐饮", "kind": "expense", "level": 1, "sortOrder": 2,
		}),
		readChange(nil, "category", "cat-lunch", "upsert", map[string]any{
			"syncId": "cat-lunch", "name": "午餐", "kind": "expense", "level": 2, "sortOrder": 1,
			"parentSyncId": "cat-food", "parentName": "餐饮",
		}),
		readChange(nil, "tag", "tag-food", "upsert", map[string]any{
			"syncId": "tag-food", "name": "餐饮标签", "color": "#ff0000",
		}),
		readChange("lg1", "budget", "b-total", "upsert", map[string]any{
			"syncId": "b-total", "type": "total", "amount": 500.0, "period": "monthly", "enabled": true,
		}),
		readChange("lg1", "transaction", "tx1", "upsert", map[string]any{
			"syncId": "tx1", "type": "expense", "amount": 100.0,
			"happenedAt": "2026-06-15T02:30:00Z", "note": "午餐,好吃",
			"categoryId": "cat-lunch", "categoryName": "午餐", "categoryKind": "expense",
			"accountId": "acc-cash", "accountName": "现金",
			"tags": "餐饮标签,外卖", "tagIds": []any{"tag-food"},
			"attachments":  []any{map[string]any{"cloudFileId": "f1", "fileName": "receipt,1.jpg"}},
			"currencyCode": "USD", "nativeAmount": 700.0,
		}),
		readChange("lg1", "transaction", "tx2", "upsert", map[string]any{
			"syncId": "tx2", "type": "expense", "amount": 50.0,
			"happenedAt": "2026-06-16T00:00:00Z", "note": "coffee",
			"categoryId": "cat-food", "categoryName": "餐饮", "categoryKind": "expense",
			"accountId": "acc-cash", "accountName": "现金",
			"excludeFromStats": true, "excludeFromBudget": true,
		}),
		readChange("lg1", "transaction", "tx3", "upsert", map[string]any{
			"syncId": "tx3", "type": "income", "amount": 1000.0,
			"happenedAt": "2026-06-10T00:00:00Z", "note": "工资",
			"categoryId": "cat-food", "categoryName": "餐饮", "categoryKind": "income",
			"accountId": "acc-cash", "accountName": "现金",
		}),
		readChange("lg1", "transaction", "tx4", "upsert", map[string]any{
			"syncId": "tx4", "type": "transfer", "amount": 200.0,
			"happenedAt": "2026-06-17T00:00:00Z", "note": "还卡",
			"accountId": "acc-cash", "accountName": "现金",
			"fromAccountId": "acc-cash", "fromAccountName": "现金",
			"toAccountId": "acc-cash", "toAccountName": "现金",
		}),
		readChange(nil, "exchange_rate_override", "rate-usd", "upsert", map[string]any{
			"syncId": "rate-usd", "baseCurrency": "CNY", "quoteCurrency": "USD",
			"rate": "7.5", "updatedAt": "2026-06-01T00:00:00+00:00",
		}),
	})

	editor := registerUser(t, env.app, "editor@example.com", "app")
	editorID = readUserID(t, editor)
	editorToken, editorDevice := readToken(t, editor)
	readPush(t, env, editorToken, editorDevice, []map[string]any{
		readChange("lg2", "ledger", "lg2", "upsert", map[string]any{
			"syncId": "lg2", "ledgerName": "editor账本", "currency": "CNY",
		}),
		readChange("lg2", "transaction", "u2tx", "upsert", map[string]any{
			"syncId": "u2tx", "type": "expense", "amount": 999.0,
			"happenedAt": "2026-06-11T00:00:00Z", "note": "editor private",
			"categoryId": "cat-food", "categoryName": "餐饮", "categoryKind": "expense",
		}),
		readChange(nil, "category", "cat-food", "upsert", map[string]any{
			"syncId": "cat-food", "name": "餐饮", "kind": "expense", "level": 1, "sortOrder": 2,
		}),
	})
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id = 'lg1' AND user_id = ?`,
			editorID, httpx.FormatTime(env.now), ownerID)
		return err
	})
	if err != nil {
		t.Fatalf("写入共享 editor 成员：%v", err)
	}
	return ownerID, editorID, editorToken
}

func TestReadHTTPAllRoutesAuthAndScope(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "owner@example.com", "app")
	ownerToken, _ := readToken(t, owner)
	ownerID := readUserID(t, owner)
	ownerDevice := readStringField(owner, "device_id")
	_ = ownerDevice

	// 直接验证真实 read.New + store 投影：先用同步推送写入正式投影。
	ownerAppToken, ownerDevice2 := readToken(t, owner)
	readPush(t, env, ownerAppToken, ownerDevice2, []map[string]any{
		readChange("lg1", "ledger", "lg1", "upsert", map[string]any{
			"syncId": "lg1", "ledgerName": "个人账本", "currency": "CNY", "monthStartDay": 10,
		}),
		readChange(nil, "account", "acc-cash", "upsert", map[string]any{
			"syncId": "acc-cash", "name": "现金", "type": "cash", "currency": "CNY", "initialBalance": 1000.0,
		}),
		readChange("lg1", "transaction", "tx1", "upsert", map[string]any{
			"syncId": "tx1", "type": "expense", "amount": 100.0,
			"happenedAt": "2026-06-15T02:30:00Z", "note": "午餐",
			"categoryId": "cat-food", "categoryName": "餐饮", "categoryKind": "expense",
			"accountId": "acc-cash", "accountName": "现金",
		}),
	})
	_ = ownerID
	webToken := readWebLogin(t, env.app, "owner@example.com")
	headers := bearer(ownerToken)

	// 匿名 401。
	status, parsed, _ := readJSON(t, env.app, "/api/v1/read/ledgers", nil)
	if status != http.StatusUnauthorized || readStringField(parsed["error"].(map[string]any), "code") != "UNAUTHORIZED" {
		t.Fatalf("匿名读取 = %d %v", status, parsed)
	}

	// 错误 scope（仅 web_write）403。
	user, err := env.store.UserByID(context.Background(), ownerID)
	if err != nil || user == nil {
		t.Fatalf("加载用户：%v", err)
	}
	wrongScope, err := env.auth.tokens.CreateAccessToken(ownerID, []string{auth.ScopeWebWrite}, auth.ClientTypeWeb, time.Hour)
	if err != nil {
		t.Fatalf("签发错误 scope token：%v", err)
	}
	status, parsed, _ = readJSON(t, env.app, "/api/v1/read/ledgers", bearer(wrongScope))
	if status != http.StatusForbidden || readStringField(parsed["error"].(map[string]any), "code") != "AUTH_INSUFFICIENT_SCOPE" {
		t.Fatalf("错误 scope 读取 = %d %v", status, parsed)
	}

	// Bearer + web_read 可读；Bearer + app_write 可读。
	if status, body, raw := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(webToken)); status != http.StatusOK || !strings.Contains(string(raw), `"ledger_id":"lg1"`) {
		t.Fatalf("web_read 读取账本列表 = %d %v %s", status, body, raw)
	}
	if status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers", headers); status != http.StatusOK || !strings.Contains(string(raw), `"ledger_id":"lg1"`) {
		t.Fatalf("app_write 读取账本列表 = %d %s", status, raw)
	}

	// 全部读路径端点在真实路由下可达。
	jsonEndpoints := []string{
		"/api/v1/read/ledgers",
		"/api/v1/read/ledgers/lg1",
		"/api/v1/read/ledgers/lg1/stats",
		"/api/v1/read/ledgers/lg1/transactions",
		"/api/v1/read/ledgers/lg1/accounts",
		"/api/v1/read/ledgers/lg1/categories",
		"/api/v1/read/ledgers/lg1/tags",
		"/api/v1/read/ledgers/lg1/budgets",
		"/api/v1/read/ledgers/lg1/budgets/usage",
		"/api/v1/read/summary?ledger_id=lg1",
		"/api/v1/read/workspace/transactions",
		"/api/v1/read/workspace/accounts",
		"/api/v1/read/workspace/categories",
		"/api/v1/read/workspace/tags",
		"/api/v1/read/workspace/ledger-counts?ledger_id=lg1",
		"/api/v1/read/workspace/analytics?scope=month&period=2026-06&metric=expense",
		"/api/v1/read/workspace/net-worth-history",
		"/api/v1/read/exchange-rate-overrides",
	}
	for _, path := range jsonEndpoints {
		status, _, raw := readJSON(t, env.app, path, headers)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, status, raw)
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("GET %s 非 JSON：%v %s", path, err, raw)
		}
	}

	// CSV：真实流式输出与表头。
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/read/workspace/transactions.csv?lang=zh-CN&tz_offset_minutes=480", nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("CSV 请求：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CSV 状态 = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/csv") || !strings.Contains(strings.ToLower(ct), "charset=utf-8") {
		t.Fatalf("CSV Content-Type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment;") || !strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("CSV Content-Disposition = %q", cd)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("CSV Cache-Control = %q", cc)
	}
	csvBody := readAll(t, resp.Body)
	if !strings.HasPrefix(csvBody, "\ufeff类型,分类,二级分类,金额,币种,账户,转出账户,转入账户,备注,时间,标签,附件\n") {
		t.Fatalf("CSV 表头/BOM = %q", csvBody)
	}
	if !strings.Contains(csvBody, "支出,餐饮,,100.00,CNY,现金,,,午餐,  2026-06-15 10:30:00  ,,") {
		t.Fatalf("CSV 行 = %q", csvBody)
	}

	// exchange-rates：合法 base 但代理未启用 -> 404 上游文案。
	status, parsed, _ = readJSON(t, env.app, "/api/v1/read/exchange-rates?base=USD", headers)
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate proxy disabled" {
		t.Fatalf("exchange-rates disabled = %d %v", status, parsed)
	}
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取响应体：%v", err)
	}
	return string(raw)
}

func readExpectError(t *testing.T, env *readTestEnv, path string, headers map[string]string, wantStatus int, wantCode, wantDetail, wantLoc string) {
	t.Helper()
	status, parsed, raw := readJSON(t, env.app, path, headers)
	if status != wantStatus {
		t.Fatalf("GET %s 状态 = %d want %d body=%s", path, status, wantStatus, raw)
	}
	errObj, _ := parsed["error"].(map[string]any)
	if wantCode != "" && readStringField(errObj, "code") != wantCode {
		t.Fatalf("GET %s error.code = %v want %s body=%s", path, errObj["code"], wantCode, raw)
	}
	if wantDetail != "" && parsed["detail"] != wantDetail {
		t.Fatalf("GET %s detail = %v want %s body=%s", path, parsed["detail"], wantDetail, raw)
	}
	if wantStatus == http.StatusUnprocessableEntity {
		validation, ok := parsed["validation"].([]any)
		if !ok || len(validation) == 0 {
			t.Fatalf("GET %s 缺少 validation 数组：%s", path, raw)
		}
		if wantLoc != "" {
			first, _ := validation[0].(map[string]any)
			loc, _ := first["loc"].([]any)
			found := false
			for _, part := range loc {
				if part == wantLoc {
					found = true
				}
			}
			if !found {
				t.Fatalf("GET %s validation.loc = %v want 含 %s body=%s", path, loc, wantLoc, raw)
			}
		}
	}
}

func TestReadHTTPValidationSentinelMapping(t *testing.T) {
	env := newReadTestEnv(t)
	seedReadHTTPData(t, env)
	owner := map[string]any{}
	_ = owner
	status, login, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": "owner@example.com", "password": "pw123456", "client_type": "web",
		"device_name": "web-console", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("owner 登录：%d %s", status, raw)
	}
	_ = login
	headers := bearer(readWebLogin(t, env.app, "owner@example.com"))

	readExpectError(t, env, "/api/v1/read/ledgers/missing", headers, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "")
	readExpectError(t, env, "/api/v1/read/ledgers/lg1/transactions?limit=0", headers, 422, "VALIDATION_ERROR", "", "limit")
	readExpectError(t, env, "/api/v1/read/ledgers/lg1/transactions?limit=abc", headers, 422, "VALIDATION_ERROR", "", "limit")
	readExpectError(t, env, "/api/v1/read/ledgers/lg1/transactions?offset=-1", headers, 422, "VALIDATION_ERROR", "", "offset")
	readExpectError(t, env, "/api/v1/read/ledgers/lg1/transactions?start_at=not-a-date", headers, 422, "VALIDATION_ERROR", "", "start_at")
	// 缺省 limit 仍通过。
	if status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers/lg1/transactions", headers); status != http.StatusOK {
		t.Fatalf("缺省 limit = %d %s", status, raw)
	}
	readExpectError(t, env, "/api/v1/read/workspace/transactions?date_from=bad", headers, 422, "VALIDATION_ERROR", "", "date_from")
	readExpectError(t, env, "/api/v1/read/workspace/transactions?amount_min=abc", headers, 422, "VALIDATION_ERROR", "", "amount_min")
	readExpectError(t, env, "/api/v1/read/workspace/transactions?limit=0", headers, 422, "VALIDATION_ERROR", "", "limit")
	readExpectError(t, env, "/api/v1/read/workspace/transactions?offset=-1", headers, 422, "VALIDATION_ERROR", "", "offset")
	readExpectError(t, env, "/api/v1/read/workspace/accounts?limit=0", headers, 422, "VALIDATION_ERROR", "", "limit")
	readExpectError(t, env, "/api/v1/read/workspace/accounts?offset=-2", headers, 422, "VALIDATION_ERROR", "", "offset")
	readExpectError(t, env, "/api/v1/read/workspace/tags?limit=5001", headers, 422, "VALIDATION_ERROR", "", "limit")
	readExpectError(t, env, "/api/v1/read/summary", headers, 422, "VALIDATION_ERROR", "", "ledger_id")
	readExpectError(t, env, "/api/v1/read/summary?ledger_id=", headers, 422, "VALIDATION_ERROR", "", "ledger_id")
	readExpectError(t, env, "/api/v1/read/summary?ledger_id=missing", headers, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "")

	readExpectError(t, env, "/api/v1/read/workspace/analytics?period=2026-13", headers, http.StatusBadRequest, "BAD_REQUEST", "Invalid analytics period", "")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?scope=week", headers, 422, "VALIDATION_ERROR", "", "scope")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?metric=cost", headers, 422, "VALIDATION_ERROR", "", "metric")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?tz_offset_minutes=999", headers, 422, "VALIDATION_ERROR", "", "tz_offset_minutes")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?tz_offset_minutes=abc", headers, 422, "VALIDATION_ERROR", "", "tz_offset_minutes")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?natural_month=maybe", headers, 422, "VALIDATION_ERROR", "", "natural_month")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?scope=", headers, 422, "VALIDATION_ERROR", "", "scope")
	readExpectError(t, env, "/api/v1/read/workspace/net-worth-history?tz_offset_minutes=-721", headers, 422, "VALIDATION_ERROR", "", "tz_offset_minutes")
	// CSV 不接受 limit/offset：任意值（含非法值）都不参与解析与校验，返回 200 且结果不变。
	var plainCSV string
	for i, q := range []string{"", "limit=0", "limit=5000", "offset=-1", "offset=abc", "limit=abc&offset=xyz", "limit=1&offset=2"} {
		path := "/api/v1/read/workspace/transactions.csv"
		if q != "" {
			path += "?" + q
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", headers["Authorization"])
		resp, err := env.app.Test(req, defaultAppTestConfig)
		if err != nil {
			t.Fatalf("CSV %q 请求：%v", q, err)
		}
		body := readAll(t, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CSV %q 状态 = %d body=%s", q, resp.StatusCode, body)
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/csv") || !strings.HasPrefix(body, "\ufeff") {
			t.Fatalf("CSV %q 响应 = ct %q body %q", q, resp.Header.Get("Content-Type"), body)
		}
		if i == 0 {
			plainCSV = body
		} else if body != plainCSV {
			t.Fatalf("CSV %q 改变了输出（应忽略 limit/offset）", q)
		}
	}
	// analytics scope/metric 实际值校验与 tz 边界。
	for _, scope := range []string{"month", "year", "all"} {
		if status, _, raw := readJSON(t, env.app, "/api/v1/read/workspace/analytics?scope="+scope+"&metric=expense", headers); status != http.StatusOK {
			t.Fatalf("analytics scope=%s = %d %s", scope, status, raw)
		}
	}
	for _, metric := range []string{"expense", "income", "balance"} {
		if status, _, raw := readJSON(t, env.app, "/api/v1/read/workspace/analytics?scope=month&period=2026-06&metric="+metric, headers); status != http.StatusOK {
			t.Fatalf("analytics metric=%s = %d %s", metric, status, raw)
		}
	}
	readExpectError(t, env, "/api/v1/read/workspace/analytics?scope=MONTH", headers, 422, "VALIDATION_ERROR", "", "scope")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?metric=cost", headers, 422, "VALIDATION_ERROR", "", "metric")
	readExpectError(t, env, "/api/v1/read/workspace/analytics?metric=", headers, 422, "VALIDATION_ERROR", "", "metric")
	for _, tz := range []string{"-720", "840"} {
		if status, _, raw := readJSON(t, env.app, "/api/v1/read/workspace/analytics?scope=all&tz_offset_minutes="+tz, headers); status != http.StatusOK {
			t.Fatalf("analytics tz=%s = %d %s", tz, status, raw)
		}
		if status, _, raw := readJSON(t, env.app, "/api/v1/read/workspace/net-worth-history?tz_offset_minutes="+tz, headers); status != http.StatusOK {
			t.Fatalf("net-worth tz=%s = %d %s", tz, status, raw)
		}
	}
	readExpectError(t, env, "/api/v1/read/workspace/analytics?scope=all&tz_offset_minutes=841", headers, 422, "VALIDATION_ERROR", "", "tz_offset_minutes")
	readExpectError(t, env, "/api/v1/read/workspace/net-worth-history?tz_offset_minutes=841", headers, 422, "VALIDATION_ERROR", "", "tz_offset_minutes")
	readExpectError(t, env, "/api/v1/read/exchange-rates", headers, 422, "VALIDATION_ERROR", "", "base")
	readExpectError(t, env, "/api/v1/read/exchange-rates?base=US", headers, 422, "VALIDATION_ERROR", "", "base")
	readExpectError(t, env, "/api/v1/read/exchange-rates?base=US%20D", headers, 422, "VALIDATION_ERROR", "", "base")

	// 内部错误统一 500，不泄露文本。
	readRouter, err := NewRead(env.auth, env.svc)
	if err != nil {
		t.Fatalf("NewRead：%v", err)
	}
	mapped := readRouter.readError(errors.New("secret sqlite detail"))
	var apiErr *httpx.APIError
	if !errors.As(mapped, &apiErr) || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "Internal server error" {
		t.Fatalf("内部错误映射 = %#v", mapped)
	}

	// 启用态注入缝：不伪造汇率，只验证 provider 缝接通。
	providerEnv := newReadTestEnv(t)
	providerTokenRaw := registerUser(t, providerEnv.app, "rates@example.com", "web")
	providerToken := readStringField(providerTokenRaw, "access_token")
	injected, err := NewRead(providerEnv.auth, providerEnv.svc, WithExchangeRatesProvider(func(ctx context.Context, base string) (any, error) {
		return map[string]any{
			"base": base, "rate_date": "2026-06-20", "source": "stub", "fetched_at": "2026-06-20T00:00:00+00:00",
			"stale": false, "rates": map[string]string{"USD": "1"},
		}, nil
	}))
	if err != nil {
		t.Fatalf("NewRead provider：%v", err)
	}
	_ = injected
	_ = providerToken
	// 通过直接注册新路由到独立 app 太重；此处只验证构造缝不改变默认 disabled 行为。
	status, parsed, _ := readJSON(t, providerEnv.app, "/api/v1/read/exchange-rates?base=USD", bearer(providerToken))
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate proxy disabled" {
		t.Fatalf("默认 disabled = %d %v", status, parsed)
	}
}

func TestReadHTTPCSVAndVisibilitySharing(t *testing.T) {
	env := newReadTestEnv(t)
	ownerID, editorID, editorToken := seedReadHTTPData(t, env)
	_ = ownerID
	_ = editorID
	ownerRegistered := registerUser(t, env.app, "unused@example.com", "web")
	_ = ownerRegistered
	_ = ownerRegistered
	// 用已有 owner 账号登录拿 token。
	loginStatus, loginParsed, loginRaw := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": "owner@example.com", "password": "pw123456", "client_type": "web",
		"device_name": "web", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if loginStatus != http.StatusOK {
		t.Fatalf("owner 登录：%d %s", loginStatus, loginRaw)
	}
	_ = loginParsed
	ownerToken := readWebLogin(t, env.app, "owner@example.com")
	ownerHeaders := bearer(ownerToken)
	editorHeaders := bearer(editorToken)

	// 共享 editor 可读 owner 的账本。
	status, parsed, raw := readJSON(t, env.app, "/api/v1/read/ledgers", editorHeaders)
	if status != http.StatusOK {
		t.Fatalf("editor 账本列表：%d %s", status, raw)
	}
	_ = parsed
	if !strings.Contains(string(raw), `"ledger_id":"lg1"`) || !strings.Contains(string(raw), `"role":"editor"`) || !strings.Contains(string(raw), `"is_shared":true`) || !strings.Contains(string(raw), `"member_count":2`) {
		t.Fatalf("editor 共享可见性 = %s", raw)
	}
	if status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers/lg1", editorHeaders); status != http.StatusOK {
		t.Fatalf("editor 读共享账本详情 = %d %s", status, raw)
	}
	// 跨用户隐私：owner 看不到 editor 的 lg2 详情与交易。
	readExpectError(t, env, "/api/v1/read/ledgers/lg2", ownerHeaders, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "")
	status, parsedPage, raw := readJSON(t, env.app, "/api/v1/read/workspace/transactions", ownerHeaders)
	if status != http.StatusOK || parsedPage["total"] != float64(4) || strings.Contains(string(raw), "u2tx") {
		t.Fatalf("owner workspace 交易隐藏 = %d %s", status, raw)
	}
	status, parsedPage, raw = readJSON(t, env.app, "/api/v1/read/workspace/transactions", editorHeaders)
	if status != http.StatusOK || parsedPage["total"] != float64(5) || !strings.Contains(string(raw), "u2tx") || !strings.Contains(string(raw), "tx1") {
		t.Fatalf("editor workspace 交易共享+自有 = %d %s", status, raw)
	}

	// CSV：ledger_id 限定 + tx_ids 覆盖过滤，流式输出。
	csvURL := "/api/v1/read/workspace/transactions.csv?ledger_id=lg1&lang=zh-CN&tz_offset_minutes=480&q=nonexistent&tx_ids=tx1&tx_ids=tx2"
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, csvURL, nil)
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("CSV tx_ids 请求：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CSV tx_ids 状态 = %d", resp.StatusCode)
	}
	body := readAll(t, resp.Body)
	lines := strings.Split(strings.TrimPrefix(body, "\ufeff"), "\n")
	if len(lines) != 4 { // 表头 + 2 个选中行 + 末尾空行
		t.Fatalf("CSV tx_ids 行数 = %d body=%q", len(lines), body)
	}
	if !strings.Contains(body, "午餐") || !strings.Contains(body, "coffee") {
		t.Fatalf("CSV tx_ids 缺少选中的 tx1/tx2：%q", body)
	}
	if strings.Contains(body, "工资") || strings.Contains(body, "还卡") {
		t.Fatalf("CSV tx_ids 未排除非选中行：%q", body)
	}
	if !strings.Contains(lines[1], "2026-06-15 10:30:00") && !strings.Contains(lines[2], "2026-06-15 10:30:00") {
		t.Fatalf("CSV 时区偏移未生效：%q", body)
	}
}

func TestReadHTTPAppVersionGate(t *testing.T) {
	env := newReadTestEnv(t)
	registered := registerUser(t, env.app, "appver@example.com", "app")
	token, deviceID := readToken(t, registered)
	headers := map[string]string{
		"Authorization":      "Bearer " + token,
		httpx.HeaderDeviceID: deviceID,
		HeaderAppVersion:     "1.0.0",
	}
	status, parsed, raw := readJSON(t, env.app, "/api/v1/read/ledgers", headers)
	if status != http.StatusUpgradeRequired {
		t.Fatalf("旧版本读请求 = %d %s", status, raw)
	}
	errObj, _ := parsed["error"].(map[string]any)
	if readStringField(errObj, "code") != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("旧版本错误码 = %v", parsed)
	}
}

func readCSVRequest(t *testing.T, env *readTestEnv, path, token string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := env.app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("CSV 请求 %s：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := readAll(t, resp.Body)
	return resp.StatusCode, resp.Header, body
}

func TestReadHTTPCSVFilenameRawDatesAndPagination(t *testing.T) {
	env := newReadTestEnv(t)
	seedReadHTTPData(t, env)
	token := readWebLogin(t, env.app, "owner@example.com")

	// 无参数：200 全量流式，包含 4 条交易 + 表头。
	status, headers, body := readCSVRequest(t, env, "/api/v1/read/workspace/transactions.csv?lang=en", token)
	if status != http.StatusOK || !strings.Contains(headers.Get("Content-Disposition"), "-20260620-120000.csv") {
		t.Fatalf("无参数 CSV = %d headers=%v body=%q", status, headers, body)
	}
	if got := len(strings.Split(strings.TrimSuffix(strings.TrimPrefix(body, "\ufeff"), "\n"), "\n")); got != 5 {
		t.Fatalf("无参数 CSV 行数 = %d body=%q", got, body)
	}

	// limit=1 仅校验参数，不截断导出：仍导出全部 4 行匹配交易。
	status, _, body = readCSVRequest(t, env, "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=lg1&limit=1", token)
	if status != http.StatusOK {
		t.Fatalf("CSV limit=1 状态 = %d", status)
	}
	if got := len(strings.Split(strings.TrimSuffix(strings.TrimPrefix(body, "\ufeff"), "\n"), "\n")); got != 5 {
		t.Fatalf("CSV limit=1 不应截断，行数 = %d body=%q", got, body)
	}

	// date_from 带 -08:00：文件名用原始本地日期，过滤边界仍为解析后的 UTC。
	fromPath := "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=lg1&date_from=" +
		url.QueryEscape("2026-06-15T23:00:00-08:00")
	status, headers, body = readCSVRequest(t, env, fromPath, token)
	if status != http.StatusOK || !strings.Contains(headers.Get("Content-Disposition"), "beecount-????-2026-06-15_all.csv") {
		t.Fatalf("date_from 文件名 = %d %q", status, headers.Get("Content-Disposition"))
	}
	if strings.Contains(body, "coffee") || strings.Contains(body, "午餐") || !strings.Contains(body, "还卡") {
		t.Fatalf("date_from UTC 过滤边界错误：%q", body)
	}

	// date_to 带 -08:00：文件名用原始本地日期，过滤仍按 UTC 独占边界。
	toPath := "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=lg1&date_to=" +
		url.QueryEscape("2026-06-15T23:00:00-08:00")
	status, headers, body = readCSVRequest(t, env, toPath, token)
	if status != http.StatusOK || !strings.Contains(headers.Get("Content-Disposition"), "beecount-????-all_2026-06-15.csv") {
		t.Fatalf("date_to 文件名 = %d %q", status, headers.Get("Content-Disposition"))
	}
	if strings.Contains(body, "还卡") || !strings.Contains(body, "coffee") || !strings.Contains(body, "午餐") || !strings.Contains(body, "工资") {
		t.Fatalf("date_to UTC 过滤边界错误：%q", body)
	}

	// 无偏移 UTC 日期：文件名与过滤保持原规则。
	utcPath := "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=lg1&date_from=2026-06-15T00:00:00Z"
	status, headers, body = readCSVRequest(t, env, utcPath, token)
	if status != http.StatusOK || !strings.Contains(headers.Get("Content-Disposition"), "beecount-????-2026-06-15_all.csv") {
		t.Fatalf("UTC 日期文件名 = %d %q", status, headers.Get("Content-Disposition"))
	}
	if strings.Contains(body, "工资") || !strings.Contains(body, "午餐") || !strings.Contains(body, "coffee") || !strings.Contains(body, "还卡") {
		t.Fatalf("UTC 日期过滤错误：%q", body)
	}
}

func TestReadHTTPProviderSeamJSON(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) { cfg.ExchangeRateProxyEnabled = true }, nil)
	registered := registerUser(t, env.app, "rates2@example.com", "web")
	token := readStringField(registered, "access_token")
	injected, err := NewRead(env.auth, env.svc, WithExchangeRatesProvider(func(ctx context.Context, base string) (any, error) {
		return map[string]any{
			"base": base, "rate_date": "2026-06-20", "source": "stub",
			"fetched_at": "2026-06-20T00:00:00+00:00", "stale": false,
			"rates": map[string]string{"USD": "1"},
		}, nil
	}))
	if err != nil {
		t.Fatalf("NewRead provider：%v", err)
	}
	// 直接挂到独立 app 的 /read/exchange-rates 上，验证启用态输出 200 JSON。
	cfg := env.auth.cfg
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
	httpx.Install(app, httpx.Deps{})
	registrar, err := NewRegistrar(app, cfg.APIPrefixOrDefault(), false)
	if err != nil {
		t.Fatalf("NewRegistrar：%v", err)
	}
	if err := env.auth.Register(registrar); err != nil {
		t.Fatalf("注册 auth：%v", err)
	}
	if err := injected.Register(registrar); err != nil {
		t.Fatalf("注册 read：%v", err)
	}
	// Finish 会因未注册 sync 等报错，这里只验证该端点真实响应。
	_ = registrar
	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base="+url.QueryEscape("usd"), bearer(token))
	if status != http.StatusOK || parsed["base"] != "usd" || parsed["source"] != "stub" {
		t.Fatalf("provider 启用态 = %d %s", status, raw)
	}
}

func TestReadHTTPPayloadValues(t *testing.T) {
	env := newReadTestEnv(t)
	seedReadHTTPData(t, env)
	token := readWebLogin(t, env.app, "owner@example.com")
	headers := bearer(token)

	num := func(m map[string]any, key string) float64 {
		v, _ := m[key].(float64)
		return v
	}
	mapField := func(m map[string]any, key string) map[string]any {
		v, _ := m[key].(map[string]any)
		return v
	}
	arrField := func(m map[string]any, key string) []any {
		v, _ := m[key].([]any)
		return v
	}

	// stats 13 字段关键值。
	status, stats, raw := readJSON(t, env.app, "/api/v1/read/ledgers/lg1/stats", headers)
	if status != http.StatusOK {
		t.Fatalf("stats = %d %s", status, raw)
	}
	if num(stats, "transaction_count") != 4 || num(stats, "transaction_total") != 4 ||
		num(stats, "budget_count") != 1 || num(stats, "budget_total") != 1 ||
		num(stats, "account_count") != 1 || num(stats, "category_count") != 2 ||
		num(stats, "tag_count") != 1 || num(stats, "attachment_count") != 0 ||
		num(stats, "category_attachment_total") != 0 {
		t.Fatalf("stats 值 = %v", stats)
	}

	// 分析接口：month / year / all / natural_month / tz。
	cases := []struct {
		query     string
		period    any
		startAt   any
		endAt     any
		seriesLen int
	}{
		{"scope=month&period=2026-06&metric=expense", "2026-06", "2026-06-10T00:00:00+00:00", "2026-07-09T23:59:59+00:00", 3},
		{"scope=year&period=2026&metric=expense", "2026", "2026-01-10T00:00:00+00:00", "2027-01-09T23:59:59+00:00", 1},
		{"scope=all&metric=expense", nil, nil, nil, 1},
		{"scope=month&period=2026-06&metric=expense&natural_month=true", "2026-06", "2026-06-01T00:00:00+00:00", "2026-06-30T23:59:59+00:00", 3},
		{"scope=month&period=2026-06&metric=expense&tz_offset_minutes=480", "2026-06", "2026-06-09T16:00:00+00:00", "2026-07-09T15:59:59+00:00", 3},
	}
	for _, tc := range cases {
		status, body, raw := readJSON(t, env.app, "/api/v1/read/workspace/analytics?"+tc.query, headers)
		if status != http.StatusOK {
			t.Fatalf("analytics %s = %d %s", tc.query, status, raw)
		}
		summary := mapField(body, "summary")
		if num(summary, "transaction_count") != 3 || num(summary, "income_total") != 1000 ||
			num(summary, "expense_total") != 700 || num(summary, "balance") != 300 ||
			num(summary, "distinct_days") != 3 {
			t.Fatalf("analytics %s summary = %v", tc.query, summary)
		}
		rr := mapField(body, "range")
		if rr["period"] != tc.period || rr["start_at"] != tc.startAt || rr["end_at"] != tc.endAt {
			t.Fatalf("analytics %s range = %v", tc.query, rr)
		}
		if len(arrField(body, "series")) != tc.seriesLen {
			t.Fatalf("analytics %s series = %v", tc.query, body["series"])
		}
		if tc.query == "scope=month&period=2026-06&metric=expense" {
			ranks := arrField(body, "category_ranks")
			if len(ranks) != 1 {
				t.Fatalf("analytics ranks = %v", ranks)
			}
			rank := ranks[0].(map[string]any)
			if rank["category_name"] != "午餐" || num(rank, "total") != 700 || num(rank, "tx_count") != 1 {
				t.Fatalf("analytics rank = %v", rank)
			}
		}
	}

	// 净值历史：账户 CNY 1000 初始 + 工资 1000 - 支出 100 - 50，转账 0。
	status, netWorth, raw := readJSON(t, env.app, "/api/v1/read/workspace/net-worth-history", headers)
	if status != http.StatusOK {
		t.Fatalf("net-worth = %d %s", status, raw)
	}
	if netWorth["multi_currency"] != false {
		t.Fatalf("net-worth multi_currency = %v", netWorth)
	}
	series := arrField(netWorth, "series")
	if len(series) != 1 {
		t.Fatalf("net-worth series = %v", series)
	}
	point := series[0].(map[string]any)
	if point["bucket"] != "2026-06" || num(point, "net_worth") != 1850 ||
		num(point, "assets") != 1850 || num(point, "liabilities") != 0 {
		t.Fatalf("net-worth point = %v", point)
	}

	// 汇率 override 关键字段。
	status, overrides, raw := readJSON(t, env.app, "/api/v1/read/exchange-rate-overrides", headers)
	if status != http.StatusOK {
		t.Fatalf("overrides = %d %s", status, raw)
	}
	_ = overrides
	if !strings.Contains(string(raw), `"sync_id":"rate-usd"`) || !strings.Contains(string(raw), `"base_currency":"CNY"`) ||
		!strings.Contains(string(raw), `"quote_currency":"USD"`) || !strings.Contains(string(raw), `"rate":"7.5"`) ||
		!strings.Contains(string(raw), `"updated_at":"2026-06-01T00:00:00+00:00"`) {
		t.Fatalf("overrides = %s", raw)
	}
}

func TestReadHTTPStrictAppRWScope(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) { cfg.AllowAppRWScopes = false }, nil)
	appUser := registerUser(t, env.app, "strict-app@example.com", "app")
	appToken := readStringField(appUser, "access_token")
	webUser := registerUser(t, env.app, "strict-web@example.com", "web")
	webToken := readStringField(webUser, "access_token")

	status, parsed, _ := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(appToken))
	if status != http.StatusForbidden || readStringField(parsed["error"].(map[string]any), "code") != "AUTH_INSUFFICIENT_SCOPE" {
		t.Fatalf("ALLOW_APP_RW_SCOPES=false app token = %d %v", status, parsed)
	}
	status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(webToken))
	if status != http.StatusOK {
		t.Fatalf("ALLOW_APP_RW_SCOPES=false web token = %d %s", status, raw)
	}
}

type failingReadDB struct{ err error }

func (f failingReadDB) WithReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return f.err
}

func TestReadHTTPUnknownError500AndLog(t *testing.T) {
	var logs bytes.Buffer
	env := newReadTestEnvWith(t, nil, func(o *AuthOptions) {
		o.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	user := registerUser(t, env.app, "fail@example.com", "web")
	token := readStringField(user, "access_token")
	app, _, err := Build(Options{
		Config: env.auth.cfg,
		Auth:   env.auth,
		Read:   read.New(failingReadDB{err: errors.New("secret sqlite detail")}),
		Probes: Probes{Config: env.auth.cfg},
	})
	if err != nil {
		t.Fatalf("Build failing read app：%v", err)
	}
	status, parsed, raw := readJSON(t, app, "/api/v1/read/ledgers", bearer(token))
	if status != http.StatusInternalServerError || parsed["detail"] != "Internal server error" {
		t.Fatalf("内部错误响应 = %d %s", status, raw)
	}
	if readStringField(parsed["error"].(map[string]any), "code") != "INTERNAL_ERROR" {
		t.Fatalf("内部错误码 = %v", parsed)
	}
	if strings.Contains(string(raw), "secret sqlite detail") {
		t.Fatalf("响应泄露内部文本：%s", raw)
	}
	if !strings.Contains(logs.String(), "secret sqlite detail") {
		t.Fatalf("内部错误未写入日志：%q", logs.String())
	}
}

func TestReadHTTPPATValidAndExpired(t *testing.T) {
	env := newReadTestEnv(t)
	user := registerUser(t, env.app, "pat-read@example.com", "web")
	webToken := readStringField(user, "access_token")
	createPAT := func(name string, scopes []string) (token, id string) {
		status, created, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats", map[string]any{
			"name": name, "scopes": scopes, "expires_in_days": 1,
		}, bearer(webToken))
		if status != http.StatusCreated {
			t.Fatalf("创建 PAT %s = %d %s", name, status, raw)
		}
		return readStringField(created, "token"), readStringField(created, "id")
	}
	readPAT, readPATID := createPAT("read-pat", []string{"mcp:read"})
	writePAT, writePATID := createPAT("write-pat", []string{"mcp:write"})
	assertPATDenied := func(label, token string) {
		t.Helper()
		status, parsed, raw := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(token))
		if status != http.StatusForbidden {
			t.Fatalf("%s PAT 读 = %d %s", label, status, raw)
		}
		if parsed["detail"] != "PAT can only be used for MCP endpoints" {
			t.Fatalf("%s PAT detail = %v body=%s", label, parsed["detail"], raw)
		}
		errObj, _ := parsed["error"].(map[string]any)
		if readStringField(errObj, "code") != "FORBIDDEN" {
			t.Fatalf("%s PAT error.code = %v", label, errObj["code"])
		}
	}

	assertPATDenied("有效 mcp:read", readPAT)
	assertPATDenied("有效 mcp:write", writePAT)
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`UPDATE personal_access_tokens SET expires_at = ? WHERE id = ?`,
			store.FormatTime(env.now.Add(-time.Hour)), readPATID)
		return err
	})
	if err != nil {
		t.Fatalf("设置 PAT 过期：%v", err)
	}
	assertPATDenied("过期", readPAT)
	err = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`UPDATE personal_access_tokens SET revoked_at = ? WHERE id = ?`,
			store.FormatTime(env.now), writePATID)
		return err
	})
	if err != nil {
		t.Fatalf("设置 PAT 撤销：%v", err)
	}
	assertPATDenied("撤销", writePAT)
	assertPATDenied("不存在", auth.PATPrefix+strings.Repeat("A", 43))
	assertPATDenied("伪造前缀", auth.PATPrefix+"forged")

	// 合法 JWT 的 web_read / app_write 语义不受影响。
	if status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(webToken)); status != http.StatusOK {
		t.Fatalf("合法 web JWT 读 = %d %s", status, raw)
	}
	appUser := registerUser(t, env.app, "pat-app@example.com", "app")
	appToken := readStringField(appUser, "access_token")
	if status, _, raw := readJSON(t, env.app, "/api/v1/read/ledgers", bearer(appToken)); status != http.StatusOK {
		t.Fatalf("合法 app JWT 读 = %d %s", status, raw)
	}
}

func TestReadHTTPProviderErrors(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) { cfg.ExchangeRateProxyEnabled = true }, nil)
	user := registerUser(t, env.app, "provider@example.com", "web")
	token := readStringField(user, "access_token")
	build := func(provider ExchangeRatesProvider) *fiber.App {
		injected, err := NewRead(env.auth, env.svc, WithExchangeRatesProvider(provider))
		if err != nil {
			t.Fatalf("NewRead provider：%v", err)
		}
		app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
		httpx.Install(app, httpx.Deps{})
		registrar, err := NewRegistrar(app, env.auth.cfg.APIPrefixOrDefault(), false)
		if err != nil {
			t.Fatalf("NewRegistrar：%v", err)
		}
		if err := injected.Register(registrar); err != nil {
			t.Fatalf("注册 read：%v", err)
		}
		return app
	}

	// 普通 provider 错误 -> 503。
	app := build(func(ctx context.Context, base string) (any, error) {
		return nil, errors.New("upstream network failure")
	})
	status, parsed, raw := readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusServiceUnavailable {
		t.Fatalf("provider 普通错误 = %d %s", status, raw)
	}
	_ = parsed

	// 非 404/503 的 APIError 也归一到 503，避免透传任意错误状态。
	app = build(func(ctx context.Context, base string) (any, error) {
		return nil, httpx.NewError(http.StatusInternalServerError, "upstream internal")
	})
	status, _, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusServiceUnavailable {
		t.Fatalf("provider 500 APIError = %d %s", status, raw)
	}

	// 允许的 404/503 原样返回。
	app = build(func(ctx context.Context, base string) (any, error) {
		return nil, httpx.NewError(http.StatusNotFound, "exchange rate not found")
	})
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusNotFound || parsed["detail"] != "exchange rate not found" {
		t.Fatalf("provider 404 = %d %s", status, raw)
	}
	app = build(func(ctx context.Context, base string) (any, error) {
		return nil, httpx.NewError(http.StatusServiceUnavailable, "exchange rate upstream unavailable")
	})
	status, parsed, raw = readJSON(t, app, "/api/v1/read/exchange-rates?base=USD", bearer(token))
	if status != http.StatusServiceUnavailable || parsed["detail"] != "exchange rate upstream unavailable" {
		t.Fatalf("provider 503 = %d %s", status, raw)
	}
}
