package importdata

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

//go:fix inline
func testStrPtr(s string) *string { return new(s) }

//go:fix inline
func testIntPtr(n int) *int { return new(n) }

func fullTestMapping() ImportFieldMapping {
	return ImportFieldMapping{
		TxType:               new("类型"),
		Amount:               new("金额"),
		HappenedAt:           new("时间"),
		CategoryName:         new("分类"),
		SubcategoryName:      new("子分类"),
		AccountName:          new("账户"),
		FromAccountName:      new("转出"),
		ToAccountName:        new("转入"),
		Note:                 new("备注"),
		Currency:             new("币种"),
		Tags:                 []string{"标签", "标签2"},
		StripCurrencySymbols: true,
	}
}

func TestApplyMappingHappyAndUpstreamCases(t *testing.T) {
	// 上游 test_apply_mapping_happy_path。
	data := ParseCSVText("类型,金额,时间,分类,备注\n支出,35.00,2024-05-01 12:30,餐饮,星巴克\n")
	txs, errorsList, warnings := ApplyMapping(data.Rows, data.SuggestedMapping)
	if len(errorsList) != 0 || len(warnings) != 0 || len(txs) != 1 {
		t.Fatalf("happy errors=%+v warnings=%+v txs=%d", errorsList, warnings, len(txs))
	}
	tx := txs[0]
	if tx.TxType != "expense" || tx.Amount.String() != "35.00" || tx.Note == nil || *tx.Note != "星巴克" ||
		tx.CategoryName == nil || *tx.CategoryName != "餐饮" || tx.ParentCategoryName != nil || tx.SourceRowNumber != 2 ||
		tx.SourceRawLine != "支出,35.00,2024-05-01 12:30,餐饮,星巴克" || len(tx.TagNames) != 0 ||
		FormatISO(tx.HappenedAt) != "2024-05-01T12:30:00+00:00" {
		t.Fatalf("tx = %+v", tx)
	}

	// 上游 test_apply_mapping_required_field_missing：缺 tx_type 列 → mapping 不全。
	data = ParseCSVText("金额,时间\n35,2024-05-01\n")
	if data.SuggestedMapping.TxType != nil {
		t.Fatalf("unexpected tx_type mapping: %v", *data.SuggestedMapping.TxType)
	}
	txs, errorsList, _ = ApplyMapping(data.Rows, data.SuggestedMapping)
	if len(txs) != 0 || len(errorsList) != 1 {
		t.Fatalf("incomplete txs=%d errors=%+v", len(txs), errorsList)
	}
	e := errorsList[0]
	if e.Code != "PARSE_MAPPING_INCOMPLETE" || e.RowNumber != 0 || e.Message != "required mapping fields missing: tx_type, category_name" || e.FieldName != nil || e.RawLine != "" {
		t.Fatalf("incomplete error = %+v", e)
	}

	// 上游 test_apply_mapping_user_override。
	data = ParseCSVText("状态,金额,时间,分类\n支出,35,2024-05-01,餐饮\n")
	if data.SuggestedMapping.TxType != nil {
		t.Fatal("default mapping should not infer tx_type")
	}
	mapping := ImportFieldMapping{TxType: new("状态"), Amount: new("金额"), HappenedAt: new("时间"), CategoryName: new("分类"), StripCurrencySymbols: true}
	txs, errorsList, _ = ApplyMapping(data.Rows, mapping)
	if len(errorsList) != 0 || len(txs) != 1 || txs[0].TxType != "expense" || txs[0].Amount.String() != "35" {
		t.Fatalf("user override = %+v %+v", txs, errorsList)
	}

	// 上游 test_expense_is_negative_option：type 空 + 负号（U+2212）+ expense_is_negative。
	data = ParseCSVText("类型,金额,时间,分类\n,−35.00,2024-05-01,餐饮\n")
	mapping = ImportFieldMapping{
		TxType: new("类型"), Amount: new("金额"), HappenedAt: new("时间"), CategoryName: new("分类"),
		ExpenseIsNegative: true, StripCurrencySymbols: true,
	}
	txs, errorsList, _ = ApplyMapping(data.Rows, mapping)
	if len(errorsList) != 0 || txs[0].TxType != "expense" || txs[0].Amount.String() != "35.00" {
		t.Fatalf("expense_is_negative = %+v %+v", txs, errorsList)
	}
	// 上游 test_currency_symbol_stripped。
	data = ParseCSVText("类型,金额,时间,分类\n支出,\"¥1,234.50\",2024-05-01,餐饮\n")
	txs, errorsList, _ = ApplyMapping(data.Rows, data.SuggestedMapping)
	if len(errorsList) != 0 || txs[0].Amount.String() != "1234.50" {
		t.Fatalf("currency strip = %+v %+v", txs, errorsList)
	}
}

func TestApplyMappingTypesAmountsAndNegativeSemantics(t *testing.T) {
	rows := []ParsedRow{
		{RowNumber: 2, Cells: map[string]string{"type": "支出", "amount": "-35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 3, Cells: map[string]string{"type": "收入", "amount": "-35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 4, Cells: map[string]string{"type": "转账", "amount": "-35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 5, Cells: map[string]string{"type": "转账", "amount": "35.00", "when": "2024-05-01", "cat": "c", "from": "A", "to": "B"}},
		{RowNumber: 6, Cells: map[string]string{"type": "收入", "amount": "35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 7, Cells: map[string]string{"type": "consume支出", "amount": "35.00", "when": "2024-05-01", "cat": "c"}},
	}
	mapping := ImportFieldMapping{
		TxType: new("type"), Amount: new("amount"), HappenedAt: new("when"), CategoryName: new("cat"),
		FromAccountName: new("from"), ToAccountName: new("to"), StripCurrencySymbols: true,
	}
	txs, errorsList, _ := ApplyMapping(rows, mapping)
	if len(errorsList) != 0 || len(txs) != 6 {
		t.Fatalf("errors=%+v", errorsList)
	}
	if txs[0].TxType != "expense" || txs[0].Amount.String() != "35.00" {
		t.Fatalf("negative expense = %+v", txs[0])
	}
	// 负值且未开 expense_is_negative：非 transfer 一律改 expense（即使原 type=income）。
	if txs[1].TxType != "expense" || txs[1].Amount.String() != "35.00" {
		t.Fatalf("negative income → expense = %+v", txs[1])
	}
	if txs[2].TxType != "transfer" || txs[2].Amount.String() != "35.00" {
		t.Fatalf("negative transfer = %+v", txs[2])
	}
	if txs[3].TxType != "transfer" || txs[3].FromAccountName == nil || *txs[3].FromAccountName != "A" || txs[3].ToAccountName == nil || *txs[3].ToAccountName != "B" {
		t.Fatalf("positive transfer = %+v", txs[3])
	}
	if txs[4].TxType != "income" || txs[4].Amount.String() != "35.00" {
		t.Fatalf("positive income = %+v", txs[4])
	}
	if txs[5].TxType != "expense" {
		t.Fatalf("substring fallback = %+v", txs[5])
	}

	// expense_is_negative 组合。
	rows = []ParsedRow{
		{RowNumber: 2, Cells: map[string]string{"type": "", "amount": "-35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 3, Cells: map[string]string{"type": "收入", "amount": "−35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 4, Cells: map[string]string{"type": "收入", "amount": "35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 5, Cells: map[string]string{"type": "+", "amount": "¥ 35.00", "when": "2024-05-01", "cat": "c"}},
		{RowNumber: 6, Cells: map[string]string{"type": "-", "amount": "-¥35.00", "when": "2024-05-01", "cat": "c"}},
	}
	mapping.ExpenseIsNegative = true
	txs, errorsList, _ = ApplyMapping(rows, mapping)
	if len(errorsList) != 0 {
		t.Fatalf("errors = %+v", errorsList)
	}
	if txs[0].TxType != "expense" || txs[0].Amount.String() != "35.00" {
		t.Fatalf("neg empty type = %+v", txs[0])
	}
	if txs[1].TxType != "expense" || txs[1].Amount.String() != "35.00" {
		t.Fatalf("neg overrides income = %+v", txs[1])
	}
	if txs[2].TxType != "income" || txs[2].Amount.String() != "35.00" {
		t.Fatalf("positive income stays income = %+v", txs[2])
	}
	if txs[3].TxType != "income" || txs[3].Amount.String() != "35.00" {
		t.Fatalf("plus income = %+v", txs[3])
	}
	if txs[4].TxType != "expense" || txs[4].Amount.String() != "35.00" {
		t.Fatalf("minus symbol type and -¥ = %+v", txs[4])
	}

	// 所有 type 集合与子串回退。
	typeCases := map[string]string{
		"expense": "expense", "支出": "expense", "消费": "expense", "出": "expense", "-": "expense", "支": "expense",
		"income": "income", "收入": "income", "收": "income", "+": "income", "入": "income",
		"transfer": "transfer", "转账": "transfer", "转出转入": "transfer", "转": "transfer",
		"某支出项": "expense", "my expense": "expense", "wx消费": "expense", "利息收入": "income", "wx-income": "income",
		"跨行转账": "transfer", "bank transfer": "transfer",
	}
	for raw, want := range typeCases {
		if got, ok := ParseTxType(raw, false); !ok || got != want {
			t.Fatalf("ParseTxType(%q) = %q,%v want %q", raw, got, ok, want)
		}
	}
	if got, ok := ParseTxType("", true); !ok || got != "expense" {
		t.Fatalf("empty type with expense_is_negative = %q,%v", got, ok)
	}
	if _, ok := ParseTxType("", false); ok {
		t.Fatal("empty type without option should fail")
	}
	if _, ok := ParseTxType("其他", false); ok {
		t.Fatal("unknown type should fail")
	}
}

func TestApplyMappingRowErrorsAndOptionalFields(t *testing.T) {
	mapping := fullTestMapping()
	rows := []ParsedRow{
		{RowNumber: 2, Cells: map[string]string{"类型": "foo", "金额": "1", "时间": "2024-05-01", "分类": "c"}, RawLine: "raw1"},
		{RowNumber: 3, Cells: map[string]string{"类型": "支出", "金额": "", "时间": "2024-05-01", "分类": "c"}, RawLine: "raw2"},
		{RowNumber: 4, Cells: map[string]string{"类型": "支出", "金额": "abc", "时间": "2024-05-01", "分类": "c"}, RawLine: "raw3"},
		{RowNumber: 5, Cells: map[string]string{"类型": "支出", "金额": "1", "时间": "", "分类": "c"}, RawLine: "raw4"},
		{RowNumber: 6, Cells: map[string]string{"类型": "支出", "金额": "1", "时间": "bad", "分类": "c"}, RawLine: "raw5"},
	}
	txs, errorsList, _ := ApplyMapping(rows, mapping)
	if len(txs) != 0 || len(errorsList) != 5 {
		t.Fatalf("txs=%d errors=%+v", len(txs), errorsList)
	}
	want := []struct {
		code, field, msg, raw string
		row                   int
	}{
		{"PARSE_INVALID_FIELD", "tx_type", "unrecognized tx_type 'foo'", "raw1", 2},
		{"PARSE_MISSING_REQUIRED", "amount", "amount is empty", "raw2", 3},
		{"PARSE_INVALID_FIELD", "amount", "invalid amount 'abc': [<class 'decimal.ConversionSyntax'>]", "raw3", 4},
		{"PARSE_MISSING_REQUIRED", "happened_at", "happened_at is empty", "raw4", 5},
		{"PARSE_INVALID_FIELD", "happened_at", "could not parse datetime 'bad'", "raw5", 6},
	}
	for i, w := range want {
		e := errorsList[i]
		if e.Code != w.code || e.FieldName == nil || *e.FieldName != w.field || e.Message != w.msg || e.RawLine != w.raw || e.RowNumber != w.row {
			t.Fatalf("error %d = %+v want %+v", i, e, w)
		}
	}
	// 空 type 但不是 expense_is_negative：unrecognized tx_type ''。
	rows = []ParsedRow{{RowNumber: 9, Cells: map[string]string{"类型": "", "金额": "1", "时间": "2024-05-01", "分类": "c"}}}
	_, errorsList, _ = ApplyMapping(rows, mapping)
	if len(errorsList) != 1 || errorsList[0].Message != "unrecognized tx_type ''" {
		t.Fatalf("empty type error = %+v", errorsList)
	}

	// 可选字段、分类合成、标签拆分散去重、币种校验。
	rows = []ParsedRow{{
		RowNumber: 2,
		Cells: map[string]string{
			"类型": "支出", "金额": " 35.00 ", "时间": " 2024-05-01 ", "分类": " 餐饮 ",
			"子分类": " 午餐 ", "账户": " 招行 ", "转出": "  ", "转入": "", "备注": " 拉面 ",
			"币种": " usd ", "标签": "差旅, 报销、差旅; 同事；", "标签2": " 同事 ， 会议 ",
		},
	}}
	txs, errorsList, _ = ApplyMapping(rows, mapping)
	if len(errorsList) != 0 || len(txs) != 1 {
		t.Fatalf("optional errors = %+v", errorsList)
	}
	tx := txs[0]
	if tx.CategoryName == nil || *tx.CategoryName != "午餐" || tx.ParentCategoryName == nil || *tx.ParentCategoryName != "餐饮" {
		t.Fatalf("category composition = %+v", tx)
	}
	if tx.AccountName == nil || *tx.AccountName != "招行" || tx.FromAccountName != nil || tx.ToAccountName != nil || tx.Note == nil || *tx.Note != "拉面" {
		t.Fatalf("optional fields = %+v", tx)
	}
	if tx.CurrencyCode == nil || *tx.CurrencyCode != "USD" {
		t.Fatalf("currency = %+v", tx.CurrencyCode)
	}
	if strings.Join(tx.TagNames, "|") != "差旅|报销|同事|会议" {
		t.Fatalf("tags = %v", tx.TagNames)
	}
	// 只有子分类没有一级分类 → parent nil。
	rows[0].Cells["分类"] = "  "
	txs, _, _ = ApplyMapping(rows, mapping)
	if txs[0].CategoryName == nil || *txs[0].CategoryName != "午餐" || txs[0].ParentCategoryName != nil {
		t.Fatalf("sub without parent = %+v", txs[0])
	}
	// 币种非法/边界（3-8 位字母）。
	for raw, want := range map[string]*string{"usd": new("USD"), "US": nil, "US$": nil, "USDD": new("USDD"), "USDDDDDDDD": nil, "": nil, "  eur  ": new("EUR")} {
		rows[0].Cells["币种"] = raw
		rows[0].Cells["分类"] = "餐饮"
		txs, _, _ = ApplyMapping(rows, mapping)
		got := txs[0].CurrencyCode
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("currency %q => %v want %v", raw, got, want)
		}
	}
}

func TestParseDatetimeCandidatesTZAndISO(t *testing.T) {
	type tc struct {
		raw     string
		format  *string
		tz      *int
		wantISO string // 空表示 nil
	}
	cases := []tc{
		{"2024-05-01 12:30:45", nil, nil, "2024-05-01T12:30:45+00:00"},
		{"2024-05-01 12:30", nil, nil, "2024-05-01T12:30:00+00:00"},
		{"2024-05-01T12:30:00", nil, nil, "2024-05-01T12:30:00+00:00"},
		{"2024-05-01T12:30:00Z", nil, nil, "2024-05-01T12:30:00+00:00"},
		// quirk：候选 4 %SZ 把 Z 当字面量消费后成为 naive，再按 tz_offset 本地化 → 04:30 UTC。
		{"2024-05-01T12:30:00Z", nil, new(480), "2024-05-01T04:30:00+00:00"},
		{"2024-05-01T12:30:00+08:00", nil, nil, "2024-05-01T12:30:00+08:00"},
		{"2024-05-01T12:30:00+08:00", nil, new(480), "2024-05-01T12:30:00+08:00"},
		{"2024-05-01T12:30:00+0800", nil, nil, "2024-05-01T12:30:00+08:00"},
		{"2024/05/01 12:30:45", nil, nil, "2024-05-01T12:30:45+00:00"},
		{"2024/05/01 12:30", nil, nil, "2024-05-01T12:30:00+00:00"},
		{"2024-05-01", nil, nil, "2024-05-01T00:00:00+00:00"},
		{"2024-05-01", nil, new(480), "2024-04-30T16:00:00+00:00"},
		{"2024/05/01", nil, nil, "2024-05-01T00:00:00+00:00"},
		{"01/02/2024 12:30", nil, nil, "2024-02-01T12:30:00+00:00"},
		{"01/02/2024", nil, nil, "2024-02-01T00:00:00+00:00"},
		{"04/05/2024", nil, nil, "2024-05-04T00:00:00+00:00"},
		{"12/31/2024 12:30", nil, nil, "2024-12-31T12:30:00+00:00"},
		{"12/31/2024", nil, nil, "2024-12-31T00:00:00+00:00"},
		{"2024-08-29 23:16", nil, new(480), "2024-08-29T15:16:00+00:00"},
		// fromisoformat 回退。
		{"2024-05-01 12:30:00.123456+08:00", nil, nil, "2024-05-01T12:30:00.123456+08:00"},
		{"2024-05-01T12:30:00.123Z", nil, nil, "2024-05-01T12:30:00.123000+00:00"},
		{"2024-05-01T12:30:00.5Z", nil, nil, "2024-05-01T12:30:00.500000+00:00"},
		{"2024-05-01T12:30:00.123456789Z", nil, nil, "2024-05-01T12:30:00.123456+00:00"},
		{"2024-05-01T12:30", nil, new(480), "2024-05-01T04:30:00+00:00"},
		{"2024-05-01 12:30:00+08:00", nil, nil, "2024-05-01T12:30:00+08:00"},
		{"20240501", nil, nil, "2024-05-01T00:00:00+00:00"},
		{"2024-05-01T12", nil, nil, "2024-05-01T12:00:00+00:00"},
		// 显式 format 只尝试给定格式。
		{"1/2/2024", new("%m/%d/%Y"), nil, "2024-01-02T00:00:00+00:00"},
		{"1/2/2024", new("%d/%m/%Y"), nil, "2024-02-01T00:00:00+00:00"},
		{"2024-05-01 12:30:00", new("%Y-%m-%d %H:%M:%S"), new(480), "2024-05-01T04:30:00+00:00"},
		{"2024-05-01 12:30:00", new("%d/%m/%Y"), nil, ""},
		{"1/2/2024", new(""), nil, "2024-01-02T00:00:00+00:00"}, // 空 format 视为 auto? auto "1/2/2024" → %d/%m/%Y → Feb 1（见上）
		// 非法日期/时间。
		{"2024-02-30", nil, nil, ""},
		{"25:00", nil, nil, ""},
		{"2024-05-01 25:00:00", nil, nil, ""},
		{"not a date", nil, nil, ""},
	}
	for _, c := range cases {
		// 特例：空 format 在上游走 auto；"%m/%d/%Y" 不适用于我写的期望，改为单独断言下面。
		if c.format != nil && *c.format == "" {
			got := ParseDatetime(c.raw, c.format, c.tz)
			wantAuto := ParseDatetime(c.raw, nil, c.tz)
			if (got == nil) != (wantAuto == nil) || (got != nil && !got.Equal(*wantAuto)) {
				t.Fatalf("empty format should behave as auto for %q", c.raw)
			}
			continue
		}
		got := ParseDatetime(c.raw, c.format, c.tz)
		if c.wantISO == "" {
			if got != nil {
				t.Fatalf("ParseDatetime(%q,%v,%v) = %s want nil", c.raw, ptrText(c.format), ptrInt(c.tz), FormatISO(*got))
			}
			continue
		}
		if got == nil {
			t.Fatalf("ParseDatetime(%q,%v,%v) = nil want %s", c.raw, ptrText(c.format), ptrInt(c.tz), c.wantISO)
		}
		if iso := FormatISO(*got); iso != c.wantISO {
			t.Fatalf("ParseDatetime(%q,%v,%v) = %s want %s", c.raw, ptrText(c.format), ptrInt(c.tz), iso, c.wantISO)
		}
	}
	// 时区偏移保留：UTC 瞬时值一致，偏移量 +8h。
	got := ParseDatetime("2024-05-01T12:30:00+0800", nil, nil)
	if got == nil || got.UTC().Format(time.RFC3339) != "2024-05-01T04:30:00Z" {
		t.Fatalf("aware UTC instant = %v", got)
	}
}

func ptrText(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// TestParseSourceDatetimeForMCP 对齐上游 MCP preview_import_file 的解析顺序：
// 显式 format 仅 strptime；否则先 fromisoformat，再按候选表。
func TestParseSourceDatetimeForMCP(t *testing.T) {
	type tc struct {
		raw     string
		format  *string
		aware   bool
		wantUTC string // 空表示失败
	}
	cases := []tc{
		{"2026/01/02 15:04:05", nil, false, "2026-01-02T15:04:05Z"},
		{"2026-01-02T15:04:05.123456", nil, false, "2026-01-02T15:04:05.123456Z"},
		{"2026-01-02T15:04:05+0800", nil, true, "2026-01-02T07:04:05Z"},
		{"2026-01-02T15:04:05Z", nil, true, "2026-01-02T15:04:05Z"},
		{"02/01/2026 15:04", new("%d/%m/%Y %H:%M"), false, "2026-01-02T15:04:00Z"},
		{"2026-01-02T15:04:05.123456", new("%Y-%m-%dT%H:%M:%S.%f"), false, "2026-01-02T15:04:05.123456Z"},
		{"2026/01/02 15:04:05", new("%Y/%m/%d %H:%M:%S"), false, "2026-01-02T15:04:05Z"},
		{"2026-01-02 15:04:05+0800", new("%Y-%m-%d %H:%M:%S%z"), true, "2026-01-02T07:04:05Z"},
		{"2026-01-02", new("%d/%m/%Y"), false, ""},
		{"not a date", nil, false, ""},
	}
	for _, c := range cases {
		got, aware, ok := ParseSourceDatetime(c.raw, c.format)
		if c.wantUTC == "" {
			if ok {
				t.Fatalf("ParseSourceDatetime(%q,%v) = %v aware=%v want failure", c.raw, ptrText(c.format), got, aware)
			}
			continue
		}
		if !ok {
			t.Fatalf("ParseSourceDatetime(%q,%v) failed want %s", c.raw, ptrText(c.format), c.wantUTC)
		}
		if aware != c.aware || got.UTC().Format(time.RFC3339Nano) != c.wantUTC {
			t.Fatalf("ParseSourceDatetime(%q,%v) = utc %s aware=%v, want utc %s aware=%v",
				c.raw, ptrText(c.format), got.UTC().Format(time.RFC3339Nano), aware, c.wantUTC, c.aware)
		}
	}
}

func ptrInt(p *int) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprint(*p)
}
