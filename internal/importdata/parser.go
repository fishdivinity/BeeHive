package importdata

import (
	"fmt"
	"strings"
)

func defaultFieldMapping() ImportFieldMapping {
	return ImportFieldMapping{Tags: []string{}, StripCurrencySymbols: true}
}

// StripBOMNormalize 对齐 parser._strip_bom_and_normalize。
func StripBOMNormalize(text string) string {
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text
}

// DetectSourceFormat 对齐 parser.detect_source_format（只看前 5000 字符）。
func DetectSourceFormat(rawText string) string {
	sample := strings.ToLower(truncateRunes(rawText, 5000))
	if BeeCountSniff(sample) {
		return SourceBeecount
	}
	return SourceGeneric
}

func truncateRunes(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n])
}

// ParseCSVText 对齐 parser.parse_csv_text。forcedSource 为空表示自动嗅探。
func ParseCSVText(rawText string, forcedSource ...string) *ImportData {
	cleaned := StripBOMNormalize(rawText)
	rows2d := parseCSVRows(cleaned)
	forced := ""
	if len(forcedSource) > 0 {
		forced = forcedSource[0]
	}
	return buildImportData(rows2d, forced)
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

func countOutsideQuotes(line string, delim rune) int {
	count := 0
	inQuotes := false
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == '"' {
			if inQuotes && i+1 < len(rs) && rs[i+1] == '"' {
				i++
				continue
			}
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && r == delim {
			count++
		}
	}
	return count
}

// parseCSVRecords 是 Python csv.reader 默认 dialect 的等价实现（双引号转义、引号内换行）。
func parseCSVRecords(text string, delim rune) [][]string {
	rs := []rune(text)
	records := make([][]string, 0)
	var row []string
	i := 0
	for i < len(rs) {
		// 空行 → csv.reader 返回 []（不是 [""]）。
		if rs[i] == '\n' {
			if row == nil {
				records = append(records, []string{})
			}
			i++
			continue
		}
		var field strings.Builder
		if rs[i] == '"' {
			i++
			for i < len(rs) {
				if rs[i] == '"' {
					if i+1 < len(rs) && rs[i+1] == '"' {
						field.WriteRune('"')
						i += 2
						continue
					}
					i++
					break
				}
				field.WriteRune(rs[i])
				i++
			}
			// 闭合引号后到分隔符/换行前的残余字符按宽松模式并入字段。
			for i < len(rs) && rs[i] != delim && rs[i] != '\n' {
				field.WriteRune(rs[i])
				i++
			}
		} else {
			for i < len(rs) && rs[i] != delim && rs[i] != '\n' {
				field.WriteRune(rs[i])
				i++
			}
		}
		row = append(row, field.String())
		if i < len(rs) && rs[i] == delim {
			i++
			if i == len(rs) {
				row = append(row, "")
				records = append(records, row)
				row = nil
				break
			}
			if rs[i] == '\n' {
				row = append(row, "")
				records = append(records, row)
				row = nil
				i++
			}
			continue
		}
		if i < len(rs) && rs[i] == '\n' {
			records = append(records, row)
			row = nil
			i++
			continue
		}
		if i >= len(rs) {
			records = append(records, row)
			row = nil
		}
	}
	if row != nil {
		records = append(records, row)
	}
	return records
}

func parseCSVRows(text string) [][]string {
	if strings.TrimSpace(text) == "" {
		return [][]string{}
	}
	sample := truncateRunes(text, 4096)
	delim := sniffDelimiter(sample)
	return parseCSVRecords(text, delim)
}

func joinCellsComma(cells []string) string {
	return strings.Join(cells, ",")
}

func buildImportData(rows2d [][]string, forcedSource string) *ImportData {
	if len(rows2d) == 0 {
		return &ImportData{
			SourceFormat:     SourceGeneric,
			Headers:          []string{},
			Rows:             []ParsedRow{},
			SuggestedMapping: defaultFieldMapping(),
			ParseWarnings:    []ParseWarning{},
		}
	}
	source := forcedSource
	if source == "" {
		maxRows := min(len(rows2d), 30)
		lines := make([]string, 0, maxRows)
		for _, row := range rows2d[:maxRows] {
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
	headerIndex := -1
	if source == SourceBeecount {
		headerIndex = BeeCountFindHeaderRow(rows2d)
	} else {
		headerIndex = GenericFindHeaderRow(rows2d)
	}
	if headerIndex < 0 || headerIndex >= len(rows2d) {
		headerIndex = 0
	}
	headers := make([]string, 0, len(rows2d[headerIndex]))
	for _, h := range rows2d[headerIndex] {
		headers = append(headers, strings.TrimSpace(h))
	}
	dataRows := rows2d[headerIndex+1:]
	expectedCols := len(headers)
	parsedRows := make([]ParsedRow, 0, len(dataRows))
	warnings := make([]ParseWarning, 0)
	for offset, rawCells := range dataRows {
		rowNumber := headerIndex + 2 + offset
		if len(rawCells) == 0 {
			continue
		}
		allBlank := true
		for _, c := range rawCells {
			if strings.TrimSpace(c) != "" {
				allBlank = false
				break
			}
		}
		if allBlank {
			continue
		}
		cells := make([]string, len(rawCells))
		copy(cells, rawCells)
		if len(rawCells) != expectedCols {
			warnings = append(warnings, ParseWarning{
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
		parsedRows = append(parsedRows, ParsedRow{
			RowNumber: rowNumber,
			Cells:     cellDict,
			RawLine:   joinCellsComma(rawCells),
		})
	}
	return &ImportData{
		SourceFormat:     source,
		Headers:          headers,
		Rows:             parsedRows,
		SuggestedMapping: SuggestMapping(headers, source),
		ParseWarnings:    warnings,
	}
}
