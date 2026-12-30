package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
)

func annualRequest(
	t *testing.T, app *fiber.App, method, path, token string, body any,
) (int, map[string]any, []byte, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求：%v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s：%v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体：%v", err)
	}
	var parsed map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, raw, resp.Header.Clone()
}

func annualSeedLedger(
	t *testing.T, env *readTestEnv, token, device, externalID, currency string, monthStartDay int,
) {
	t.Helper()
	readPush(t, env, token, device, []map[string]any{
		readChange(externalID, "ledger", externalID, "upsert", map[string]any{
			"syncId": externalID, "ledgerName": "PRIVATE_LEDGER",
			"currency": currency, "monthStartDay": monthStartDay,
		}),
	})
}

func annualPushTransactions(
	t *testing.T, env *readTestEnv, token, device, ledgerID string, changes []map[string]any,
) {
	t.Helper()
	batch := make([]map[string]any, 0, len(changes))
	for i, payload := range changes {
		syncID := "tx-" + strconv.Itoa(i)
		if raw, ok := payload["syncId"].(string); ok {
			syncID = raw
		}
		payload["syncId"] = syncID
		batch = append(batch, readChange(ledgerID, "transaction", syncID, "upsert", payload))
	}
	readPush(t, env, token, device, batch)
}

func TestAnnualStoryScopeBoundsAndPrivacy(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "year@example.org", "app")
	appToken, appDevice := readToken(t, owner)
	webToken := readWebLogin(t, env.app, "year@example.org")
	annualSeedLedger(t, env, appToken, appDevice, "year-test", "CNY", 10)

	url := "/api/v1/read/ledgers/year-test/annual-story?year=2024&zone=Asia/Shanghai"

	status, _, raw, _ := annualRequest(t, env.app, http.MethodGet, url, "", nil)
	if status != http.StatusUnauthorized || !strings.Contains(string(raw), "UNAUTHORIZED") {
		t.Fatalf("匿名读取 = %d %s", status, raw)
	}
	status, parsed, raw, _ := annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/year-test/annual-story?year=2024&zone=Invalid%2FZone", webToken, nil)
	if status != http.StatusUnprocessableEntity || parsed["detail"] != "Invalid time zone" ||
		parsed["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
		t.Fatalf("非法时区 = %d %s", status, raw)
	}
	for _, zone := range []string{"Local", "../etc/passwd", "UTC%2B8"} {
		status, parsed, raw, _ = annualRequest(t, env.app, http.MethodGet,
			"/api/v1/read/ledgers/year-test/annual-story?year=2024&zone="+zone, webToken, nil)
		if status != http.StatusUnprocessableEntity || parsed["detail"] != "Invalid time zone" {
			t.Fatalf("时区 %s = %d %s", zone, status, raw)
		}
	}

	status, _, raw, headers := annualRequest(t, env.app, http.MethodGet, url, webToken, nil)
	if status != http.StatusOK || string(bytes.TrimSpace(raw)) != "null" {
		t.Fatalf("空年度 = %d %s", status, raw)
	}
	if headers.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("空年度 Cache-Control = %q", headers.Get("Cache-Control"))
	}

	changes := []map[string]any{
		{
			"syncId": "PRIVATE_TX_0", "type": "income", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2023-01-09T16:00:00Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
		},
		{
			"syncId": "PRIVATE_TX_1", "type": "expense", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2024-01-09T16:00:00Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
		},
		{
			"syncId": "PRIVATE_TX_2", "type": "expense", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2024-02-29T08:00:00Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
			"excludeFromStats": true,
		},
		{
			"syncId": "PRIVATE_TX_3", "type": "transfer", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2024-06-10T00:00:00Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
		},
		{
			"syncId": "PRIVATE_TX_4", "type": "income", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2025-01-09T15:59:59Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
		},
		{
			"syncId": "PRIVATE_TX_5", "type": "expense", "amount": 1.05, "categoryName": "餐饮",
			"happenedAt": "2025-01-09T16:00:00Z", "note": "PRIVATE_NOTE", "accountName": "PRIVATE_ACCOUNT",
		},
	}
	annualPushTransactions(t, env, appToken, appDevice, "year-test", changes)

	status, data, raw, headers := annualRequest(t, env.app, http.MethodGet, url, webToken, nil)
	if status != http.StatusOK {
		t.Fatalf("年度报告 = %d %s", status, raw)
	}
	if headers.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control = %q", headers.Get("Cache-Control"))
	}
	if strings.Contains(string(raw), "PRIVATE_") {
		t.Fatalf("响应泄露隐私字段：%s", raw)
	}
	if data["schema"] != float64(1) || data["source"] != "web" || data["year"] != float64(2024) ||
		data["currency"] != "CNY" || data["digits"] != float64(2) || data["zone"] != "Asia/Shanghai" ||
		data["start"] != "2024-01-10" || data["firstDay"] != float64(10) ||
		data["through"] != "2025-01-09" || data["fullYear"] != true || data["missing"] != float64(0) {
		t.Fatalf("报告头部 = %v", data)
	}
	if data["entries"] != float64(2) || data["active"] != float64(2) ||
		data["incomeCount"] != float64(1) || data["expenseCount"] != float64(1) ||
		data["monthCount"] != float64(12) {
		t.Fatalf("报告计数 = %v", data)
	}
	days := data["days"].([]any)
	if len(days) != 366 || days[0] != float64(1) || days[len(days)-1] != float64(1) {
		t.Fatalf("days 长度/首尾 = %d %v", len(days), days)
	}
	if !equalJSONStrings(data["totals"], []string{"105", "105"}) ||
		!equalJSONStrings(data["previous"], []string{"105", "0"}) {
		t.Fatalf("totals/previous = %v / %v", data["totals"], data["previous"])
	}
	hours := data["hours"].([]any)
	if hours[0] != float64(1) {
		t.Fatalf("hours[0] = %v", hours[0])
	}
	categories := data["categories"].([]any)
	firstCategory := categories[0].(map[string]any)
	if len(categories) != 1 || firstCategory["name"] != "餐饮" || firstCategory["minor"] != "105" ||
		firstCategory["count"] != float64(1) {
		t.Fatalf("categories = %v", categories)
	}
	months := data["months"].([]any)
	if len(months) != 12 {
		t.Fatalf("months 长度 = %d", len(months))
	}
	firstMonth := months[0].([]any)
	lastMonth := months[11].([]any)
	if firstMonth[1] != "105" || firstMonth[0] != "0" || lastMonth[0] != "105" || lastMonth[1] != "0" {
		t.Fatalf("months 首尾 = %v / %v", firstMonth, lastMonth)
	}
	monthlyDays := data["monthlyDays"].([]any)
	if monthlyDays[0] != float64(1) || monthlyDays[11] != float64(1) {
		t.Fatalf("monthlyDays = %v", monthlyDays)
	}

	status, preview, raw, headers := annualRequest(t, env.app, http.MethodGet,
		url+"&preview=1", webToken, nil)
	if status != http.StatusOK || preview["active"] != float64(2) || preview["entries"] != float64(2) ||
		len(preview) != 2 || headers.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("preview = %d %v %s", status, preview, raw)
	}
	status, _, raw, _ = annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/year-test/annual-story?year=2026&zone=Asia/Shanghai&preview=true", webToken, nil)
	if status != http.StatusOK || string(bytes.TrimSpace(raw)) != "null" {
		t.Fatalf("未到年底 preview = %d %s", status, raw)
	}
	status, _, raw, _ = annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/year-test/annual-story?year=2027&zone=Asia/Shanghai", webToken, nil)
	if status != http.StatusOK || string(bytes.TrimSpace(raw)) != "null" {
		t.Fatalf("未来年份 = %d %s", status, raw)
	}

	for _, query := range []string{
		"year=1900&zone=UTC", "year=9998&zone=UTC", "year=abc&zone=UTC", "zone=UTC",
		"year=2024", "year=2024&zone=", "year=2024&zone=" + strings.Repeat("a", 81),
		"year=2024&zone=UTC&preview=maybe",
	} {
		status, parsed, raw, _ = annualRequest(t, env.app, http.MethodGet,
			"/api/v1/read/ledgers/year-test/annual-story?"+query, webToken, nil)
		if status != http.StatusUnprocessableEntity || parsed["detail"] != "Request validation failed" {
			t.Fatalf("参数 %s = %d %s", query, status, raw)
		}
		validation, ok := parsed["validation"].([]any)
		if !ok || len(validation) == 0 {
			t.Fatalf("参数 %s 缺少 validation：%s", query, raw)
		}
	}

	stranger := registerUser(t, env.app, "stranger@example.org", "app")
	strangerToken, _ := readToken(t, stranger)
	status, parsed, raw, _ = annualRequest(t, env.app, http.MethodGet, url, strangerToken, nil)
	if status != http.StatusNotFound || parsed["detail"] != "Ledger not found" ||
		parsed["error"].(map[string]any)["code"] != "LEDGER_NOT_FOUND" {
		t.Fatalf("非成员读取 = %d %s", status, raw)
	}
}

func TestAnnualStoryAppScopeDisabled(t *testing.T) {
	env := newReadTestEnvWith(t, func(cfg *config.Config) { cfg.AllowAppRWScopes = false }, nil)
	owner := registerUser(t, env.app, "app-scope@example.org", "app")
	token, device := readToken(t, owner)
	annualSeedLedger(t, env, token, device, "scope-ledger", "CNY", 1)
	url := "/api/v1/read/ledgers/scope-ledger/annual-story?year=2024&zone=UTC"
	status, _, raw, _ := annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusForbidden || !strings.Contains(string(raw), "AUTH_INSUFFICIENT_SCOPE") {
		t.Fatalf("关闭 app 读写后 app token 读取 = %d %s", status, raw)
	}
	status, _, raw, _ = annualRequest(t, env.app, http.MethodGet, url, "", nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("匿名读取 = %d %s", status, raw)
	}
}

func TestAnnualStoryOwnerCategoryHierarchyOnSharedLedger(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "cat-owner@example.org", "app")
	ownerToken, ownerDevice := readToken(t, owner)
	ownerID := readUserID(t, owner)
	annualSeedLedger(t, env, ownerToken, ownerDevice, "shared-cat", "CNY", 1)
	readPush(t, env, ownerToken, ownerDevice, []map[string]any{
		readChange(nil, "category", "owner-food", "upsert", map[string]any{
			"syncId": "owner-food", "name": "餐饮", "kind": "expense", "level": 1,
		}),
		readChange(nil, "category", "owner-lunch", "upsert", map[string]any{
			"syncId": "owner-lunch", "name": "午餐", "kind": "expense", "level": 2,
			"parentSyncId": "owner-food", "parentName": "餐饮",
		}),
	})
	annualPushTransactions(t, env, ownerToken, ownerDevice, "shared-cat", []map[string]any{
		{
			"syncId": "shared-tx", "type": "expense", "amount": 12.34, "categoryName": "午餐",
			"categoryId": "owner-lunch", "categoryKind": "expense",
			"happenedAt": "2024-03-01T00:00:00Z",
		},
	})
	editor := registerUser(t, env.app, "cat-editor@example.org", "app")
	editorToken, editorDevice := readToken(t, editor)
	editorID := readUserID(t, editor)
	readPush(t, env, editorToken, editorDevice, []map[string]any{
		readChange(nil, "category", "editor-food", "upsert", map[string]any{
			"syncId": "editor-food", "name": "编辑分类", "kind": "expense", "level": 1,
		}),
	})
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id = 'shared-cat' AND user_id = ?`,
			editorID, httpx.FormatTime(env.now), ownerID)
		return err
	})
	if err != nil {
		t.Fatalf("写入共享成员：%v", err)
	}
	status, data, raw, _ := annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/shared-cat/annual-story?year=2024&zone=Asia/Shanghai", editorToken, nil)
	if status != http.StatusOK {
		t.Fatalf("共享成员读取 = %d %s", status, raw)
	}
	categories := data["categories"].([]any)
	if len(categories) != 1 || categories[0].(map[string]any)["name"] != "餐饮" ||
		categories[0].(map[string]any)["minor"] != "1234" {
		t.Fatalf("共享账本分类标签 = %v", categories)
	}
}

func TestAnnualStoryPartialYearAndPreviousClamp(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "partial@example.org", "app")
	token, device := readToken(t, owner)
	annualSeedLedger(t, env, token, device, "partial-ledger", "CNY", 10)
	annualPushTransactions(t, env, token, device, "partial-ledger", []map[string]any{
		{
			"syncId": "prior-in", "type": "income", "amount": 1.00, "categoryName": "工资",
			"happenedAt": "2025-01-09T16:00:00Z",
		},
		{
			"syncId": "prior-edge-out", "type": "expense", "amount": 9.99, "categoryName": "边界",
			"happenedAt": "2025-06-20T12:00:00Z",
		},
		{
			"syncId": "prior-edge-in", "type": "expense", "amount": 2.00, "categoryName": "边界",
			"happenedAt": "2025-06-20T11:59:59Z",
		},
		{
			"syncId": "current-in", "type": "expense", "amount": 3.00, "categoryName": "本期",
			"happenedAt": "2026-06-20T11:59:59Z",
		},
		{
			"syncId": "current-out", "type": "expense", "amount": 4.00, "categoryName": "超出",
			"happenedAt": "2026-06-20T12:00:00Z",
		},
	})
	status, data, raw, _ := annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/partial-ledger/annual-story?year=2026&zone=Asia/Shanghai", token, nil)
	if status != http.StatusOK {
		t.Fatalf("部分年度 = %d %s", status, raw)
	}
	if data["fullYear"] != false || data["start"] != "2026-01-10" || data["through"] != "2026-06-20" ||
		data["monthCount"] != float64(6) || data["entries"] != float64(1) || data["active"] != float64(1) {
		t.Fatalf("部分年度头部 = %v", data)
	}
	if len(data["days"].([]any)) != 365 {
		t.Fatalf("days 长度 = %d", len(data["days"].([]any)))
	}
	if !equalJSONStrings(data["totals"], []string{"0", "300"}) ||
		!equalJSONStrings(data["previous"], []string{"100", "200"}) {
		t.Fatalf("部分年度 totals/previous = %v / %v", data["totals"], data["previous"])
	}
	hours := data["hours"].([]any)
	if hours[19] != float64(1) {
		t.Fatalf("本地小时 = %v", hours)
	}
	monthlyDays := data["monthlyDays"].([]any)
	if monthlyDays[5] != float64(1) {
		t.Fatalf("monthlyDays = %v", monthlyDays)
	}
}

func TestAnnualStoryDSTDateAndHourAttribution(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "dst@example.org", "app")
	token, device := readToken(t, owner)
	annualSeedLedger(t, env, token, device, "dst-ledger", "CNY", 1)
	annualPushTransactions(t, env, token, device, "dst-ledger", []map[string]any{
		{
			"syncId": "dst-1", "type": "expense", "amount": 10.00, "categoryName": "DST",
			"happenedAt": "2024-03-10T06:30:00Z",
		},
		{
			"syncId": "dst-2", "type": "expense", "amount": 10.00, "categoryName": "DST",
			"happenedAt": "2024-03-10T07:30:00Z",
		},
	})
	status, data, raw, _ := annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/dst-ledger/annual-story?year=2024&zone=America%2FNew_York", token, nil)
	if status != http.StatusOK {
		t.Fatalf("DST 年度 = %d %s", status, raw)
	}
	if data["entries"] != float64(2) || data["active"] != float64(1) {
		t.Fatalf("DST 计数 = %v", data)
	}
	days := data["days"].([]any)
	if len(days) != 366 || days[69] != float64(2) {
		t.Fatalf("DST 日归属 = %v", data["days"])
	}
	hours := data["hours"].([]any)
	if hours[1] != float64(1) || hours[3] != float64(1) {
		t.Fatalf("DST 小时归属 = %v", hours)
	}
	if !equalJSONStrings(data["totals"], []string{"0", "2000"}) {
		t.Fatalf("DST totals = %v", data["totals"])
	}
}

func TestAnnualStoryLargeInputAndMissingCurrency(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "bulk@example.org", "app")
	token, device := readToken(t, owner)
	ownerID := readUserID(t, owner)
	annualSeedLedger(t, env, token, device, "bulk-ledger", "CNY", 1)

	var ledgerID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = ?`, "bulk-ledger").Scan(&ledgerID); err != nil {
		t.Fatalf("查账本 id：%v", err)
	}
	const bulkRows = 10001
	err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(context.Background(), `
			INSERT INTO read_tx_projection
				(ledger_id, sync_id, user_id, tx_type, amount, happened_at)
			VALUES (?, ?, ?, 'expense', 0.03, '2024-02-29 00:00:00.000000')`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := range bulkRows {
			if _, err := stmt.ExecContext(context.Background(), ledgerID, "bulk-"+strconv.Itoa(i), ownerID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("写入批量交易：%v", err)
	}
	url := "/api/v1/read/ledgers/bulk-ledger/annual-story?year=2024&zone=Asia/Shanghai"
	status, data, raw, _ := annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusOK {
		t.Fatalf("批量读取 = %d %s", status, raw)
	}
	if data["entries"] != float64(bulkRows) || !equalJSONStrings(data["totals"], []string{"0", "30003"}) ||
		data["active"] != float64(1) || data["previous"] != nil {
		t.Fatalf("批量头部 = entries=%v totals=%v active=%v previous=%v",
			data["entries"], data["totals"], data["active"], data["previous"])
	}
	months, ok := data["months"].([]any)
	if !ok || len(months) != 12 {
		t.Fatalf("批量 months = %v", data["months"])
	}
	categories := data["categories"].([]any)
	if len(categories) != 1 || categories[0].(map[string]any)["name"] != "未分类" ||
		categories[0].(map[string]any)["minor"] != "30003" {
		t.Fatalf("批量 categories = %v", categories)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO read_tx_projection
				(ledger_id, sync_id, user_id, tx_type, amount, happened_at, currency_code)
			VALUES (?, 'foreign', ?, 'expense', 0.03, '2024-02-29 00:00:00.000000', 'USD')`,
			ledgerID, ownerID)
		return err
	}); err != nil {
		t.Fatalf("写入外币缺失交易：%v", err)
	}
	status, data, raw, _ = annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusOK {
		t.Fatalf("外币缺失读取 = %d %s", status, raw)
	}
	if data["entries"] != float64(bulkRows+1) || data["missing"] != float64(1) ||
		data["months"] != nil || data["totals"] != nil || data["previous"] != nil {
		t.Fatalf("外币缺失头部 = %v", data)
	}
	missingCategories, ok := data["categories"].([]any)
	if !ok || len(missingCategories) != 0 {
		t.Fatalf("外币缺失 categories = %v", data["categories"])
	}
}

func TestAnnualStoryPreviousOnlyMissingCurrency(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "prev-missing@example.org", "app")
	token, device := readToken(t, owner)
	annualSeedLedger(t, env, token, device, "prev-missing", "CNY", 1)
	annualPushTransactions(t, env, token, device, "prev-missing", []map[string]any{
		{
			"syncId": "current", "type": "expense", "amount": 5.00, "categoryName": "本期",
			"happenedAt": "2024-03-01T00:00:00Z",
		},
		{
			"syncId": "prior-foreign", "type": "income", "amount": 5.00, "categoryName": "上期",
			"happenedAt": "2023-03-01T00:00:00Z", "currencyCode": "USD",
		},
	})
	status, data, raw, _ := annualRequest(t, env.app, http.MethodGet,
		"/api/v1/read/ledgers/prev-missing/annual-story?year=2024&zone=UTC", token, nil)
	if status != http.StatusOK {
		t.Fatalf("上期外币缺失 = %d %s", status, raw)
	}
	if data["missing"] != float64(0) || data["previous"] != nil ||
		!equalJSONStrings(data["totals"], []string{"0", "500"}) || data["months"] == nil {
		t.Fatalf("上期外币缺失响应 = %s", raw)
	}
	if len(data["categories"].([]any)) != 1 {
		t.Fatalf("上期外币缺失 categories = %v", data["categories"])
	}
}

func TestAnnualStoryInvalidData(t *testing.T) {
	env := newReadTestEnv(t)
	owner := registerUser(t, env.app, "invalid-data@example.org", "app")
	token, device := readToken(t, owner)
	annualSeedLedger(t, env, token, device, "invalid-ledger", "CNY", 1)
	annualPushTransactions(t, env, token, device, "invalid-ledger", []map[string]any{
		{"syncId": "ok", "type": "expense", "amount": 1.00, "happenedAt": "2024-03-01T00:00:00Z"},
	})
	url := "/api/v1/read/ledgers/invalid-ledger/annual-story?year=2024&zone=UTC"
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `UPDATE ledgers SET currency = 'US' WHERE external_id = 'invalid-ledger'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, parsed, raw, _ := annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusUnprocessableEntity || parsed["detail"] != "Invalid annual report data" {
		t.Fatalf("非法币种 = %d %s", status, raw)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `UPDATE ledgers SET currency = 'CNY', month_start_day = 31 WHERE external_id = 'invalid-ledger'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, parsed, raw, _ = annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusUnprocessableEntity || parsed["detail"] != "Invalid annual report data" {
		t.Fatalf("非法起始日 = %d %s", status, raw)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `UPDATE ledgers SET month_start_day = 1 WHERE external_id = 'invalid-ledger'`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(context.Background(), `UPDATE read_tx_projection SET amount = -1 WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id = 'invalid-ledger')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, parsed, raw, _ = annualRequest(t, env.app, http.MethodGet, url, token, nil)
	if status != http.StatusUnprocessableEntity || parsed["detail"] != "Invalid annual report data" {
		t.Fatalf("负金额 = %d %s", status, raw)
	}
}

func TestAnnualMoneyCurrencyDigitsAndBreakdown(t *testing.T) {
	for currency, want := range map[string]int{
		"JPY": 0, "BIF": 0, "KWD": 3, "BHD": 3, "CLF": 4, "UYW": 4, "CNY": 2, "USD": 2,
	} {
		if got := annualCurrencyDigits(currency); got != want {
			t.Fatalf("digits(%s) = %d want %d", currency, got, want)
		}
	}
	for _, tc := range []struct {
		value float64
		scale int64
		want  int64
	}{
		{1.05, 100, 105},
		{1.005, 100, 101},
		{2.675, 100, 268},
		{0.03, 100, 3},
		{7.21, 100, 721},
		{1.005, 1000, 1005},
		{1.00005, 10000, 10001},
		{100, 1, 100},
		{1e15, 1, 1_000_000_000_000_000},
		{0, 100, 0},
	} {
		got, err := annualMoneyMinor(tc.value, tc.scale)
		if err != nil || got != tc.want {
			t.Fatalf("money(%v,%d) = %d err=%v want %d", tc.value, tc.scale, got, err, tc.want)
		}
	}
	for _, value := range []float64{-0.01, math.NaN(), math.Inf(1), 1e15 + 1} {
		if _, err := annualMoneyMinor(value, 100); err == nil {
			t.Fatalf("money(%v) 应拒绝", value)
		}
	}
	if _, err := annualMoneyMinor(1e15, 10000); err == nil {
		t.Fatalf("超出 int64 的 minor 应拒绝")
	}

	groups := map[string]annualGroup{
		"a": {minor: 900, count: 2}, "b": {minor: 800, count: 1}, "c": {minor: 700, count: 1},
		"d": {minor: 600, count: 1}, "e": {minor: 500, count: 1}, "f": {minor: 400, count: 1},
		"g": {minor: 100, count: 1},
	}
	breakdown := annualExpenseBreakdown(groups)
	if len(breakdown) != 5 || breakdown[0].Name != "a" || breakdown[3].Name != "d" ||
		breakdown[4].Name != "其余分类" || breakdown[4].Minor != "1000" || breakdown[4].Count != 3 {
		t.Fatalf("breakdown = %+v", breakdown)
	}
	if label := annualSafeLabel(" \x00可\x07见\u200b名字1234567890abcdef "); label != "可见名字1234567890ab" {
		t.Fatalf("safe label = %q", label)
	}
	if label := annualSafeLabel(" \x00\x01 "); label != "未分类" {
		t.Fatalf("空 safe label = %q", label)
	}
}

func TestAnnualStoryBoundsAt(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := annualStoryBoundsAt(1900, 1, loc, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, errAnnualProblem) {
		t.Fatalf("年份下界 err = %v", err)
	}
	if _, err := annualStoryBoundsAt(2024, 29, loc, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, errAnnualProblem) {
		t.Fatalf("起始日 err = %v", err)
	}
	if _, err := annualStoryBoundsAt(2024, 0, loc, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, errAnnualProblem) {
		t.Fatalf("起始日 0 err = %v", err)
	}
	if _, err := annualStoryBoundsAt(2025, 10, loc, time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC)); !errors.Is(err, errAnnualEmptyYear) {
		t.Fatalf("年度未开始 err = %v", err)
	}
	// 2024-02-29 的上一比较期在 2023 年截到 2 月 28 日。
	bounds, err := annualStoryBoundsAt(2024, 1, time.UTC, time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2023, 2, 28, 12, 0, 0, 0, time.UTC); !bounds.previousEnd.Equal(want) {
		t.Fatalf("闰日 previousEnd = %v want %v", bounds.previousEnd, want)
	}
	full, err := annualStoryBoundsAt(2024, 10, loc, time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !full.cutoff.Equal(full.stop) || !full.previousEnd.Equal(time.Date(2024, 1, 10, 0, 0, 0, 0, loc)) {
		t.Fatalf("完整年度边界 = %+v", full)
	}
}

func equalJSONStrings(value any, want []string) bool {
	items, ok := value.([]any)
	if !ok || len(items) != len(want) {
		return false
	}
	for i, item := range items {
		if item != want[i] {
			return false
		}
	}
	return true
}
