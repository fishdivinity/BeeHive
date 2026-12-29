package importdata

import (
	"archive/zip"
	"bytes"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func minimalXLSXFiles(sheetXML string) map[string]string {
	return map[string]string{
		"xl/workbook.xml": `<?xml version="1.0"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="first" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml": sheetXML,
	}
}

func xlsxSheet(rows string) string {
	return `<?xml version="1.0"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` + rows + `</sheetData></worksheet>`
}

func excelColumnName(index int) string {
	name := ""
	for n := index + 1; n > 0; n = (n - 1) / 26 {
		name = string(rune('A'+(n-1)%26)) + name
	}
	return name
}

func buildZipWithSizedEntries(t *testing.T, files map[string]string, sizes map[string]int64) []byte {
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
	chunk := make([]byte, 1<<20)
	for name, size := range sizes {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		for remaining := size; remaining > 0; {
			n := int64(len(chunk))
			if remaining < n {
				n = remaining
			}
			if _, err := w.Write(chunk[:n]); err != nil {
				t.Fatal(err)
			}
			remaining -= n
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type bigZipEntry struct {
	prefix   string
	fill     byte
	fillSize int64
	suffix   string
}

func buildZipWithBigEntries(t *testing.T, files map[string]string, big map[string]bigZipEntry) []byte {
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
	chunk := make([]byte, 1<<20)
	for name, entry := range big {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry.prefix)); err != nil {
			t.Fatal(err)
		}
		for i := range chunk {
			chunk[i] = entry.fill
		}
		for remaining := entry.fillSize; remaining > 0; {
			n := int64(len(chunk))
			if remaining < n {
				n = remaining
			}
			if _, err := w.Write(chunk[:n]); err != nil {
				t.Fatal(err)
			}
			remaining -= n
		}
		if _, err := w.Write([]byte(entry.suffix)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestXLSXRejectsHugeSparseCoordinates(t *testing.T) {
	// A single far-away cell must be rejected during parsing, before any dense
	// sheet materialization. A1 + XFD1048576 would otherwise describe
	// 16384 x 1048576 cells.
	sheet := xlsxSheet(`<row r="1"><c r="A1" t="inlineStr"><is><t>header</t></is></c></row>` +
		`<row r="1048576"><c r="XFD1048576" t="inlineStr"><is><t>far</t></is></c></row>`)
	if _, err := ParseExcelBytes(buildZipWithSizedEntries(t, minimalXLSXFiles(sheet), nil)); err == nil {
		t.Fatal("sparse coordinate beyond sheet bounds should be rejected")
	}

	rowOver := "A" + strconv.Itoa(MaxXLSXRows+1)
	sheet = xlsxSheet(`<row r="1"><c r="` + rowOver + `" t="inlineStr"><is><t>x</t></is></c></row>`)
	if _, err := ParseExcelBytes(buildZipWithSizedEntries(t, minimalXLSXFiles(sheet), nil)); err == nil {
		t.Fatalf("row %d beyond %d should be rejected", MaxXLSXRows+1, MaxXLSXRows)
	}

	colOver := excelColumnName(MaxXLSXColumns+1) + "1"
	sheet = xlsxSheet(`<row r="1"><c r="` + colOver + `" t="inlineStr"><is><t>x</t></is></c></row>`)
	if _, err := ParseExcelBytes(buildZipWithSizedEntries(t, minimalXLSXFiles(sheet), nil)); err == nil {
		t.Fatalf("column %d beyond %d should be rejected", MaxXLSXColumns+1, MaxXLSXColumns)
	}
}

func TestXLSXRejectsDenseSheetOverCellBudget(t *testing.T) {
	// Both coordinates are individually valid, but spanning them would
	// materialize more cells than the sheet budget allows.
	overRow := MaxXLSXCells/MaxXLSXColumns + 2
	farCol := excelColumnName(MaxXLSXColumns - 1)
	rows := `<row r="1"><c r="A1"><v>1</v></c></row>` +
		`<row r="` + strconv.Itoa(overRow) + `"><c r="` + farCol + strconv.Itoa(overRow) + `"><v>2</v></c></row>`
	if _, err := ParseExcelBytes(buildZipWithSizedEntries(t, minimalXLSXFiles(xlsxSheet(rows)), nil)); err == nil {
		t.Fatalf("dense span %d x %d exceeds the %d cell budget", overRow, MaxXLSXColumns, MaxXLSXCells)
	}
}

func TestXLSXRejectsOversizedEntryBeforeReading(t *testing.T) {
	// A valid sheet with one huge inline string: without the entry bound the
	// parser would materialize the whole value.
	payload := buildZipWithBigEntries(t, minimalXLSXFiles(""), map[string]bigZipEntry{
		"xl/worksheets/sheet1.xml": {
			prefix:   `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>`,
			fill:     'a',
			fillSize: MaxXLSXEntryBytes + 1<<20,
			suffix:   `</t></is></c></row></sheetData></worksheet>`,
		},
	})
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ParseExcelBytes(payload)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("entry larger than the decompression limit should be rejected")
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 16<<20 {
		t.Fatalf("rejecting an oversized entry allocated %d bytes; expected to stop before decompression", delta)
	}
}

func TestXLSXRejectsTotalExpansionBeforeReading(t *testing.T) {
	// Three individually valid entries under the per-entry bound, but together
	// above the total bound (45 MiB each, 128 MiB total).
	const perEntry = 45 << 20
	if perEntry >= MaxXLSXEntryBytes || 3*perEntry <= MaxXLSXTotalBytes {
		t.Fatal("test fixture sizes must respect the per-entry bound and exceed the total bound")
	}
	payload := buildZipWithBigEntries(t, minimalXLSXFiles(""), map[string]bigZipEntry{
		"xl/sharedStrings.xml": {
			prefix:   `<?xml version="1.0"?><sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`,
			fill:     ' ',
			fillSize: perEntry,
			suffix:   `<si><t>shared</t></si></sst>`,
		},
		"xl/styles.xml": {
			prefix:   `<?xml version="1.0"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`,
			fill:     ' ',
			fillSize: perEntry,
			suffix:   `<cellXfs count="0"></cellXfs></styleSheet>`,
		},
		"xl/worksheets/sheet1.xml": {
			prefix:   `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">`,
			fill:     ' ',
			fillSize: perEntry,
			suffix:   `<sheetData><row r="1"><c r="A1" t="s"><v>0</v></c></row></sheetData></worksheet>`,
		},
	})
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ParseExcelBytes(payload)
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Fatal("declared expanded size over the total limit should be rejected")
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 16<<20 {
		t.Fatalf("rejecting an oversized archive allocated %d bytes; expected to stop before decompression", delta)
	}
}

func TestXLSXStillParsesNormalWorkbookAfterLimits(t *testing.T) {
	sheet := xlsxSheet(`<row r="1"><c r="A1" t="inlineStr"><is><t>类型</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c></row>` +
		`<row r="2"><c r="A2" t="inlineStr"><is><t>支出</t></is></c><c r="B2"><v>12.50</v></c></row>`)
	data, err := ParseExcelBytes(buildZipWithSizedEntries(t, minimalXLSXFiles(sheet), nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Rows) != 1 || data.Rows[0].Cells["金额"] != "12.5" {
		t.Fatalf("parsed rows = %+v", data.Rows)
	}
	if strings.Contains(data.Rows[0].Cells["金额"], "e") {
		t.Fatalf("amount cell unexpectedly reformatted: %q", data.Rows[0].Cells["金额"])
	}
}
