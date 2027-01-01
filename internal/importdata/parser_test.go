package importdata

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseCSVDialectsQuotesAndNormalization(t *testing.T) {
	// 逗号 + CRLF + BOM + 引号内逗号/换行/转义引号。
	raw := "\ufeff类型,金额,时间,分类,备注\r\n支出,\"¥1,234.50\",2024-05-01 12:30,餐饮,\"星巴克, \"\"拿铁\"\"\"\r\n收入,8000,2024-05-05,工资,\"第一行\n第二行\"\r\n"
	data := ParseCSVText(raw)
	if data.SourceFormat != SourceGeneric {
		t.Fatalf("source = %s", data.SourceFormat)
	}
	if strings.Join(data.Headers, "|") != "类型|金额|时间|分类|备注" {
		t.Fatalf("headers = %v", data.Headers)
	}
	if len(data.Rows) != 2 {
		t.Fatalf("rows = %d: %+v", len(data.Rows), data.Rows)
	}
	if data.Rows[0].RowNumber != 2 || data.Rows[0].Cells["金额"] != "¥1,234.50" || data.Rows[0].Cells["备注"] != `星巴克, "拿铁"` {
		t.Fatalf("row0 = %+v", data.Rows[0])
	}
	if data.Rows[1].RowNumber != 3 || data.Rows[1].Cells["备注"] != "第一行\n第二行" {
		t.Fatalf("row1 = %+v", data.Rows[1])
	}
	if data.Rows[0].RawLine != `支出,¥1,234.50,2024-05-01 12:30,餐饮,星巴克, "拿铁"` {
		t.Fatalf("raw_line = %q", data.Rows[0].RawLine)
	}

	// TSV / 分号 / 竖线嗅探。
	tsv := "类型\t金额\t时间\t分类\n支出\t35\t2024-05-01\t餐饮\n"
	d := ParseCSVText(tsv)
	if len(d.Rows) != 1 || d.Rows[0].Cells["金额"] != "35" {
		t.Fatalf("tsv rows = %+v", d.Rows)
	}
	semi := "类型;金额;时间;分类\n支出;35;2024-05-01;餐饮\n"
	d = ParseCSVText(semi)
	if len(d.Rows) != 1 || d.Rows[0].Cells["金额"] != "35" {
		t.Fatalf("semicolon rows = %+v", d.Rows)
	}
	pipe := "类型|金额|时间|分类\n支出|35|2024-05-01|餐饮\n"
	d = ParseCSVText(pipe)
	if len(d.Rows) != 1 || d.Rows[0].Cells["金额"] != "35" {
		t.Fatalf("pipe rows = %+v", d.Rows)
	}
	// 单列无分隔符 → 回退逗号；空文本/空白 → 无行。
	d = ParseCSVText("金额\n35\n")
	if len(d.Headers) != 1 || d.Headers[0] != "金额" || len(d.Rows) != 1 {
		t.Fatalf("single col = %+v", d)
	}
	d = ParseCSVText("   \n\n")
	if d.SourceFormat != SourceGeneric || len(d.Headers) != 0 || len(d.Rows) != 0 || !d.SuggestedMapping.StripCurrencySymbols || d.SuggestedMapping.Tags == nil {
		t.Fatalf("empty data = %+v", d)
	}
}

func TestParseCSVBlankRowsRowNumbersAndColumnMismatch(t *testing.T) {
	raw := "类型,金额,时间,分类,备注\n" +
		"\n" + // row 2 空白行（仍占行号）
		"支出,35,2024-05-01,餐饮\n" + // row 3 少一列 → padding + warning
		"收入,8000,2024-05-05,工资,5月工资,多余\n" + // row 4 多一列 → truncate + warning
		"   ,  , , \n" // row 5 全空白行跳过
	data := ParseCSVText(raw)
	if len(data.Rows) != 2 {
		t.Fatalf("rows = %+v", data.Rows)
	}
	if data.Rows[0].RowNumber != 3 || data.Rows[0].Cells["备注"] != "" || data.Rows[0].Cells["分类"] != "餐饮" {
		t.Fatalf("short row = %+v", data.Rows[0])
	}
	if data.Rows[1].RowNumber != 4 || data.Rows[1].Cells["备注"] != "5月工资" || len(data.Rows[1].Cells) != 5 {
		t.Fatalf("long row = %+v", data.Rows[1])
	}
	if len(data.ParseWarnings) != 2 {
		t.Fatalf("warnings = %+v", data.ParseWarnings)
	}
	w0 := data.ParseWarnings[0]
	if w0.Code != "COLUMN_COUNT_MISMATCH" || w0.RowNumber != 3 || w0.Message != "got 4 columns, header has 5" || w0.RawLine != "支出,35,2024-05-01,餐饮" {
		t.Fatalf("warning0 = %+v", w0)
	}
	w1 := data.ParseWarnings[1]
	if w1.RowNumber != 4 || w1.Message != "got 6 columns, header has 5" || w1.RawLine != "收入,8000,2024-05-05,工资,5月工资,多余" {
		t.Fatalf("warning1 = %+v", w1)
	}
	if data.Rows[1].RawLine != w1.RawLine {
		t.Fatalf("raw_line should be original untruncated: %q", data.Rows[1].RawLine)
	}
}

func TestParseCSVGenericHeaderSearch(t *testing.T) {
	// 前导说明行（1 列 / 2 列），header 在第 2 行（0-based 2），其后 >=5 行 4 列一致。
	var b strings.Builder
	b.WriteString("支付宝账单导出\n")
	b.WriteString("说明,仅供本人使用\n")
	b.WriteString("交易时间,商品说明,金额(元),收/支,收/付款方式\n")
	for range 5 {
		b.WriteString("2024-05-01,星巴克,35,支出,招行\n")
	}
	data := ParseCSVText(b.String())
	if len(data.Rows) != 5 || data.Rows[0].RowNumber != 4 {
		t.Fatalf("rows=%d firstRow=%d", len(data.Rows), data.Rows[0].RowNumber)
	}
	if len(data.Headers) != 5 || data.Headers[0] != "交易时间" {
		t.Fatalf("headers = %v", data.Headers)
	}
	m := data.SuggestedMapping
	if *m.TxType != "收/支" || *m.Amount != "金额(元)" || *m.HappenedAt != "交易时间" || m.CategoryName != nil ||
		*m.Note != "商品说明" || *m.AccountName != "收/付款方式" {
		t.Fatalf("mapping = %+v", m)
	}
}

func TestSuggestMappingsUpstreamSamples(t *testing.T) {
	// 上游 test_beecount_parser_sniff_and_mapping。
	csv := "Type,Category,Subcategory,Amount,Account,From Account,To Account,Note,Time,Tags,Attachments\n" +
		"Expense,餐饮,午餐,35.00,招行,,,星巴克,2024-05-01 12:30:00,商务,\n"
	data := ParseCSVText(csv)
	if data.SourceFormat != SourceBeecount || !data.SuggestedMapping.RequiredComplete() {
		t.Fatalf("beecount sniff/mapping = %s %+v", data.SourceFormat, data.SuggestedMapping)
	}
	m := data.SuggestedMapping
	if *m.TxType != "Type" || *m.Amount != "Amount" || *m.HappenedAt != "Time" || *m.CategoryName != "Category" ||
		*m.SubcategoryName != "Subcategory" || *m.AccountName != "Account" || *m.FromAccountName != "From Account" ||
		*m.ToAccountName != "To Account" || *m.Note != "Note" || len(m.Tags) != 1 || m.Tags[0] != "Tags" ||
		m.StripCurrencySymbols || m.ExpenseIsNegative || m.DatetimeFormat != nil {
		t.Fatalf("beecount mapping = %+v", m)
	}
	if !BeeCountSniff(strings.ToLower("类型,分类,子分类,金额,账户,转出账户,转入账户,备注,时间,标签,附件")) {
		t.Fatal("chinese aliases should sniff beecount")
	}
	if BeeCountSniff(strings.ToLower("类型,分类,金额")) {
		t.Fatal("only 3 aliases must not sniff beecount")
	}

	// 上游 test_generic_parser_fuzzy_columns。
	d := ParseCSVText("类型,金额,时间,备注\n支出,35.00,2024-05-01 12:30,星巴克\n")
	if d.SourceFormat != SourceGeneric {
		t.Fatalf("generic source = %s", d.SourceFormat)
	}
	m = d.SuggestedMapping
	if *m.TxType != "类型" || *m.Amount != "金额" || *m.HappenedAt != "时间" || *m.Note != "备注" || !m.StripCurrencySymbols || m.Tags == nil {
		t.Fatalf("generic mapping = %+v", m)
	}

	// 上游 test_alipay_columns_via_generic。
	d = ParseCSVText("交易时间,商品说明,金额(元),收/支,类别,收/付款方式\n2024-05-01,星巴克,35,支出,餐饮,招行\n")
	m = d.SuggestedMapping
	if d.SourceFormat != SourceGeneric || *m.TxType != "收/支" || *m.Amount != "金额(元)" || *m.HappenedAt != "交易时间" ||
		*m.CategoryName != "类别" || *m.Note != "商品说明" || *m.AccountName != "收/付款方式" {
		t.Fatalf("alipay mapping = %+v", m)
	}

	// 上游 test_wechat_columns_via_generic：交易类型不能归到 tx_type 之下，应为 category。
	d = ParseCSVText("交易时间,交易类型,商品,金额(元),收/支\n2024-05-01,商品消费,星巴克,35,支出\n")
	m = d.SuggestedMapping
	if *m.TxType != "收/支" || *m.HappenedAt != "交易时间" || *m.CategoryName != "交易类型" {
		t.Fatalf("wechat mapping = %+v", m)
	}

	// 列只能被占用一次；币种整列匹配；空 header 跳过；大小写不敏感。
	d = ParseCSVText("Account,Amount,Currency,Currency Code,Note,Label,标签\n")
	m = d.SuggestedMapping
	if *m.AccountName != "Account" || *m.Amount != "Amount" || *m.Currency != "Currency" || *m.Note != "Note" || len(m.Tags) != 1 || m.Tags[0] != "Label" {
		t.Fatalf("taken/currency mapping = %+v", m)
	}
	if d.SourceFormat != SourceGeneric {
		t.Fatalf("source = %s", d.SourceFormat)
	}
}

func TestSourceFormatDetectionAndForced(t *testing.T) {
	bee := "Type,Category,Subcategory,Amount,Account,From Account,To Account,Note,Time,Tags,Attachments\n"
	if got := DetectSourceFormat(bee); got != SourceBeecount {
		t.Fatalf("detect = %s", got)
	}
	if got := DetectSourceFormat("类型,金额,时间\n"); got != SourceGeneric {
		t.Fatalf("detect generic = %s", got)
	}
	d := ParseCSVText("类型,金额,时间,分类\n支出,1,2024-05-01,餐饮\n", SourceBeecount)
	if d.SourceFormat != SourceBeecount || d.SuggestedMapping.TxType == nil || *d.SuggestedMapping.TxType != "类型" {
		t.Fatalf("forced beecount = %s %+v", d.SourceFormat, d.SuggestedMapping)
	}
	// detect 只看前 5000 字符：beecount 表头放在 5000 之后不算。
	long := strings.Repeat("x", 6000) + "\n" + bee
	if got := DetectSourceFormat(long); got != SourceGeneric {
		t.Fatalf("detect should sample first 5000 = %s", got)
	}
}

func TestDecodeTextBytesGBKAndBOM(t *testing.T) {
	bomRaw := readTestdata(t, "bom.csv")
	text, err := DecodeTextBytes(bomRaw)
	if err != nil || strings.HasPrefix(text, "\ufeff") || !strings.HasPrefix(text, "类型,金额") {
		t.Fatalf("utf8 bom decode = %q err=%v", text[:min(10, len(text))], err)
	}
	gbkRaw := readTestdata(t, "gbk.csv")
	text, err = DecodeTextBytes(gbkRaw)
	gbkText := strings.ReplaceAll(text, "\r\n", "\n")
	if err != nil || !strings.HasPrefix(gbkText, "类型,金额,时间,分类,备注\n") {
		t.Fatalf("gbk decode = %q err=%v", text, err)
	}
	data := ParseCSVText(text)
	if len(data.Rows) != 2 || data.Rows[0].Cells["分类"] != "餐饮" || data.Rows[1].Cells["备注"] != "5月工资" {
		t.Fatalf("gbk parsed = %+v", data.Rows)
	}
	if _, err := DecodeTextBytes([]byte{0xff, 0xff, 0xff}); !errors.Is(err, ErrDecodeFailed) {
		t.Fatalf("invalid encoding err = %v", err)
	}
}

func TestXLSXFixturesMatchOpenpyxl(t *testing.T) {
	// 上游 test_xlsx_parse 的数据样本。
	sample := readTestdata(t, "sample.xlsx")
	data, err := ParseExcelBytes(sample)
	if err != nil {
		t.Fatal(err)
	}
	if data.SourceFormat != SourceGeneric || len(data.Rows) != 2 {
		t.Fatalf("sample xlsx = %+v", data)
	}
	txs, errs, warns := ApplyMapping(data.Rows, data.SuggestedMapping)
	if len(errs) != 0 || len(warns) != 0 || len(txs) != 2 {
		t.Fatalf("sample xlsx errors=%+v warns=%+v txs=%d", errs, warns, len(txs))
	}
	if txs[0].TxType != "expense" || txs[0].Amount.String() != "35.5" || txs[1].TxType != "income" || txs[1].Amount.String() != "8000" {
		t.Fatalf("sample xlsx txs = %+v", txs)
	}

	// types.xlsx 与 openpyxl.load_workbook(read_only=True, data_only=True) 输出逐格对齐。
	types := readTestdata(t, "types.xlsx")
	rows, err := parseExcelRows(types)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"35", "8000", "4500", "0.1", "1e-05"},
		{"2024-05-01 12:30:00", "2024-05-01 00:00:00", "12:30:00", "True", "False"},
		{"中文", "", "", "", ""},
		{"2:30:00", "2024-05-01 12:30:00.123000", "", "", ""},
	}
	if len(rows) != len(want) {
		t.Fatalf("types rows = %d %#v", len(rows), rows)
	}
	for i := range want {
		if strings.Join(rows[i], "|") != strings.Join(want[i], "|") {
			t.Fatalf("types row %d = %q want %q", i, strings.Join(rows[i], "|"), strings.Join(want[i], "|"))
		}
	}
	// ParseExcelBytes 只取第一张 sheet（第二张 "ignore" 被忽略），第一行当表头。
	data, err = ParseExcelBytes(types)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Rows) != 3 || data.Headers[0] != "35" {
		t.Fatalf("types parsed = headers %v rows %d", data.Headers, len(data.Rows))
	}
}

// buildTestZip 手写最小 xlsx（sharedStrings/样式/多命名空间/稀疏单元格）。
func buildTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestXLSXHandcraftedSharedStringsStylesAndEdges(t *testing.T) {
	files := map[string]string{
		"xl/workbook.xml": `<?xml version="1.0"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<workbookPr date1904="0"/><sheets><sheet name="first" sheetId="1" r:id="rId1"/><sheet name="second" sheetId="2" r:id="rId2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<?xml version="1.0"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="3" uniqueCount="3">
<si><t>共享字符串</t></si>
<si><r><t>富文本</t></r><r><t xml:space="preserve"> 拼接 </t></r><rPh sb="0" eb="1"><t>注音忽略</t></rPh></si>
<si><t>第三</t></si>
</sst>`,
		"xl/styles.xml": `<?xml version="1.0"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
<numFmts count="1"><numFmt numFmtId="164" formatCode="yyyy-mm-dd hh:mm:ss"/></numFmts>
<cellXfs count="3">
<xf numFmtId="0"/><xf numFmtId="164"/><xf numFmtId="21"/>
</cellXfs></styleSheet>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>
<row r="1">
<c r="A1" t="s"><v>0</v></c>
<c r="B1" t="inlineStr"><is><t>内联</t></is></c>
<c r="C1" t="s"><v>1</v></c>
<c r="D1" t="str"><v>公式串</v></c>
<c r="E1" t="b"><v>1</v></c>
<c r="F1" t="b"><v>0</v></c>
<c r="G1" t="e"><v>#DIV/0!</v></c>
<c r="H1"><f>1+1</f><v>2</v></c>
<c r="I1" s="1"><v>45413.5208333333</v></c>
<c r="J1" s="2"><v>0.5208333333</v></c>
</row>
<row r="3">
<c r="B3" t="s"><v>2</v></c>
<c r="C3"><f>1/0</f><v></v></c>
</row>
</sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>不该出现</t></is></c></row></sheetData></worksheet>`,
	}
	rows, err := parseExcelRows(buildTestZip(t, files))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows len = %d: %#v", len(rows), rows)
	}
	// 行1（r=1）；行2 缺失但仍占位 → 全空；行3（r=3）从 B 列开始，minCol=A，maxCol=J。
	if len(rows[0]) != 10 {
		t.Fatalf("row width = %d: %q", len(rows[0]), rows[0])
	}
	if rows[0][0] != "共享字符串" || rows[0][1] != "内联" || rows[0][2] != "富文本 拼接 " || rows[0][3] != "公式串" ||
		rows[0][4] != "True" || rows[0][5] != "False" || rows[0][6] != "#DIV/0!" || rows[0][7] != "2" {
		t.Fatalf("row0 = %q", rows[0])
	}
	if rows[0][8] != "2024-05-01 12:30:00" || rows[0][9] != "12:30:00" {
		t.Fatalf("date/time row0 = %q", rows[0][8:])
	}
	if strings.Join(rows[1], "|") != strings.Repeat("|", 9) {
		t.Fatalf("missing row should be empty cells: %q", rows[1])
	}
	if rows[2][1] != "第三" || rows[2][2] != "" {
		t.Fatalf("row3 = %q", rows[2])
	}

	// 无 sheet 元素 → 空工作簿 → ImportData 空（source generic）。
	emptyFiles := map[string]string{
		"xl/workbook.xml": `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheets/></workbook>`,
	}
	data, err := ParseExcelBytes(buildTestZip(t, emptyFiles))
	if err != nil || data.SourceFormat != SourceGeneric || len(data.Rows) != 0 || len(data.Headers) != 0 {
		t.Fatalf("no sheets = %+v err=%v", data, err)
	}
	// 损坏 zip / 缺 workbook.xml 返回错误（由路由层决定映射 500/400）。
	if _, err := ParseExcelBytes([]byte("PK\x03\x04not-a-zip")); err == nil {
		t.Fatal("bad zip should error")
	}
	if _, err := ParseExcelBytes(buildTestZip(t, map[string]string{"x.txt": "x"})); err == nil {
		t.Fatal("missing workbook should error")
	}
	// date1904 工作簿：serial 0 → 1904-01-01；1.5 → 1904-01-02 12:00:00。
	files1904 := map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><workbookPr date1904="1"/><sheets><sheet name="s" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/styles.xml":              `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><cellXfs count="1"><xf numFmtId="14"/></cellXfs></styleSheet>`,
		"xl/worksheets/sheet1.xml":   `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" s="0"><v>0</v></c><c r="B1" s="0"><v>1.5</v></c></row></sheetData></worksheet>`,
	}
	rows, err = parseExcelRows(buildTestZip(t, files1904))
	if err != nil {
		t.Fatal(err)
	}
	// openpyxl from_excel：0 <= value < 1 恒返回 time（即使单元格格式是日期）。
	if rows[0][0] != "00:00:00" || rows[0][1] != "1904-01-02 12:00:00" {
		t.Fatalf("date1904 rows = %q", rows[0])
	}
}
