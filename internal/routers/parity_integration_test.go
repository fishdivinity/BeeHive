package routers

// 双实现 Golden：全部期望由 CPython 3.13.17 标准库 json/sha256 独立生成，
// 生成脚本 scripts/qa/gen_parity_goldens.py（测试运行不依赖 Python）。
// 数据库 JSON 列按 db_semantic 比较（严格区分 int/float、null/缺键、
// 数组顺序，仅允许 allowlist 登记的对象键顺序差异）；文件/校验字节与有序内容逐字节。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func parityPostRaw(t *testing.T, app *fiber.App, token, method, path, body string, headers map[string]string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, raw
}

func parityDecodeNumber(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode JSON %q: %v", raw, err)
	}
	return v
}

func parityCompareNumberJSON(t *testing.T, got, want any, path string) {
	t.Helper()
	switch g := got.(type) {
	case map[string]any:
		w, ok := want.(map[string]any)
		if !ok {
			t.Fatalf("%s: got object, want %T", path, want)
		}
		if len(g) != len(w) {
			t.Fatalf("%s: key count got=%d want=%d\n got=%v\nwant=%v", path, len(g), len(w), paritySortedKeys(g), paritySortedKeys(w))
		}
		for k, gv := range g {
			wv, exists := w[k]
			if !exists {
				t.Fatalf("%s: unexpected key %q (got keys %v)", path, k, paritySortedKeys(g))
			}
			parityCompareNumberJSON(t, gv, wv, path+"."+k)
		}
	case []any:
		w, ok := want.([]any)
		if !ok {
			t.Fatalf("%s: got array, want %T", path, want)
		}
		if len(g) != len(w) {
			t.Fatalf("%s: array len got=%d want=%d\n got=%v\nwant=%v", path, len(g), len(w), g, w)
		}
		for i := range g {
			parityCompareNumberJSON(t, g[i], w[i], fmt.Sprintf("%s[%d]", path, i))
		}
	case json.Number:
		w, ok := want.(json.Number)
		if !ok || g.String() != w.String() {
			t.Fatalf("%s: number token got=%q want=%v (int/float 类型必须一致)", path, g.String(), want)
		}
	default:
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got=%#v want=%#v", path, got, want)
		}
	}
}

func paritySortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// parityAssertSemanticJSON 按数据库 JSON 语义比较：对象键序不敏感，数字 token 必须逐字相同
// （5 与 5.0 不同）、null/缺键不同、数组顺序严格。
func parityAssertSemanticJSON(t *testing.T, gotRaw, wantRaw, what string) {
	t.Helper()
	got := parityDecodeNumber(t, []byte(gotRaw))
	want := parityDecodeNumber(t, []byte(wantRaw))
	parityCompareNumberJSON(t, got, want, what)
}

func parityAssertToken(t *testing.T, raw, what string, path []string, want string) {
	t.Helper()
	node := parityDecodeNumber(t, []byte(raw))
	for _, p := range path {
		switch cur := node.(type) {
		case map[string]any:
			next, ok := cur[p]
			if !ok {
				t.Fatalf("%s: path %v missing key %q", what, path, p)
			}
			node = next
		case []any:
			var idx int
			if _, err := fmt.Sscanf(p, "%d", &idx); err != nil || idx < 0 || idx >= len(cur) {
				t.Fatalf("%s: path %v bad index %q", what, path, p)
			}
			node = cur[idx]
		default:
			t.Fatalf("%s: path %v: not container at %q: %v", what, path, p, node)
		}
	}
	n, ok := node.(json.Number)
	if !ok || n.String() != want {
		t.Fatalf("%s: path %v number token got=%v want=%q", what, path, node, want)
	}
}

func parityQueryRaw(t *testing.T, db *sql.DB, query string, args ...any) (string, bool) {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&s); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return s.String, s.Valid
}

func parityQuoteJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := pyjson.Marshal(s, func() pyjson.Options {
		o := pyjson.DefaultOptions()
		o.EnsureASCII = false
		return o
	}())
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	return string(b)
}

// ---- 1) 同步 push / changed_fields / pull ----

func TestParitySyncPushNumbersChangedFieldsHTTP(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	token, userID := env.register("parity-sync@example.com", "app")
	deviceID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, userID)
	if deviceID == "" {
		t.Fatal("missing device")
	}
	status, raw := parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers",
		`{"ledger_id":"L01","ledger_name":"Main","currency":"CNY"}`, map[string]string{"X-Device-ID": deviceID})
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}
	// Python oracle: json.dumps(payload)（ensure_ascii=True、int/float 保留）+ 推送注入的 actor。
	syncWantPayload := `{"syncId": "tx-sync-1", "type": "expense", "amount": 12, "startDay": 5, "ratio": 1.5, "happenedAt": "2026-01-02T03:03:05+00:00", "note": "\u4e2d\u6587<&>", "excludeFromStats": true, "excludeFromBudget": false, "attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5}], "count": 7, "big": 9007199254740993}`
	syncWantPayload = strings.TrimSuffix(syncWantPayload, "}") +
		fmt.Sprintf(`, "createdByUserId": %q, "updatedByUserId": %q}`, userID, userID)
	pushBody := fmt.Sprintf(`{"device_id":%q,"return_results":true,"changes":[{"operation_id":"op-sync-1","ledger_id":"L01","entity_type":"transaction","entity_sync_id":"tx-sync-1","action":"upsert","payload":{"syncId":"tx-sync-1","type":"expense","amount":12,"startDay":5,"ratio":1.5,"happenedAt":"2026-01-02T03:03:05+00:00","note":"中文<&>","excludeFromStats":true,"excludeFromBudget":false,"attachments":[{"cloudFileId":"f1","sizeBytes":123,"ratio":1.5}],"count":7,"big":9007199254740993},"updated_at":"2026-01-02T03:04:04+00:00"}]}`, deviceID)
	status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/sync/push", pushBody, nil)
	if status != http.StatusOK {
		t.Fatalf("push = %d %s", status, raw)
	}
	gotChange, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM change_log WHERE entity_type='transaction' AND entity_sync_id='tx-sync-1' ORDER BY seq DESC LIMIT 1`)
	parityAssertSemanticJSON(t, gotChange, syncWantPayload, "sync push change_log.payload")
	gotEntity, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM entity WHERE entity_type='transaction' AND sync_id='tx-sync-1'`)
	if gotEntity != gotChange {
		t.Fatalf("entity.payload != change_log.payload\n got=%s\nwant=%s", gotEntity, gotChange)
	}
	if strings.Contains(gotChange, "中文") || !strings.Contains(gotChange, `\u4e2d\u6587`) {
		t.Fatalf("SQLAlchemy JSON column must default ensure_ascii=True: %s", gotChange)
	}
	if !strings.Contains(gotChange, `"startDay": 5,`) || !strings.Contains(gotChange, `"amount": 12,`) ||
		strings.Contains(gotChange, `"startDay": 5.0`) || strings.Contains(gotChange, `"sizeBytes": 123.0`) ||
		!strings.Contains(gotChange, `"big": 9007199254740993`) {
		t.Fatalf("sync push numeric tokens lost: %s", gotChange)
	}
	gotAtt, ok := parityQueryRaw(t, env.store.DB(), `SELECT attachments_json FROM read_tx_projection WHERE sync_id='tx-sync-1'`)
	if !ok {
		t.Fatal("missing sync projection attachments_json")
	}
	parityAssertSemanticJSON(t, gotAtt, `[{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5}]`, "sync projection attachments_json")
	if strings.Contains(gotAtt, `123.0`) || !strings.Contains(gotAtt, `"sizeBytes": 123`) {
		t.Fatalf("projection attachments numeric tokens = %s", gotAtt)
	}

	// changed_fields 部分更新：patch 中的整数 20 必须是 int，附件内 123 保持 int；replay 不新增行。
	changedBody := fmt.Sprintf(`{"device_id":%q,"return_results":true,"changes":[{"operation_id":"op-sync-2","changed_fields":["amount","note"],"ledger_id":"L01","entity_type":"transaction","entity_sync_id":"tx-sync-1","action":"upsert","payload":{"amount":20,"note":"更新<&>"},"updated_at":"2026-01-02T03:04:05+00:00"}]}`, deviceID)
	status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/sync/push", changedBody, nil)
	if status != http.StatusOK {
		t.Fatalf("changed_fields push = %d %s", status, raw)
	}
	var changeCount int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log WHERE entity_type='transaction' AND entity_sync_id='tx-sync-1'`).Scan(&changeCount); err != nil || changeCount != 2 {
		t.Fatalf("changed_fields change rows = %d err=%v want 2", changeCount, err)
	}
	gotChanged, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM change_log WHERE entity_type='transaction' AND entity_sync_id='tx-sync-1' ORDER BY seq DESC LIMIT 1`)
	changedNode := parityDecodeNumber(t, []byte(gotChanged)).(map[string]any)
	if n, ok := changedNode["amount"].(json.Number); !ok || n.String() != "20" {
		t.Fatalf("changed_fields amount token = %#v want int 20 (%s)", changedNode["amount"], gotChanged)
	}
	if changedNode["note"] != "更新<&>" {
		t.Fatalf("changed_fields note = %#v", changedNode["note"])
	}
	if !strings.Contains(gotChanged, `"sizeBytes": 123`) || strings.Contains(gotChanged, `"sizeBytes": 123.0`) {
		t.Fatalf("changed_fields attachment lost int: %s", gotChanged)
	}
	gotAtt2, _ := parityQueryRaw(t, env.store.DB(), `SELECT attachments_json FROM read_tx_projection WHERE sync_id='tx-sync-1'`)
	if gotAtt2 != gotAtt {
		t.Fatalf("changed_fields rewrote attachments_json: got=%s want=%s", gotAtt2, gotAtt)
	}

	// 同 operation_id 重放：accepted 且同 change_id，不新增 change_log。
	status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/sync/push", changedBody, nil)
	if status != http.StatusOK {
		t.Fatalf("replay push = %d %s", status, raw)
	}
	rep := parityDecodeNumber(t, raw).(map[string]any)
	if rep["accepted"].(json.Number).String() != "1" {
		t.Fatalf("replay response = %s", raw)
	}
	var afterCount int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log WHERE entity_type='transaction' AND entity_sync_id='tx-sync-1'`).Scan(&afterCount); err != nil || afterCount != 2 {
		t.Fatalf("replay created change rows: %d err=%v", afterCount, err)
	}

	// /sync/pull 回读：payload 数字 token 保持 int（20，不是 20.0）。
	status, raw = parityPostRaw(t, env.app, token, http.MethodGet, "/api/v1/sync/pull?since=0&device_id="+deviceID, "", nil)
	if status != http.StatusOK {
		t.Fatalf("pull = %d %s", status, raw)
	}
	pullDoc := parityDecodeNumber(t, raw).(map[string]any)
	changes := pullDoc["changes"].([]any)
	var found bool
	var latestAmount json.Number
	for _, item := range changes {
		m := item.(map[string]any)
		if m["entity_sync_id"] == "tx-sync-1" {
			payload := m["payload"].(map[string]any)
			n, ok := payload["amount"].(json.Number)
			if !ok {
				t.Fatalf("pull payload amount = %#v", payload["amount"])
			}
			latestAmount = n
			found = true
		}
	}
	if !found {
		t.Fatalf("pull missing tx-sync-1: %s", raw)
	}
	if latestAmount.String() != "20" {
		t.Fatalf("pull latest payload amount = %q want int 20", latestAmount.String())
	}
}

// ---- 2) write 创建 + PATCH 未改动的附件 + 幂等响应 ----

func TestParityWriteAttachmentNumbersHTTP(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	token, userID := env.register("parity-write@example.com", "app")
	deviceID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, userID)
	status, raw := parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers",
		`{"ledger_id":"L01","ledger_name":"主账本","currency":"CNY"}`, map[string]string{"X-Device-ID": deviceID})
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}
	createBody := `{"base_change_id":0,"tx_type":"expense","amount":12,"happened_at":"2026-01-02T03:04:05Z","note":"午餐<&>","attachments":[{"cloudFileId":"f1","sizeBytes":123,"ratio":1.5,"note":"中文"}],"exclude_from_stats":false,"exclude_from_budget":false}`
	status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers/L01/transactions", createBody,
		map[string]string{"X-Device-ID": deviceID, "Idempotency-Key": "idem-tx-1"})
	if status != http.StatusOK {
		t.Fatalf("create tx = %d %s", status, raw)
	}
	created := parityDecodeNumber(t, raw).(map[string]any)
	txID, _ := created["entity_id"].(string)
	if txID == "" {
		t.Fatalf("create tx missing entity_id: %s", raw)
	}
	wantAttJSON := `[{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "\u4e2d\u6587"}]`
	wantCreateWire := fmt.Sprintf(`{"syncId": %q, "type": "expense", "amount": 12.0, "happenedAt": "2026-01-02T03:04:05+00:00", "excludeFromStats": false, "excludeFromBudget": false, "note": "\u5348\u9910<&>", "attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "\u4e2d\u6587"}], "createdByUserId": %q, "updatedByUserId": %q, "tags": "", "tagIds": [], "fromAccountId": null, "fromAccountName": null, "toAccountId": null, "toAccountName": null}`, txID, userID, userID)
	gotCreate, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM change_log WHERE entity_type='transaction' AND entity_sync_id=? ORDER BY seq DESC LIMIT 1`, txID)
	parityAssertSemanticJSON(t, gotCreate, wantCreateWire, "write create change_log.payload")
	// 附件内层保持请求键序（cloudFileId,sizeBytes,ratio,note）与整数 123；wire 与投影列逐字节 Golden。
	wantAttFragment := `"attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "\u4e2d\u6587"}]`
	if !strings.Contains(gotCreate, wantAttFragment) {
		t.Fatalf("write create wire attachment fragment missing/order changed:\n got=%s\nwant fragment=%s", gotCreate, wantAttFragment)
	}
	gotAtt, ok := parityQueryRaw(t, env.store.DB(), `SELECT attachments_json FROM read_tx_projection WHERE sync_id=?`, txID)
	if !ok || gotAtt != wantAttJSON {
		t.Fatalf("write create attachments_json\n got=%s (%v)\nwant=%s", gotAtt, ok, wantAttJSON)
	}
	// 写幂等 response_json：Python 3.13.17 oracle（int 0/2、bool false、固定时间）。
	wantRespJSON := fmt.Sprintf(`{"ledger_id": "L01", "base_change_id": 0, "new_change_id": 2, "server_timestamp": "2026-01-02T03:04:05+00:00", "idempotency_replayed": false, "entity_id": %q}`, txID)
	gotRespJSON, ok := parityQueryRaw(t, env.store.DB(), `SELECT response_json FROM sync_push_idempotency WHERE user_id=? AND device_id=? AND idempotency_key='idem-tx-1'`, userID, deviceID)
	if !ok {
		t.Fatal("missing write idempotency response_json")
	}
	parityAssertSemanticJSON(t, gotRespJSON, wantRespJSON, "write response_json")
	if !strings.Contains(gotRespJSON, `"base_change_id": 0,`) || !strings.Contains(gotRespJSON, `"new_change_id": 2,`) ||
		strings.Contains(gotRespJSON, `"new_change_id": 2.0`) {
		t.Fatalf("write response_json numeric tokens = %s", gotRespJSON)
	}
	// 幂等重放：响应 idempotency_replayed=true，response_json 不变、无新 change。
	status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers/L01/transactions", createBody,
		map[string]string{"X-Device-ID": deviceID, "Idempotency-Key": "idem-tx-1"})
	if status != http.StatusOK {
		t.Fatalf("replay tx = %d %s", status, raw)
	}
	replay := parityDecodeNumber(t, raw).(map[string]any)
	if replay["idempotency_replayed"] != true {
		t.Fatalf("write replay body = %s", raw)
	}
	gotRespJSON2, _ := parityQueryRaw(t, env.store.DB(), `SELECT response_json FROM sync_push_idempotency WHERE user_id=? AND device_id=? AND idempotency_key='idem-tx-1'`, userID, deviceID)
	if gotRespJSON2 != gotRespJSON {
		t.Fatalf("replay rewrote response_json:\n got=%s\nwant=%s", gotRespJSON2, gotRespJSON)
	}
	// PATCH 仅改 note（未触碰附件）：投影回读再编码后 123 仍为 int，内层键序不变。
	patchBody := `{"base_change_id":0,"note":"改<&>"}`
	status, raw = parityPostRaw(t, env.app, token, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID, patchBody,
		map[string]string{"X-Device-ID": deviceID})
	if status != http.StatusOK {
		t.Fatalf("patch tx = %d %s", status, raw)
	}
	gotPatch, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM change_log WHERE entity_type='transaction' AND entity_sync_id=? ORDER BY seq DESC LIMIT 1`, txID)
	wantPatchWire := fmt.Sprintf(`{"syncId": %q, "type": "expense", "amount": 12.0, "happenedAt": "2026-01-02T03:04:05+00:00", "excludeFromStats": false, "excludeFromBudget": false, "note": "\u6539<&>", "attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "\u4e2d\u6587"}], "createdByUserId": %q, "updatedByUserId": %q, "tags": "", "tagIds": [], "fromAccountId": null, "fromAccountName": null, "toAccountId": null, "toAccountName": null}`, txID, userID, userID)
	parityAssertSemanticJSON(t, gotPatch, wantPatchWire, "write PATCH change_log.payload")
	if !strings.Contains(gotPatch, wantAttFragment) || strings.Contains(gotPatch, `"sizeBytes": 123.0`) {
		t.Fatalf("write PATCH rewrote attachment numbers/order: %s", gotPatch)
	}
	gotAttAfter, _ := parityQueryRaw(t, env.store.DB(), `SELECT attachments_json FROM read_tx_projection WHERE sync_id=?`, txID)
	if gotAttAfter != wantAttJSON {
		t.Fatalf("write PATCH attachments_json changed:\n got=%s\nwant=%s", gotAttAfter, wantAttJSON)
	}
}

// ---- 3) /sync/full 内嵌 content（ordered builder 逐字节） ----

func TestParitySyncFullContentHTTPOracle(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	token, userID := env.register("parity-full@example.com", "app")
	deviceID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, userID)
	hdr := map[string]string{"X-Device-ID": deviceID}
	writeID := func(path, body string) string {
		t.Helper()
		status, raw := parityPostRaw(t, env.app, token, http.MethodPost, path, body, hdr)
		if status != http.StatusOK {
			t.Fatalf("POST %s = %d %s", path, status, raw)
		}
		m := parityDecodeNumber(t, raw).(map[string]any)
		id, _ := m["entity_id"].(string)
		return id
	}
	if id := writeID("/api/v1/write/ledgers", `{"ledger_id":"LEF","ledger_name":"日常账本","currency":"CNY","month_start_day":1}`); id != "LEF" {
		t.Fatalf("ledger id = %q", id)
	}
	accID := writeID("/api/v1/write/ledgers/LEF/accounts", `{"base_change_id":0,"name":"现金","account_type":"cash","currency":"CNY","initial_balance":100}`)
	catID := writeID("/api/v1/write/ledgers/LEF/categories", `{"base_change_id":0,"name":"餐饮","kind":"expense","level":1,"sort_order":1}`)
	tagID := writeID("/api/v1/write/ledgers/LEF/tags", `{"base_change_id":0,"name":"午餐","color":"#FF0000"}`)
	budID := writeID("/api/v1/write/ledgers/LEF/budgets", `{"base_change_id":0,"type":"total","amount":1000,"period":"monthly","start_day":1,"enabled":true}`)
	txBody := fmt.Sprintf(`{"base_change_id":0,"tx_type":"expense","amount":12,"happened_at":"2026-01-02T03:03:05Z","note":"午餐<&>","category_id":%q,"category_name":"餐饮","category_kind":"expense","account_id":%q,"account_name":"现金","tags":["午餐"],"tag_ids":[%q],"attachments":[{"cloudFileId":"f1","sizeBytes":123,"ratio":1.5,"note":"中文"}]}`, catID, accID, tagID)
	txID := writeID("/api/v1/write/ledgers/LEF/transactions", txBody)
	status, raw := parityPostRaw(t, env.app, token, http.MethodGet, "/api/v1/sync/full?ledger_id=LEF", "", nil)
	if status != http.StatusOK {
		t.Fatalf("sync/full = %d %s", status, raw)
	}
	doc := parityDecodeNumber(t, raw).(map[string]any)
	snap := doc["snapshot"].(map[string]any)
	payload := snap["payload"].(map[string]any)
	content, _ := payload["content"].(string)
	// Python 3.13.17 oracle: json.dumps(snapshot_builder 同形 snapshot, ensure_ascii=False)
	wantTemplate := `{"ledgerSyncId": "LEF", "ledgerName": "日常账本", "currency": "CNY", "monthStartDay": 1, "count": 1, "items": [{"syncId": "TX", "type": "expense", "amount": 12.0, "happenedAt": "2026-01-02T03:03:05+00:00", "excludeFromStats": false, "excludeFromBudget": false, "note": "午餐<&>", "categoryId": "CAT", "categoryName": "餐饮", "categoryKind": "expense", "accountId": "ACC", "accountName": "现金", "tags": "午餐", "tagIds": ["TAG"], "attachments": [{"cloudFileId": "f1", "sizeBytes": 123, "ratio": 1.5, "note": "中文"}], "createdByUserId": "USER"}], "accounts": [{"syncId": "ACC", "name": "现金", "type": "cash", "currency": "CNY", "initialBalance": 100.0, "hidden": false, "excludeFromTotal": false}], "categories": [{"syncId": "CAT", "name": "餐饮", "kind": "expense", "level": 1, "sortOrder": 1, "icon": "restaurant"}], "tags": [{"syncId": "TAG", "name": "午餐", "color": "#FF0000"}], "budgets": [{"syncId": "BUD", "ledgerSyncId": "LEF", "type": "total", "amount": 1000.0, "period": "monthly", "startDay": 1, "enabled": true}]}`
	want := strings.NewReplacer("TX", txID, "ACC", accID, "CAT", catID, "TAG", tagID, "BUD", budID, "USER", userID).Replace(wantTemplate)
	if content != want {
		t.Fatalf("sync/full content mismatch\n got=%s\nwant=%s", content, want)
	}
}

// ---- 4) 管理端 upload-snapshot / upload-db / restore / audit ----

func TestParityAdminBackupHTTPOracle(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	adminTok, _, adminID := env.register("parity-admin@example.com", "web")
	env.promoteAdmin(adminID)
	nowStr := store.FormatTime(env.now)
	for _, row := range []struct{ id, ext, name string }{
		{"l-r", "EXT-R", "Restore"},
		{"l-db", "EXT-P", "DB"},
		{"l-zh", "EXT-中文", "中文账本"},
	} {
		env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
			VALUES (?, ?, ?, ?, 'CNY', 1, ?)`, row.id, adminID, row.ext, row.name, nowStr)
		env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES (?, ?, 'owner', ?)`, row.id, adminID, nowStr)
	}

	// 4.1 upload-snapshot 带 content + metadata/note 中文（ordered payload + 排序文件字节）。
	content := `{"items": [{"syncId": "tx-r", "amount": 12.5, "attachments": [{"cloudFileId": "f1", "sizeBytes": 123}]}], "count": 1}`
	uploadReq := `{"ledger_id":"EXT-R","payload":{"content":` + parityQuoteJSON(t, content) + `,"extra":{"z":1,"a":[2.5,3]}},"note":"备注<&>","metadata":{"m":2,"f":1.5,"note":"n2","zh":"中文"}}`
	status, raw := parityPostRaw(t, env.app, adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", uploadReq, nil)
	if status != http.StatusOK {
		t.Fatalf("upload-snapshot = %d %s", status, raw)
	}
	body := parityDecodeNumber(t, raw).(map[string]any)
	artID, _ := body["id"].(string)
	snapID, _ := body["snapshot_id"].(string)
	wantFile := `{"content": "{\"items\": [{\"syncId\": \"tx-r\", \"amount\": 12.5, \"attachments\": [{\"cloudFileId\": \"f1\", \"sizeBytes\": 123}]}], \"count\": 1}", "extra": {"a": [2.5, 3], "z": 1}, "metadata": {"f": 1.5, "m": 2, "note": "备注<&>", "zh": "中文"}}`
	wantSnap := `{"content": "{\"items\": [{\"syncId\": \"tx-r\", \"amount\": 12.5, \"attachments\": [{\"cloudFileId\": \"f1\", \"sizeBytes\": 123}]}], \"count\": 1}", "extra": {"z": 1, "a": [2.5, 3]}, "metadata": {"m": 2, "f": 1.5, "note": "备注<&>", "zh": "中文"}}`
	wantMeta := `{"m": 2, "f": 1.5, "note": "\u5907\u6ce8<&>", "zh": "\u4e2d\u6587"}`
	sum := sha256.Sum256([]byte(wantFile))
	wantSHA := hex.EncodeToString(sum[:])
	if wantSHA != "192ee9a418832158965b437cb4fda8b8e325f948af6ef36c30f9be9d719bc22f" || len([]byte(wantFile)) != 253 {
		t.Fatalf("oracle self-check failed: %s %d", wantSHA, len([]byte(wantFile)))
	}
	filePath, _ := parityQueryRaw(t, env.store.DB(), `SELECT storage_path FROM backup_artifacts WHERE id=?`, artID)
	fileBytes, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read snapshot file: %v", err)
	}
	if string(fileBytes) != wantFile {
		t.Fatalf("upload-snapshot file bytes mismatch\n got=%q\nwant=%q", fileBytes, wantFile)
	}
	if body["checksum"] != wantSHA || body["size"].(json.Number).String() != "253" || body["note"] != "备注<&>" {
		t.Fatalf("upload-snapshot response fields = %s", raw)
	}
	meta := body["metadata"].(map[string]any)
	if meta["m"].(json.Number).String() != "2" || meta["f"].(json.Number).String() != "1.5" || meta["zh"] != "中文" {
		t.Fatalf("upload-snapshot response metadata numeric type: %s", raw)
	}
	if _, hasNote := meta["note"]; hasNote {
		t.Fatalf("response metadata must remove note: %s", raw)
	}
	gotSnap, _ := parityQueryRaw(t, env.store.DB(), `SELECT snapshot_json FROM backup_snapshots WHERE id=?`, snapID)
	if gotSnap != wantSnap {
		t.Fatalf("backup_snapshots.snapshot_json mismatch\n got=%q\nwant=%q", gotSnap, wantSnap)
	}
	gotMeta, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM backup_artifacts WHERE id=?`, artID)
	if gotMeta != wantMeta {
		t.Fatalf("backup_artifacts.metadata_json mismatch\n got=%q\nwant=%q", gotMeta, wantMeta)
	}
	// 审计 metadata_json：int size、默认 ensure_ascii=True（中文转义）、键序 allowlist。
	auditRaw, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM audit_logs WHERE action='backup_upload_snapshot' ORDER BY id DESC LIMIT 1`)
	parityAssertSemanticJSON(t, auditRaw, fmt.Sprintf(`{"ledgerId": "EXT-R", "artifactId": %q, "snapshotId": %q, "size": 253}`, artID, snapID), "audit backup_upload_snapshot metadata")
	parityAssertToken(t, auditRaw, "audit backup_upload_snapshot", []string{"size"}, "253")

	// 4.2 upload-snapshot 无 content（自动包装）+ 中文 ledger_id 审计转义。
	wrapReq := `{"ledger_id":"EXT-中文","payload":{"a":1},"note":"n2","metadata":{"m":2}}`
	status, raw = parityPostRaw(t, env.app, adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", wrapReq, nil)
	if status != http.StatusOK {
		t.Fatalf("upload-snapshot wrap = %d %s", status, raw)
	}
	wrapBody := parityDecodeNumber(t, raw).(map[string]any)
	wrapArtID := wrapBody["id"].(string)
	wrapSnapID := wrapBody["snapshot_id"].(string)
	wantWrap := `{"content": "{\"a\": 1}", "metadata": {"m": 2, "note": "n2"}}`
	wrapSum := sha256.Sum256([]byte(wantWrap))
	if hex.EncodeToString(wrapSum[:]) != "958f4cc3bb4894b9fe6f3557f1cdb6ba58975dcfe5e6fb57321e47db6e1d5dee" || len([]byte(wantWrap)) != 61 {
		t.Fatalf("wrap oracle self-check failed")
	}
	wrapPath, _ := parityQueryRaw(t, env.store.DB(), `SELECT storage_path FROM backup_artifacts WHERE id=?`, wrapArtID)
	wrapBytes, err := os.ReadFile(wrapPath)
	if err != nil {
		t.Fatalf("read wrap file: %v", err)
	}
	if string(wrapBytes) != wantWrap || wrapBody["checksum"] != hex.EncodeToString(wrapSum[:]) || wrapBody["size"].(json.Number).String() != "61" {
		t.Fatalf("wrapped upload file/checksum/size = %q %s", wrapBytes, raw)
	}
	if got, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM backup_artifacts WHERE id=?`, wrapArtID); got != `{"m": 2, "note": "n2"}` {
		t.Fatalf("wrapped metadata_json = %s", got)
	}
	wrapAudit, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM audit_logs WHERE action='backup_upload_snapshot' ORDER BY id DESC LIMIT 1`)
	parityAssertSemanticJSON(t, wrapAudit, fmt.Sprintf(`{"ledgerId": "EXT-中文", "artifactId": %q, "snapshotId": %q, "size": 61}`, wrapArtID, wrapSnapID), "audit Chinese ledger metadata")
	if strings.Contains(wrapAudit, "中文") || !strings.Contains(wrapAudit, `EXT-\u4e2d\u6587`) || strings.Contains(wrapAudit, `"size": 61.0`) {
		t.Fatalf("audit metadata ensure_ascii/int token = %s", wrapAudit)
	}

	// 4.3 upload-db：multipart metadata 有序 + 默认 ensure_ascii 落库 + 响应数字语义。
	dbFile := []byte("SQLiteDB-中文<&>")
	dbMeta := `{"k": 3, "ratio": 1.5, "zh": "中文"}`
	status, _, raw = attMultipart(t, env.app, adminTok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": "EXT-P", "note": "db备注<&>", "metadata": dbMeta},
		"file", "db.bin", "application/octet-stream", dbFile)
	if status != http.StatusOK {
		t.Fatalf("upload-db = %d %s", status, raw)
	}
	dbBody := parityDecodeNumber(t, raw).(map[string]any)
	dbArtID := dbBody["id"].(string)
	wantDBMeta := `{"k": 3, "ratio": 1.5, "zh": "\u4e2d\u6587", "note": "db\u5907\u6ce8<&>"}`
	gotDBMeta, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM backup_artifacts WHERE id=?`, dbArtID)
	if gotDBMeta != wantDBMeta {
		t.Fatalf("upload-db metadata_json mismatch\n got=%q\nwant=%q", gotDBMeta, wantDBMeta)
	}
	dbSum := sha256.Sum256(dbFile)
	if dbBody["checksum"] != hex.EncodeToString(dbSum[:]) || dbBody["size"].(json.Number).String() != fmt.Sprint(len(dbFile)) || dbBody["note"] != "db备注<&>" {
		t.Fatalf("upload-db response = %s", raw)
	}
	dbMetaResp := dbBody["metadata"].(map[string]any)
	if dbMetaResp["k"].(json.Number).String() != "3" || dbMetaResp["ratio"].(json.Number).String() != "1.5" || dbMetaResp["zh"] != "中文" {
		t.Fatalf("upload-db response metadata numbers = %s", raw)
	}

	// 4.4 restore：从上传快照重建投影，附件内层 int 与键序保留；change_log payload 字节对齐 Python。
	restoreContent := `{"ledgerSyncId": "EXT-R", "ledgerName": "恢复账本", "currency": "CNY", "monthStartDay": 1, "count": 1, "items": [{"syncId": "tx-r", "type": "expense", "amount": 12.5, "happenedAt": "2026-01-02T03:04:05+00:00", "excludeFromStats": false, "excludeFromBudget": false, "note": "恢复<&>", "attachments": [{"cloudFileId": "f1", "sizeBytes": 123}], "txIndex": 2, "createdByUserId": "u-1"}], "accounts": [], "categories": [], "tags": [], "budgets": []}`
	restoreUploadReq := `{"ledger_id":"EXT-R","payload":{"content":` + parityQuoteJSON(t, restoreContent) + `,"metadata":{"source":"test"}}}`
	status, raw = parityPostRaw(t, env.app, adminTok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", restoreUploadReq, nil)
	if status != http.StatusOK {
		t.Fatalf("upload restore snapshot = %d %s", status, raw)
	}
	restoreSID := parityDecodeNumber(t, raw).(map[string]any)["snapshot_id"].(string)
	status, raw = parityPostRaw(t, env.app, adminTok, http.MethodPost, "/api/v1/admin/backups/restore",
		fmt.Sprintf(`{"snapshot_id":%q}`, restoreSID), nil)
	if status != http.StatusOK {
		t.Fatalf("restore = %d %s", status, raw)
	}
	gotRestorePayload, _ := parityQueryRaw(t, env.store.DB(), `SELECT payload FROM change_log WHERE entity_type='ledger_snapshot' AND entity_sync_id='ledger_snapshot_restore' ORDER BY seq DESC LIMIT 1`)
	wantRestorePayload := `{"content": "{\"ledgerSyncId\": \"EXT-R\", \"ledgerName\": \"\u6062\u590d\u8d26\u672c\", \"currency\": \"CNY\", \"monthStartDay\": 1, \"count\": 1, \"items\": [{\"syncId\": \"tx-r\", \"type\": \"expense\", \"amount\": 12.5, \"happenedAt\": \"2026-01-02T03:04:05+00:00\", \"excludeFromStats\": false, \"excludeFromBudget\": false, \"note\": \"\u6062\u590d<&>\", \"attachments\": [{\"cloudFileId\": \"f1\", \"sizeBytes\": 123}], \"txIndex\": 2, \"createdByUserId\": \"u-1\"}], \"accounts\": [], \"categories\": [], \"tags\": [], \"budgets\": []}", "metadata": {"source": "test"}}`
	if gotRestorePayload != wantRestorePayload {
		t.Fatalf("restore change_log.payload mismatch\n got=%q\nwant=%q", gotRestorePayload, wantRestorePayload)
	}
	gotRestoreAtt, ok := parityQueryRaw(t, env.store.DB(), `SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l-r' AND sync_id='tx-r'`)
	if !ok || gotRestoreAtt != `[{"cloudFileId": "f1", "sizeBytes": 123}]` {
		t.Fatalf("restore attachments_json = %q ok=%v", gotRestoreAtt, ok)
	}
	var txAmount float64
	var txIndex int64
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT amount, tx_index FROM read_tx_projection WHERE ledger_id='l-r' AND sync_id='tx-r'`).Scan(&txAmount, &txIndex); err != nil || txAmount != 12.5 || txIndex != 2 {
		t.Fatalf("restore projection numeric columns amount=%v idx=%d err=%v", txAmount, txIndex, err)
	}
}

// ---- 5) MCP：参数/plan/results/error/request_hash/source metadata/state data ----

func TestParityMCPNumbersHTTPAndState(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	token, userID := env.register("parity-mcp@example.com", "app")
	deviceID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, userID)
	pat := env.createPAT(token, []string{"mcp:read", "mcp:write"})
	status, raw := parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers",
		`{"ledger_id":"LM1","ledger_name":"MCP账本","currency":"CNY"}`, map[string]string{"X-Device-ID": deviceID})
	if status != http.StatusOK {
		t.Fatalf("create ledger = %d %s", status, raw)
	}
	// tools/call create_transaction：amount 输入 12 → Pydantic float 12.0；请求指纹/plan/results 保型。
	_, structured, text := mcpTool(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "LM1", "amount": 12, "happened_at": "2026-01-02T03:04:05+00:00",
		"note": "午餐<&>", "idempotency_key": "mcp-key-1",
	})
	if structured == nil {
		t.Fatalf("create_transaction missing structured content: %s", text)
	}
	opRaw, _ := parityQueryRaw(t, env.store.DB(), `SELECT request_hash FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-key-1'`, userID)
	const wantRequestHash = "4e84982d4b49114ac6693abe0b520916c29096fd60f5711c202e0d2cca53ad92"
	if opRaw != wantRequestHash {
		t.Fatalf("MCP request_hash = %s want %s", opRaw, wantRequestHash)
	}
	tagID, _ := parityQueryRaw(t, env.store.DB(), `SELECT sync_id FROM user_tag_projection WHERE user_id=? AND name='MCP'`, userID)
	if tagID == "" {
		t.Fatal("missing MCP tag")
	}
	planJSON, _ := parityQueryRaw(t, env.store.DB(), `SELECT plan_json FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-key-1'`, userID)
	wantPlan := strings.ReplaceAll(`[{"method": "POST", "path": "/api/v1/write/ledgers/LM1/transactions", "body": {"amount": 12.0, "base_change_id": 0, "exclude_from_budget": false, "exclude_from_stats": false, "happened_at": "2026-01-02T03:04:05+00:00", "note": "\u5348\u9910<&>", "tag_ids": ["TAGID"], "tags": ["MCP"], "tx_type": "expense"}}]`, "TAGID", tagID)
	// plan_json 为数据库 JSON 列，对象键序允许差异（db_semantic），数字 token 严格。
	parityAssertSemanticJSON(t, planJSON, wantPlan, "MCP plan_json")
	parityAssertToken(t, planJSON, "MCP plan_json", []string{"0", "body", "amount"}, "12.0")
	parityAssertToken(t, planJSON, "MCP plan_json", []string{"0", "body", "base_change_id"}, "0")
	txID, _ := parityQueryRaw(t, env.store.DB(), `SELECT t.sync_id FROM read_tx_projection t JOIN ledgers l ON l.id=t.ledger_id WHERE l.external_id='LM1' LIMIT 1`)
	if txID == "" {
		t.Fatal("missing MCP-created transaction")
	}
	resultsJSON, _ := parityQueryRaw(t, env.store.DB(), `SELECT results_json FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-key-1'`, userID)
	wantResults := strings.ReplaceAll(`[{"base_change_id": 0, "entity_id": "TXID", "idempotency_replayed": false, "ledger_id": "LM1", "new_change_id": 3, "server_timestamp": "2026-01-02T03:04:05+00:00"}]`, "TXID", txID)
	parityAssertSemanticJSON(t, resultsJSON, wantResults, "MCP results_json")
	parityAssertToken(t, resultsJSON, "MCP results_json", []string{"0", "base_change_id"}, "0")
	parityAssertToken(t, resultsJSON, "MCP results_json", []string{"0", "new_change_id"}, "3")
	if errJSON, valid := parityQueryRaw(t, env.store.DB(), `SELECT error_json FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-key-1'`, userID); valid || errJSON != "" {
		t.Fatalf("successful operation error_json must be NULL: %q valid=%v", errJSON, valid)
	}

	// 失败操作 error_json：重复账户名，step=0/code=HTTP_400/retryable=false（int 0）。
	if status, raw := parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers/LM1/accounts",
		`{"base_change_id":0,"name":"现金","account_type":"cash","currency":"CNY"}`, map[string]string{"X-Device-ID": deviceID}); status != http.StatusOK {
		t.Fatalf("create account = %d %s", status, raw)
	}
	_, failedStructured, failedText := mcpTool(t, env, pat, "manage_account", map[string]any{
		"action": "create", "ledger_id": "LM1", "data": map[string]any{"name": "现金"}, "idempotency_key": "mcp-err-key",
	})
	if failedStructured == nil {
		t.Fatalf("manage_account failed missing structured: %s", failedText)
	}
	errJSON, _ := parityQueryRaw(t, env.store.DB(), `SELECT error_json FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-err-key'`, userID)
	parityAssertSemanticJSON(t, errJSON, `{"step": 0, "code": "HTTP_400", "retryable": false}`, "MCP error_json")
	parityAssertToken(t, errJSON, "MCP error_json", []string{"step"}, "0")
	if got, _ := parityQueryRaw(t, env.store.DB(), `SELECT results_json FROM mcp_write_operations WHERE user_id=? AND request_key='mcp-err-key'`, userID); got != "[]" {
		t.Fatalf("failed operation results_json = %s", got)
	}

	// source reference metadata：row_number 整数保持 7。
	_, srcOut, srcText := mcpTool(t, env, pat, "link_transaction_source", map[string]any{
		"ledger_id": "LM1", "sync_id": txID,
		"source": map[string]any{"source_system": "bank", "source_id": "src-1", "order_id": "ord-1", "row_number": 7},
	})
	if srcOut == nil {
		t.Fatalf("link_transaction_source failed: %s", srcText)
	}
	metaJSON, _ := parityQueryRaw(t, env.store.DB(), `SELECT metadata_json FROM mcp_source_references WHERE source_id='src-1'`)
	parityAssertSemanticJSON(t, metaJSON, `{"order_id": "ord-1", "row_number": 7}`, "MCP source metadata_json")
	parityAssertToken(t, metaJSON, "MCP source metadata_json", []string{"row_number"}, "7")

	// workflow state 创建 + 更新：data_json 中 int 保持 int、float 保持 float、中文默认转义。
	recurring := map[string]any{
		"name": "租金<&>", "frequency": "monthly", "interval": 3, "starts_at": "2026-01-02",
		"time_zone": "UTC", "enabled": true, "allow_backfill": true, "dst_policy": "skip",
		"transaction": map[string]any{"amount": 100, "tx_type": "expense", "note": "午餐<&>"},
	}
	if _, out, text := mcpTool(t, env, pat, "manage_recurring_rule", map[string]any{
		"action": "create", "ledger_id": "LM1", "data": recurring, "confirm": true,
	}); out == nil {
		t.Fatalf("manage_recurring_rule create failed: %s", text)
	}
	recID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM mcp_state_records WHERE user_id=? AND kind='recurring_rule' ORDER BY created_at DESC LIMIT 1`, userID)
	if recID == "" {
		t.Fatal("missing recurring rule state record")
	}
	checkState := func(label string, paused bool) {
		t.Helper()
		dataJSON, _ := parityQueryRaw(t, env.store.DB(), `SELECT data_json FROM mcp_state_records WHERE id=?`, recID)
		node := parityDecodeNumber(t, []byte(dataJSON)).(map[string]any)
		rule := node["rule"].(map[string]any)
		if n, ok := rule["interval"].(json.Number); !ok || n.String() != "3" {
			t.Fatalf("%s: rule.interval = %#v want int 3 (%s)", label, rule["interval"], dataJSON)
		}
		tx := rule["transaction"].(map[string]any)
		if n, ok := tx["amount"].(json.Number); !ok || n.String() != "100.0" {
			t.Fatalf("%s: rule.transaction.amount = %#v want float 100.0 (%s)", label, tx["amount"], dataJSON)
		}
		if rule["name"] != "租金<&>" || !strings.Contains(dataJSON, `"\u79df\u91d1<&>"`) {
			t.Fatalf("%s: rule name/ensure_ascii = %s", label, dataJSON)
		}
		if !strings.Contains(dataJSON, `"interval": 3`) || strings.Contains(dataJSON, `"interval": 3.0`) ||
			!strings.Contains(dataJSON, `"amount": 100.0`) {
			t.Fatalf("%s: state data numeric tokens = %s", label, dataJSON)
		}
		if enabled, _ := rule["enabled"].(bool); enabled == paused {
			t.Fatalf("%s: rule.enabled = %v want paused=%v (%s)", label, rule["enabled"], paused, dataJSON)
		}
	}
	checkState("state create", false)
	var revision int64
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT revision FROM mcp_state_records WHERE id=?`, recID).Scan(&revision); err != nil {
		t.Fatalf("read revision: %v", err)
	}
	if _, out, text := mcpTool(t, env, pat, "manage_recurring_rule", map[string]any{
		"action": "pause", "ledger_id": "LM1", "record_id": recID, "expected_revision": revision, "confirm": true,
	}); out == nil {
		t.Fatalf("manage_recurring_rule pause failed: %s", text)
	}
	checkState("state update", true)
}

var _ = filepath.Join
