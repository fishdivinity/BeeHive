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
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))] = f
	}
	readEntry := func(name string) ([]byte, bool, error) {
		f, ok := files[path.Clean(name)]
		if !ok {
			return nil, false, nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil, true, err
		}
		defer rc.Close()
		raw, err := io.ReadAll(rc)
		if err != nil {
			return nil, true, err
		}
		return raw, true, nil
	}

	workbookRaw, ok, err := readEntry("xl/workbook.xml")
	if err != nil {
		return nil, fmt.Errorf("xlsx: read workbook: %w", err)
	}
	if !ok {
		return nil, errors.New("xlsx: missing xl/workbook.xml")
	}
	sheets, date1904, err := parseWorkbookXML(workbookRaw)
	if err != nil {
		return nil, fmt.Errorf("xlsx: workbook: %w", err)
	}
	if len(sheets) == 0 {
		return [][]string{}, nil
	}
	first := sheets[0]
	relsRaw, ok, err := readEntry("xl/_rels/workbook.xml.rels")
	if err != nil {
		return nil, fmt.Errorf("xlsx: read workbook rels: %w", err)
	}
	target := ""
	if ok {
		rels, err := parseRelsXML(relsRaw)
		if err != nil {
			return nil, fmt.Errorf("xlsx: workbook rels: %w", err)
		}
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

	shared, _, err := readEntry("xl/sharedStrings.xml")
	if err != nil {
		return nil, fmt.Errorf("xlsx: read shared strings: %w", err)
	}
	sharedStrings, err := parseSharedStrings(shared)
	if err != nil {
		return nil, fmt.Errorf("xlsx: shared strings: %w", err)
	}
	stylesRaw, hasStyles, err := readEntry("xl/styles.xml")
	if err != nil {
		return nil, fmt.Errorf("xlsx: read styles: %w", err)
	}
	var styleKinds []cellStyleKind
	if hasStyles {
		styleKinds, err = parseStylesXML(stylesRaw)
		if err != nil {
			return nil, fmt.Errorf("xlsx: styles: %w", err)
		}
	}

	sheetRaw, ok, err := readEntry(sheetPath)
	if err != nil {
		return nil, fmt.Errorf("xlsx: read sheet: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("xlsx: missing sheet %s", sheetPath)
	}
	rows2d, err := parseWorksheetXML(sheetRaw, sharedStrings, styleKinds, date1904)
	if err != nil {
		return nil, fmt.Errorf("xlsx: sheet: %w", err)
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

func parseWorkbookXML(raw []byte) ([]workbookSheet, bool, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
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

func parseRelsXML(raw []byte) ([]relationship, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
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
func collectRichText(raw []byte, rootLocal string) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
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

func parseSharedStrings(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	return collectRichText(raw, "si")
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

func parseStylesXML(raw []byte) ([]cellStyleKind, error) {
	custom := map[int]string{}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "numFmt" {
			continue
		}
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
	}
	var xfNumFmtIDs []int
	dec = xml.NewDecoder(bytes.NewReader(raw))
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
		if se.Name.Local == "cellXfs" {
			// 只处理 cellXfs 下的 xf（忽略 cellStyleXfs）
			done := false
			for !done {
				inner, err := dec.Token()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, err
				}
				switch t := inner.(type) {
				case xml.StartElement:
					if t.Name.Local == "xf" {
						numID := 0
						for _, a := range t.Attr {
							if a.Name.Local == "numFmtId" {
								numID, _ = strconv.Atoi(a.Value)
							}
						}
						xfNumFmtIDs = append(xfNumFmtIDs, numID)
						if err := dec.Skip(); err != nil {
							return nil, err
						}
					} else {
						if err := dec.Skip(); err != nil {
							return nil, err
						}
					}
				case xml.EndElement:
					if t.Name.Local == "cellXfs" {
						done = true
					}
				}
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
	if i == 0 || i == len(ref) {
		return 0, 0, false
	}
	col = colLettersToIndex(ref[:i])
	rowNum, err := strconv.Atoi(ref[i:])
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

func parseWorksheetXML(raw []byte, sharedStrings []string, styles []cellStyleKind, date1904 bool) ([][]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	cellsByRow := map[int]map[int]string{}
	rowOrder := map[int]bool{}
	minRow, maxRow := math.MaxInt, -1
	minCol, maxCol := math.MaxInt, -1
	currentRow := -1
	inSheetData := false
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
					for k := range cellsByRow[row] {
						if k >= col {
							col = k + 1
						}
					}
				}
				if row < 0 {
					row = 0
				}
				value, err := xlsxCellValue(cell, sharedStrings, styles, date1904)
				if err != nil {
					return nil, err
				}
				if cellsByRow[row] == nil {
					cellsByRow[row] = map[int]string{}
				}
				cellsByRow[row][col] = value
				rowOrder[row] = true
				if row < minRow {
					minRow = row
				}
				if row > maxRow {
					maxRow = row
				}
				if col < minCol {
					minCol = col
				}
				if col > maxCol {
					maxCol = col
				}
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
	for r := minRow; r <= maxRow; r++ {
		row := make([]string, 0, maxCol-minCol+1)
		for c := minCol; c <= maxCol; c++ {
			val := ""
			if cells := cellsByRow[r]; cells != nil {
				val = cells[c]
			}
			row = append(row, val)
		}
		rows = append(rows, row)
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
