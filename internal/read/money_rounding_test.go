package read_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/read"
)

func pushLedger(e *testEnv, ledgerID, name, currency string) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(&ledgerID, "ledger", ledgerID, "upsert", map[string]any{
		"syncId": ledgerID, "ledgerName": name, "currency": currency, "monthStartDay": 1,
	}))
}

func pushAccount(e *testEnv, syncID, name, currency string) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(nil, "account", syncID, "upsert", map[string]any{
		"syncId": syncID, "name": name, "type": "cash", "currency": currency, "initialBalance": 0.0,
	}))
}

func pushBudget(e *testEnv, ledgerID, syncID string) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(&ledgerID, "budget", syncID, "upsert", map[string]any{
		"syncId": syncID, "type": "total", "amount": 500.0, "period": "monthly", "enabled": true,
	}))
}

func pushExpense(e *testEnv, ledgerID, syncID, accountID, accountName string, amount float64) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(&ledgerID, "transaction", syncID, "upsert", map[string]any{
		"syncId": syncID, "type": "expense", "amount": amount,
		"happenedAt": "2026-06-15T00:00:00Z", "accountId": accountID, "accountName": accountName,
	}))
}

func pushIncome(e *testEnv, ledgerID, syncID, accountID, accountName string, amount float64) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(&ledgerID, "transaction", syncID, "upsert", map[string]any{
		"syncId": syncID, "type": "income", "amount": amount,
		"happenedAt": "2026-06-15T00:00:00Z", "accountId": accountID, "accountName": accountName,
	}))
}

func pushTransfer(e *testEnv, ledgerID, syncID, fromID, fromName, toID, toName string, amount float64) {
	e.t.Helper()
	e.push("u1", "d1", pushChange(&ledgerID, "transaction", syncID, "upsert", map[string]any{
		"syncId": syncID, "type": "transfer", "amount": amount,
		"happenedAt": "2026-06-15T00:00:00Z",
		"accountId":  fromID, "accountName": fromName,
		"fromAccountId": fromID, "fromAccountName": fromName,
		"toAccountId": toID, "toAccountName": toName,
	}))
}

func assertJSONNumber(t *testing.T, v any, want, forbidden string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, want) {
		t.Fatalf("JSON %s does not contain %s", text, want)
	}
	if forbidden != "" && strings.Contains(text, forbidden) {
		t.Fatalf("JSON %s contains forbidden %s", text, forbidden)
	}
}

// 上游 tests/test_workspace_accounts_balance_rounding.py 的 Go 对照：
// 账本列表/详情/汇总统一经由 ledgerTotalsTx 出口舍入；0.1+0.7 的分组尾差落回 0.8，
// 舍入为零的余额归一为 +0.0（JSON 不得出现 -0 / -0.0）。
func TestLedgerReadEndpointsRoundAmounts(t *testing.T) {
	env := newTestEnv(t)
	pushLedger(env, "lg-tail", "尾差账本", "CNY")
	pushLedger(env, "lg-zero", "负零账本", "CNY")
	pushAccount(env, "acc-round", "尾差账户", "CNY")
	pushIncome(env, "lg-tail", "tx-tail-i", "acc-round", "尾差账户", 100.0)
	pushExpense(env, "lg-tail", "tx-tail-e1", "acc-round", "尾差账户", 0.1)
	pushExpense(env, "lg-tail", "tx-tail-e2", "acc-round", "尾差账户", 0.7)
	pushIncome(env, "lg-zero", "tx-zero-i", "acc-round", "尾差账户", 0.3)
	pushExpense(env, "lg-zero", "tx-zero-e1", "acc-round", "尾差账户", 0.1)
	pushExpense(env, "lg-zero", "tx-zero-e2", "acc-round", "尾差账户", 0.2)

	ledgers, err := env.svc.ListLedgers(env.ctx, "u1")
	if err != nil {
		t.Fatalf("ListLedgers: %v", err)
	}
	byID := make(map[string]read.ReadLedgerOut, len(ledgers))
	for _, lg := range ledgers {
		byID[lg.LedgerID] = lg
	}
	tail := byID["lg-tail"]
	if tail.IncomeTotal != 100.0 || tail.ExpenseTotal != 0.8 || tail.Balance != 99.2 {
		t.Fatalf("lg-tail totals = income:%v expense:%v balance:%v, want 100/0.8/99.2",
			tail.IncomeTotal, tail.ExpenseTotal, tail.Balance)
	}
	zero := byID["lg-zero"]
	if zero.IncomeTotal != 0.3 || zero.ExpenseTotal != 0.3 || zero.Balance != 0 || math.Signbit(zero.Balance) {
		t.Fatalf("lg-zero totals = income:%v expense:%v balance:%v (signbit=%v), want 0.3/0.3/+0.0",
			zero.IncomeTotal, zero.ExpenseTotal, zero.Balance, math.Signbit(zero.Balance))
	}
	assertJSONNumber(t, tail, `"expense_total":0.8`, "0.799999")
	assertJSONNumber(t, tail, `"balance":99.2`, "e+")
	assertJSONNumber(t, zero, `"balance":0`, `"balance":-0`)

	detail, err := env.svc.GetLedger(env.ctx, "u1", "lg-tail")
	if err != nil {
		t.Fatalf("GetLedger: %v", err)
	}
	if detail.IncomeTotal != 100.0 || detail.ExpenseTotal != 0.8 || detail.Balance != 99.2 {
		t.Fatalf("GetLedger totals = %+v", detail.ReadLedgerOut)
	}
	summary, err := env.svc.GetSummary(env.ctx, "u1", "lg-tail")
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if summary.IncomeTotal != 100.0 || summary.ExpenseTotal != 0.8 || summary.Balance != 99.2 {
		t.Fatalf("GetSummary totals = %+v", summary)
	}
	zeroSummary, err := env.svc.GetSummary(env.ctx, "u1", "lg-zero")
	if err != nil {
		t.Fatalf("GetSummary zero: %v", err)
	}
	if zeroSummary.Balance != 0 || math.Signbit(zeroSummary.Balance) {
		t.Fatalf("GetSummary zero balance = %v (signbit=%v), want +0.0",
			zeroSummary.Balance, math.Signbit(zeroSummary.Balance))
	}
	assertJSONNumber(t, summary, `"expense_total":0.8`, "0.799999")
	assertJSONNumber(t, zeroSummary, `"balance":0`, `"balance":-0`)
}

// list_budgets_usage.used：SQL SUM 的 0.1+0.7 尾差落回 0.8；0.615 半进位到 0.62
// （不是内置 round 的 0.61）；极小值舍入到 +0.0。
func TestBudgetUsageRoundsAmounts(t *testing.T) {
	env := newTestEnv(t)
	pushLedger(env, "lg-budget", "预算尾差", "CNY")
	pushLedger(env, "lg-budget-half", "预算半进位", "CNY")
	pushLedger(env, "lg-budget-zero", "预算归零", "CNY")
	pushAccount(env, "acc-round", "尾差账户", "CNY")
	pushBudget(env, "lg-budget", "b-total")
	pushBudget(env, "lg-budget-half", "b-half")
	pushBudget(env, "lg-budget-zero", "b-zero")
	pushExpense(env, "lg-budget", "tx-b1", "acc-round", "尾差账户", 0.1)
	pushExpense(env, "lg-budget", "tx-b2", "acc-round", "尾差账户", 0.7)
	pushExpense(env, "lg-budget-half", "tx-b-half", "acc-round", "尾差账户", 0.615)
	pushExpense(env, "lg-budget-zero", "tx-b-zero", "acc-round", "尾差账户", 0.0001)

	check := func(ledgerID, budgetID string, want float64) {
		t.Helper()
		usage, err := env.svc.GetBudgetUsage(env.ctx, "u1", ledgerID)
		if err != nil {
			t.Fatalf("GetBudgetUsage(%s): %v", ledgerID, err)
		}
		if len(usage.Items) != 1 || usage.Items[0].BudgetID != budgetID || usage.Items[0].Used != want {
			t.Fatalf("GetBudgetUsage(%s) = %+v, want item %s used=%v", ledgerID, usage.Items, budgetID, want)
		}
		if want == 0 && math.Signbit(usage.Items[0].Used) {
			t.Fatalf("GetBudgetUsage(%s) used = -0.0, want +0.0", ledgerID)
		}
		return
	}
	zeroBudgetUsage := func() read.ReadBudgetUsageOut {
		u, err := env.svc.GetBudgetUsage(env.ctx, "u1", "lg-budget-zero")
		if err != nil {
			t.Fatalf("GetBudgetUsage zero: %v", err)
		}
		return u
	}
	check("lg-budget", "b-total", 0.8)
	check("lg-budget-half", "b-half", 0.62)
	check("lg-budget-zero", "b-zero", 0)

	tailUsage, _ := env.svc.GetBudgetUsage(env.ctx, "u1", "lg-budget")
	assertJSONNumber(t, tailUsage, `"used":0.8`, "0.799999")
	halfUsage, _ := env.svc.GetBudgetUsage(env.ctx, "u1", "lg-budget-half")
	assertJSONNumber(t, halfUsage, `"used":0.62`, `"used":0.61`)
	assertJSONNumber(t, zeroBudgetUsage(), `"used":0`, `"used":-0`)
}

// list_workspace_accounts 的 income_total / expense_total / balance：复刻上游
// tests/test_workspace_accounts_balance_rounding.py 的各组金额组合与 JSON 断言。
func TestWorkspaceAccountsRoundAmounts(t *testing.T) {
	env := newTestEnv(t)
	pushLedger(env, "lg-ws", "账户尾差", "CNY")
	pushAccount(env, "acc-neg", "NEG", "CNY")
	pushAccount(env, "acc-dst", "DST", "CNY")
	pushAccount(env, "acc-tail", "SUMTAIL", "CNY")
	pushAccount(env, "acc-half", "HALF", "CNY")
	pushAccount(env, "acc-jpy", "JPYACC", "JPY")
	pushAccount(env, "acc-krw", "KRWACC", "KRW")

	// 负尾差：income - expense - 转出 + 转入 精确为 0，float 合并链为负的 1e-11 量级。
	pushIncome(env, "lg-ws", "tx-neg-i", "acc-neg", "NEG", 39509.28)
	pushExpense(env, "lg-ws", "tx-neg-e", "acc-neg", "NEG", 35862.91)
	pushTransfer(env, "lg-ws", "tx-neg-o", "acc-neg", "NEG", "acc-dst", "DST", 7640.78)
	pushTransfer(env, "lg-ws", "tx-neg-i2", "acc-dst", "DST", "acc-neg", "NEG", 3994.41)
	// 分组小计尾差：0.1 + 0.7 → 0.7999999999999999。
	pushIncome(env, "lg-ws", "tx-sum-i", "acc-tail", "SUMTAIL", 100.0)
	pushExpense(env, "lg-ws", "tx-sum-e1", "acc-tail", "SUMTAIL", 0.1)
	pushExpense(env, "lg-ws", "tx-sum-e2", "acc-tail", "SUMTAIL", 0.7)
	// .xx5 半进位：0.615 → 0.62。
	pushIncome(env, "lg-ws", "tx-half-i", "acc-half", "HALF", 0.615)
	// 零小数位币种不做整数化：JPY 保留 100.5；KRW SUM 尾差落回 1000.7。
	pushIncome(env, "lg-ws", "tx-jpy-i", "acc-jpy", "JPYACC", 100.50)
	pushIncome(env, "lg-ws", "tx-krw-i1", "acc-krw", "KRWACC", 1000.4)
	pushIncome(env, "lg-ws", "tx-krw-i2", "acc-krw", "KRWACC", 0.1)
	pushIncome(env, "lg-ws", "tx-krw-i3", "acc-krw", "KRWACC", 0.2)

	accounts, err := env.svc.WorkspaceAccounts(env.ctx, "u1", read.WorkspaceListFilter{})
	if err != nil {
		t.Fatalf("WorkspaceAccounts: %v", err)
	}
	byID := make(map[string]read.WorkspaceAccountOut, len(accounts))
	for _, account := range accounts {
		byID[account.ID] = account
	}
	neg := byID["acc-neg"]
	if neg.TxCount != 4 || neg.IncomeTotal != 39509.28 || neg.ExpenseTotal != 35862.91 ||
		neg.Balance != 0 || math.Signbit(neg.Balance) {
		t.Fatalf("acc-neg = tx:%d income:%v expense:%v balance:%v signbit:%v",
			neg.TxCount, neg.IncomeTotal, neg.ExpenseTotal, neg.Balance, math.Signbit(neg.Balance))
	}
	tail := byID["acc-tail"]
	if tail.IncomeTotal != 100.0 || tail.ExpenseTotal != 0.8 || tail.Balance != 99.2 {
		t.Fatalf("acc-tail = %+v, want income 100 expense 0.8 balance 99.2", tail)
	}
	half := byID["acc-half"]
	if half.IncomeTotal != 0.62 || half.Balance != 0.62 {
		t.Fatalf("acc-half = income:%v balance:%v, want 0.62/0.62", half.IncomeTotal, half.Balance)
	}
	jpy := byID["acc-jpy"]
	if jpy.IncomeTotal != 100.5 || jpy.Balance != 100.5 {
		t.Fatalf("acc-jpy = income:%v balance:%v, want 100.5 (not integer-rounded)", jpy.IncomeTotal, jpy.Balance)
	}
	krw := byID["acc-krw"]
	if krw.IncomeTotal != 1000.7 || krw.Balance != 1000.7 {
		t.Fatalf("acc-krw = income:%v balance:%v, want 1000.7", krw.IncomeTotal, krw.Balance)
	}
	assertJSONNumber(t, neg, `"balance":0`, `"balance":-0`)
	assertJSONNumber(t, neg, `"expense_total":35862.91`, "")
	assertJSONNumber(t, tail, `"expense_total":0.8`, "0.799999")
	assertJSONNumber(t, jpy, `"income_total":100.5`, `"income_total":101`)
	assertJSONNumber(t, krw, `"income_total":1000.7`, "1000.699")
}
