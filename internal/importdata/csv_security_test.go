package importdata

import (
	"errors"
	"runtime"
	"strings"
	"testing"
)

func parseCSVMemory(t *testing.T, raw string) (*ImportData, error, uint64) {
	t.Helper()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	data, err := ParseCSVTextChecked(raw)
	runtime.ReadMemStats(&after)
	return data, err, after.TotalAlloc - before.TotalAlloc
}

func TestCSVAcceptsMaxDataRows(t *testing.T) {
	raw := "类型,金额\n" + strings.Repeat("支出,1\n", MaxRowCount)
	data, err := ParseCSVTextChecked(raw)
	if err != nil {
		t.Fatalf("ParseCSVTextChecked: %v", err)
	}
	if len(data.Rows) != MaxRowCount {
		t.Fatalf("rows = %d want %d", len(data.Rows), MaxRowCount)
	}
	if data.Rows[0].RowNumber != 2 || data.Rows[len(data.Rows)-1].RowNumber != MaxRowCount+1 {
		t.Fatalf("row numbers = %d..%d", data.Rows[0].RowNumber, data.Rows[len(data.Rows)-1].RowNumber)
	}
}

func TestCSVRejectsRowsBeyondMaxDuringParse(t *testing.T) {
	raw := "类型,金额\n" + strings.Repeat("支出,1\n", 200_000)
	data, err := ParseCSVTextChecked(raw)
	if !errors.Is(err, ErrCSVTooManyRows) {
		t.Fatalf("err = %v want ErrCSVTooManyRows", err)
	}
	if data == nil || len(data.Rows) != MaxRowCount+1 {
		t.Fatalf("rows = %d want %d", len(data.Rows), MaxRowCount+1)
	}
	if got := data.Rows[len(data.Rows)-1].RowNumber; got != MaxRowCount+2 {
		t.Fatalf("last row number = %d want %d", got, MaxRowCount+2)
	}
}

func TestCSVRowLimitBoundsAllocation(t *testing.T) {
	raw := "类型,金额\n" + strings.Repeat("支出,1\n", 300_000)
	data, err, alloc := parseCSVMemory(t, raw)
	if !errors.Is(err, ErrCSVTooManyRows) {
		t.Fatalf("err = %v want ErrCSVTooManyRows", err)
	}
	if len(data.Rows) != MaxRowCount+1 {
		t.Fatalf("rows = %d want %d", len(data.Rows), MaxRowCount+1)
	}
	if alloc > 96<<20 {
		t.Fatalf("parse allocated %d bytes after row limit; expected bounded construction", alloc)
	}
}

func TestCSVRejectsWideRowBeforeBuildingRow(t *testing.T) {
	raw := strings.Repeat("x,", MaxCSVColumns) + "x\n"
	_, err := ParseCSVTextChecked(raw)
	if !errors.Is(err, ErrCSVTooManyColumns) {
		t.Fatalf("err = %v want ErrCSVTooManyColumns", err)
	}
	limitErr, ok := errors.AsType[*CSVLimitError](err)
	if !ok || limitErr.Kind != CSVLimitColumns || limitErr.Limit != MaxCSVColumns {
		t.Fatalf("limit error = %#v ok=%v", limitErr, ok)
	}

	// A line of commas must hit the column bound after MaxCSVColumns fields,
	// not materialize a million fields.
	commas := strings.Repeat(",", 2_000_000)
	_, err, alloc := parseCSVMemory(t, commas)
	if !errors.Is(err, ErrCSVTooManyColumns) {
		t.Fatalf("comma line err = %v want ErrCSVTooManyColumns", err)
	}
	if alloc > 8<<20 {
		t.Fatalf("comma line allocated %d bytes before hitting column limit", alloc)
	}
}

func TestCSVRejectsOversizedFieldBeforeMaterializing(t *testing.T) {
	cases := map[string]string{
		"unquoted": strings.Repeat("a", MaxCSVFieldBytes+1) + "\n",
		"quoted":   `"` + strings.Repeat("a", MaxCSVFieldBytes+1) + `"` + "\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err, alloc := parseCSVMemory(t, raw)
			if !errors.Is(err, ErrCSVFieldTooLarge) {
				t.Fatalf("err = %v want ErrCSVFieldTooLarge", err)
			}
			limitErr, ok := errors.AsType[*CSVLimitError](err)
			if !ok || limitErr.Kind != CSVLimitFieldBytes || limitErr.Limit != MaxCSVFieldBytes {
				t.Fatalf("limit error = %#v ok=%v", limitErr, ok)
			}
			if alloc > 8<<20 {
				t.Fatalf("oversized field allocated %d bytes before rejection", alloc)
			}
		})
	}
}

func TestCSVRejectsOversizedRowBeforeMaterializing(t *testing.T) {
	field := strings.Repeat("b", MaxCSVFieldBytes)
	raw := strings.Repeat(field+",", 20) + "\n"
	_, err, alloc := parseCSVMemory(t, raw)
	if !errors.Is(err, ErrCSVRecordTooLarge) {
		t.Fatalf("err = %v want ErrCSVRecordTooLarge", err)
	}
	limitErr, ok := errors.AsType[*CSVLimitError](err)
	if !ok || limitErr.Kind != CSVLimitRowBytes || limitErr.Limit != MaxCSVRecordBytes {
		t.Fatalf("limit error = %#v ok=%v", limitErr, ok)
	}
	if alloc > 16<<20 {
		t.Fatalf("oversized row allocated %d bytes before rejection", alloc)
	}
}

func TestCSVRejectsUnterminatedQuoteAtLimit(t *testing.T) {
	raw := `"` + strings.Repeat("line\n", MaxCSVFieldBytes/5+100)
	_, err, alloc := parseCSVMemory(t, raw)
	if !errors.Is(err, ErrCSVFieldTooLarge) {
		t.Fatalf("err = %v want ErrCSVFieldTooLarge", err)
	}
	if alloc > 8<<20 {
		t.Fatalf("unterminated quote allocated %d bytes before rejection", alloc)
	}
}

func TestCSVRejectsTotalCellsDuringParse(t *testing.T) {
	row := strings.Repeat(",", MaxCSVColumns-1) + "\n"
	raw := strings.Repeat(row, MaxCSVCells/MaxCSVColumns+2)
	_, err := ParseCSVTextChecked(raw)
	if !errors.Is(err, ErrCSVTooManyCells) {
		t.Fatalf("err = %v want ErrCSVTooManyCells", err)
	}
	limitErr, ok := errors.AsType[*CSVLimitError](err)
	if !ok || limitErr.Kind != CSVLimitCells || limitErr.Limit != MaxCSVCells {
		t.Fatalf("limit error = %#v ok=%v", limitErr, ok)
	}
}

func TestCSVByteParserPreservesCRLFQuotesAndTrailingDelimiter(t *testing.T) {
	raw := "a,b\r\n\"x\r\ny\",\"q\"\"z\"\r\n1,2,\r\n"
	data, err := ParseCSVTextChecked(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Headers) != 2 || data.Headers[0] != "a" || data.Headers[1] != "b" {
		t.Fatalf("headers = %v", data.Headers)
	}
	if len(data.Rows) != 2 {
		t.Fatalf("rows = %+v", data.Rows)
	}
	if data.Rows[0].RowNumber != 2 || data.Rows[0].Cells["a"] != "x\ny" || data.Rows[0].Cells["b"] != `q"z` {
		t.Fatalf("row0 = %+v", data.Rows[0])
	}
	if data.Rows[1].RowNumber != 3 || data.Rows[1].Cells["a"] != "1" || data.Rows[1].Cells["b"] != "2" ||
		data.Rows[1].RawLine != "1,2," {
		t.Fatalf("row1 = %+v", data.Rows[1])
	}
	if len(data.ParseWarnings) != 1 || data.ParseWarnings[0].Message != "got 3 columns, header has 2" {
		t.Fatalf("warnings = %+v", data.ParseWarnings)
	}
}

func TestParseCSVTextLegacyEntryStaysBounded(t *testing.T) {
	wide := strings.Repeat("x,", MaxCSVColumns) + "x\n"
	if data := ParseCSVText(wide); data == nil || len(data.Rows) != 0 {
		t.Fatalf("legacy ParseCSVText wide row = %+v", data)
	}
	rows := "a,b\n" + strings.Repeat("1,2\n", 60_000)
	data := ParseCSVText(rows)
	if data == nil || len(data.Rows) != MaxRowCount+1 {
		t.Fatalf("legacy ParseCSVText rows = %d want %d", len(data.Rows), MaxRowCount+1)
	}
}
