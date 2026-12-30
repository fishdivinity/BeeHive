package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

type accountPolicyEnv struct {
	t      *testing.T
	st     *store.Store
	svc    *Service
	engine *write.Engine
	frames []map[string]any
}

func newAccountPolicyEnv(t *testing.T) *accountPolicyEnv {
	t.Helper()
	st := newTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	seed := []string{
		`UPDATE users SET is_enabled = 1 WHERE id = 'u2'`,
		`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l1', 'u1', 'owner', '2026-12-21 12:00:00.000000')`,
		`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l1', 'u2', 'editor', '2026-12-21 12:00:00.000000')`,
		`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
			VALUES ('l2', 'u2', 'ext-l2', 'Editor Book', 'CNY', 1, '2026-12-21 12:00:00.000000')`,
		`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l2', 'u2', 'owner', '2026-12-21 12:00:00.000000')`,
		`INSERT INTO user_profiles(user_id, primary_currency, updated_at)
			VALUES ('u1', 'CNY', '2026-12-21 12:00:00.000000')`,
		`INSERT INTO user_profiles(user_id, primary_currency, updated_at)
			VALUES ('u2', 'CNY', '2026-12-21 12:00:00.000000')`,
	}
	for _, stmt := range seed {
		if _, err := st.DB().ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	engine, err := write.New(st, write.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("write.New: %v", err)
	}
	env := &accountPolicyEnv{t: t, st: st, engine: engine}
	svc, err := New(Options{
		Store:         st,
		Authenticator: newFakeAuthenticator(),
		ServerVersion: "test-version",
		Clock:         func() time.Time { return now },
		Config:        &config.Config{APIPrefix: "/api/v1"},
		WriteEngine:   engine,
		Broadcast: func(userID string, payload map[string]any) {
			env.frames = append(env.frames, map[string]any{"user_id": userID, "payload": payload})
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.RegisterDefaultHandlers(); err != nil {
		t.Fatalf("RegisterDefaultHandlers: %v", err)
	}
	env.svc = svc
	return env
}

func (e *accountPolicyEnv) call(userID, tool string, args map[string]any) (any, error) {
	return e.svc.handlers[tool](context.Background(), &ToolCall{
		Name: tool, Arguments: args,
		Auth: &AuthContext{UserID: userID, Scopes: map[string]struct{}{ScopeMCPRead: {}, ScopeMCPWrite: {}}},
	})
}

func (e *accountPolicyEnv) callMap(userID, tool string, args map[string]any) map[string]any {
	e.t.Helper()
	out, err := e.call(userID, tool, args)
	if err != nil {
		e.t.Fatalf("%s as %s: %v", tool, userID, err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		e.t.Fatalf("%s as %s returned %T want map", tool, userID, out)
	}
	return m
}

func (e *accountPolicyEnv) callList(userID, tool string, args map[string]any) []any {
	e.t.Helper()
	out, err := e.call(userID, tool, args)
	if err != nil {
		e.t.Fatalf("%s as %s: %v", tool, userID, err)
	}
	list, ok := out.([]any)
	if !ok {
		e.t.Fatalf("%s as %s returned %T want list", tool, userID, out)
	}
	return list
}

func (e *accountPolicyEnv) wantToolError(userID, tool string, args map[string]any, substr string) {
	e.t.Helper()
	_, err := e.call(userID, tool, args)
	if err == nil {
		e.t.Fatalf("%s as %s should fail with %q", tool, userID, substr)
	}
	if !strings.Contains(err.Error(), substr) {
		e.t.Fatalf("%s as %s error = %q want substring %q", tool, userID, err.Error(), substr)
	}
}

func (e *accountPolicyEnv) createAccount(userID, ledgerID, name, accountType string, initial float64, extra map[string]any) string {
	e.t.Helper()
	data := map[string]any{
		"name": name, "account_type": accountType, "currency": "CNY", "initial_balance": initial,
	}
	maps.Copy(data, extra)
	out := e.callMap(userID, "manage_account", map[string]any{
		"action": "create", "ledger_id": ledgerID, "data": data,
	})
	if out["status"] != "completed" {
		e.t.Fatalf("manage_account create %s = %v", name, out)
	}
	ids, _ := out["sync_ids"].([]any)
	if len(ids) != 1 {
		e.t.Fatalf("manage_account create %s sync_ids = %v", name, out["sync_ids"])
	}
	id, _ := ids[0].(string)
	if id == "" {
		e.t.Fatalf("manage_account create %s empty sync id", name)
	}
	return id
}

func listItemsBy(t *testing.T, list []any, key string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item == nil {
			t.Fatalf("list item is %T want map", raw)
		}
		id, _ := item[key].(string)
		if id == "" {
			t.Fatalf("list item missing %q: %v", key, item)
		}
		out[id] = item
	}
	return out
}

func TestAccountExcludeFlagAndSharedLedgerReadPolicies(t *testing.T) {
	env := newAccountPolicyEnv(t)

	mainBank := env.createAccount("u1", "ext-l1", "Main Bank", "bank_card", 10000, nil)
	creditCard := env.createAccount("u1", "ext-l1", "Credit Card", "credit_card", -1000, nil)
	positiveLoan := env.createAccount("u1", "ext-l1", "Positive Loan", "loan", 200, nil)
	excludedDeposit := env.createAccount("u1", "ext-l1", "Excluded Deposit", "deposit", 5000, map[string]any{"exclude_from_total": true})
	privateSavings := env.createAccount("u1", "ext-l1", "Private Savings", "bank_card", 300000, map[string]any{"exclude_from_total": true})
	secretCash := env.createAccount("u1", "ext-l1", "Secret Cash", "cash", 20000, map[string]any{"hidden": true})
	editorCash := env.createAccount("u2", "ext-l2", "Editor Cash", "cash", 500, nil)

	// 模拟存量投影：currency 含空格/小写或为空时，MCP 读数必须归一。
	for _, stmt := range []string{
		`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, initial_balance, hidden)
			VALUES ('u1', 'acc-legacy-usd', 'Legacy USD', 'cash', ' usd ', 100.0, 1)`,
		`INSERT INTO user_account_projection(user_id, sync_id, name, account_type, currency, initial_balance, hidden)
			VALUES ('u1', 'acc-blank-currency', 'Blank Currency', 'cash', '  ', 50.0, 1)`,
		`INSERT INTO user_exchange_rate_projection(user_id, sync_id, base_currency, quote_currency, rate, updated_at)
			VALUES ('u1', 'rate-usd', 'CNY', 'USD', '8.0', '2026-12-21 12:00:00.000000')`,
	} {
		if _, err := env.st.DB().ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	// list_accounts：Owner 看全量真值，Editor 只看到非隐藏且未排除的账户，期初余额脱敏。
	ownerAccounts := listItemsBy(t, env.callList("u1", "list_accounts", map[string]any{"ledger_id": "ext-l1"}), "id")
	if len(ownerAccounts) != 8 {
		t.Fatalf("owner list_accounts count = %d want 8: %v", len(ownerAccounts), ownerAccounts)
	}
	if item := ownerAccounts[mainBank]; item["initial_balance"] != 10000.0 || item["exclude_from_total"] != false {
		t.Fatalf("owner Main Bank = %v", item)
	}
	if item := ownerAccounts[excludedDeposit]; item["initial_balance"] != 5000.0 || item["exclude_from_total"] != true {
		t.Fatalf("owner Excluded Deposit = %v", item)
	}
	if item := ownerAccounts[privateSavings]; item["initial_balance"] != 300000.0 || item["exclude_from_total"] != true {
		t.Fatalf("owner Private Savings = %v", item)
	}
	if item := ownerAccounts[secretCash]; item["hidden"] != true || item["initial_balance"] != 20000.0 {
		t.Fatalf("owner Secret Cash = %v", item)
	}
	if _, ok := ownerAccounts[editorCash]; ok {
		t.Fatal("owner list_accounts leaked editor account")
	}

	editorAccounts := listItemsBy(t, env.callList("u2", "list_accounts", map[string]any{"ledger_id": "ext-l1"}), "id")
	if len(editorAccounts) != 3 {
		t.Fatalf("editor list_accounts count = %d want 3: %v", len(editorAccounts), editorAccounts)
	}
	for _, id := range []string{mainBank, creditCard, positiveLoan} {
		item, ok := editorAccounts[id]
		if !ok {
			t.Fatalf("editor list_accounts missing visible account %s: %v", id, editorAccounts)
		}
		if item["initial_balance"] != 0.0 {
			t.Fatalf("editor list_accounts %s initial_balance = %v want 0.0", id, item["initial_balance"])
		}
		if item["exclude_from_total"] != false {
			t.Fatalf("editor list_accounts %s exclude_from_total = %v want false", id, item["exclude_from_total"])
		}
	}
	for _, id := range []string{excludedDeposit, privateSavings, secretCash} {
		if _, ok := editorAccounts[id]; ok {
			t.Fatalf("editor list_accounts leaked private account %s", id)
		}
	}
	// Editor 不传 ledger_id 时仍读取自己的字典，不落到共享账本 Owner。
	ownEditorAccounts := listItemsBy(t, env.callList("u2", "list_accounts", map[string]any{}), "id")
	if len(ownEditorAccounts) != 1 || ownEditorAccounts[editorCash] == nil {
		t.Fatalf("editor own list_accounts = %v", ownEditorAccounts)
	}
	if ownEditorAccounts[editorCash]["initial_balance"] != 500.0 {
		t.Fatalf("editor own account initial_balance = %v want 500", ownEditorAccounts[editorCash]["initial_balance"])
	}

	// get_bookkeeping_context 的共享字典：行不丢，但非 Owner 的期初余额必须脱敏。
	ownerContext := env.callMap("u1", "get_bookkeeping_context", map[string]any{"ledger_id": "ext-l1"})
	ownerDict := listItemsBy(t, ownerContext["dictionary"].(map[string]any)["accounts"].([]any), "sync_id")
	excludedInitial, _ := ownerDict[excludedDeposit]["initial_balance"].(*float64)
	if excludedInitial == nil || *excludedInitial != 5000.0 || ownerDict[excludedDeposit]["exclude_from_total"] != true {
		t.Fatalf("owner bookkeeping dictionary excluded account = %v", ownerDict[excludedDeposit])
	}
	secretInitial, _ := ownerDict[secretCash]["initial_balance"].(*float64)
	if ownerDict[secretCash]["hidden"] != true || secretInitial == nil || *secretInitial != 20000.0 {
		t.Fatalf("owner bookkeeping dictionary secret account = %v", ownerDict[secretCash])
	}
	editorContext := env.callMap("u2", "get_bookkeeping_context", map[string]any{"ledger_id": "ext-l1"})
	editorDict := listItemsBy(t, editorContext["dictionary"].(map[string]any)["accounts"].([]any), "sync_id")
	if len(editorDict) != 8 {
		t.Fatalf("editor bookkeeping dictionary accounts = %d want 8 (rows retained)", len(editorDict))
	}
	for id, item := range editorDict {
		if item["initial_balance"] != 0.0 {
			t.Fatalf("editor bookkeeping dictionary %s initial_balance = %v want 0.0", id, item["initial_balance"])
		}
	}
	if editorDict[privateSavings]["exclude_from_total"] != true || editorDict[secretCash]["hidden"] != true {
		t.Fatalf("editor bookkeeping dictionary flags = %v / %v", editorDict[privateSavings], editorDict[secretCash])
	}

	// get_account_balances：单账户真实余额、exclude 不进 totals、loan 正余额计资产、币种归一。
	ownerBalances := env.callMap("u1", "get_account_balances", map[string]any{})
	ownerSlots := listItemsBy(t, ownerBalances["accounts"].([]any), "account_id")
	if ownerSlots[excludedDeposit]["balance"] != 5000.0 || ownerSlots[excludedDeposit]["exclude_from_total"] != true {
		t.Fatalf("excluded account slot = %v", ownerSlots[excludedDeposit])
	}
	if ownerSlots[mainBank]["balance"] != 10000.0 || ownerSlots[mainBank]["exclude_from_total"] != false {
		t.Fatalf("main bank slot = %v", ownerSlots[mainBank])
	}
	if ownerSlots["acc-legacy-usd"]["currency"] != "USD" || ownerSlots["acc-legacy-usd"]["balance"] != 100.0 {
		t.Fatalf("legacy usd slot = %v", ownerSlots["acc-legacy-usd"])
	}
	if ownerSlots["acc-blank-currency"]["currency"] != "CNY" {
		t.Fatalf("blank currency slot = %v", ownerSlots["acc-blank-currency"])
	}
	if _, leaked := ownerSlots[editorCash]; leaked {
		t.Fatal("owner get_account_balances included editor account")
	}
	totals := ownerBalances["totals_by_currency"].(map[string]any)
	if len(totals) != 2 {
		t.Fatalf("owner totals currencies = %v want CNY and USD", totals)
	}
	cny := totals["CNY"].(map[string]any)
	if cny["assets"] != 30250.0 || cny["liabilities"] != 1000.0 || cny["net_worth"] != 29250.0 {
		t.Fatalf("owner CNY totals = %v", cny)
	}
	usd := totals["USD"].(map[string]any)
	if usd["assets"] != 100.0 || usd["liabilities"] != 0.0 || usd["net_worth"] != 100.0 {
		t.Fatalf("owner USD totals = %v", usd)
	}

	// 显式传别人的 ledger_id 必须拒绝；无 ledger_id 的 personal/visible 都只返回本人账户。
	for _, scope := range []string{"personal", "visible"} {
		env.wantToolError("u2", "get_account_balances", map[string]any{
			"ledger_id": "ext-l1", "scope": scope,
		}, "Insufficient ledger role")
		editorBalances := env.callMap("u2", "get_account_balances", map[string]any{"scope": scope})
		editorSlots := listItemsBy(t, editorBalances["accounts"].([]any), "account_id")
		if len(editorSlots) != 1 || editorSlots[editorCash] == nil {
			t.Fatalf("editor %s balances leaked accounts: %v", scope, editorSlots)
		}
		editorCNY := editorBalances["totals_by_currency"].(map[string]any)["CNY"].(map[string]any)
		if editorCNY["assets"] != 500.0 || editorCNY["net_worth"] != 500.0 {
			t.Fatalf("editor %s CNY totals = %v", scope, editorCNY)
		}
	}
	env.wantToolError("u2", "get_account_balances", map[string]any{"ledger_id": "ext-l1"}, "Insufficient ledger role")
	// Editor 对自有账本显式查询仍可用。
	editorOwn := env.callMap("u2", "get_account_balances", map[string]any{"ledger_id": "ext-l2"})
	if len(editorOwn["accounts"].([]any)) != 1 {
		t.Fatalf("editor own ledger balances = %v", editorOwn)
	}

	// get_net_worth_history：沿用同一隐私边界，排除 exclude_from_total 账户，统一币种，并沿用资产/负债符号规则。
	env.wantToolError("u2", "get_net_worth_history", map[string]any{"ledger_id": "ext-l1"}, "Insufficient ledger role")
	ownerHistory := env.callMap("u1", "get_net_worth_history", map[string]any{"base_currency": " cny "})
	if ownerHistory["currency"] != "CNY" {
		t.Fatalf("owner history currency = %v want CNY", ownerHistory["currency"])
	}
	missingCurrencies, _ := ownerHistory["missing_conversion_currencies"].([]string)
	if ownerHistory["conversion_complete"] != true || len(missingCurrencies) != 0 {
		t.Fatalf("owner history conversion = complete:%v missing:%v", ownerHistory["conversion_complete"], ownerHistory["missing_conversion_currencies"])
	}
	ownerSeries := ownerHistory["series"].([]any)
	if len(ownerSeries) == 0 {
		t.Fatal("owner history series is empty")
	}
	latest := ownerSeries[len(ownerSeries)-1].(map[string]any)
	if latest["assets"] != 31050.0 || latest["liabilities"] != 1000.0 || latest["net_worth"] != 30050.0 {
		t.Fatalf("owner history latest = %v", latest)
	}
	seriesByCurrency := ownerHistory["series_by_currency"].([]any)
	lastCurrencies := seriesByCurrency[len(seriesByCurrency)-1].(map[string]any)["by_currency"].(map[string]any)
	if len(lastCurrencies) != 2 {
		t.Fatalf("owner history currencies = %v want CNY and USD", lastCurrencies)
	}
	historyCNY := lastCurrencies["CNY"].(map[string]any)
	if historyCNY["assets"] != 30250.0 || historyCNY["liabilities"] != 1000.0 || historyCNY["net_worth"] != 29250.0 {
		t.Fatalf("owner history CNY = %v", historyCNY)
	}
	historyUSD := lastCurrencies["USD"].(map[string]any)
	if historyUSD["assets"] != 100.0 || historyUSD["liabilities"] != 0.0 || historyUSD["net_worth"] != 100.0 {
		t.Fatalf("owner history USD = %v", historyUSD)
	}

	editorHistory := env.callMap("u2", "get_net_worth_history", map[string]any{})
	editorSeries := editorHistory["series"].([]any)
	if len(editorSeries) == 0 {
		t.Fatal("editor history series is empty")
	}
	editorLatest := editorSeries[len(editorSeries)-1].(map[string]any)
	if editorLatest["net_worth"] != 500.0 || editorLatest["assets"] != 500.0 {
		t.Fatalf("editor history latest = %v want net worth 500", editorLatest)
	}
	editorCurrencies := editorHistory["series_by_currency"].([]any)
	editorCurrencyMap := editorCurrencies[len(editorCurrencies)-1].(map[string]any)["by_currency"].(map[string]any)
	if len(editorCurrencyMap) != 1 || editorCurrencyMap["CNY"] == nil {
		t.Fatalf("editor history currencies = %v want only CNY", editorCurrencyMap)
	}

	// manage_account：exclude_from_total 透传到写引擎；update 缺键保留，显式 false 清除。
	toggleID := env.createAccount("u1", "ext-l1", "Toggle Account", "cash", 10, map[string]any{"exclude_from_total": true})
	rename := env.callMap("u1", "manage_account", map[string]any{
		"action": "update", "ledger_id": "ext-l1", "account_id": toggleID,
		"data": map[string]any{"name": "Toggle Account Renamed"},
	})
	if rename["status"] != "completed" {
		t.Fatalf("manage_account rename = %v", rename)
	}
	if got := accountProjectionExcludeFlag(t, env.st, "u1", toggleID); got != 1 {
		t.Fatalf("exclude_from_total after key-omitted update = %d want 1", got)
	}
	clearExclude := env.callMap("u1", "manage_account", map[string]any{
		"action": "update", "ledger_id": "ext-l1", "account_id": toggleID,
		"data": map[string]any{"exclude_from_total": false},
	})
	if clearExclude["status"] != "completed" {
		t.Fatalf("manage_account clear exclude = %v", clearExclude)
	}
	if got := accountProjectionExcludeFlag(t, env.st, "u1", toggleID); got != 0 {
		t.Fatalf("exclude_from_total after explicit false = %d want 0", got)
	}

	// 读侧 rename 后名称已更新。
	listedAfter := listItemsBy(t, env.callList("u1", "list_accounts", map[string]any{"ledger_id": "ext-l1"}), "id")
	if listedAfter[toggleID]["name"] != "Toggle Account Renamed" {
		t.Fatalf("renamed account = %v", listedAfter[toggleID])
	}
}

func accountProjectionExcludeFlag(t *testing.T, st *store.Store, userID, syncID string) int {
	t.Helper()
	var flag int
	if err := st.DB().QueryRowContext(context.Background(), `SELECT exclude_from_total FROM user_account_projection
		WHERE user_id = ? AND sync_id = ?`, userID, syncID).Scan(&flag); err != nil {
		t.Fatalf("read exclude_from_total %s/%s: %v", userID, syncID, err)
	}
	return flag
}

func TestListChangesMasksSharedAccountInitialBalance(t *testing.T) {
	env := newAccountPolicyEnv(t)
	mainID := env.createAccount("u1", "ext-l1", "Shared Main", "bank_card", 10000, nil)
	secretID := env.createAccount("u1", "ext-l1", "Shared Secret", "bank_card", 20000, map[string]any{"hidden": true})
	privateID := env.createAccount("u1", "ext-l1", "Shared Private", "bank_card", 300000, map[string]any{"exclude_from_total": true})
	tempID := env.createAccount("u1", "ext-l1", "Temp Delete", "cash", 5, nil)

	now := "2026-12-21 12:00:00.000000"
	insertChange := func(entityType, syncID, action, payload string) {
		t.Helper()
		if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO change_log(scope, scope_key, ledger_id, user_id,
			entity_type, entity_sync_id, action, payload, updated_at, updated_by_device_id, updated_by_user_id, created_at)
			VALUES ('user', 'u1', NULL, 'u1', ?, ?, ?, ?, ?, 'test-device', 'u1', ?)`,
			entityType, syncID, action, payload, now, now); err != nil {
			t.Fatalf("insert change %s/%s: %v", entityType, syncID, err)
		}
	}
	insertChange("account", "acc-legacy-snake", "upsert",
		`{"syncId":"acc-legacy-snake","name":"Legacy Snake","initialBalance":9999.0,"initial_balance":9999.0}`)
	insertChange("account", "acc-legacy-delete", "delete",
		`{"syncId":"acc-legacy-delete","initialBalance":123.0,"initial_balance":456.0}`)
	insertChange("transaction", "tx-manual", "upsert",
		`{"syncId":"tx-manual","initialBalance":777.0}`)
	if _, err := env.st.DB().ExecContext(context.Background(), `UPDATE seq_counter SET value = (SELECT COALESCE(MAX(seq), 0) FROM change_log)
		WHERE name = 'change_log'`); err != nil {
		t.Fatalf("sync seq_counter after manual changes: %v", err)
	}

	deleted := env.callMap("u1", "manage_account", map[string]any{
		"action": "delete", "ledger_id": "ext-l1", "account_id": tempID, "confirm": true,
	})
	if deleted["status"] != "completed" {
		t.Fatalf("manage_account delete = %v", deleted)
	}

	editorItems := listItemsBy(t, env.callMap("u2", "list_changes", map[string]any{"ledger_id": "ext-l1"})["items"].([]any), "sync_id")
	editorPayload := func(syncID string) map[string]any {
		t.Helper()
		item, ok := editorItems[syncID]
		if !ok {
			t.Fatalf("editor list_changes missing %s", syncID)
		}
		payload, _ := item["payload"].(map[string]any)
		if payload == nil {
			t.Fatalf("editor list_changes %s payload = %v", syncID, item["payload"])
		}
		return payload
	}
	for _, id := range []string{mainID, secretID, privateID} {
		if got := editorPayload(id)["initialBalance"]; got != 0.0 {
			t.Fatalf("editor list_changes %s initialBalance = %v want 0.0", id, got)
		}
		if _, ok := editorPayload(id)["initial_balance"]; ok {
			t.Fatalf("editor list_changes %s invented snake key: %v", id, editorPayload(id))
		}
	}
	if p := editorPayload("acc-legacy-snake"); p["initialBalance"] != 0.0 || p["initial_balance"] != 0.0 {
		t.Fatalf("editor legacy snake payload = %v", p)
	}
	if p := editorPayload("acc-legacy-delete"); p["initialBalance"] != 0.0 || p["initial_balance"] != 0.0 {
		t.Fatalf("editor legacy delete payload = %v", p)
	}
	realDelete := editorPayload(tempID)
	if _, ok := realDelete["initialBalance"]; ok {
		t.Fatalf("editor delete payload invented initialBalance: %v", realDelete)
	}
	if _, ok := realDelete["initial_balance"]; ok {
		t.Fatalf("editor delete payload invented initial_balance: %v", realDelete)
	}
	if got := editorPayload("tx-manual")["initialBalance"]; !jsonNumberEquals(got, "777.0") {
		t.Fatalf("editor non-account payload initialBalance = %v want 777", got)
	}

	ownerItems := listItemsBy(t, env.callMap("u1", "list_changes", map[string]any{"ledger_id": "ext-l1"})["items"].([]any), "sync_id")
	ownerPayload := func(syncID string) map[string]any {
		t.Helper()
		item, ok := ownerItems[syncID]
		if !ok {
			t.Fatalf("owner list_changes missing %s", syncID)
		}
		payload, _ := item["payload"].(map[string]any)
		if payload == nil {
			t.Fatalf("owner list_changes %s payload = %v", syncID, item["payload"])
		}
		return payload
	}
	if got := ownerPayload(mainID)["initialBalance"]; !jsonNumberEquals(got, "10000.0") {
		t.Fatalf("owner list_changes main initialBalance = %v want 10000", got)
	}
	if got := ownerPayload(privateID)["initialBalance"]; !jsonNumberEquals(got, "300000.0") {
		t.Fatalf("owner list_changes private initialBalance = %v want 300000", got)
	}
	if p := ownerPayload("acc-legacy-snake"); !jsonNumberEquals(p["initialBalance"], "9999.0") || !jsonNumberEquals(p["initial_balance"], "9999.0") {
		t.Fatalf("owner legacy snake payload = %v", p)
	}
	if p := ownerPayload("acc-legacy-delete"); !jsonNumberEquals(p["initialBalance"], "123.0") || !jsonNumberEquals(p["initial_balance"], "456.0") {
		t.Fatalf("owner legacy delete payload = %v", p)
	}
	realDelete = ownerPayload(tempID)
	if _, ok := realDelete["initialBalance"]; ok {
		t.Fatalf("owner delete payload mutated: %v", realDelete)
	}
	if got := ownerPayload("tx-manual")["initialBalance"]; !jsonNumberEquals(got, "777.0") {
		t.Fatalf("owner non-account payload = %v", ownerPayload("tx-manual"))
	}
}

func TestReconcileAndCheckpointRequireLedgerOwner(t *testing.T) {
	env := newAccountPolicyEnv(t)
	accountID := env.createAccount("u1", "ext-l1", "Reconcile Bank", "bank_card", 1000, nil)

	reconcileArgs := func() map[string]any {
		return map[string]any{
			"ledger_id": "ext-l1", "account_id": accountID,
			"at": "2026-12-31", "actual_balance": 1000.0, "time_zone": "UTC",
		}
	}
	env.wantToolError("u2", "reconcile_account", reconcileArgs(), "Insufficient ledger role")
	ownerResult := env.callMap("u1", "reconcile_account", reconcileArgs())
	if ownerResult["reconciled"] != true || ownerResult["calculated_balance"] != 1000.0 {
		t.Fatalf("owner reconcile_account = %v", ownerResult)
	}

	checkpointArgs := reconcileArgs()
	checkpointArgs["source_system"] = "manual"
	checkpointArgs["confirm"] = true
	env.wantToolError("u2", "save_reconciliation_checkpoint", checkpointArgs, "Insufficient ledger role")
	checkpoint := env.callMap("u1", "save_reconciliation_checkpoint", checkpointArgs)
	if checkpoint["kind"] != "checkpoint" || checkpoint["status"] != "confirmed" {
		t.Fatalf("owner save_reconciliation_checkpoint = %v", checkpoint)
	}
}

func TestMCPAccountSharedResourceBroadcastMasksInitialBalance(t *testing.T) {
	env := newAccountPolicyEnv(t)
	accountID := env.createAccount("u1", "ext-l1", "Broadcast Acc", "bank_card", 777, map[string]any{
		"hidden": true, "exclude_from_total": true,
	})
	sharedFrames := func() []map[string]any {
		out := []map[string]any{}
		for _, frame := range env.frames {
			if frame["user_id"] != "u2" {
				continue
			}
			payload, _ := frame["payload"].(map[string]any)
			if payload["type"] == "shared_resource_change" && payload["resourceType"] == "account" {
				out = append(out, payload)
			}
		}
		return out
	}
	frames := sharedFrames()
	if len(frames) != 1 {
		t.Fatalf("shared_resource_change account frames = %d want 1: %v", len(frames), frames)
	}
	if frames[0]["action"] != "upsert" {
		t.Fatalf("shared_resource_change action = %v", frames[0]["action"])
	}
	payload := frames[0]["payload"].(map[string]any)
	if payload["initialBalance"] != 0.0 {
		t.Fatalf("shared_resource_change initialBalance = %v want 0.0", payload["initialBalance"])
	}
	if payload["hidden"] != true || payload["excludeFromTotal"] != true {
		t.Fatalf("shared_resource_change flags = %v", payload)
	}

	env.frames = nil
	deleted := env.callMap("u1", "manage_account", map[string]any{
		"action": "delete", "ledger_id": "ext-l1", "account_id": accountID, "confirm": true,
	})
	if deleted["status"] != "completed" {
		t.Fatalf("manage_account delete = %v", deleted)
	}
	frames = sharedFrames()
	if len(frames) != 1 || frames[0]["action"] != "delete" {
		t.Fatalf("shared_resource_change delete frames = %v", frames)
	}
	deletePayload := frames[0]["payload"].(map[string]any)
	if _, ok := deletePayload["initialBalance"]; ok {
		t.Fatalf("shared_resource_change delete payload invented initialBalance: %v", deletePayload)
	}
}

func TestManageAccountSchemaExposesExcludeFromTotal(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatalf("ToolDefinitions: %v", err)
	}
	var manage *ToolSpec
	for _, spec := range specs {
		if spec.Name == "manage_account" {
			manage = spec
			break
		}
	}
	if manage == nil {
		t.Fatal("manage_account tool missing")
	}
	accountFields := manage.schemaNode["$defs"].(map[string]any)["AccountFields"].(map[string]any)
	properties := accountFields["properties"].(map[string]any)
	exclude, ok := properties["exclude_from_total"].(map[string]any)
	if !ok {
		t.Fatalf("AccountFields.exclude_from_total missing: %v", properties)
	}
	branches, _ := exclude["anyOf"].([]any)
	if len(branches) != 2 || branches[0].(map[string]any)["type"] != "boolean" || branches[1].(map[string]any)["type"] != "null" {
		t.Fatalf("AccountFields.exclude_from_total schema = %v", exclude)
	}
	if _, ok := exclude["default"]; !ok {
		t.Fatalf("AccountFields.exclude_from_total default missing: %v", exclude)
	}

	args, err := manage.validateArguments(json.RawMessage(
		`{"action":"create","ledger_id":"ext-l1","data":{"name":"Cash","exclude_from_total":true}}`))
	if err != nil {
		t.Fatalf("validate exclude_from_total true: %v", err)
	}
	data := args["data"].(map[string]any)
	if data["exclude_from_total"] != true {
		t.Fatalf("validated data exclude_from_total = %v want true", data["exclude_from_total"])
	}
	args, err = manage.validateArguments(json.RawMessage(
		`{"action":"update","ledger_id":"ext-l1","account_id":"acc-1","data":{"exclude_from_total":false}}`))
	if err != nil {
		t.Fatalf("validate exclude_from_total false: %v", err)
	}
	if args["data"].(map[string]any)["exclude_from_total"] != false {
		t.Fatalf("validated data exclude_from_total = %v want false", args["data"].(map[string]any)["exclude_from_total"])
	}
	if _, err := manage.validateArguments(json.RawMessage(
		`{"action":"create","ledger_id":"ext-l1","data":{"name":"Cash","exclude_from_total":"yes"}}`)); err == nil {
		t.Fatal("exclude_from_total string should fail schema validation")
	}
}
