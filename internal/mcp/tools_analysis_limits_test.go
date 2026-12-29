package mcp

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"
)

func analysisSeedLedger(t *testing.T, env *testEnv, count int) (income, expense float64) {
	t.Helper()
	ctx := context.Background()
	if _, err := env.st.DB().ExecContext(ctx, `INSERT OR IGNORE INTO ledger_members(ledger_id, user_id, role, joined_at)
		VALUES ('l1', 'u1', 'owner', '2026-12-21 12:00:00.000000')`); err != nil {
		t.Fatalf("seed ledger_members: %v", err)
	}
	if _, err := env.st.DB().ExecContext(ctx, `INSERT INTO user_account_projection(
		user_id, sync_id, name, account_type, currency, initial_balance, exclude_from_total, hidden, source_change_id)
		VALUES ('u1', 'acc-1', 'Wallet', 'checking', 'CNY', 1000, 0, 0, 1)`); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	dbTx, err := env.st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin fixture tx: %v", err)
	}
	stmt, err := dbTx.PrepareContext(ctx, `INSERT INTO read_tx_projection(
		ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, category_sync_id,
		category_name, account_sync_id, account_name, tag_sync_ids_json, currency_code,
		tx_index, source_change_id, exclude_from_stats)
		VALUES ('l1', ?, 'u1', ?, ?, ?, ?, ?, ?, 'acc-1', 'Wallet', '[]', 'CNY', 0, 1, 0)`)
	if err != nil {
		t.Fatalf("prepare fixture insert: %v", err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range count {
		txType := "expense"
		amount := 1.5
		categoryID, categoryName := "cat-expense", "Everyday"
		if i%10 == 0 {
			txType = "income"
			amount = 100
			categoryID, categoryName = "cat-income", "Salary"
			income += amount
		} else {
			expense += amount
		}
		happened := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05.000000")
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("tx-%06d", i), txType, amount, happened,
			fmt.Sprintf("note %d", i), categoryID, categoryName); err != nil {
			t.Fatalf("insert fixture tx %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := dbTx.Commit(); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}
	return income, expense
}

func analysisMeasureTotalAlloc(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestAnalyzeTransactionsLargeLedgerStreams verifies aggregate semantics on a large
// ledger and a bounded allocation budget (no full transaction slice).
func TestAnalyzeTransactionsLargeLedgerStreams(t *testing.T) {
	fixedNow := time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC)
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, func(opts *Options) {
		opts.Clock = func() time.Time { return fixedNow }
	}))
	const count = 50000
	wantIncome, wantExpense := analysisSeedLedger(t, env, count)
	ctx := context.Background()
	args := map[string]any{
		"ledger_id": "ext-l1", "group_by": "day", "time_zone": "UTC",
		"filters": map[string]any{"date_from": "2026-01-01", "date_to": "2026-02-28"},
	}
	call := func() (map[string]any, error) {
		out, err := env.svc.handlers["analyze_transactions"](ctx, &ToolCall{
			Name: "analyze_transactions", Auth: &AuthContext{UserID: "u1"}, Arguments: args,
		})
		if err != nil {
			return nil, err
		}
		m, ok := out.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("analyze result type %T", out)
		}
		return m, nil
	}
	if _, err := call(); err != nil {
		t.Fatalf("warm analyze: %v", err)
	}
	var result map[string]any
	var callErr error
	allocated := analysisMeasureTotalAlloc(func() {
		result, callErr = call()
	})
	if callErr != nil {
		t.Fatalf("analyze: %v", callErr)
	}
	totals := result["totals"].(map[string]any)
	if totals["transaction_count"] != count {
		t.Fatalf("transaction_count = %v want %d", totals["transaction_count"], count)
	}
	if totals["income"] != wantIncome || totals["expense"] != wantExpense {
		t.Fatalf("totals income/expense = %v/%v want %v/%v", totals["income"], totals["expense"], wantIncome, wantExpense)
	}
	groups := result["groups"].([]any)
	if len(groups) != 35 || result["total_groups"] != 35 {
		t.Fatalf("day groups = %d total_groups=%v want 35", len(groups), result["total_groups"])
	}
	coverage := result["recorded_coverage"].(map[string]any)
	if coverage["first_transaction"] != "2026-01-01T00:00:00+00:00" {
		t.Fatalf("first_transaction = %v", coverage["first_transaction"])
	}
	lastWant := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(count-1) * time.Minute).
		Format("2006-01-02T15:04:05-07:00")
	if coverage["last_transaction"] != lastWant {
		t.Fatalf("last_transaction = %v want %s", coverage["last_transaction"], lastWant)
	}
	const maxAllocBytes = 48 << 20
	if allocated > maxAllocBytes {
		t.Fatalf("analyze total allocations = %d bytes, want <= %d", allocated, maxAllocBytes)
	}
	t.Logf("analyze total allocations = %d bytes", allocated)
}

// TestNetWorthHistoryLargeLedgerStreams verifies month bucketing and currency totals
// while streaming transactions instead of materializing the ledger.
func TestNetWorthHistoryLargeLedgerStreams(t *testing.T) {
	fixedNow := time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC)
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, func(opts *Options) {
		opts.Clock = func() time.Time { return fixedNow }
	}))
	const count = 50000
	wantIncome, wantExpense := analysisSeedLedger(t, env, count)
	ctx := context.Background()
	call := func() (map[string]any, error) {
		out, err := env.svc.handlers["get_net_worth_history"](ctx, &ToolCall{
			Name: "get_net_worth_history", Auth: &AuthContext{UserID: "u1"},
			Arguments: map[string]any{"ledger_id": "ext-l1", "time_zone": "UTC"},
		})
		if err != nil {
			return nil, err
		}
		m, ok := out.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("net worth result type %T", out)
		}
		return m, nil
	}
	if _, err := call(); err != nil {
		t.Fatalf("warm net worth: %v", err)
	}
	var result map[string]any
	var callErr error
	allocated := analysisMeasureTotalAlloc(func() {
		result, callErr = call()
	})
	if callErr != nil {
		t.Fatalf("net worth: %v", callErr)
	}
	series := result["series_by_currency"].([]any)
	if len(series) != 2 {
		t.Fatalf("series months = %d want 2", len(series))
	}
	last := series[len(series)-1].(map[string]any)
	if last["bucket"] != "2026-02" {
		t.Fatalf("last bucket = %v", last["bucket"])
	}
	cny := last["by_currency"].(map[string]any)["CNY"].(map[string]any)
	wantNet := 1000 + wantIncome - wantExpense
	if cny["net_worth"] != wantNet {
		t.Fatalf("latest net worth = %v want %v", cny["net_worth"], wantNet)
	}
	converted := result["series"].([]any)
	if len(converted) != 2 || converted[len(converted)-1].(map[string]any)["net_worth"] != wantNet {
		t.Fatalf("converted series = %v want latest %v", converted, wantNet)
	}
	const maxAllocBytes = 20 << 20
	if allocated > maxAllocBytes {
		t.Fatalf("net worth total allocations = %d bytes, want <= %d", allocated, maxAllocBytes)
	}
	t.Logf("net worth total allocations = %d bytes", allocated)
}
