package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

func accountCompatLoginApp(t *testing.T, env *writeTestEnv, email string) (token, deviceID string) {
	t.Helper()
	status, parsed, raw := env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "pw123456", "client_type": "app",
		"device_name": "app", "platform": "android", "app_version": "4.3.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("app login %s: %d %s", email, status, raw)
	}
	token, _ = parsed["access_token"].(string)
	deviceID, _ = parsed["device_id"].(string)
	if token == "" || deviceID == "" {
		t.Fatalf("app login %s missing token/device: %v", email, parsed)
	}
	return token, deviceID
}

func accountCompatPushChanges(t *testing.T, env *writeTestEnv, token, deviceID string, changes ...map[string]any) {
	t.Helper()
	status, body, raw := env.send(token, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "return_results": true, "changes": changes,
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("sync push: %d %s", status, raw)
	}
	if body["accepted"].(float64) != float64(len(changes)) || body["rejected"].(float64) != 0 {
		t.Fatalf("sync push counts = %v, want %d accepted", body, len(changes))
	}
}

func accountCompatAccountChange(syncID string, payload map[string]any, updatedAt string) map[string]any {
	return map[string]any{
		"ledger_id": nil, "entity_type": "account", "entity_sync_id": syncID, "action": "upsert",
		"updated_at": updatedAt, "payload": payload,
	}
}

func accountCompatTxChange(ledgerID, syncID string, payload map[string]any, updatedAt string) map[string]any {
	return map[string]any{
		"ledger_id": ledgerID, "entity_type": "transaction", "entity_sync_id": syncID, "action": "upsert",
		"updated_at": updatedAt, "payload": payload,
	}
}

func accountCompatPullLatestAccount(t *testing.T, env *writeTestEnv, token, accountID string) map[string]any {
	t.Helper()
	status, parsed, raw := env.send(token, http.MethodGet, "/api/v1/sync/pull?since=0&limit=200", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("sync pull: %d %s", status, raw)
	}
	items, _ := parsed["changes"].([]any)
	var latest map[string]any
	for _, item := range items {
		change, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if change["entity_type"] == "account" && change["entity_sync_id"] == accountID {
			if payload, ok := change["payload"].(map[string]any); ok {
				latest = payload
			}
		}
	}
	if latest == nil {
		t.Fatalf("sync pull missing account %s: %s", accountID, raw)
	}
	return latest
}

func accountCompatReadArrayByID(t *testing.T, app *fiber.App, token, path, id string) map[string]any {
	t.Helper()
	status, list, raw := readJSONArray(t, app, path, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, status, raw)
	}
	for _, item := range list {
		row, ok := item.(map[string]any)
		if ok && row["id"] == id {
			return row
		}
	}
	t.Fatalf("GET %s: id %s not found in %s", path, id, raw)
	return nil
}

func accountCompatFullAccountsHTTP(t *testing.T, env *writeTestEnv, token, ledgerID string) map[string]map[string]any {
	t.Helper()
	status, body, raw := env.send(token, http.MethodGet, "/api/v1/sync/full?ledger_id="+ledgerID, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("sync full %s: %d %s", ledgerID, status, raw)
	}
	snapshot, _ := body["snapshot"].(map[string]any)
	payload, _ := snapshot["payload"].(map[string]any)
	contentText, _ := payload["content"].(string)
	var doc struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(contentText), &doc); err != nil {
		t.Fatalf("decode full content: %v (%s)", err, raw)
	}
	out := make(map[string]map[string]any, len(doc.Accounts))
	for _, account := range doc.Accounts {
		id, _ := account["syncId"].(string)
		out[id] = account
	}
	return out
}

func accountCompatWaitSharedAccountFrame(t *testing.T, client *wsTestClient, syncID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for shared_resource_change account %s", syncID)
		}
		frame, err := client.readJSON(remaining)
		if err != nil {
			t.Fatalf("read ws frame while waiting for %s: %v", syncID, err)
		}
		if frame["type"] != "shared_resource_change" || frame["resourceType"] != "account" {
			continue
		}
		payload, _ := frame["payload"].(map[string]any)
		if payload["syncId"] == syncID {
			return frame
		}
	}
}

func accountCompatSharedLoginApp(t *testing.T, env *sharedTestEnv, email string) (token, deviceID string) {
	t.Helper()
	status, parsed, raw := env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": email, "password": "pw123456", "client_type": "app",
		"device_name": "app", "platform": "android", "app_version": "4.3.0",
	})
	if status != http.StatusOK {
		t.Fatalf("app login %s: %d %s", email, status, raw)
	}
	token, _ = parsed["access_token"].(string)
	deviceID, _ = parsed["device_id"].(string)
	if token == "" || deviceID == "" {
		t.Fatalf("app login %s missing token/device: %v", email, parsed)
	}
	return token, deviceID
}

func accountCompatSharedPush(t *testing.T, env *sharedTestEnv, token, deviceID string, changes ...map[string]any) {
	t.Helper()
	status, body, raw := env.send(token, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "return_results": true, "changes": changes,
	})
	if status != http.StatusOK {
		t.Fatalf("sync push: %d %s", status, raw)
	}
	if body["accepted"].(float64) != float64(len(changes)) || body["rejected"].(float64) != 0 {
		t.Fatalf("sync push counts = %v, want %d accepted", body, len(changes))
	}
}

func TestWebAccountExcludeFromTotalCreatePatchAndRead(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	webToken, _, _ := env.register("web-exclude@example.com", "web")
	status, _, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Ledger", "currency": "CNY"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}

	status, created, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{
		"base_change_id": 0, "name": "招行定期", "account_type": " deposit ", "currency": " usd ",
		"initial_balance": 10000.0, "exclude_from_total": true,
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("create account: %d %s", status, raw)
	}
	accountID, _ := created["entity_id"].(string)
	if accountID == "" {
		t.Fatalf("create account missing entity_id: %v", created)
	}

	account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", accountID)
	if account["exclude_from_total"] != true {
		t.Fatalf("read account exclude_from_total = %v, want true", account["exclude_from_total"])
	}
	if account["account_type"] != "deposit" || account["currency"] != "USD" {
		t.Fatalf("read account type/currency = %v/%v, want deposit/USD", account["account_type"], account["currency"])
	}
	if account["initial_balance"] != 10000.0 {
		t.Fatalf("read account initial_balance = %v, want 10000", account["initial_balance"])
	}
	workspace := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/workspace/accounts", accountID)
	if workspace["exclude_from_total"] != true || workspace["balance"] != 10000.0 {
		t.Fatalf("workspace account = %v", workspace)
	}

	appToken, _ := accountCompatLoginApp(t, env, "web-exclude@example.com")
	if got := accountCompatPullLatestAccount(t, env, appToken, accountID); got["excludeFromTotal"] != true {
		t.Fatalf("pull after create excludeFromTotal = %v, want true", got["excludeFromTotal"])
	}

	// PATCH without the key keeps the existing value.
	status, _, raw = env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accountID,
		map[string]any{"base_change_id": 0, "note": "keep"}, nil)
	if status != http.StatusOK {
		t.Fatalf("patch note: %d %s", status, raw)
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", accountID); account["exclude_from_total"] != true {
		t.Fatalf("patch without key changed exclude_from_total: %v", account["exclude_from_total"])
	}
	// PATCH also trims/uppercases currency without disturbing the exclude flag.
	status, _, raw = env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accountID,
		map[string]any{"base_change_id": 0, "currency": " eur "}, nil)
	if status != http.StatusOK {
		t.Fatalf("patch currency: %d %s", status, raw)
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", accountID); account["currency"] != "EUR" || account["exclude_from_total"] != true {
		t.Fatalf("patched account currency/exclude = %v/%v, want EUR/true", account["currency"], account["exclude_from_total"])
	}

	// Explicit false overrides and reaches the sync change payload.
	status, _, raw = env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accountID,
		map[string]any{"base_change_id": 0, "exclude_from_total": false}, nil)
	if status != http.StatusOK {
		t.Fatalf("patch false: %d %s", status, raw)
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", accountID); account["exclude_from_total"] != false {
		t.Fatalf("read after explicit false = %v, want false", account["exclude_from_total"])
	}
	if workspace := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/workspace/accounts", accountID); workspace["exclude_from_total"] != false {
		t.Fatalf("workspace after explicit false = %v, want false", workspace["exclude_from_total"])
	}
	if got := accountCompatPullLatestAccount(t, env, appToken, accountID); got["excludeFromTotal"] != false {
		t.Fatalf("pull after explicit false excludeFromTotal = %v, want false", got["excludeFromTotal"])
	}
}

func TestWebAccountNewTypesAndCrossSwitchGuard(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	webToken, _, _ := env.register("web-types@example.com", "web")
	status, _, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Ledger", "currency": "CNY"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	create := func(name, accountType string) string {
		t.Helper()
		status, body, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{
			"base_change_id": 0, "name": name, "account_type": accountType, "currency": "CNY",
		}, nil)
		if status != http.StatusOK {
			t.Fatalf("create account %s/%s: %d %s", name, accountType, status, raw)
		}
		id, _ := body["entity_id"].(string)
		if id == "" {
			t.Fatalf("create account %s missing entity_id: %v", name, body)
		}
		return id
	}

	for _, accountType := range []string{"deposit", "receivable", "investment"} {
		id := create("type-"+accountType, accountType)
		account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", id)
		if account["account_type"] != accountType {
			t.Fatalf("new account type %s persisted as %v", accountType, account["account_type"])
		}
	}

	bankID := create("资产卡", "bank_card")
	ccID := create("负债卡", "credit_card")
	for _, tc := range []struct {
		name string
		id   string
		body map[string]any
	}{
		{"asset->credit_card", bankID, map[string]any{"base_change_id": 0, "account_type": "credit_card"}},
		{"asset->loan", bankID, map[string]any{"base_change_id": 0, "account_type": "loan"}},
		{"liability->bank_card", ccID, map[string]any{"base_change_id": 0, "account_type": "bank_card"}},
		{"liability->deposit", ccID, map[string]any{"base_change_id": 0, "account_type": "deposit"}},
		{"liability->null", ccID, map[string]any{"base_change_id": 0, "account_type": nil}},
	} {
		status, body, raw := env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+tc.id, tc.body, nil)
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", tc.name, status, raw)
		}
		if !strings.Contains(string(raw), "cannot switch between asset and liability account types") {
			t.Fatalf("%s: error message mismatch: %s", tc.name, raw)
		}
		_ = body
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", ccID); account["account_type"] != "credit_card" {
		t.Fatalf("rejected switch mutated credit_card account type: %v", account["account_type"])
	}

	status, _, raw = env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+bankID,
		map[string]any{"base_change_id": 0, "account_type": " deposit "}, nil)
	if status != http.StatusOK {
		t.Fatalf("same-side asset switch: %d %s", status, raw)
	}
	status, _, raw = env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+ccID,
		map[string]any{"base_change_id": 0, "account_type": " loan "}, nil)
	if status != http.StatusOK {
		t.Fatalf("same-side liability switch: %d %s", status, raw)
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", bankID); account["account_type"] != "deposit" {
		t.Fatalf("same-side asset switch type = %v, want deposit", account["account_type"])
	}
	if account := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/ledgers/L01/accounts", ccID); account["account_type"] != "loan" {
		t.Fatalf("same-side liability switch type = %v, want loan", account["account_type"])
	}
}

func TestWorkspaceNetWorthHistoryExcludesAccountsAndLoanOverpayment(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	webToken, _, _ := env.register("networth@example.com", "web")
	appToken, appDevice := accountCompatLoginApp(t, env, "networth@example.com")
	status, _, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Ledger", "currency": "CNY"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	updated := tsAt(env.now, -5*time.Second)
	accounts := []map[string]any{
		accountCompatAccountChange("acc-bank", map[string]any{"syncId": "acc-bank", "name": "储蓄卡", "type": "bank_card", "currency": "CNY", "initialBalance": 10000.0, "excludeFromTotal": false}, updated),
		accountCompatAccountChange("acc-cc", map[string]any{"syncId": "acc-cc", "name": "信用卡", "type": "credit_card", "currency": "CNY", "initialBalance": -1000.0, "excludeFromTotal": false}, updated),
		accountCompatAccountChange("acc-loan", map[string]any{"syncId": "acc-loan", "name": "小额贷", "type": "loan", "currency": "CNY", "initialBalance": -500.0, "excludeFromTotal": false}, updated),
		accountCompatAccountChange("acc-tax", map[string]any{"syncId": "acc-tax", "name": "个税", "type": "cash", "currency": "CNY", "initialBalance": 5000.0, "excludeFromTotal": true}, updated),
		accountCompatAccountChange("acc-ex-loan", map[string]any{"syncId": "acc-ex-loan", "name": "代管借款", "type": "loan", "currency": "CNY", "initialBalance": -3000.0, "excludeFromTotal": true}, updated),
	}
	accountCompatPushChanges(t, env, appToken, appDevice, accounts...)
	accountCompatPushChanges(t, env, appToken, appDevice,
		accountCompatTxChange("L01", "tx-1", map[string]any{
			"syncId": "tx-1", "type": "transfer", "amount": 300.0,
			"fromAccountId": "acc-bank", "toAccountId": "acc-tax",
			"happenedAt": "2026-01-15T00:00:00+00:00",
		}, updated),
		accountCompatTxChange("L01", "tx-2", map[string]any{
			"syncId": "tx-2", "type": "transfer", "amount": 700.0,
			"fromAccountId": "acc-bank", "toAccountId": "acc-loan",
			"happenedAt": "2026-02-15T00:00:00+00:00",
		}, updated),
	)

	status, body, raw := readJSON(t, env.app, "/api/v1/read/workspace/net-worth-history", bearer(webToken))
	if status != http.StatusOK {
		t.Fatalf("net worth history: %d %s", status, raw)
	}
	byBucket := map[string]map[string]any{}
	for _, item := range body["series"].([]any) {
		point, _ := item.(map[string]any)
		bucket, _ := point["bucket"].(string)
		byBucket[bucket] = point
	}
	assertPoint := func(bucket string, assets, liabilities, netWorth float64) {
		t.Helper()
		point := byBucket[bucket]
		if point == nil {
			t.Fatalf("missing net worth bucket %s in %s", bucket, raw)
		}
		if point["assets"] != assets || point["liabilities"] != liabilities || point["net_worth"] != netWorth {
			t.Fatalf("%s = assets:%v liabilities:%v net_worth:%v, want %v/%v/%v",
				bucket, point["assets"], point["liabilities"], point["net_worth"], assets, liabilities, netWorth)
		}
	}
	assertPoint("2026-01", 9700.0, -1500.0, 8200.0)
	assertPoint("2026-02", 9200.0, -1000.0, 8200.0)

	// Excluded accounts still show their real balance in workspace accounts.
	tax := accountCompatReadArrayByID(t, env.app, webToken, "/api/v1/read/workspace/accounts", "acc-tax")
	if tax["exclude_from_total"] != true || tax["balance"] != 5300.0 {
		t.Fatalf("workspace excluded account = %v, want exclude=true balance=5300", tax)
	}
}

func TestWorkspaceAccountsExcludeJoinedSharedLedgerTransactions(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerWeb, _, _ := env.register("ws2-owner@example.com", "web")
	editorWeb, _, _ := env.register("ws2-editor@example.com", "web")
	ownerApp, ownerDevice := accountCompatLoginApp(t, env, "ws2-owner@example.com")
	editorApp, editorDevice := accountCompatLoginApp(t, env, "ws2-editor@example.com")
	for token, ledgerID := range map[string]string{ownerWeb: "shared-ws2", editorWeb: "ed-own"} {
		status, _, raw := env.send(token, http.MethodPost, "/api/v1/write/ledgers",
			map[string]any{"ledger_id": ledgerID, "ledger_name": ledgerID, "currency": "CNY"}, nil)
		if status != http.StatusOK {
			t.Fatalf("create ledger %s: %d %s", ledgerID, status, raw)
		}
	}
	updated := tsAt(env.now, -5*time.Second)
	accountCompatPushChanges(t, env, ownerApp, ownerDevice,
		accountCompatAccountChange("acc-collide", map[string]any{
			"syncId": "acc-collide", "name": "家庭卡", "type": "bank_card", "currency": "CNY", "initialBalance": 100.0,
		}, updated),
		accountCompatTxChange("shared-ws2", "tx-shared-big", map[string]any{
			"syncId": "tx-shared-big", "type": "expense", "amount": 900.0,
			"accountId": "acc-collide", "happenedAt": "2026-02-10T00:00:00+00:00",
		}, updated),
	)
	accountCompatPushChanges(t, env, editorApp, editorDevice,
		accountCompatAccountChange("acc-collide", map[string]any{
			"syncId": "acc-collide", "name": "个人卡", "type": "bank_card", "currency": "CNY", "initialBalance": 2000.0,
		}, updated),
		accountCompatTxChange("ed-own", "tx-ed-1", map[string]any{
			"syncId": "tx-ed-1", "type": "expense", "amount": 100.0,
			"accountId": "acc-collide", "happenedAt": "2026-02-15T00:00:00+00:00",
		}, updated),
	)

	status, invite, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/ledgers/shared-ws2/invites",
		map[string]any{"role": "editor", "expires_in_hours": 24}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create invite: %d %s", status, raw)
	}
	code, _ := invite["code"].(string)
	if code == "" {
		t.Fatalf("invite response missing code: %s", raw)
	}
	status, _, raw = env.send(editorWeb, http.MethodPost, "/api/v1/invites/"+code+"/accept", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("accept invite: %d %s", status, raw)
	}

	account := accountCompatReadArrayByID(t, env.app, editorWeb, "/api/v1/read/workspace/accounts", "acc-collide")
	if account["balance"] != 1900.0 || account["tx_count"] != 1.0 || account["exclude_from_total"] != false {
		t.Fatalf("editor workspace account = %v, want balance=1900 tx_count=1 exclude=false", account)
	}
	status, body, raw := readJSON(t, env.app, "/api/v1/read/workspace/net-worth-history", bearer(editorWeb))
	if status != http.StatusOK {
		t.Fatalf("editor net worth history: %d %s", status, raw)
	}
	for _, item := range body["series"].([]any) {
		point, _ := item.(map[string]any)
		if point["bucket"] == "2026-02" {
			if point["net_worth"] != 1900.0 {
				t.Fatalf("editor 2026-02 net_worth = %v, want 1900 (shared ledger excluded)", point["net_worth"])
			}
			return
		}
	}
	t.Fatalf("editor net worth history missing 2026-02 bucket: %s", raw)
}

func TestSharedResourcesPrivacyAndFlags(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerWeb, _ := env.register("shared-owner@example.com", "web")
	editorApp, _ := env.register("shared-editor@example.com", "app")
	env.createLedger(ownerWeb, "shared-priv", "Family", "CNY", 1)
	ownerApp, ownerDevice := accountCompatSharedLoginApp(t, env, "shared-owner@example.com")
	updated := tsAt(env.now, -5*time.Second)
	accountCompatSharedPush(t, env, ownerApp, ownerDevice,
		accountCompatAccountChange("acc-normal", map[string]any{"syncId": "acc-normal", "name": "家用卡", "type": "bank_card", "currency": "CNY", "initialBalance": 88888.0, "hidden": false, "excludeFromTotal": false}, updated),
		accountCompatAccountChange("acc-hidden", map[string]any{"syncId": "acc-hidden", "name": "停用旧卡", "type": "bank_card", "currency": "CNY", "initialBalance": 12345.0, "hidden": true, "excludeFromTotal": false}, updated),
		accountCompatAccountChange("acc-private", map[string]any{"syncId": "acc-private", "name": "私人股票户", "type": "bank_card", "currency": "CNY", "initialBalance": 500000.0, "hidden": false, "excludeFromTotal": true}, updated),
	)
	code := env.createInvite(ownerWeb, "shared-priv", map[string]any{"role": "editor", "expires_in_hours": 24})
	status, _, raw := env.send(editorApp, http.MethodPost, "/api/v1/invites/"+code+"/accept", nil)
	if status != http.StatusOK {
		t.Fatalf("accept invite: %d %s", status, raw)
	}

	accountsBySyncID := func(body map[string]any) map[string]map[string]any {
		t.Helper()
		out := map[string]map[string]any{}
		items, _ := body["accounts"].([]any)
		for _, item := range items {
			account, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := account["sync_id"].(string)
			out[id] = account
		}
		return out
	}

	status, body, raw := env.send(editorApp, http.MethodGet, "/api/v1/ledgers/shared-priv/shared-resources", nil)
	if status != http.StatusOK {
		t.Fatalf("editor shared-resources: %d %s", status, raw)
	}
	editorAccounts := accountsBySyncID(body)
	if len(editorAccounts) != 3 {
		t.Fatalf("editor shared-resources accounts = %d, want 3 (rows must not be dropped)", len(editorAccounts))
	}
	for _, tc := range []struct {
		id      string
		hidden  bool
		exclude bool
	}{
		{"acc-normal", false, false},
		{"acc-hidden", true, false},
		{"acc-private", false, true},
	} {
		account := editorAccounts[tc.id]
		if account == nil {
			t.Fatalf("editor shared-resources missing %s", tc.id)
		}
		if account["initial_balance"] != 0.0 || account["hidden"] != tc.hidden || account["exclude_from_total"] != tc.exclude {
			t.Fatalf("editor shared-resources %s = %v", tc.id, account)
		}
	}

	status, body, raw = env.send(ownerWeb, http.MethodGet, "/api/v1/ledgers/shared-priv/shared-resources", nil)
	if status != http.StatusOK {
		t.Fatalf("owner shared-resources: %d %s", status, raw)
	}
	ownerAccounts := accountsBySyncID(body)
	for _, tc := range []struct {
		id      string
		initial float64
		hidden  bool
		exclude bool
	}{
		{"acc-normal", 88888.0, false, false},
		{"acc-hidden", 12345.0, true, false},
		{"acc-private", 500000.0, false, true},
	} {
		account := ownerAccounts[tc.id]
		if account == nil {
			t.Fatalf("owner shared-resources missing %s", tc.id)
		}
		if account["initial_balance"] != tc.initial || account["hidden"] != tc.hidden || account["exclude_from_total"] != tc.exclude {
			t.Fatalf("owner shared-resources %s = %v", tc.id, account)
		}
	}

	// The read endpoint keeps the caller's own accounts and real values for the owner.
	readAccount := accountCompatReadArrayByID(t, env.app, ownerWeb, "/api/v1/read/ledgers/shared-priv/accounts", "acc-private")
	if readAccount["initial_balance"] != 500000.0 || readAccount["exclude_from_total"] != true {
		t.Fatalf("owner read account = %v", readAccount)
	}
}

func TestSharedResourceWSWebWriteMasksInitialBalance(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerWeb, _, _ := env.register("ws-web-owner@example.com", "web")
	editorApp, _, editorID := env.register("ws-web-editor@example.com", "app")
	addr := startWriteListener(t, env.app)
	ownerWS, status := dialWS(t, addr, ownerWeb)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("owner ws status = %d", status)
	}
	defer ownerWS.conn.Close()
	editorWS, status := dialWS(t, addr, editorApp)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("editor ws status = %d", status)
	}
	defer editorWS.conn.Close()

	status, _, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Shared"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	if frame, err := ownerWS.readJSON(3 * time.Second); err != nil || frame["type"] != "sync_change" {
		t.Fatalf("owner ledger frame = %v err=%v", frame, err)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id = 'L01'`, editorID, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	status, created, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{
		"base_change_id": 0, "name": "私房定存", "account_type": "deposit", "currency": "CNY",
		"initial_balance": 250000.0, "hidden": true, "exclude_from_total": true,
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("create account: %d %s", status, raw)
	}
	accountID, _ := created["entity_id"].(string)
	if frame, err := ownerWS.readJSON(3 * time.Second); err != nil || frame["type"] != "sync_change" {
		t.Fatalf("owner account frame = %v err=%v", frame, err)
	}
	payload := accountCompatWaitSharedAccountFrame(t, editorWS, accountID)["payload"].(map[string]any)
	if payload["initialBalance"] != 0.0 || payload["hidden"] != true || payload["excludeFromTotal"] != true {
		t.Fatalf("web create shared payload = %v", payload)
	}
	if payload["name"] != "私房定存" || payload["type"] != "deposit" {
		t.Fatalf("web create shared payload lost fields: %v", payload)
	}

	// PATCH only the note: the broadcast must still carry a complete account with flags.
	status, _, raw = env.send(ownerWeb, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accountID,
		map[string]any{"base_change_id": 0, "note": "only owner"}, nil)
	if status != http.StatusOK {
		t.Fatalf("patch account: %d %s", status, raw)
	}
	if frame, err := ownerWS.readJSON(3 * time.Second); err != nil || frame["type"] != "sync_change" {
		t.Fatalf("owner patch frame = %v err=%v", frame, err)
	}
	payload = accountCompatWaitSharedAccountFrame(t, editorWS, accountID)["payload"].(map[string]any)
	if payload["initialBalance"] != 0.0 || payload["hidden"] != true || payload["excludeFromTotal"] != true || payload["note"] != "only owner" {
		t.Fatalf("web patch shared payload = %v", payload)
	}

	status, body, raw := env.send(ownerWeb, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("owner shared-resources: %d %s", status, raw)
	}
	for _, item := range body["accounts"].([]any) {
		account, _ := item.(map[string]any)
		if account["sync_id"] == accountID {
			if account["initial_balance"] != 250000.0 || account["hidden"] != true || account["exclude_from_total"] != true {
				t.Fatalf("owner shared account after broadcast = %v", account)
			}
		}
	}
}

func TestSharedResourceWSSyncPushMasksInitialBalance(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerWeb, _, _ := env.register("ws-push-owner@example.com", "web")
	editorApp, _, editorID := env.register("ws-push-editor@example.com", "app")
	ownerApp, ownerDevice := accountCompatLoginApp(t, env, "ws-push-owner@example.com")
	addr := startWriteListener(t, env.app)
	editorWS, status := dialWS(t, addr, editorApp)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("editor ws status = %d", status)
	}
	defer editorWS.conn.Close()

	status, _, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Shared"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id = 'L01'`, editorID, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	accountCompatPushChanges(t, env, ownerApp, ownerDevice, accountCompatAccountChange("acc-bcast", map[string]any{
		"syncId": "acc-bcast", "name": "个人定存", "type": "deposit", "currency": "CNY",
		"initialBalance": 123456.0, "hidden": false, "excludeFromTotal": true,
	}, tsAt(env.now, -5*time.Second)))
	payload := accountCompatWaitSharedAccountFrame(t, editorWS, "acc-bcast")["payload"].(map[string]any)
	if payload["initialBalance"] != 0.0 || payload["hidden"] != false || payload["excludeFromTotal"] != true {
		t.Fatalf("sync push shared payload = %v", payload)
	}

	ownerAccounts := accountCompatFullAccountsHTTP(t, env, ownerWeb, "L01")
	if ownerAccounts["acc-bcast"] == nil || ownerAccounts["acc-bcast"]["initialBalance"] != 123456.0 ||
		ownerAccounts["acc-bcast"]["excludeFromTotal"] != true {
		t.Fatalf("owner full account = %v", ownerAccounts["acc-bcast"])
	}
	editorAccounts := accountCompatFullAccountsHTTP(t, env, editorApp, "L01")
	if editorAccounts["acc-bcast"] == nil || editorAccounts["acc-bcast"]["initialBalance"] != 0.0 ||
		editorAccounts["acc-bcast"]["excludeFromTotal"] != true {
		t.Fatalf("editor full account = %v", editorAccounts["acc-bcast"])
	}
}

func TestSharedLedgerTxWriteRejectsForeignAccountAndCategoryIDs(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerWeb, _, _ := env.register("txref-owner@example.com", "web")
	editorWeb, _, _ := env.register("txref-editor@example.com", "web")
	ownerApp, ownerDevice := accountCompatLoginApp(t, env, "txref-owner@example.com")
	editorApp, editorDevice := accountCompatLoginApp(t, env, "txref-editor@example.com")
	status, _, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "shared-txval", "ledger_name": "Family", "currency": "CNY"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create ledger: %d %s", status, raw)
	}
	updated := tsAt(env.now, -5*time.Second)
	accountCompatPushChanges(t, env, ownerApp, ownerDevice,
		accountCompatAccountChange("ow-acc-1", map[string]any{"syncId": "ow-acc-1", "name": "家用卡1", "type": "bank_card", "currency": "CNY"}, updated),
		accountCompatAccountChange("ow-acc-2", map[string]any{"syncId": "ow-acc-2", "name": "家用卡2", "type": "bank_card", "currency": "CNY"}, updated),
		map[string]any{
			"ledger_id": nil, "entity_type": "category", "entity_sync_id": "ow-cat-1", "action": "upsert",
			"updated_at": updated, "payload": map[string]any{"syncId": "ow-cat-1", "name": "买菜", "kind": "expense"},
		},
	)
	accountCompatPushChanges(t, env, editorApp, editorDevice,
		accountCompatAccountChange("ed-acc-priv", map[string]any{"syncId": "ed-acc-priv", "name": "编辑者私卡", "type": "bank_card", "currency": "CNY"}, updated),
		map[string]any{
			"ledger_id": nil, "entity_type": "category", "entity_sync_id": "ed-cat-priv", "action": "upsert",
			"updated_at": updated, "payload": map[string]any{"syncId": "ed-cat-priv", "name": "编辑者私分类", "kind": "expense"},
		},
	)

	status, invite, raw := env.send(ownerWeb, http.MethodPost, "/api/v1/ledgers/shared-txval/invites",
		map[string]any{"role": "editor", "expires_in_hours": 24}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create invite: %d %s", status, raw)
	}
	code, _ := invite["code"].(string)
	status, _, raw = env.send(editorWeb, http.MethodPost, "/api/v1/invites/"+code+"/accept", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("accept invite: %d %s", status, raw)
	}

	baseTx := map[string]any{
		"base_change_id": 0, "tx_type": "expense", "amount": 35.0,
		"happened_at": "2026-04-01T00:00:00+00:00",
	}
	postTx := func(token string, body map[string]any) (int, map[string]any, []byte) {
		t.Helper()
		return env.send(token, http.MethodPost, "/api/v1/write/ledgers/shared-txval/transactions", body, nil)
	}
	patchTx := func(token, txID string, body map[string]any) (int, map[string]any, []byte) {
		t.Helper()
		return env.send(token, http.MethodPatch, "/api/v1/write/ledgers/shared-txval/transactions/"+txID, body, nil)
	}
	wantOK := func(name string, status int, raw []byte) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", name, status, raw)
		}
	}
	wantBad := func(name string, status int, raw []byte, want string) {
		t.Helper()
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status=%d body=%s", name, status, raw)
		}
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s: body %s missing %q", name, raw, want)
		}
	}

	body := map[string]any{}
	maps.Copy(body, baseTx)
	body["account_id"] = "ed-acc-priv"
	status, _, raw = postTx(editorWeb, body)
	wantBad("POST foreign account_id", status, raw, "account_id does not belong to ledger owner's accounts")

	body = map[string]any{}
	maps.Copy(body, baseTx)
	body["tx_type"] = "transfer"
	body["from_account_id"] = "ow-acc-1"
	body["to_account_id"] = "ed-acc-priv"
	status, _, raw = postTx(editorWeb, body)
	wantBad("POST foreign to_account_id", status, raw, "to_account_id does not belong to ledger owner's accounts")

	body = map[string]any{}
	maps.Copy(body, baseTx)
	body["tx_type"] = "transfer"
	body["from_account_id"] = "ed-acc-priv"
	body["to_account_id"] = "ow-acc-2"
	status, _, raw = postTx(editorWeb, body)
	wantBad("POST foreign from_account_id", status, raw, "from_account_id does not belong to ledger owner's accounts")

	body = map[string]any{}
	maps.Copy(body, baseTx)
	body["account_id"] = "ow-acc-1"
	body["category_id"] = "ed-cat-priv"
	status, _, raw = postTx(editorWeb, body)
	wantBad("POST foreign category_id", status, raw, "category_id does not belong to ledger owner's categories")

	body = map[string]any{}
	maps.Copy(body, baseTx)
	body["account_id"] = "ow-acc-1"
	body["category_id"] = "ow-cat-1"
	status, created, raw := postTx(editorWeb, body)
	wantOK("POST owner dictionary ids", status, raw)
	txID, _ := created["entity_id"].(string)
	if txID == "" {
		t.Fatalf("POST tx missing entity_id: %v", created)
	}

	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"PATCH foreign account_id", map[string]any{"base_change_id": 0, "account_id": "ed-acc-priv"}, "account_id does not belong to ledger owner's accounts"},
		{"PATCH foreign from_account_id", map[string]any{"base_change_id": 0, "from_account_id": "ed-acc-priv"}, "from_account_id does not belong to ledger owner's accounts"},
		{"PATCH foreign to_account_id", map[string]any{"base_change_id": 0, "to_account_id": "ed-acc-priv"}, "to_account_id does not belong to ledger owner's accounts"},
		{"PATCH foreign category_id", map[string]any{"base_change_id": 0, "category_id": "ed-cat-priv"}, "category_id does not belong to ledger owner's categories"},
	} {
		status, _, raw = patchTx(editorWeb, txID, tc.body)
		wantBad(tc.name, status, raw, tc.want)
	}
	status, _, raw = patchTx(editorWeb, txID, map[string]any{"base_change_id": 0, "account_id": "ow-acc-2", "note": "合法更新"})
	wantOK("PATCH owner account_id", status, raw)

	// Owner is never subject to the foreign-reference guard on their own ledger.
	body = map[string]any{}
	maps.Copy(body, baseTx)
	body["account_id"] = "ow-acc-1"
	body["category_id"] = "ow-cat-1"
	status, _, raw = postTx(ownerWeb, body)
	wantOK("owner POST own account/category", status, raw)
}

func TestVersionEndpointReportsCompatPolicy(t *testing.T) {
	probes := Probes{
		Config:        &config.Config{AppName: "BeeCount Cloud"},
		VersionPolicy: LoadVersionPolicy(),
	}
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler})
	app.Get("/api/v1/version", probes.VersionHandler)
	resp, err := app.Test(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/version", nil), defaultAppTestConfig)
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/version status = %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /version: %v", err)
	}
	if body["version"] != "1.13.0" || body["min_app_version"] != "4.0.0" || body["recommended_app_version"] != "4.3.0" {
		t.Fatalf("version policy payload = %v, want 1.13.0 / 4.0.0 / 4.3.0", body)
	}
	capabilities, ok := body["capabilities"].([]any)
	if !ok || len(capabilities) != 0 {
		t.Fatalf("capabilities = %v, want empty array", body["capabilities"])
	}
}
