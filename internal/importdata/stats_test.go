package importdata

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBuildExistingSets(t *testing.T) {
	snapshot := map[string]any{
		"accounts": []any{
			map[string]any{"name": " 招行 "},
			map[string]any{"name": ""},
			map[string]any{"name": 123},
			"bad",
			map[string]any{"name": "微信"},
		},
		"categories": []any{
			map[string]any{"name": " 餐饮 ", "kind": "expense"},
			map[string]any{"name": "Salary", "kind": "income"},
			map[string]any{"name": "", "kind": "expense"},
			map[string]any{"name": "交通", "kind": ""},
		},
		"tags": []any{map[string]any{"name": " 差旅 "}, map[string]any{"name": "商务"}},
		"items": []any{
			map[string]any{"type": "expense", "amount": 35.0, "happenedAt": "2024-05-01T12:30:00+00:00"},
			map[string]any{"type": " income ", "amount": int64(8000), "happenedAt": "2024-05-05T00:00:00+00:00"},
			map[string]any{"type": "", "amount": 1, "happenedAt": "x"},
			map[string]any{"type": "expense", "happenedAt": "x"},
			map[string]any{"type": "expense", "amount": 1, "happenedAt": ""},
			map[string]any{"type": "transfer", "amount": 35.5, "happenedAt": "2024-05-02T00:00:00+00:00"},
		},
	}
	sets := BuildExistingSets(snapshot)
	for _, name := range []string{"招行", "微信"} {
		if _, ok := sets.AccountNames[name]; !ok {
			t.Fatalf("missing account %q: %v", name, sets.AccountNames)
		}
	}
	if len(sets.AccountNames) != 2 || len(sets.CategoryKeys) != 2 || len(sets.TagNames) != 2 {
		t.Fatalf("sets = %+v", sets)
	}
	if _, ok := sets.CategoryKeys[CategoryKey{Name: "餐饮", Kind: "expense"}]; !ok {
		t.Fatal("missing category key")
	}
	keys := []DedupKey{
		{TxType: "expense", Amount: "35.0", HappenedAt: "2024-05-01T12:30:00+00:00"},
		{TxType: "income", Amount: "8000", HappenedAt: "2024-05-05T00:00:00+00:00"},
		{TxType: "transfer", Amount: "35.5", HappenedAt: "2024-05-02T00:00:00+00:00"},
	}
	for _, k := range keys {
		if _, ok := sets.DedupKeys[k]; !ok {
			t.Fatalf("missing dedup key %+v in %+v", k, sets.DedupKeys)
		}
	}
	if len(sets.DedupKeys) != 3 {
		t.Fatalf("dedup keys count = %d: %+v", len(sets.DedupKeys), sets.DedupKeys)
	}
	if empty := BuildExistingSets(nil); empty == nil || len(empty.AccountNames) != 0 {
		t.Fatal("nil snapshot should yield empty sets")
	}
}

//go:fix inline
func sptr(s string) *string { return new(s) }

func TestComputeStatsAndPayload(t *testing.T) {
	t0 := time.Date(2024, 5, 1, 12, 30, 0, 0, time.UTC)
	txs := []ImportTransaction{
		{TxType: "expense", Amount: mustDecimal(t, "35.00"), HappenedAt: t0,
			CategoryName: new("餐饮"), ParentCategoryName: new("Food"), AccountName: new("招行"), TagNames: []string{"商务", "差旅"}},
		{TxType: "expense", Amount: mustDecimal(t, "28.50"), HappenedAt: time.Date(2024, 5, 6, 8, 0, 0, 0, time.UTC),
			CategoryName: new("交通"), AccountName: new("微信"), TagNames: []string{"差旅"}},
		{TxType: "income", Amount: mustDecimal(t, "8000.00"), HappenedAt: time.Date(2024, 5, 5, 0, 0, 0, 0, time.UTC),
			CategoryName: new("Salary"), AccountName: new("招行"), TagNames: []string{"工资"}},
		{TxType: "transfer", Amount: mustDecimal(t, "100.00"), HappenedAt: time.Date(2024, 5, 2, 10, 0, 0, 0, time.UTC),
			CategoryName: new("ShouldIgnore"), ParentCategoryName: new("AlsoIgnore"),
			FromAccountName: new("招行"), ToAccountName: new("储蓄")},
	}
	existing := &ExistingSets{
		AccountNames: map[string]struct{}{"招行": {}},
		CategoryKeys: map[CategoryKey]struct{}{{"Salary", "income"}: {}, {"餐饮", "expense"}: {}},
		TagNames:     map[string]struct{}{"差旅": {}},
		DedupKeys: map[DedupKey]struct{}{
			{TxType: "expense", Amount: "35.00", HappenedAt: "2024-05-01T12:30:00+00:00"}: {},
		},
	}
	stats := ComputeStats(txs, nil, nil, existing, []string{"差旅", "自动"})
	if stats.TotalRows != 4 || stats.SkippedDedup != 1 {
		t.Fatalf("stats totals rows=%d skipped=%d", stats.TotalRows, stats.SkippedDedup)
	}
	if stats.ByType.ExpenseCount != 2 || stats.ByType.ExpenseTotal.String() != "63.50" ||
		stats.ByType.IncomeCount != 1 || stats.ByType.IncomeTotal.String() != "8000.00" ||
		stats.ByType.TransferCount != 1 || stats.TotalSignedAmount.String() != "7936.50" {
		t.Fatalf("by_type = %+v signed=%s", stats.ByType, stats.TotalSignedAmount)
	}
	if stats.TimeRangeStart == nil || FormatISO(*stats.TimeRangeStart) != "2024-05-01T12:30:00+00:00" ||
		stats.TimeRangeEnd == nil || FormatISO(*stats.TimeRangeEnd) != "2024-05-06T08:00:00+00:00" {
		t.Fatalf("time range = %v %v", stats.TimeRangeStart, stats.TimeRangeEnd)
	}
	if strings.Join(stats.Accounts.NewNames, ",") != "储蓄,微信" || strings.Join(stats.Accounts.MatchedNames, ",") != "招行" {
		t.Fatalf("accounts diff = %+v", stats.Accounts)
	}
	if strings.Join(stats.Categories.NewNames, ",") != "Food,交通" || strings.Join(stats.Categories.MatchedNames, ",") != "Salary,餐饮" {
		t.Fatalf("categories diff = %+v", stats.Categories)
	}
	if strings.Join(stats.Tags.NewNames, ",") != "商务,工资,自动" || strings.Join(stats.Tags.MatchedNames, ",") != "差旅" {
		t.Fatalf("tags diff = %+v", stats.Tags)
	}

	// 55 errors / 60 warnings → total 保留、列表截 50；payload 13 键。
	errs := make([]ImportError, 55)
	for i := range errs {
		errs[i] = ImportError{Code: "E", RowNumber: i + 1, Message: "m"}
	}
	warns := make([]ParseWarning, 60)
	for i := range warns {
		warns[i] = ParseWarning{Code: "W", RowNumber: i + 1, Message: "w"}
	}
	stats2 := ComputeStats(nil, errs, warns, nil, nil)
	payload := stats2.ToPayload()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 13 {
		t.Fatalf("stats payload keys = %d: %s", len(decoded), raw)
	}
	if decoded["time_range_start"] != nil || decoded["time_range_end"] != nil || decoded["total_signed_amount"] != "0" {
		t.Fatalf("empty stats values = %s", raw)
	}
	if int(decoded["parse_errors_total"].(float64)) != 55 || len(decoded["parse_errors"].([]any)) != 50 ||
		int(decoded["parse_warnings_total"].(float64)) != 60 || len(decoded["parse_warnings"].([]any)) != 50 {
		t.Fatalf("truncation = %s", raw)
	}
	firstErr := decoded["parse_errors"].([]any)[0].(map[string]any)
	if _, ok := firstErr["field_name"]; !ok || firstErr["field_name"] != nil || len(firstErr) != 4 {
		t.Fatalf("parse_error payload shape = %#v", firstErr)
	}
	firstWarn := decoded["parse_warnings"].([]any)[0].(map[string]any)
	if len(firstWarn) != 3 {
		t.Fatalf("parse_warning payload shape = %#v", firstWarn)
	}
	if len(decoded["accounts"].(map[string]any)["new_names"].([]any)) != 0 {
		t.Fatal("new_names should be [] not null")
	}
	if _, ok := decoded["by_type"].(map[string]any)["expense_total"]; !ok {
		t.Fatal("by_type missing expense_total")
	}
}

func TestBuildSummaryPayloads(t *testing.T) {
	csv := "类型,金额,时间,分类,标签\n"
	for range 12 {
		csv += "支出,1.00,2024-05-01,餐饮,差旅\n"
	}
	data := ParseCSVText(csv)
	mapping := data.SuggestedMapping
	mapping.Tags = []string{"标签"}
	mapping.StripCurrencySymbols = true
	expires := time.Date(2026, 12, 21, 16, 30, 0, 0, time.UTC)
	existing := &ExistingSets{
		AccountNames: map[string]struct{}{},
		CategoryKeys: map[CategoryKey]struct{}{},
		TagNames:     map[string]struct{}{},
		DedupKeys:    map[DedupKey]struct{}{},
	}
	summary := BuildSummary("imp_abcdefghijklmnopqrstuvwx", expires, data, mapping, new("0b6c3f36-0000-4000-8000-000000000001"), "skip_duplicates", []string{"导入"}, existing)
	if summary.ImportToken != "imp_abcdefghijklmnopqrstuvwx" || summary.SourceFormat != SourceGeneric {
		t.Fatalf("summary = %+v", summary)
	}
	if len(summary.SampleRows) != 5 || len(summary.SampleTransactions) != 10 {
		t.Fatalf("samples rows=%d txs=%d", len(summary.SampleRows), len(summary.SampleTransactions))
	}
	if summary.SampleRows[0]["类型"] != "支出" || summary.SampleTransactions[0].Amount != "1.00" ||
		summary.SampleTransactions[0].HappenedAt != "2024-05-01T00:00:00+00:00" ||
		summary.SampleTransactions[0].SourceRowNumber != 2 || len(summary.SampleTransactions[0].TagNames) != 1 ||
		summary.SampleTransactions[0].TagNames[0] != "差旅" {
		t.Fatalf("sample tx = %+v", summary.SampleTransactions[0])
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 12 {
		t.Fatalf("summary keys = %d: %s", len(decoded), raw)
	}
	if decoded["expires_at"] != "2026-12-21T16:30:00Z" {
		t.Fatalf("expires_at = %v", decoded["expires_at"])
	}
	mappingKeys := []string{"tx_type", "amount", "happened_at", "category_name", "subcategory_name", "account_name",
		"from_account_name", "to_account_name", "note", "currency", "tags", "datetime_format",
		"strip_currency_symbols", "expense_is_negative", "tz_offset_minutes"}
	for _, key := range mappingKeys {
		if _, ok := decoded["current_mapping"].(map[string]any)[key]; !ok {
			t.Fatalf("current_mapping missing %s: %s", key, raw)
		}
	}
	if len(decoded["current_mapping"].(map[string]any)) != 15 || len(decoded["suggested_mapping"].(map[string]any)) != 15 {
		t.Fatalf("mapping key count wrong: %s", raw)
	}
	txKeys := []string{"tx_type", "amount", "happened_at", "note", "category_name", "parent_category_name",
		"account_name", "from_account_name", "to_account_name", "tag_names", "source_row_number"}
	firstTxJSON := decoded["sample_transactions"].([]any)[0].(map[string]any)
	if len(firstTxJSON) != 11 {
		t.Fatalf("sample tx keys = %d: %#v", len(firstTxJSON), firstTxJSON)
	}
	for _, key := range txKeys {
		if _, ok := firstTxJSON[key]; !ok {
			t.Fatalf("sample tx missing %s", key)
		}
	}
	if firstTxJSON["category_name"] != "餐饮" || firstTxJSON["account_name"] != nil || firstTxJSON["parent_category_name"] != nil {
		t.Fatalf("sample tx values = %#v", firstTxJSON)
	}
	if summary.Stats.TotalRows != 12 || summary.Stats.ByType.ExpenseTotal != "12.00" || len(summary.AutoTagNames) != 1 {
		t.Fatalf("stats = %+v", summary.Stats)
	}

	// 解析错误时 summary.stats.parse_errors 也有内容。
	badData := ParseCSVText("分类,金额,时间\n餐饮,1,not-a-date\n")
	_ = badData
	mappingIncomplete := ImportFieldMapping{}
	emptySummary := BuildSummary("t", expires, ParseCSVText("金额\n1\n"), mappingIncomplete, nil, "insert_all", []string{}, nil)
	if len(emptySummary.Stats.ParseErrors) != 1 || emptySummary.Stats.ParseErrors[0].Code != "PARSE_MAPPING_INCOMPLETE" ||
		emptySummary.SampleRows == nil || emptySummary.AutoTagNames == nil || emptySummary.Headers == nil {
		t.Fatalf("incomplete summary = %+v", emptySummary)
	}
}

func TestCollectors(t *testing.T) {
	txs := []ImportTransaction{
		{TxType: "expense", AccountName: new("A"), CategoryName: new("午餐"), ParentCategoryName: new("餐饮"), TagNames: []string{"t1", "t2"}},
		{TxType: "expense", AccountName: new("A"), CategoryName: new("交通"), TagNames: []string{"t2", "t3"}},
		{TxType: "income", AccountName: new("B"), CategoryName: new("工资")},
		{TxType: "transfer", FromAccountName: new("A"), ToAccountName: new("C"), CategoryName: new("$ignore"), TagNames: []string{"t1"}},
	}
	existingAcc := map[string]struct{}{"B": {}}
	if got := strings.Join(CollectNewAccounts(txs, existingAcc), ","); got != "A,C" {
		t.Fatalf("new accounts = %s", got)
	}
	existingCats := map[CategoryKey]struct{}{{"餐饮", "expense"}: {}, {"交通", "expense"}: {}}
	cats := CollectNewCategories(txs, existingCats)
	// income 的「工资」不在 existing(category,kind) → 新建；父先子后：[工资, 午餐]。
	if len(cats) != 2 || cats[0].Name != "工资" || cats[0].Kind != "income" ||
		cats[1].Name != "午餐" || cats[1].Kind != "expense" || cats[1].ParentName == nil || *cats[1].ParentName != "餐饮" {
		t.Fatalf("new categories = %+v", cats)
	}
	// parent 不存在时先 parent 后 children（同一循环内父在前）。
	txs2 := []ImportTransaction{
		{TxType: "expense", CategoryName: new("子1"), ParentCategoryName: new("父")},
		{TxType: "expense", CategoryName: new("子2"), ParentCategoryName: new("父")},
		{TxType: "expense", CategoryName: new("独立")},
	}
	cats = CollectNewCategories(txs2, map[CategoryKey]struct{}{})
	if len(cats) != 4 || cats[0].Name != "父" || cats[0].ParentName != nil ||
		cats[1].Name != "独立" || cats[2].Name != "子1" || cats[2].ParentName == nil || *cats[2].ParentName != "父" ||
		cats[3].Name != "子2" {
		t.Fatalf("category order = %+v", cats)
	}
	existingTags := map[string]struct{}{"t2": {}}
	tags := CollectNewTags(txs, []string{"auto", "t2", "auto"}, existingTags)
	if strings.Join(tags, ",") != "auto,t1,t3" {
		t.Fatalf("new tags = %v", tags)
	}
	if got := MergedTags([]string{"t1", "t2"}, []string{"t2", "auto", "", "t1"}); strings.Join(got, ",") != "t1,t2,auto" {
		t.Fatalf("merged tags = %v", got)
	}
}
