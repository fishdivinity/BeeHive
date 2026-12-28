package routers

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestAccountBillingDayRuleWriteReadAndSync(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	webToken, _, _ := env.register("billing-rule@example.com", "web")
	status, ledger, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Billing", "currency": "CNY"}, nil)
	requireOK(t, status, ledger, raw, "create ledger")

	status, login, raw := env.send("", http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": "billing-rule@example.com", "password": "pw123456", "client_type": "app",
		"device_name": "billing-app", "platform": "android", "app_version": "4.1.0",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("app login = %d %s", status, raw)
	}
	appToken, _ := login["access_token"].(string)
	deviceID, _ := login["device_id"].(string)
	if appToken == "" || deviceID == "" {
		t.Fatalf("app login missing token/device: %v", login)
	}

	webHeaders := map[string]string{"Authorization": "Bearer " + webToken}
	readAccount := func(id string) map[string]any {
		t.Helper()
		status, list, raw := readJSONArray(t, env.app, "/api/v1/read/ledgers/L01/accounts", webHeaders)
		if status != http.StatusOK {
			t.Fatalf("read accounts = %d %s", status, raw)
		}
		for _, item := range list {
			account, ok := item.(map[string]any)
			if ok && account["id"] == id {
				return account
			}
		}
		t.Fatalf("account %s not found in %s", id, raw)
		return nil
	}
	createAccount := func(body map[string]any) map[string]any {
		t.Helper()
		status, created, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", body, nil)
		if status != http.StatusOK {
			t.Fatalf("create account = %d %s", status, raw)
		}
		return created
	}
	patchAccount := func(id string, body map[string]any) map[string]any {
		t.Helper()
		status, updated, raw := env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+id, body, nil)
		if status != http.StatusOK {
			t.Fatalf("patch account = %d %s", status, raw)
		}
		return updated
	}

	created := createAccount(map[string]any{
		"base_change_id": 0, "name": "招行 Visa", "account_type": "credit_card", "currency": "CNY",
		"billing_day": 5, "payment_due_day": 23, "billing_day_rule": "current_cycle",
	})
	accountID := created["entity_id"].(string)
	account := readAccount(accountID)
	if account["billing_day_rule"] != "current_cycle" || account["billing_day"].(float64) != 5 {
		t.Fatalf("created account billing fields = %v", account)
	}
	status, workspace, raw := readJSONArray(t, env.app, "/api/v1/read/workspace/accounts", webHeaders)
	if status != http.StatusOK {
		t.Fatalf("read workspace accounts = %d %s", status, raw)
	}
	foundWorkspace := false
	for _, item := range workspace {
		if a, ok := item.(map[string]any); ok && a["id"] == accountID {
			foundWorkspace = true
			if a["billing_day_rule"] != "current_cycle" {
				t.Fatalf("workspace account billing_day_rule = %v", a["billing_day_rule"])
			}
		}
	}
	if !foundWorkspace {
		t.Fatalf("workspace account %s missing: %s", accountID, raw)
	}

	status, invalid, raw := env.send(webToken, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{
		"base_change_id": 0, "name": "非法偏好", "billing_day_rule": "future_unknown_mode",
	}, nil)
	if status != http.StatusUnprocessableEntity || invalid["error"] == nil {
		t.Fatalf("invalid create = %d %s", status, raw)
	}

	minimal := createAccount(map[string]any{"base_change_id": 0, "name": "备用卡"})
	minimalID := minimal["entity_id"].(string)
	if got := readAccount(minimalID)["billing_day_rule"]; got != nil {
		t.Fatalf("minimal account billing_day_rule = %v", got)
	}

	updated := patchAccount(accountID, map[string]any{"base_change_id": 0, "name": "招行白金卡"})
	if updated["entity_id"] != accountID {
		t.Fatalf("patch returned entity_id %v", updated["entity_id"])
	}
	if got := readAccount(accountID); got["name"] != "招行白金卡" || got["billing_day_rule"] != "current_cycle" {
		t.Fatalf("partial update changed billing preference: %v", got)
	}
	patchAccount(accountID, map[string]any{"base_change_id": 0, "billing_day_rule": "next_cycle"})
	if got := readAccount(accountID)["billing_day_rule"]; got != "next_cycle" {
		t.Fatalf("billing_day_rule after switch = %v", got)
	}

	status, shared, raw := env.send(webToken, http.MethodGet, "/api/v1/ledgers/L01/shared-resources", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("shared resources = %d %s", status, raw)
	}
	sharedFound := false
	for _, item := range shared["accounts"].([]any) {
		a := item.(map[string]any)
		if a["sync_id"] == accountID {
			sharedFound = true
			if a["billing_day_rule"] != "next_cycle" {
				t.Fatalf("shared account billing_day_rule = %v", a)
			}
		}
	}
	if !sharedFound {
		t.Fatalf("shared account %s missing: %s", accountID, raw)
	}

	status, invalidPatch, raw := env.send(webToken, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accountID,
		map[string]any{"base_change_id": 0, "billing_day_rule": "future_unknown_mode"}, nil)
	if status != http.StatusUnprocessableEntity || invalidPatch["error"] == nil {
		t.Fatalf("invalid patch = %d %s", status, raw)
	}
	patchAccount(accountID, map[string]any{"base_change_id": 0, "billing_day_rule": nil})
	if got := readAccount(accountID)["billing_day_rule"]; got != nil {
		t.Fatalf("billing_day_rule after clear = %v", got)
	}

	push := func(changes []any) {
		t.Helper()
		status, pushed, raw := env.send(appToken, http.MethodPost, "/api/v1/sync/push", map[string]any{
			"device_id": deviceID, "return_results": true, "changes": changes,
		}, nil)
		if status != http.StatusOK {
			t.Fatalf("sync push = %d %s", status, raw)
		}
		if pushed["accepted"].(float64) != float64(len(changes)) || pushed["rejected"].(float64) != 0 {
			t.Fatalf("sync push counts = %v", pushed)
		}
	}
	change := func(id string, payload map[string]any, secondsAgo int) map[string]any {
		return map[string]any{
			"ledger_id": nil, "entity_type": "account", "entity_sync_id": id, "action": "upsert",
			"updated_at": tsAt(env.now, time.Duration(-secondsAgo)*time.Second), "payload": payload,
		}
	}
	push([]any{change("cc-sync", map[string]any{
		"syncId": "cc-sync", "name": "Sync Card", "type": "credit_card", "currency": "CNY",
		"billingDayRule": "current_cycle",
	}, 10)})
	if got := readAccount("cc-sync"); got["billing_day_rule"] != "current_cycle" {
		t.Fatalf("pushed account billing_day_rule = %v", got["billing_day_rule"])
	}
	push([]any{change("cc-sync", map[string]any{"syncId": "cc-sync", "name": "Sync Card Renamed"}, 5)})
	if got := readAccount("cc-sync"); got["name"] != "Sync Card Renamed" || got["billing_day_rule"] != "current_cycle" {
		t.Fatalf("partial sync push changed billing preference: %v", got)
	}
	push([]any{change("cc-invalid", map[string]any{
		"syncId": "cc-invalid", "name": "Invalid Rule", "type": "credit_card",
		"billingDayRule": "future_unknown_mode",
	}, 5)})
	if got := readAccount("cc-invalid")["billing_day_rule"]; got != nil {
		t.Fatalf("invalid pushed billing_day_rule = %v", got)
	}

	status, pulled, raw := env.send(appToken, http.MethodGet,
		"/api/v1/sync/pull?since=0&limit=200&device_id="+deviceID, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("sync pull = %d %s", status, raw)
	}
	foundPulledRule := false
	for _, item := range pulled["changes"].([]any) {
		c := item.(map[string]any)
		if c["entity_type"] == "account" && c["entity_sync_id"] == "cc-sync" {
			payload := c["payload"].(map[string]any)
			if payload["billingDayRule"] == "current_cycle" {
				foundPulledRule = true
			}
		}
	}
	if !foundPulledRule {
		t.Fatalf("sync pull has no account change with billingDayRule=current_cycle: %s", raw)
	}

	status, full, raw := env.send(appToken, http.MethodGet, "/api/v1/sync/full?ledger_id=L01", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("sync full = %d %s", status, raw)
	}
	snapshotRaw, ok := full["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot missing: %s", raw)
	}
	snapshot := snapshotRaw
	payload, ok := snapshot["payload"].(map[string]any)
	if !ok {
		t.Fatalf("snapshot payload type %T: %s", snapshot["payload"], raw)
	}
	contentText, ok := payload["content"].(string)
	if !ok {
		t.Fatalf("snapshot content type %T: %s", payload["content"], raw)
	}
	var content map[string]any
	if err := json.Unmarshal([]byte(contentText), &content); err != nil {
		t.Fatalf("snapshot content: %v", err)
	}
	seenAccounts := map[string]map[string]any{}
	for _, item := range content["accounts"].([]any) {
		a := item.(map[string]any)
		seenAccounts[a["syncId"].(string)] = a
	}
	if seenAccounts["cc-sync"]["billingDayRule"] != "current_cycle" {
		t.Fatalf("snapshot cc-sync = %v", seenAccounts["cc-sync"])
	}
	if _, present := seenAccounts["cc-invalid"]["billingDayRule"]; present {
		t.Fatalf("snapshot must omit unset billingDayRule: %v", seenAccounts["cc-invalid"])
	}
}
