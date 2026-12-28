package aggregate

import (
	"errors"
	"math"
	"testing"
	"time"
)

//go:fix inline
func ptrF(v float64) *float64 { return new(v) }

func TestAnalyticsRangeAndBucketKey(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	rr, err := ResolveAnalyticsRange(ScopeMonth, "2026-06", now, 480, 10)
	if err != nil {
		t.Fatal(err)
	}
	wantStart := time.Date(2026, 6, 9, 16, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 7, 9, 16, 0, 0, 0, time.UTC)
	if !rr.Start.Equal(wantStart) || !rr.End.Equal(wantEnd) || rr.Period == nil || *rr.Period != "2026-06" {
		t.Fatalf("range = %+v, want %v %v", rr, wantStart, wantEnd)
	}
	rr, err = ResolveAnalyticsRange(ScopeYear, "2026", now, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !rr.Start.Equal(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)) ||
		!rr.End.Equal(time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("year range = %+v", rr)
	}
	// 默认年度周期：仅 1 月且 day < month_start_day 借上一年，其余月份不借。
	rr, err = ResolveAnalyticsRange(ScopeYear, "", time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), 0, 10)
	if err != nil || rr.Period == nil || *rr.Period != "2025" ||
		!rr.Start.Equal(time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC)) ||
		!rr.End.Equal(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("default year borrow = %+v err=%v", rr, err)
	}
	rr, err = ResolveAnalyticsRange(ScopeYear, "", time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC), 0, 10)
	if err != nil || rr.Period == nil || *rr.Period != "2026" ||
		!rr.Start.Equal(time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("default year feb must not borrow = %+v err=%v", rr, err)
	}
	if _, err := ResolveAnalyticsRange(ScopeMonth, "2026-13", now, 0, 1); !errors.Is(err, ErrInvalidAnalyticsPeriod) {
		t.Fatalf("invalid explicit period err = %v", err)
	}
	if _, err := ResolveAnalyticsRange(ScopeMonth, "bad", now, 0, 1); !errors.Is(err, ErrInvalidAnalyticsPeriod) {
		t.Fatalf("invalid period err = %v", err)
	}
	// 默认 period 在 day < month_start_day 时借上一个标签月。
	rr, err = ResolveAnalyticsRange(ScopeMonth, "", time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC), 0, 10)
	if err != nil || rr.Period == nil || *rr.Period != "2026-05" {
		t.Fatalf("default month period = %+v err=%v", rr, err)
	}
	if got := BucketKey(ScopeYear, time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC), 0, 10); got != "2026-12" {
		t.Fatalf("bucket before start day = %q", got)
	}
	if got := BucketKey(ScopeYear, time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC), 0, 10); got != "2027-01" {
		t.Fatalf("bucket on start day = %q", got)
	}
	if got := BucketKey(ScopeMonth, time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC), 0, 10); got != "2026-06-05" {
		t.Fatalf("month bucket = %q", got)
	}
}

func TestBuildAnalyticsExcludeFlagsAndRange(t *testing.T) {
	now := time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)
	txs := []Transaction{
		{TxType: "expense", Amount: 100, HappenedAt: time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC), CategoryName: "餐饮"},
		{TxType: "expense", Amount: 500, HappenedAt: time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC), CategoryName: "餐饮", ExcludeFromStats: true},
		{TxType: "income", Amount: 300, HappenedAt: time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC), CategoryName: "工资", ExcludeFromStats: true},
		{TxType: "income", Amount: 50, HappenedAt: time.Date(2026, 6, 18, 0, 0, 0, 0, time.UTC), CategoryName: "工资"},
		{TxType: "transfer", Amount: 20, HappenedAt: time.Date(2026, 6, 19, 0, 0, 0, 0, time.UTC)},
	}
	out, err := BuildAnalytics(AnalyticsInput{
		Scope: ScopeAll, Metric: MetricExpense, Now: now, NaturalMonth: true,
		Transactions: txs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Summary.TransactionCount != 3 || out.Summary.ExpenseTotal != 100 ||
		out.Summary.IncomeTotal != 50 || out.Summary.Balance != -50 {
		t.Fatalf("summary = %+v", out.Summary)
	}
	if out.Summary.DistinctDays != 3 || len(out.Series) != 1 || out.Series[0].Bucket != "2026-06" {
		t.Fatalf("series = %+v distinct=%d", out.Series, out.Summary.DistinctDays)
	}
	if out.Series[0].Expense != 100 || out.Series[0].Income != 50 {
		t.Fatalf("series item = %+v", out.Series[0])
	}
	if len(out.CategoryRanks) != 1 || out.CategoryRanks[0].CategoryName != "餐饮" ||
		out.CategoryRanks[0].Total != 100 || out.CategoryRanks[0].TxCount != 1 {
		t.Fatalf("ranks = %+v", out.CategoryRanks)
	}
	if out.Range.Period != nil || out.Range.StartAt != nil || out.Range.EndAt != nil {
		t.Fatalf("all range = %+v", out.Range)
	}

	monthOut, err := BuildAnalytics(AnalyticsInput{
		Scope: ScopeMonth, Period: "2026-06", Metric: MetricBalance, Now: now,
		MonthStartDay: 10, TZOffsetMinutes: 480, Transactions: txs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(monthOut.CategoryRanks) != 0 {
		t.Fatalf("balance metric must not return category ranks: %+v", monthOut.CategoryRanks)
	}
	if monthOut.Range.StartAt == nil || *monthOut.Range.StartAt != "2026-06-09T16:00:00+00:00" ||
		monthOut.Range.EndAt == nil || *monthOut.Range.EndAt != "2026-07-09T15:59:59+00:00" {
		t.Fatalf("month range = %+v", monthOut.Range)
	}
}

func TestComputeAnomalyMonths(t *testing.T) {
	series := []WorkspaceAnalyticsSeriesItemOut{
		{Bucket: "2026-01", Expense: 800},
		{Bucket: "2026-02", Expense: 850},
		{Bucket: "2026-03", Expense: 820},
		{Bucket: "2026-04", Expense: 800},
		{Bucket: "2026-05", Expense: 1923},
	}
	cats := map[string]map[string]float64{
		"2026-01": {"餐饮": 600, "购物": 200},
		"2026-02": {"餐饮": 650, "购物": 200},
		"2026-03": {"餐饮": 620, "购物": 200},
		"2026-04": {"餐饮": 600, "购物": 200},
		"2026-05": {"餐饮": 700, "购物": 1000, "教育": 223},
	}
	out := ComputeAnomalyMonths(series, cats)
	if len(out) != 1 || out[0].Bucket != "2026-05" || out[0].Baseline != 820 {
		t.Fatalf("anomaly = %+v", out)
	}
	if len(out[0].TopAttributions) != 2 || out[0].TopAttributions[0].CategoryName != "购物" {
		t.Fatalf("attributions = %+v", out[0].TopAttributions)
	}
	if len(ComputeAnomalyMonths(series[:2], cats)) != 0 {
		t.Fatal("fewer than 3 occurred months must return empty")
	}
	uniqueSeries := []WorkspaceAnalyticsSeriesItemOut{
		{Bucket: "2026-01", Expense: 500}, {Bucket: "2026-02", Expense: 500},
		{Bucket: "2026-03", Expense: 500}, {Bucket: "2026-04", Expense: 1500},
	}
	uniqueCats := map[string]map[string]float64{
		"2026-01": {"餐饮": 500}, "2026-02": {"餐饮": 500},
		"2026-03": {"餐饮": 500}, "2026-04": {"餐饮": 500, "装修": 1000},
	}
	uniqueOut := ComputeAnomalyMonths(uniqueSeries, uniqueCats)
	if len(uniqueOut) != 1 || len(uniqueOut[0].TopAttributions) == 0 ||
		uniqueOut[0].TopAttributions[0].CategoryName != "装修" ||
		uniqueOut[0].TopAttributions[0].Multiplier != nil {
		t.Fatalf("unique attribution = %+v", uniqueOut)
	}
}

func TestBuildBudgetUsage(t *testing.T) {
	now := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	budgets := []Budget{
		{SyncID: "a-old", Type: "total", Amount: 1},
		{SyncID: "z-new", Type: "", Amount: 100, Enabled: true},
		{SyncID: "cat-b", Type: "category", CategorySyncID: "cat-food", Amount: 50},
		{SyncID: "orphan", Type: "category", CategorySyncID: "", Amount: 50},
	}
	txs := []Transaction{
		{TxType: "expense", Amount: 10, HappenedAt: time.Date(2026, 5, 9, 23, 0, 0, 0, time.UTC), CategorySyncID: "cat-lunch"},
		{TxType: "expense", Amount: 100, NativeAmount: new(float64(90)), HappenedAt: time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC), CategorySyncID: "cat-lunch"},
		{TxType: "expense", Amount: 50, HappenedAt: time.Date(2026, 6, 9, 23, 0, 0, 0, time.UTC), CategorySyncID: "cat-food", ExcludeFromBudget: true},
		{TxType: "expense", Amount: 30, HappenedAt: time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC), CategorySyncID: "cat-food"},
		{TxType: "income", Amount: 999, HappenedAt: time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC), CategorySyncID: "cat-food"},
	}
	items := BuildBudgetUsage(BudgetUsageInput{
		Budgets: budgets,
		Categories: []Category{
			{SyncID: "cat-food"}, {SyncID: "cat-lunch", ParentSyncID: "cat-food"},
		},
		Transactions: txs, MonthStartDay: 10, Now: now,
	})
	if len(items) != 2 {
		t.Fatalf("usage items = %+v", items)
	}
	byID := map[string]float64{}
	for _, item := range items {
		byID[item.BudgetID] = item.Used
	}
	if byID["z-new"] != 90 || byID["cat-b"] != 90 {
		t.Fatalf("usage = %+v", items)
	}
	if _, ok := byID["orphan"]; ok {
		t.Fatalf("orphan category budget must be dropped: %+v", items)
	}
}

func TestNetWorthRatesAndHistory(t *testing.T) {
	rates := BuildRatesToBase("CNY", map[string]any{"USD": 7.0, "JPY": "0.05", "BAD": 0},
		[]ExchangeRateOverride{
			{BaseCurrency: "CNY", QuoteCurrency: "USD", Rate: "8"},
			{BaseCurrency: "USD", QuoteCurrency: "EUR", Rate: "1.2"},
			{BaseCurrency: "CNY", QuoteCurrency: "GBP", Rate: "bad"},
		})
	if rates["CNY"] != 1 || rates["USD"] != 8 || rates["JPY"] != 20 {
		t.Fatalf("rates = %+v", rates)
	}
	if _, ok := rates["BAD"]; ok {
		t.Fatalf("invalid cache rate kept: %+v", rates)
	}
	if _, ok := rates["EUR"]; ok {
		t.Fatalf("override with wrong base applied: %+v", rates)
	}

	now := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
	out := BuildNetWorthHistory(NetWorthInput{
		Now: now,
		Accounts: []Account{
			{SyncID: "cash", AccountType: "bank_card", Currency: "CNY", InitialBalance: 1000},
			{SyncID: "credit", AccountType: "credit_card", Currency: "CNY", InitialBalance: -100},
		},
		Transactions: []Transaction{
			{TxType: "expense", Amount: 200, HappenedAt: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), AccountSyncID: "cash"},
			{TxType: "expense", Amount: 300, HappenedAt: time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC), AccountSyncID: "cash"},
		},
	})
	if out.MultiCurrency || len(out.Series) != 3 {
		t.Fatalf("networth = %+v", out)
	}
	if out.Series[0].Bucket != "2026-01" || out.Series[0].NetWorth != 700 ||
		out.Series[0].Assets != 800 || out.Series[0].Liabilities != -100 {
		t.Fatalf("jan point = %+v", out.Series[0])
	}
	if out.Series[1].Bucket != "2026-02" || out.Series[1].NetWorth != 700 {
		t.Fatalf("filled feb = %+v", out.Series[1])
	}
	if out.Series[2].Bucket != "2026-03" || out.Series[2].NetWorth != 400 {
		t.Fatalf("mar point = %+v", out.Series[2])
	}

	// 多币种：手续费缓存取倒数、手动 override 直接覆盖；缺汇率整条剔除。
	converted := BuildNetWorthHistory(NetWorthInput{
		Now: now, BaseCurrency: "CNY",
		CachePayload: map[string]any{"USD": 0.5},
		Accounts: []Account{
			{SyncID: "cny", AccountType: "bank_card", Currency: "CNY", InitialBalance: 1000},
			{SyncID: "usd", AccountType: "bank_card", Currency: "USD", InitialBalance: 100},
			{SyncID: "jpy", AccountType: "bank_card", Currency: "JPY", InitialBalance: 1000},
		},
	})
	if !converted.MultiCurrency || len(converted.Series) != 1 ||
		converted.Series[0].NetWorth != 1200 || math.Abs(converted.Series[0].Assets-1200) > 1e-9 {
		t.Fatalf("converted = %+v", converted)
	}
	// 信用卡溢缴款归入资产。
	credit := BuildNetWorthHistory(NetWorthInput{
		Now: now,
		Accounts: []Account{
			{SyncID: "bank", AccountType: "bank_card", Currency: "CNY", InitialBalance: 10000},
			{SyncID: "owed", AccountType: "credit_card", Currency: "CNY", InitialBalance: -1000},
			{SyncID: "overpaid", AccountType: "credit_card", Currency: "CNY", InitialBalance: 200},
		},
	})
	if credit.Series[0].Assets != 10200 || credit.Series[0].Liabilities != -1000 {
		t.Fatalf("credit overpayment = %+v", credit.Series[0])
	}
}

func TestSummaryAccountAndTagStats(t *testing.T) {
	txs := []Transaction{
		{TxType: "expense", Amount: 100, NativeAmount: new(float64(80)), AccountSyncID: "a", CategorySyncID: "c", TagSyncIDsJSON: `["t1"]`},
		{TxType: "expense", Amount: 50, AccountSyncID: "a", TagSyncIDsJSON: `["missing"]`, TagsCSV: "food"},
		{TxType: "income", Amount: 300, AccountSyncID: "a", TagsCSV: "salary"},
		{TxType: "transfer", Amount: 40, FromAccountSyncID: "a", ToAccountSyncID: "b"},
		{TxType: "expense", Amount: 999, AccountSyncID: "a", ExcludeFromStats: true},
	}
	summary := SummarizeTransactions(txs)
	if summary.TransactionCount != 5 || summary.IncomeTotal != 300 ||
		summary.ExpenseTotal != 130 || summary.Balance != 300-80-50-999 {
		t.Fatalf("summary = %+v", summary)
	}
	accounts := AggregateAccountStats(txs)
	if accounts["a"].Count != 5 || accounts["a"].Income != 300 ||
		accounts["a"].Expense != 1149 || accounts["a"].Balance != 300-1149-40 {
		t.Fatalf("account a = %+v", accounts["a"])
	}
	if accounts["b"].Count != 1 || accounts["b"].Balance != 40 {
		t.Fatalf("account b = %+v", accounts["b"])
	}
	tags := AggregateTagStats(txs, []TagRef{{ID: "t1", Name: "Food"}, {ID: "t2", Name: "salary"}})
	if tags["t1"].Count != 2 || tags["t1"].ExpenseTotal != 130 || tags["t1"].IncomeTotal != 0 {
		t.Fatalf("tag t1 = %+v", tags["t1"])
	}
	if tags["t2"].Count != 1 || tags["t2"].IncomeTotal != 300 {
		t.Fatalf("tag t2 = %+v", tags["t2"])
	}
}
