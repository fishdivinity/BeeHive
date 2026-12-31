package importdata

import (
	"errors"
	"fmt"
	"strings"
)

func defaultFieldMapping() ImportFieldMapping {
	return ImportFieldMapping{Tags: []string{}, StripCurrencySymbols: true}
}

// CSV 解析资源上限的错误类别（limit_kind）。
const (
	CSVLimitColumns    = "columns"
	CSVLimitCells      = "cells"
	CSVLimitFieldBytes = "field_bytes"
	CSVLimitRowBytes   = "row_bytes"
)

// CSVLimitError 携带 parser 超限类别与具体上限，HTTP 与 MCP 共用同一份信息。
type CSVLimitError struct {
	Kind    string
	Limit   int
	Message string
}

func (e *CSVLimitError) Error() string { return e.Message }

var (
	// ErrCSVTooManyRows 表示超过 5 万数据行上限，错误文案与 MCP 保持一致。
	ErrCSVTooManyRows = &CSVLimitError{Kind: "rows", Limit: MaxRowCount, Message: "Import files may contain at most 50000 rows"}
	// ErrCSVTooManyColumns 表示单行字段数超过 MaxCSVColumns。
	ErrCSVTooManyColumns = &CSVLimitError{Kind: CSVLimitColumns, Limit: MaxCSVColumns, Message: fmt.Sprintf("CSV row has more than %d columns", MaxCSVColumns)}
	// ErrCSVTooManyCells 表示整个文件字段总数超过 MaxCSVCells。
	ErrCSVTooManyCells = &CSVLimitError{Kind: CSVLimitCells, Limit: MaxCSVCells, Message: fmt.Sprintf("CSV file has more than %d cells", MaxCSVCells)}
	// ErrCSVFieldTooLarge 表示单字段（解码后）超过 MaxCSVFieldBytes。
	ErrCSVFieldTooLarge = &CSVLimitError{Kind: CSVLimitFieldBytes, Limit: MaxCSVFieldBytes, Message: fmt.Sprintf("CSV field exceeds %d bytes", MaxCSVFieldBytes)}
	// ErrCSVRecordTooLarge 表示单条记录（含引号内换行与分隔符）超过 MaxCSVRecordBytes。
	ErrCSVRecordTooLarge = &CSVLimitError{Kind: CSVLimitRowBytes, Limit: MaxCSVRecordBytes, Message: fmt.Sprintf("CSV row exceeds %d bytes", MaxCSVRecordBytes)}
)

const (
	// csvHeaderLookahead 容纳来源嗅探的前 30 行与通用表头探测的 10 行前瞻。
	csvHeaderLookahead = 40
)

// StripBOMNormalize 对齐 parser._strip_bom_and_normalize。
func StripBOMNormalize(text string) string {
	text = strings.TrimPrefix(text, "\ufeff")
	if !strings.ContainsRune(text, '\r') {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '\r' {
			b.WriteByte('\n')
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			continue
		}
		b.WriteByte(text[i])
	}
	return b.String()
}

// DetectSourceFormat 对齐 parser.detect_source_format（只看前 5000 字符）。
func DetectSourceFormat(rawText string) string {
	sample := strings.ToLower(truncateRunes(rawText, 5000))
	if BeeCountSniff(sample) {
		return SourceBeecount
	}
	return SourceGeneric
}

// truncateRunes 只扫描到第 n 个 rune，不复制整份 []rune。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

func emptyImportData() *ImportData {
	return &ImportData{
		SourceFormat:     SourceGeneric,
		Headers:          []string{},
		Rows:             []ParsedRow{},
		SuggestedMapping: defaultFieldMapping(),
		ParseWarnings:    []ParseWarning{},
	}
}

// ParseCSVText 对齐 parser.parse_csv_text。forcedSource 为空表示自动嗅探。
// 保留既有签名；需要解析超限错误的调用方使用 ParseCSVTextChecked。
func ParseCSVText(rawText string, forcedSource ...string) *ImportData {
	data, err := ParseCSVTextChecked(rawText, forcedSource...)
	if err != nil && !errors.Is(err, ErrCSVTooManyRows) {
		return emptyImportData()
	}
	if data == nil {
		return emptyImportData()
	}
	return data
}

// ParseCSVTextChecked 是 CSV 导入的统一入口：边解析边施加行/列/单元格/字段/单行
// 上限，只流式保留导入所需的数据，不先构造全量矩阵。
// 行数超限时返回已构造的 MaxRowCount+1 行与 ErrCSVTooManyRows，其余超限返回错误。
func ParseCSVTextChecked(rawText string, forcedSource ...string) (*ImportData, error) {
	cleaned := StripBOMNormalize(rawText)
	if strings.TrimSpace(cleaned) == "" {
		return emptyImportData(), nil
	}
	delim := sniffDelimiter(truncateRunes(cleaned, 4096))
	reader := &csvReader{text: cleaned, delim: byte(delim)}

	preview := make([][]string, 0, csvHeaderLookahead)
	for len(preview) < csvHeaderLookahead {
		row, ok, err := reader.next()
		if err != nil {
			return emptyImportData(), err
		}
		if !ok {
			break
		}
		preview = append(preview, row)
	}
	if len(preview) == 0 {
		return emptyImportData(), nil
	}

	forced := ""
	if len(forcedSource) > 0 {
		forced = forcedSource[0]
	}
	source := detectSource(preview, forced)
	headerIndex := findHeaderRow(preview, source)
	headers := make([]string, 0, len(preview[headerIndex]))
	for _, h := range preview[headerIndex] {
		headers = append(headers, strings.TrimSpace(h))
	}
	result := &ImportData{
		SourceFormat:     source,
		Headers:          headers,
		Rows:             make([]ParsedRow, 0),
		SuggestedMapping: SuggestMapping(headers, source),
		ParseWarnings:    make([]ParseWarning, 0),
	}
	expectedCols := len(headers)
	dataIndex := 0
	consume := func(rawCells []string) bool {
		rowNumber := headerIndex + 2 + dataIndex
		dataIndex++
		if parsed, ok := addCSVDataRow(rawCells, rowNumber, expectedCols, headers, &result.ParseWarnings); ok {
			result.Rows = append(result.Rows, parsed)
		}
		return len(result.Rows) > MaxRowCount
	}

	for i := headerIndex + 1; i < len(preview); i++ {
		if consume(preview[i]) {
			return result, ErrCSVTooManyRows
		}
	}
	for {
		rawCells, ok, err := reader.next()
		if err != nil {
			return result, err
		}
		if !ok {
			break
		}
		if consume(rawCells) {
			return result, ErrCSVTooManyRows
		}
	}
	return result, nil
}

// SuggestMapping 对齐 parser.suggest_mapping。
func SuggestMapping(headers []string, source string) ImportFieldMapping {
	switch source {
	case SourceBeecount:
		return BeeCountSuggestMapping(headers)
	default:
		return GenericSuggestMapping(headers)
	}
}

func detectSource(rows [][]string, forced string) string {
	source := forced
	if source == "" {
		maxRows := min(len(rows), 30)
		lines := make([]string, 0, maxRows)
		for _, row := range rows[:maxRows] {
			lines = append(lines, joinCellsComma(row))
		}
		sampleLower := strings.ToLower(strings.Join(lines, "\n"))
		if BeeCountSniff(sampleLower) {
			source = SourceBeecount
		} else {
			source = SourceGeneric
		}
	}
	if source != SourceBeecount {
		source = SourceGeneric
	}
	return source
}

func findHeaderRow(rows [][]string, source string) int {
	var headerIndex int
	if source == SourceBeecount {
		headerIndex = BeeCountFindHeaderRow(rows)
	} else {
		headerIndex = GenericFindHeaderRow(rows)
	}
	if headerIndex < 0 || headerIndex >= len(rows) {
		headerIndex = 0
	}
	return headerIndex
}

// sniffDelimiter 近似 Python csv.Sniffer().sniff(sample, delimiters=",;\t|")。
// 失败（无任何候选分隔符）退回逗号（excel dialect）。
func sniffDelimiter(sample string) rune {
	candidates := []rune{',', ';', '\t', '|'}
	type score struct {
		consistent float64
		mode       int
		presence   int
		total      int
	}
	best := rune(',')
	bestScore := score{}
	bestIdx := len(candidates)
	for idx, delim := range candidates {
		counts := make([]int, 0)
		lines := strings.SplitSeq(sample, "\n")
		for line := range lines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			counts = append(counts, countOutsideQuotes(line, delim))
		}
		if len(counts) == 0 {
			continue
		}
		freq := map[int]int{}
		presence := 0
		total := 0
		for _, c := range counts {
			if c > 0 {
				presence++
				freq[c]++
				total += c
			}
		}
		if presence == 0 {
			continue
		}
		mode, modeFreq := 0, 0
		for count, f := range freq {
			if f > modeFreq || (f == modeFreq && count > mode) {
				mode, modeFreq = count, f
			}
		}
		sc := score{
			consistent: float64(modeFreq) / float64(presence),
			mode:       mode,
			presence:   presence,
			total:      total,
		}
		better := false
		if bestIdx == len(candidates) {
			better = true
		} else if sc.consistent != bestScore.consistent {
			better = sc.consistent > bestScore.consistent
		} else if sc.mode != bestScore.mode {
			better = sc.mode > bestScore.mode
		} else if sc.presence != bestScore.presence {
			better = sc.presence > bestScore.presence
		} else if sc.total != bestScore.total {
			better = sc.total > bestScore.total
		}
		if better {
			best, bestScore, bestIdx = delim, sc, idx
		}
	}
	if bestIdx == len(candidates) {
		return ','
	}
	return best
}

// countOutsideQuotes 按 UTF-8 字节扫描，候选分隔符与引号都是 ASCII；
// 不分配整行 []rune。
func countOutsideQuotes(line string, delim rune) int {
	count := 0
	inQuotes := false
	d := byte(delim)
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			if inQuotes && i+1 < len(line) && line[i+1] == '"' {
				i++
				continue
			}
			inQuotes = !inQuotes
		case d:
			if !inQuotes {
				count++
			}
		}
	}
	return count
}

// csvReader 逐条解析 CSV，保留 Python csv.reader 默认 dialect 的宽松语义
// （空行→空记录、双引号转义、闭合引号后的残余字符并入字段、未闭合引号读到 EOF）。
// 每个字段/记录/列/单元格在构造前即检查上限。
type csvReader struct {
	text  string
	pos   int
	delim byte
	cells int
}

func (r *csvReader) next() ([]string, bool, error) {
	if r.pos >= len(r.text) {
		return nil, false, nil
	}
	recordStart := r.pos
	if r.text[r.pos] == '\n' {
		r.pos++
		return []string{}, true, nil
	}
	row := make([]string, 0, 8)
	appendValue := func(value string) error {
		if len(row) >= MaxCSVColumns {
			return ErrCSVTooManyColumns
		}
		r.cells++
		if r.cells > MaxCSVCells {
			return ErrCSVTooManyCells
		}
		row = append(row, value)
		return nil
	}
	fieldOver := func() error {
		if r.pos-recordStart > MaxCSVRecordBytes {
			return ErrCSVRecordTooLarge
		}
		return nil
	}
	for {
		var value string
		if r.text[r.pos] == '"' {
			var field strings.Builder
			r.pos++
			for r.pos < len(r.text) {
				c := r.text[r.pos]
				if c == '"' {
					if r.pos+1 < len(r.text) && r.text[r.pos+1] == '"' {
						if field.Len() >= MaxCSVFieldBytes {
							return nil, false, ErrCSVFieldTooLarge
						}
						field.WriteByte('"')
						r.pos += 2
						if err := fieldOver(); err != nil {
							return nil, false, err
						}
						continue
					}
					r.pos++
					break
				}
				if field.Len() >= MaxCSVFieldBytes {
					return nil, false, ErrCSVFieldTooLarge
				}
				field.WriteByte(c)
				r.pos++
				if err := fieldOver(); err != nil {
					return nil, false, err
				}
			}
			for r.pos < len(r.text) && r.text[r.pos] != r.delim && r.text[r.pos] != '\n' {
				if field.Len() >= MaxCSVFieldBytes {
					return nil, false, ErrCSVFieldTooLarge
				}
				field.WriteByte(r.text[r.pos])
				r.pos++
				if err := fieldOver(); err != nil {
					return nil, false, err
				}
			}
			value = field.String()
		} else {
			start := r.pos
			for r.pos < len(r.text) && r.text[r.pos] != r.delim && r.text[r.pos] != '\n' {
				r.pos++
				if r.pos-start > MaxCSVFieldBytes {
					return nil, false, ErrCSVFieldTooLarge
				}
				if err := fieldOver(); err != nil {
					return nil, false, err
				}
			}
			value = r.text[start:r.pos]
		}
		if err := appendValue(value); err != nil {
			return nil, false, err
		}
		if r.pos < len(r.text) && r.text[r.pos] == r.delim {
			r.pos++
			if r.pos == len(r.text) {
				if err := appendValue(""); err != nil {
					return nil, false, err
				}
				if err := fieldOver(); err != nil {
					return nil, false, err
				}
				return row, true, nil
			}
			if r.text[r.pos] == '\n' {
				if err := appendValue(""); err != nil {
					return nil, false, err
				}
				r.pos++
				if err := fieldOver(); err != nil {
					return nil, false, err
				}
				return row, true, nil
			}
			if err := fieldOver(); err != nil {
				return nil, false, err
			}
			continue
		}
		if r.pos < len(r.text) && r.text[r.pos] == '\n' {
			r.pos++
			if err := fieldOver(); err != nil {
				return nil, false, err
			}
			return row, true, nil
		}
		if r.pos >= len(r.text) {
			if err := fieldOver(); err != nil {
				return nil, false, err
			}
			return row, true, nil
		}
		return nil, false, fmt.Errorf("csv: unexpected parser state at byte %d", r.pos)
	}
}

func joinCellsComma(cells []string) string {
	return strings.Join(cells, ",")
}

// addCSVDataRow 把一条已解析记录转换成 ParsedRow / 列数告警，供 CSV 流式路径与
// XLSX 的 buildImportData 共用，保持列对齐、跳空行与告警语义一致。
func addCSVDataRow(rawCells []string, rowNumber, expectedCols int, headers []string, warnings *[]ParseWarning) (ParsedRow, bool) {
	if len(rawCells) == 0 {
		return ParsedRow{}, false
	}
	allBlank := true
	for _, c := range rawCells {
		if strings.TrimSpace(c) != "" {
			allBlank = false
			break
		}
	}
	if allBlank {
		return ParsedRow{}, false
	}
	cells := make([]string, len(rawCells))
	copy(cells, rawCells)
	if len(rawCells) != expectedCols {
		*warnings = append(*warnings, ParseWarning{
			Code:      "COLUMN_COUNT_MISMATCH",
			RowNumber: rowNumber,
			Message:   fmt.Sprintf("got %d columns, header has %d", len(rawCells), expectedCols),
			RawLine:   joinCellsComma(rawCells),
		})
		if len(cells) < expectedCols {
			padded := make([]string, expectedCols)
			copy(padded, cells)
			cells = padded
		} else {
			cells = cells[:expectedCols]
		}
	}
	cellDict := make(map[string]string, expectedCols)
	for i, h := range headers {
		if i < len(cells) {
			cellDict[h] = cells[i]
		}
	}
	return ParsedRow{
		RowNumber: rowNumber,
		Cells:     cellDict,
		RawLine:   joinCellsComma(rawCells),
	}, true
}

func buildImportData(rows2d [][]string, forcedSource string) *ImportData {
	if len(rows2d) == 0 {
		return emptyImportData()
	}
	source := detectSource(rows2d, forcedSource)
	headerIndex := findHeaderRow(rows2d, source)
	headers := make([]string, 0, len(rows2d[headerIndex]))
	for _, h := range rows2d[headerIndex] {
		headers = append(headers, strings.TrimSpace(h))
	}
	dataRows := rows2d[headerIndex+1:]
	expectedCols := len(headers)
	parsedRows := make([]ParsedRow, 0, len(dataRows))
	warnings := make([]ParseWarning, 0)
	for offset, rawCells := range dataRows {
		if row, ok := addCSVDataRow(rawCells, headerIndex+2+offset, expectedCols, headers, &warnings); ok {
			parsedRows = append(parsedRows, row)
		}
	}
	return &ImportData{
		SourceFormat:     source,
		Headers:          headers,
		Rows:             parsedRows,
		SuggestedMapping: SuggestMapping(headers, source),
		ParseWarnings:    warnings,
	}
}
