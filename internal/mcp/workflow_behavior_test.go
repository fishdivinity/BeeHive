package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/write"
)

// TestOccurrenceWallClockNonUTCMonthEndAndDST 对齐上游
// tests/test_mcp_workflows.py:248-266,332-345：anchor_local 按字面墙钟解析并落到规则时区。
func TestOccurrenceWallClockNonUTCMonthEndAndDST(t *testing.T) {
	s := &Service{}
	mustTime := func(raw string) time.Time {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatalf("parse %s: %v", raw, err)
		}
		return parsed
	}
	occur := func(data map[string]any, index int) *time.Time {
		t.Helper()
		got, err := s.occurrence(data, index)
		if err != nil {
			t.Fatalf("occurrence(%d): %v", index, err)
		}
		return got
	}

	monthly := map[string]any{
		"anchor_local": "2026-01-31T09:00:00+08:00",
		"rule": map[string]any{
			"frequency": "monthly", "interval": float64(1), "time_zone": "Asia/Shanghai", "dst_policy": "skip",
		},
	}
	for index, want := range []string{
		"2026-01-31T01:00:00Z", "2026-02-28T01:00:00Z", "2026-03-31T01:00:00Z",
	} {
		got := occur(monthly, index)
		if got == nil || !got.Equal(mustTime(want)) {
			t.Fatalf("monthly occurrence[%d] = %v want %s", index, got, want)
		}
	}
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	for index, want := range []string{
		"2026-01-31T09:00:00+08:00", "2026-02-28T09:00:00+08:00", "2026-03-31T09:00:00+08:00",
	} {
		got := occur(monthly, index)
		if got == nil || formatLocalISO(*got, shanghai) != want {
			t.Fatalf("monthly local occurrence[%d] = %v want %s", index, got, want)
		}
	}

	// 年规则夹取 2 月 29 日 → 平年 2 月 28 日，且仍按 +08:00 墙钟 09:00 落 UTC 01:00。
	yearly := map[string]any{
		"anchor_local": "2024-02-29T09:00:00+08:00",
		"rule": map[string]any{
			"frequency": "yearly", "interval": float64(1), "time_zone": "Asia/Shanghai", "dst_policy": "skip",
		},
	}
	for index, want := range []string{"2024-02-29T01:00:00Z", "2025-02-28T01:00:00Z"} {
		got := occur(yearly, index)
		if got == nil || !got.Equal(mustTime(want)) {
			t.Fatalf("yearly occurrence[%d] = %v want %s", index, got, want)
		}
	}

	// DST gap：2026-03-08 02:30 America/New_York 不存在 → skip 返回 nil，次日 UTC 06:30。
	gap := map[string]any{
		"anchor_local": "2026-03-07T02:30:00-05:00",
		"rule": map[string]any{
			"frequency": "daily", "interval": float64(1), "time_zone": "America/New_York", "dst_policy": "skip",
		},
	}
	if got := occur(gap, 0); got == nil || !got.Equal(mustTime("2026-03-07T07:30:00Z")) {
		t.Fatalf("gap occurrence[0] = %v", got)
	}
	if got := occur(gap, 1); got != nil {
		t.Fatalf("gap occurrence[1] = %v want nil", got)
	}
	if got := occur(gap, 2); got == nil || !got.Equal(mustTime("2026-03-09T06:30:00Z")) || got.Hour() != 6 {
		t.Fatalf("gap occurrence[2] = %v want 2026-03-09T06:30:00Z", got)
	}

	// DST overlap：2026-11-01 01:30 America/New_York 出现两次（05:30Z / 06:30Z）。
	overlap := map[string]any{
		"anchor_local": "2026-10-31T01:30:00-04:00",
		"rule": map[string]any{
			"frequency": "daily", "interval": float64(1), "time_zone": "America/New_York", "dst_policy": "first",
		},
	}
	first := occur(overlap, 1)
	if first == nil || !first.Equal(mustTime("2026-11-01T05:30:00Z")) {
		t.Fatalf("overlap first = %v want 2026-11-01T05:30:00Z", first)
	}
	overlap["rule"].(map[string]any)["dst_policy"] = "second"
	second := occur(overlap, 1)
	if second == nil || second.Sub(*first) != time.Hour || !second.Equal(mustTime("2026-11-01T06:30:00Z")) {
		t.Fatalf("overlap second = %v first = %v want +1h", second, first)
	}
	overlap["rule"].(map[string]any)["dst_policy"] = "skip"
	if got := occur(overlap, 1); got != nil {
		t.Fatalf("overlap skip = %v want nil", got)
	}

	// 紧凑偏移 +0800 / Z 也按字面墙钟剥离。
	for _, anchor := range []string{"2026-01-31T09:00:00+0800", "2026-01-31T09:00:00+08:00", "2026-01-31T09:00:00"} {
		data := map[string]any{
			"anchor_local": anchor,
			"rule": map[string]any{
				"frequency": "monthly", "interval": float64(1), "time_zone": "Asia/Shanghai", "dst_policy": "skip",
			},
		}
		if got := occur(data, 0); got == nil || !got.Equal(mustTime("2026-01-31T01:00:00Z")) {
			t.Fatalf("anchor %q occurrence[0] = %v", anchor, got)
		}
	}

	// nextOccurrence 的 earliest/ends_at 比较走同一修复后的瞬间。
	earliest := mustTime("2026-02-28T01:00:00Z")
	index, due, err := s.nextOccurrence(monthly, 0, &earliest)
	if err != nil || due == nil || index != 1 || !due.Equal(mustTime("2026-02-28T01:00:00Z")) {
		t.Fatalf("nextOccurrence earliest = index %d due %v err %v", index, due, err)
	}
}

//go:fix inline
func strPtrTest(v string) *string { return new(v) }

//go:fix inline
func floatPtrTest(v float64) *float64 { return new(v) }

// TestUpdateTransactionPreservesSettlementRatioAndBranches 对齐上游
// transaction_service.py:152-182：保留分支条件用原始 currency 参数判断。
func TestUpdateTransactionPreservesSettlementRatioAndBranches(t *testing.T) {
	ctx := context.Background()
	env := newProtocolEnv(t, nil)
	s := env.svc
	led := &ledgerInfo{ID: "l1", UserID: "u1", ExternalID: "ext-l1", Currency: "CNY", Role: "owner"}
	existing := txRow{
		LedgerID: "l1", SyncID: "tx-1", TxType: "expense", Amount: 50,
		CurrencyCode: new("USD"), NativeAmount: new(float64(100)),
	}
	prep := func(raw map[string]any, row *txRow) map[string]any {
		t.Helper()
		body, err := s.prepareTransaction(ctx, "u1", led, raw, "", row, false)
		if err != nil {
			t.Fatalf("prepareTransaction(%v): %v", raw, err)
		}
		return body
	}

	// 改金额且未显式给 currency/native_amount：保留历史结算比例 100 * 100 / 50 = 200。
	body := prep(map[string]any{"amount": 100.0}, &existing)
	if body["currency_code"] != "USD" || body["native_amount"] != 200.0 {
		t.Fatalf("preserve ratio body = %v", body)
	}

	// 显式 native_amount=100：native=100、currency 回退已有 USD。
	body = prep(map[string]any{"native_amount": 100.0}, &existing)
	if body["currency_code"] != "USD" || body["native_amount"] != 100.0 {
		t.Fatalf("explicit native_amount body = %v", body)
	}

	// 显式 currency=EUR：进入 buildCurrencyFields（无汇率缓存 → 1:1，currency_code=EUR）。
	body = prep(map[string]any{"currency": "EUR"}, &existing)
	if body["currency_code"] != "EUR" || body["native_amount"] != 50.0 {
		t.Fatalf("explicit currency EUR body = %v", body)
	}

	// 显式 currency=CNY（本位币）：buildCurrencyFields 返回空，不带币种字段；与 create 同路径。
	body = prep(map[string]any{"currency": "CNY"}, &existing)
	if _, ok := body["currency_code"]; ok {
		t.Fatalf("explicit base currency should not set currency_code: %v", body)
	}
	if _, ok := body["native_amount"]; ok {
		t.Fatalf("explicit base currency should not set native_amount: %v", body)
	}
	createBody := prep(map[string]any{"amount": 50.0, "currency": "CNY"}, nil)
	if _, ok := createBody["currency_code"]; ok {
		t.Fatalf("create base currency should not set currency_code: %v", createBody)
	}

	// existing.native_amount=nil：走 buildCurrencyFields（currency 回退已有 USD → 1:1）。
	noNative := existing
	noNative.NativeAmount = nil
	body = prep(map[string]any{"amount": 100.0}, &noNative)
	if body["currency_code"] != "USD" || body["native_amount"] != 100.0 {
		t.Fatalf("nil existing native_amount body = %v", body)
	}

	// existing.amount=0：不走比例分支，走 buildCurrencyFields。
	zeroAmount := existing
	zeroAmount.Amount = 0
	body = prep(map[string]any{"amount": 100.0}, &zeroAmount)
	if body["currency_code"] != "USD" || body["native_amount"] != 100.0 {
		t.Fatalf("zero existing amount body = %v", body)
	}

	// 仅改 note 不触发币种字段。
	body = prep(map[string]any{"note": "updated"}, &existing)
	if _, ok := body["currency_code"]; ok {
		t.Fatalf("note-only update should not touch currency: %v", body)
	}
	if body["note"] != "updated" {
		t.Fatalf("note-only update body = %v", body)
	}

	// 仅改 account 不触发币种字段。
	if _, err := env.st.DB().Exec(`INSERT INTO user_account_projection(user_id, sync_id, name, currency)
		VALUES ('u1','acc-usd','USD Cash','USD')`); err != nil {
		t.Fatal(err)
	}
	body = prep(map[string]any{"account_id": "acc-usd"}, &existing)
	if _, ok := body["currency_code"]; ok {
		t.Fatalf("account-only update should not touch currency: %v", body)
	}
	if body["account_id"] != "acc-usd" || body["account_name"] != "USD Cash" {
		t.Fatalf("account-only update body = %v", body)
	}
}

// TestPartialOperationRetryRunsOnlyFailedStep 验证 failed/partial 可续跑、只重跑失败 step，
// 成功后清空 error_json，且已完成 step 不重复写入。
func TestPartialOperationRetryRunsOnlyFailedStep(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	engine, err := write.New(st, write.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("write.New: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
		VALUES ('l1', 'u1', 'owner', '2026-12-21 12:00:00.000000')`); err != nil {
		t.Fatalf("seed ledger member: %v", err)
	}
	svc, err := New(Options{
		Store:         st,
		Authenticator: newFakeAuthenticator(),
		ServerVersion: "test-version",
		Clock:         func() time.Time { return now },
		Config:        &config.Config{APIPrefix: "/api/v1"},
		WriteEngine:   engine,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.RegisterDefaultHandlers(); err != nil {
		t.Fatalf("RegisterDefaultHandlers: %v", err)
	}
	scope := write.Scope{UserID: "u1", DeviceID: "test", LedgerExternalID: "ext-l1", RequiredRoles: []string{"owner"}}
	existing, err := engine.CreateAccount(ctx, scope, map[string]any{"base_change_id": 0, "name": "DupAcc"})
	if err != nil || existing.EntityID == nil {
		t.Fatalf("seed account: %+v err=%v", existing, err)
	}
	led := &ledgerInfo{ID: "l1", UserID: "u1", ExternalID: "ext-l1", Currency: "CNY", Role: "owner"}
	steps := []writeStep{
		{Method: "POST", Path: "/api/v1/write/ledgers/ext-l1/tags", Body: map[string]any{"base_change_id": 0, "name": "TagOne", "color": "#112233"}},
		{Method: "POST", Path: "/api/v1/write/ledgers/ext-l1/accounts", Body: map[string]any{"base_change_id": 0, "name": "DupAcc"}},
	}
	outcome, err := svc.runWrite(ctx, "u1", led, "partial_test", map[string]any{"k": "v"}, steps, "partial-key-1")
	if err != nil {
		t.Fatalf("runWrite: %v", err)
	}
	if outcome["status"] != "partial" || outcome["completed_steps"] != 1 || outcome["total_steps"] != 2 {
		t.Fatalf("partial outcome = %v", outcome)
	}
	if outcome["error"] == nil {
		t.Fatalf("partial outcome should carry error: %v", outcome)
	}
	opID, _ := outcome["operation_id"].(string)
	row, err := st.GetMCPWriteOperation(ctx, opID)
	if err != nil || row == nil || row.ErrorJSON == nil || row.Status != "partial" {
		t.Fatalf("stored partial op = %+v err=%v", row, err)
	}

	// 修复失败原因：删除同名账户后重试同一 operation。
	if _, err := engine.DeleteAccount(ctx, scope, *existing.EntityID); err != nil {
		t.Fatalf("delete conflicting account: %v", err)
	}
	resumed, err := svc.handlers["retry_operation"](ctx, &ToolCall{
		Name: "retry_operation", Arguments: map[string]any{"operation_id": opID},
		Auth: &AuthContext{UserID: "u1", Scopes: map[string]struct{}{ScopeMCPRead: {}, ScopeMCPWrite: {}}},
	})
	if err != nil {
		t.Fatalf("retry_operation: %v", err)
	}
	resumedMap, _ := resumed.(map[string]any)
	if resumedMap["status"] != "completed" || resumedMap["completed_steps"] != 2 || resumedMap["total_steps"] != 2 {
		t.Fatalf("resumed outcome = %v", resumedMap)
	}
	if resumedMap["error"] != nil {
		t.Fatalf("resumed outcome should clear error: %v", resumedMap)
	}
	reloaded, err := st.GetMCPWriteOperation(ctx, opID)
	if err != nil || reloaded == nil || reloaded.Status != "completed" || reloaded.ErrorJSON != nil {
		t.Fatalf("reloaded op = %+v err=%v", reloaded, err)
	}
	// 第一块（tag）只写一次：change_log 只有 1 条 tag upsert。
	var tagChanges int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM change_log WHERE scope = 'user' AND entity_type = 'tag' AND action = 'upsert'`).Scan(&tagChanges); err != nil {
		t.Fatal(err)
	}
	if tagChanges != 1 {
		t.Fatalf("tag change_log rows = %d want 1 (completed step must not re-run)", tagChanges)
	}
	var dupAccounts int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM user_account_projection WHERE user_id = 'u1' AND name = 'DupAcc'`).Scan(&dupAccounts); err != nil {
		t.Fatal(err)
	}
	if dupAccounts != 1 {
		t.Fatalf("DupAcc count = %d want 1", dupAccounts)
	}
	// 同 key 重放 completed operation 返回 completed 且不再执行。
	replay, err := svc.runWrite(ctx, "u1", led, "partial_test", map[string]any{"k": "v"}, steps, "partial-key-1")
	if err != nil {
		t.Fatalf("replay completed: %v", err)
	}
	if replay["status"] != "completed" || replay["completed_steps"] != 2 {
		t.Fatalf("replay outcome = %v", replay)
	}
}

// TestDefaultServerVersionNotUpstreamMCP 验证默认版本是 BeeHive 自身版本，可被覆盖。
func TestDefaultServerVersionNotUpstreamMCP(t *testing.T) {
	t.Setenv("APP_VERSION", "")
	v := defaultServerVersion()
	if strings.TrimSpace(v) == "" || v == "1.25.0" {
		t.Fatalf("defaultServerVersion() = %q want BeeHive own version", v)
	}
	t.Setenv("APP_VERSION", "2.3.4")
	if got := defaultServerVersion(); got != "2.3.4" {
		t.Fatalf("defaultServerVersion() with APP_VERSION = %q want 2.3.4", got)
	}
	svc, err := New(Options{Authenticator: newFakeAuthenticator()})
	if err != nil {
		t.Fatal(err)
	}
	if svc.opts.ServerVersion != "2.3.4" {
		t.Fatalf("default ServerVersion = %q want 2.3.4", svc.opts.ServerVersion)
	}
	override, err := New(Options{Authenticator: newFakeAuthenticator(), ServerVersion: "custom-version"})
	if err != nil {
		t.Fatal(err)
	}
	if override.opts.ServerVersion != "custom-version" {
		t.Fatalf("overridden ServerVersion = %q want custom-version", override.opts.ServerVersion)
	}
}

func TestAttachmentMetadataTextMatchesPythonJSONDumps(t *testing.T) {
	meta := attachmentMeta{
		FileID: "file-1", LedgerID: "L01", FileName: "收据.txt", MimeType: "text/plain",
		SizeBytes: 12, SHA256: "abc123", ResourceURI: "beecount://attachments/file-1",
	}
	want := `{"file_id": "file-1", "ledger_id": "L01", "file_name": "收据.txt", "mime_type": "text/plain", "size_bytes": 12, "sha256": "abc123", "resource_uri": "beecount://attachments/file-1"}`
	if got := formatAttachmentMetadata(meta); got != want {
		t.Fatalf("metadata text = %s want %s", got, want)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(formatAttachmentMetadata(meta)), &decoded); err != nil {
		t.Fatalf("metadata text not JSON: %v", err)
	}
	if decoded["size_bytes"] != float64(12) {
		t.Fatalf("metadata size = %v", decoded["size_bytes"])
	}
}
