package importdata

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// XLSX 解析硬上限：解压按条目与总量计，表格按坐标、行列跨度与单元格数计。
// 所有上限都在 materialize 之前生效，HTTP 与 MCP 共用 ParseExcelBytes。
const (
	MaxXLSXEntryBytes    = 64 << 20
	MaxXLSXTotalBytes    = 128 << 20
	MaxXLSXRows          = MaxRowCount + 2
	MaxXLSXColumns       = 256
	MaxXLSXCells         = 1_000_000
	maxXLSXSharedStrings = MaxXLSXCells
)

var errXLSXLimit = errors.New("xlsx: resource limit exceeded")

// xlsxByteBudget 记录所有已读条目的实际解压字节；zip 头声明的大小只用于提前拒绝，
// 不能替代这里的累计（声明值可被伪造）。
type xlsxByteBudget struct {
	remaining int64
}

// xlsxEntryReader 对单个解压流同时施加条目上限与总预算上限。
// 恰好达到上限时再探测 1 字节，以此区分合法边界与超限。
type xlsxEntryReader struct {
	r          io.Reader
	closer     io.Closer
	budget     *xlsxByteBudget
	entryLimit int64
	entryRead  int64
}

func (x *xlsxEntryReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if x.entryRead >= x.entryLimit {
		return x.probe(fmt.Errorf("%w: entry exceeds %d decompressed bytes", errXLSXLimit, MaxXLSXEntryBytes))
	}
	if x.budget.remaining <= 0 {
		return x.probe(fmt.Errorf("%w: total decompressed bytes exceed %d", errXLSXLimit, MaxXLSXTotalBytes))
	}
	maxRead := int64(len(p))
	if left := x.entryLimit - x.entryRead; left < maxRead {
		maxRead = left
	}
	if x.budget.remaining < maxRead {
		maxRead = x.budget.remaining
	}
	n, err := x.r.Read(p[:int(maxRead)])
	x.entryRead += int64(n)
	x.budget.remaining -= int64(n)
	return n, err
}

func (x *xlsxEntryReader) probe(limitErr error) (int, error) {
	var one [1]byte
	for range 100 {
		n, err := x.r.Read(one[:])
		if n > 0 {
			return 0, limitErr
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, io.ErrNoProgress
}

func (x *xlsxEntryReader) Close() error { return x.closer.Close() }

func checkXLSXDeclaredSizes(zr *zip.Reader) error {
	var total uint64
	for _, f := range zr.File {
		if f.UncompressedSize64 > uint64(MaxXLSXEntryBytes) {
			return fmt.Errorf("%w: entry %q declares %d decompressed bytes (limit %d)", errXLSXLimit, f.Name, f.UncompressedSize64, MaxXLSXEntryBytes)
		}
		if f.UncompressedSize64 > uint64(MaxXLSXTotalBytes)-total {
			return fmt.Errorf("%w: entries declare more than %d decompressed bytes", errXLSXLimit, MaxXLSXTotalBytes)
		}
		total += f.UncompressedSize64
	}
	return nil
}

func readXLSXEntry(files map[string]*zip.File, budget *xlsxByteBudget, name string, parse func(io.Reader) error) (bool, error) {
	f, ok := files[path.Clean(name)]
	if !ok {
		return false, nil
	}
	rc, err := f.Open()
	if err != nil {
		return true, err
	}
	lr := &xlsxEntryReader{r: rc, closer: rc, budget: budget, entryLimit: MaxXLSXEntryBytes}
	perr := parse(lr)
	cerr := lr.Close()
	if perr != nil {
		return true, perr
	}
	return true, cerr
}

// ParseExcelBytes 对齐 parser.parse_excel_bytes（openpyxl read_only=data_only=True，
// 只读第一张 sheet）。空工作簿（无 sheet）返回空 ImportData；损坏 zip / XML 返回错误。
func ParseExcelBytes(payload []byte, forcedSource ...string) (*ImportData, error) {
	forced := ""
	if len(forcedSource) > 0 {
		forced = forcedSource[0]
	}
	rows2d, err := parseExcelRows(payload)
	if err != nil {
		return nil, err
	}
	return buildImportData(rows2d, forced), nil
}

// parseExcelRows 读取 .xlsx 第一张 sheet 的显示值矩阵（对齐 openpyxl read_only data_only）。
func parseExcelRows(payload []byte) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return nil, fmt.Errorf("xlsx: open zip: %w", err)
	}
	if err := checkXLSXDeclaredSizes(zr); err != nil {
		return nil, err
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))] = f
	}
	budget := &xlsxByteBudget{remaining: MaxXLSXTotalBytes}

	var sheets []workbookSheet
	var date1904 bool
	ok, err := readXLSXEntry(files, budget, "xl/workbook.xml", func(r io.Reader) error {
		var perr error
		sheets, date1904, perr = parseWorkbookXML(r)
		return perr
	})
	if err != nil {
		return nil, fmt.Errorf("xlsx: read workbook: %w", err)
	}
	if !ok {
		return nil, errors.New("xlsx: missing xl/workbook.xml")
	}
	if len(sheets) == 0 {
		return [][]string{}, nil
	}
	first := sheets[0]
	var rels []relationship
	ok, err = readXLSXEntry(files, budget, "xl/_rels/workbook.xml.rels", func(r io.Reader) error {
		var perr error
		rels, perr = parseRelsXML(r)
		return perr
	})
	if err != nil {
		return nil, fmt.Errorf("xlsx: read workbook rels: %w", err)
	}
	target := ""
	if ok {
		for _, rel := range rels {
			if rel.ID == first.RID {
				target = rel.Target
				break
			}
		}
	}
	if target == "" {
		return nil, fmt.Errorf("xlsx: sheet %q relationship not found", first.Name)
	}
	sheetPath := resolveWorkbookTarget(target)

	var sharedStrings []string
	_, err = readXLSXEntry(files, budget, "xl/sharedStrings.xml", func(r io.Reader) error {
		var perr error
		sharedStrings, perr = parseSharedStrings(r)
		return perr
	})
	if err != nil {
		return nil, fmt.Errorf("xlsx: read shared strings: %w", err)
	}
	var styleKinds []cellStyleKind
	hasStyles, err := readXLSXEntry(files, budget, "xl/styles.xml", func(r io.Reader) error {
		var perr error
		styleKinds, perr = parseStylesXML(r)
		return perr
	})
	if err != nil {
		return nil, fmt.Errorf("xlsx: read styles: %w", err)
	}
	if !hasStyles {
		styleKinds = nil
	}

	rows2d := [][]string{}
	ok, err = readXLSXEntry(files, budget, sheetPath, func(r io.Reader) error {
		var perr error
		rows2d, perr = parseWorksheetXML(r, sharedStrings, styleKinds, date1904)
		return perr
	})
	if err != nil {
		return nil, fmt.Errorf("xlsx: read sheet: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("xlsx: missing sheet %s", sheetPath)
	}
	return rows2d, nil
}

func resolveWorkbookTarget(target string) string {
	target = strings.ReplaceAll(target, "\\", "/")
	if after, ok := strings.CutPrefix(target, "/"); ok {
		return path.Clean(after)
	}
	return path.Clean(path.Join("xl", target))
}

type workbookSheet struct {
	Name string
	RID  string
}

func parseWorkbookXML(r io.Reader) ([]workbookSheet, bool, error) {
	dec := xml.NewDecoder(r)
	var sheets []workbookSheet
	date1904 := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "workbookPr":
			for _, a := range se.Attr {
				if a.Name.Local == "date1904" {
					v := strings.ToLower(strings.TrimSpace(a.Value))
					date1904 = v == "1" || v == "true"
				}
			}
		case "sheet":
			sheet := workbookSheet{}
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "name":
					sheet.Name = a.Value
				case "id":
					sheet.RID = a.Value
				}
			}
			sheets = append(sheets, sheet)
			if err := dec.Skip(); err != nil {
				return nil, false, err
			}
		}
	}
	return sheets, date1904, nil
}

type relationship struct {
	ID     string
	Target string
}

func parseRelsXML(r io.Reader) ([]relationship, error) {
	dec := xml.NewDecoder(r)
	var rels []relationship
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "Relationship" {
			continue
		}
		var rel relationship
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "Id":
				rel.ID = a.Value
			case "Target":
				rel.Target = a.Value
			}
		}
		rels = append(rels, rel)
		if err := dec.Skip(); err != nil {
			return nil, err
		}
	}
	return rels, nil
}

// 收集 <si>/<is> 下所有 <t> 文本，忽略 rPh（注音）里的 t。
func collectRichText(r io.Reader, rootLocal string, limit int) ([]string, error) {
	dec := xml.NewDecoder(r)
	var out []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local != rootLocal {
			continue
		}
		if limit > 0 && len(out) >= limit {
			return nil, fmt.Errorf("%w: shared strings exceed %d", errXLSXLimit, limit)
		}
		text, err := collectTextInside(dec, se)
		if err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, nil
}

// collectTextInside 从已消费的 start 元素内部收集 t 文本（跳过 rPh 子树）。
func collectTextInside(dec *xml.Decoder, start xml.StartElement) (string, error) {
	var b strings.Builder
	skipDepth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch t.Name.Local {
			case "rPh":
				skipDepth = 1
			case "t":
				var text string
				if err := dec.DecodeElement(&text, &t); err != nil {
					return "", err
				}
				b.WriteString(text)
			}
		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			if t.Name.Local == start.Name.Local {
				return b.String(), nil
			}
		}
	}
}

func parseSharedStrings(r io.Reader) ([]string, error) {
	return collectRichText(r, "si", maxXLSXSharedStrings)
}

type cellStyleKind int

const (
	styleNumber cellStyleKind = iota
	styleDateTime
	styleTime
	styleTimeDelta
)

type numFmt struct {
	id   int
	code string
}

func parseStylesXML(r io.Reader) ([]cellStyleKind, error) {
	custom := map[int]string{}
	dec := xml.NewDecoder(r)
	var xfNumFmtIDs []int
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "numFmt":
			id := -1
			code := ""
			for _, a := range se.Attr {
				switch a.Name.Local {
				case "numFmtId":
					id, _ = strconv.Atoi(a.Value)
				case "formatCode":
					code = a.Value
				}
			}
			if id >= 0 {
				custom[id] = code
			}
			if err := dec.Skip(); err != nil {
				return nil, err
			}
		case "cellXfs":
			if err := parseCellXfsXML(dec, &xfNumFmtIDs); err != nil {
				return nil, err
			}
		}
	}
	kinds := make([]cellStyleKind, len(xfNumFmtIDs))
	for i, id := range xfNumFmtIDs {
		code := custom[id]
		kinds[i] = classifyNumberFormat(id, code)
	}
	return kinds, nil
}

// parseCellXfsXML 只处理 cellXfs 下的 xf（忽略 cellStyleXfs）。
func parseCellXfsXML(dec *xml.Decoder, out *[]int) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "xf" {
				numID := 0
				for _, a := range t.Attr {
					if a.Name.Local == "numFmtId" {
						numID, _ = strconv.Atoi(a.Value)
					}
				}
				*out = append(*out, numID)
			}
			if err := dec.Skip(); err != nil {
				return err
			}
		case xml.EndElement:
			if t.Name.Local == "cellXfs" {
				return nil
			}
		}
	}
}

var builtinTimeIDs = map[int]bool{18: true, 19: true, 20: true, 21: true, 45: true, 47: true}
var builtinDateIDs = map[int]bool{14: true, 15: true, 16: true, 17: true, 22: true, 27: true, 28: true, 29: true, 30: true, 31: true, 32: true, 33: true, 34: true, 35: true, 36: true, 50: true, 51: true, 52: true, 53: true, 54: true, 55: true, 56: true, 57: true, 58: true}
var builtinTimeDeltaIDs = map[int]bool{46: true}

func classifyNumberFormat(id int, code string) cellStyleKind {
	if builtinTimeDeltaIDs[id] {
		return styleTimeDelta
	}
	if builtinTimeIDs[id] {
		return styleTime
	}
	if builtinDateIDs[id] {
		return styleDateTime
	}
	if code == "" {
		return styleNumber
	}
	first, _, _ := strings.Cut(code, ";")
	// 去掉引号字面量、转义字符、下划线/填充占位、方括号条件/颜色、货币 [$...]。
	cleaned := stripNumberFormatNoise(first)
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "[h") || strings.Contains(lower, "[m") || strings.Contains(lower, "[s") {
		return styleTimeDelta
	}
	hasDate := strings.ContainsAny(lower, "yd") || strings.Contains(lower, "mmm")
	hasTime := strings.ContainsAny(lower, "hs") || strings.Contains(lower, "am/pm") || strings.Contains(lower, "a/p")
	if hasDate && hasTime {
		return styleDateTime
	}
	if hasDate {
		return styleDateTime
	}
	if hasTime {
		return styleTime
	}
	if strings.Contains(lower, "m") && strings.Contains(lower, ":") {
		return styleTime
	}
	return styleNumber
}

func stripNumberFormatNoise(code string) string {
	var b strings.Builder
	rs := []rune(code)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '"':
			i++
			for i < len(rs) && rs[i] != '"' {
				i++
			}
		case '\\':
			i++
		case '_', '*':
			i++
		case '[':
			// 保留 [h]/[m]/[s]，其余方括号（颜色/条件/货币）丢弃。
			j := i + 1
			for j < len(rs) && rs[j] != ']' {
				j++
			}
			content := strings.ToLower(string(rs[i+1 : j]))
			if strings.HasPrefix(content, "h") || strings.HasPrefix(content, "m") || strings.HasPrefix(content, "s") || content == "$-409" {
				// 货币格式丢弃；[h] 等保留给上层检测。
				if content == "$-409" {
					// currency
				} else {
					b.WriteString("[" + content + "]")
				}
			}
			i = j
		default:
			b.WriteRune(rs[i])
		}
	}
	return b.String()
}

func colLettersToIndex(letters string) int {
	idx := 0
	for _, r := range letters {
		if r >= 'a' && r <= 'z' {
			r = r - 'a' + 'A'
		}
		if r < 'A' || r > 'Z' {
			continue
		}
		idx = idx*26 + int(r-'A'+1)
	}
	return idx - 1
}

func parseCellRef(ref string) (row, col int, ok bool) {
	i := 0
	for i < len(ref) && ((ref[i] >= 'A' && ref[i] <= 'Z') || (ref[i] >= 'a' && ref[i] <= 'z')) {
		i++
	}
	// XLSX 列名最多 3 个字母（XFD），行号最多 7 位（1048576）；更长的引用直接视为非法，
	// 避免超长字母串在 colLettersToIndex 中整数溢出或拖慢解析。
	if i == 0 || i == len(ref) || i > 4 {
		return 0, 0, false
	}
	digits := ref[i:]
	if len(digits) > 7 {
		return 0, 0, false
	}
	for j := 0; j < len(digits); j++ {
		if digits[j] < '0' || digits[j] > '9' {
			return 0, 0, false
		}
	}
	col = colLettersToIndex(ref[:i])
	rowNum, err := strconv.Atoi(digits)
	if err != nil {
		return 0, 0, false
	}
	return rowNum - 1, col, true
}

type worksheetCell struct {
	R  string          `xml:"r,attr"`
	T  string          `xml:"t,attr"`
	S  *int            `xml:"s,attr"`
	V  *string         `xml:"v"`
	IS *xlsxInlineText `xml:"is"`
}

type xlsxInlineText struct {
	Text string
}

func (x *xlsxInlineText) UnmarshalXML(dec *xml.Decoder, start xml.StartElement) error {
	text, err := collectTextInside(dec, start)
	if err != nil {
		return err
	}
	x.Text = text
	return nil
}

func parseWorksheetXML(r io.Reader, sharedStrings []string, styles []cellStyleKind, date1904 bool) ([][]string, error) {
	dec := xml.NewDecoder(r)
	cellsByRow := map[int]map[int]string{}
	maxColByRow := map[int]int{}
	minRow, maxRow := math.MaxInt, -1
	minCol, maxCol := math.MaxInt, -1
	currentRow := -1
	inSheetData := false
	cellCount := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "sheetData":
				inSheetData = true
			case "row":
				if !inSheetData {
					continue
				}
				currentRow++
				for _, a := range t.Attr {
					if a.Name.Local == "r" {
						if n, err := strconv.Atoi(a.Value); err == nil {
							currentRow = n - 1
						}
					}
				}
				if currentRow >= MaxXLSXRows {
					return nil, fmt.Errorf("%w: row %d exceeds %d", errXLSXLimit, currentRow+1, MaxXLSXRows)
				}
			case "c":
				if !inSheetData {
					continue
				}
				var cell worksheetCell
				if err := dec.DecodeElement(&cell, &t); err != nil {
					return nil, err
				}
				row, col := currentRow, -1
				if cell.R != "" {
					if r, c, ok := parseCellRef(cell.R); ok {
						row, col = r, c
					}
				}
				if col < 0 {
					// 无 r 属性：按上一列+1（用行内已出现最大列近似）。
					col = 0
					if prev, ok := maxColByRow[row]; ok {
						col = prev + 1
					}
				}
				if row < 0 {
					row = 0
				}
				if row >= MaxXLSXRows {
					return nil, fmt.Errorf("%w: row %d exceeds %d", errXLSXLimit, row+1, MaxXLSXRows)
				}
				if col >= MaxXLSXColumns {
					return nil, fmt.Errorf("%w: column %d exceeds %d", errXLSXLimit, col+1, MaxXLSXColumns)
				}
				cellCount++
				if cellCount > MaxXLSXCells {
					return nil, fmt.Errorf("%w: more than %d cells", errXLSXLimit, MaxXLSXCells)
				}
				nextMinRow, nextMaxRow := minRow, maxRow
				if row < nextMinRow {
					nextMinRow = row
				}
				if row > nextMaxRow {
					nextMaxRow = row
				}
				nextMinCol, nextMaxCol := minCol, maxCol
				if col < nextMinCol {
					nextMinCol = col
				}
				if col > nextMaxCol {
					nextMaxCol = col
				}
				if (nextMaxRow-nextMinRow+1)*(nextMaxCol-nextMinCol+1) > MaxXLSXCells {
					return nil, fmt.Errorf("%w: sheet span exceeds %d cells", errXLSXLimit, MaxXLSXCells)
				}
				value, err := xlsxCellValue(cell, sharedStrings, styles, date1904)
				if err != nil {
					return nil, err
				}
				if cellsByRow[row] == nil {
					cellsByRow[row] = map[int]string{}
				}
				cellsByRow[row][col] = value
				if prev, ok := maxColByRow[row]; !ok || col > prev {
					maxColByRow[row] = col
				}
				minRow, maxRow, minCol, maxCol = nextMinRow, nextMaxRow, nextMinCol, nextMaxCol
			}
		case xml.EndElement:
			if t.Name.Local == "sheetData" {
				inSheetData = false
			}
		}
	}
	if maxRow < 0 || maxCol < 0 {
		return [][]string{}, nil
	}
	rows := make([][]string, 0, maxRow-minRow+1)
	width := maxCol - minCol + 1
	for r := minRow; r <= maxRow; r++ {
		row := make([]string, width)
		for c, val := range cellsByRow[r] {
			row[c-minCol] = val
		}
		rows = append(rows, row)
		delete(cellsByRow, r)
	}
	return rows, nil
}

func xlsxCellValue(cell worksheetCell, sharedStrings []string, styles []cellStyleKind, date1904 bool) (string, error) {
	rawV := ""
	hasV := false
	if cell.V != nil {
		rawV = *cell.V
		hasV = true
	}
	styleKind := styleNumber
	if cell.S != nil && *cell.S >= 0 && *cell.S < len(styles) {
		styleKind = styles[*cell.S]
	}
	switch cell.T {
	case "inlineStr":
		if cell.IS == nil {
			return "", nil
		}
		return cell.IS.Text, nil
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(rawV))
		if err != nil || idx < 0 || idx >= len(sharedStrings) {
			return "", fmt.Errorf("invalid shared string index %q", rawV)
		}
		return sharedStrings[idx], nil
	case "b":
		switch strings.TrimSpace(rawV) {
		case "1":
			return "True", nil
		case "0":
			return "False", nil
		default:
			if !hasV || rawV == "" {
				return "", nil
			}
			return "", fmt.Errorf("invalid boolean cell value %q", rawV)
		}
	case "str", "e":
		return rawV, nil
	case "d":
		return formatISODateCell(rawV), nil
	}
	if !hasV || strings.TrimSpace(rawV) == "" {
		return "", nil
	}
	return formatXLSXNumber(rawV, styleKind, date1904)
}

func formatISODateCell(raw string) string {
	s := strings.TrimSpace(raw)
	// ISO 8601 文本日期；openpyxl 转成 datetime/date，str() 形态通常是 "YYYY-MM-DD HH:MM:SS"。
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return pythonDateTimeString(t)
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return pythonDateTimeString(t)
	}
	if _, err := time.Parse("2006-01-02", s); err == nil {
		return s + " 00:00:00"
	}
	return s
}

func formatXLSXNumber(raw string, kind cellStyleKind, date1904 bool) (string, error) {
	if kind != styleNumber {
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return "", fmt.Errorf("invalid numeric cell %q: %w", raw, err)
		}
		switch kind {
		case styleTimeDelta:
			return formatExcelTimeDelta(f), nil
		case styleTime:
			loc := formatExcelDateTimeParts(f, date1904)
			return loc.timeString(), nil
		default:
			loc := formatExcelDateTimeParts(f, date1904)
			if loc.isTime {
				return loc.timeString(), nil
			}
			return loc.datetimeString(), nil
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !strings.ContainsAny(trimmed, ".eE") {
		// 整数字面量：openpyxl 读成 Python int，str(int) 规范化前导零且不限位宽。
		if n, ok := new(big.Int).SetString(trimmed, 10); ok {
			return n.String(), nil
		}
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return "", fmt.Errorf("invalid numeric cell %q: %w", raw, err)
	}
	// 对齐 parser._format_number(float)：整数值去 .0，其余 f"{v}"。
	if !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return strconv.FormatInt(int64(f), 10), nil
	}
	return pythonFloatString(f), nil
}

type excelDateTime struct {
	isTime bool
	year   int
	month  int
	day    int
	hour   int
	minute int
	second int
	micro  int
}

func (e excelDateTime) timeString() string {
	base := fmt.Sprintf("%02d:%02d:%02d", e.hour, e.minute, e.second)
	if e.micro != 0 {
		base += fmt.Sprintf(".%06d", e.micro)
	}
	return base
}

func (e excelDateTime) datetimeString() string {
	base := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", e.year, e.month, e.day, e.hour, e.minute, e.second)
	if e.micro != 0 {
		base += fmt.Sprintf(".%06d", e.micro)
	}
	return base
}

func formatExcelDateTimeParts(value float64, date1904 bool) excelDateTime {
	// 对齐 openpyxl.utils.datetime.from_excel：
	// day, fraction = divmod(value, 1)
	// diff = timedelta(milliseconds=round(fraction * 86400 * 1000))
	// if 0 <= value < 1 and diff.days == 0: return time
	// if 0 < value < 60 and epoch == WINDOWS_EPOCH: day += 1
	// return epoch + timedelta(days=day) + diff
	day := math.Floor(value)
	fraction := value - day
	ms := math.Round(fraction * 86400 * 1000)
	if 0 <= value && value < 1 && ms < 86400*1000 {
		return millisecondsToTime(ms, true)
	}
	if 0 < value && value < 60 && !date1904 {
		day++
	}
	// epoch + days + ms
	epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	if date1904 {
		epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	t := epoch.Add(time.Duration(int64(day))*24*time.Hour + time.Duration(int64(ms))*time.Millisecond)
	return excelDateTime{
		isTime: false,
		year:   t.Year(),
		month:  int(t.Month()),
		day:    t.Day(),
		hour:   t.Hour(),
		minute: t.Minute(),
		second: t.Second(),
		micro:  t.Nanosecond() / 1000,
	}
}

func millisecondsToTime(ms float64, isTime bool) excelDateTime {
	totalMicro := int64(math.Round(ms * 1000))
	secs := totalMicro / 1_000_000
	micro := int(totalMicro % 1_000_000)
	return excelDateTime{
		isTime: isTime,
		hour:   int(secs / 3600 % 24),
		minute: int(secs / 60 % 60),
		second: int(secs % 60),
		micro:  micro,
	}
}

func formatExcelTimeDelta(value float64) string {
	// timedelta(days=value) 以微秒取整。
	totalMicro := int64(math.Round(value * 86400 * 1_000_000))
	if totalMicro < 0 {
		// Python timedelta 负数 str 形态：-1 day, 23:59:...（对齐常见场景即可）
		neg := -totalMicro
		days := neg / (86400 * 1_000_000)
		rem := neg % (86400 * 1_000_000)
		secs := rem / 1_000_000
		micro := rem % 1_000_000
		base := fmt.Sprintf("%d:%02d:%02d", secs/3600, (secs/60)%60, secs%60)
		if micro != 0 {
			base += fmt.Sprintf(".%06d", micro)
		}
		if days > 0 {
			return fmt.Sprintf("-%d day, %s", days, base)
		}
		return "-" + base
	}
	days := totalMicro / (86400 * 1_000_000)
	rem := totalMicro % (86400 * 1_000_000)
	secs := rem / 1_000_000
	micro := rem % 1_000_000
	if micro != 0 {
		// openpyxl 四舍五入到毫秒，保留 3 位 000（Python timedelta str 会显示 6 位）
		// 这里保持微秒精度输出。
	}
	base := fmt.Sprintf("%d:%02d:%02d", secs/3600, (secs/60)%60, secs%60)
	if micro != 0 {
		base += fmt.Sprintf(".%06d", micro)
	}
	if days > 0 {
		unit := "days"
		if days == 1 {
			unit = "day"
		}
		return fmt.Sprintf("%d %s, %s", days, unit, base)
	}
	return base
}

func pythonDateTimeString(t time.Time) string {
	base := t.Format("2006-01-02 15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		base += fmt.Sprintf(".%06d", us)
	}
	return base
}

// pythonFloatString 对齐 Python str(float)（非 JSON）。
func pythonFloatString(f float64) string { return pyjson.FloatRepr(f) }
