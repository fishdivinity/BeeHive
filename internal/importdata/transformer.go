package importdata

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	txTypeExpense  = map[string]struct{}{"expense": {}, "支出": {}, "消费": {}, "出": {}, "-": {}, "支": {}}
	txTypeIncome   = map[string]struct{}{"income": {}, "收入": {}, "收": {}, "+": {}, "入": {}}
	txTypeTransfer = map[string]struct{}{"transfer": {}, "转账": {}, "转出转入": {}, "转": {}}
	tagSplitRe     = regexp.MustCompile(`[,，;；、]`)
	currencyISORe  = regexp.MustCompile(`^[A-Za-z]{3,8}$`)
)

// 对齐 transformer._DATETIME_CANDIDATES 的顺序（避免 / 与 - 混用歧义）。
var datetimeCandidates = []string{
	"%Y-%m-%d %H:%M:%S",
	"%Y-%m-%d %H:%M",
	"%Y-%m-%dT%H:%M:%S",
	"%Y-%m-%dT%H:%M:%SZ",
	"%Y-%m-%dT%H:%M:%S%z",
	"%Y/%m/%d %H:%M:%S",
	"%Y/%m/%d %H:%M",
	"%Y-%m-%d",
	"%Y/%m/%d",
	"%d/%m/%Y %H:%M",
	"%d/%m/%Y",
	"%m/%d/%Y %H:%M",
	"%m/%d/%Y",
}

type rowError struct {
	code      string
	fieldName string
	message   string
}

func (e *rowError) Error() string { return e.message }

func pyReprString(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if byte(r) == quote && r < 128 {
				b.WriteByte('\\')
				b.WriteByte(quote)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// ParseTxType 对齐 transformer._parse_tx_type；ok=false 表示无法识别（上游报错）。
func ParseTxType(raw string, expenseIsNegative bool) (string, bool) {
	if raw == "" {
		if expenseIsNegative {
			return "expense", true
		}
		return "", false
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := txTypeExpense[s]; ok {
		return "expense", true
	}
	if _, ok := txTypeIncome[s]; ok {
		return "income", true
	}
	if _, ok := txTypeTransfer[s]; ok {
		return "transfer", true
	}
	for _, kw := range []string{"支出", "expense", "消费"} {
		if strings.Contains(s, kw) {
			return "expense", true
		}
	}
	for _, kw := range []string{"收入", "income"} {
		if strings.Contains(s, kw) {
			return "income", true
		}
	}
	for _, kw := range []string{"转账", "transfer"} {
		if strings.Contains(s, kw) {
			return "transfer", true
		}
	}
	return "", false
}

var currencySymbols = map[rune]struct{}{'¥': {}, '￥': {}, '$': {}, '€': {}, '£': {}, ',': {}}

// ParseAmount 对齐 transformer._parse_amount（返回 Decimal 与原始负号标记）。
func ParseAmount(raw string, stripCurrency bool) (Decimal, bool, error) {
	cleaned := strings.TrimSpace(raw)
	isNegative := strings.HasPrefix(cleaned, "-") || strings.HasPrefix(cleaned, "−")
	if stripCurrency {
		var b strings.Builder
		for _, r := range cleaned {
			if _, drop := currencySymbols[r]; drop {
				continue
			}
			if unicode.IsSpace(r) {
				continue
			}
			b.WriteRune(r)
		}
		cleaned = b.String()
	}
	cleaned = strings.ReplaceAll(cleaned, "−", "-")
	d, err := ParseDecimal(cleaned)
	if err != nil {
		return Decimal{}, false, fmt.Errorf("invalid amount %s: %s", pyReprString(strings.TrimSpace(raw)), ErrInvalidDecimal.Error())
	}
	return d, isNegative, nil
}

// ParseDatetime 对齐 transformer._parse_datetime。
func ParseDatetime(raw string, format *string, tzOffsetMinutes *int) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if format != nil && *format != "" {
		if dt, aware, ok := parseStrptime(s, *format); ok {
			res := localizeParsed(dt, aware, tzOffsetMinutes)
			return &res
		}
		return nil
	}
	for _, f := range datetimeCandidates {
		if dt, aware, ok := parseStrptime(s, f); ok {
			res := localizeParsed(dt, aware, tzOffsetMinutes)
			return &res
		}
	}
	s2 := strings.ReplaceAll(s, "Z", "+00:00")
	if dt, aware, ok := parseFromISOFormat(s2); ok {
		res := localizeParsed(dt, aware, tzOffsetMinutes)
		return &res
	}
	return nil
}

// ParseSourceDatetime 按上游 MCP preview_import_file 的顺序解析导入源时间并保留 aware 标志：
// 显式 format 时只做 strptime；否则先 fromisoformat，再按 _DATETIME_CANDIDATES 顺序尝试。
// 与 ParseDatetime 的候选顺序不同（legacy 导入器先 strptime），MCP 恢复墙钟必须走这里。
func ParseSourceDatetime(raw string, format *string) (time.Time, bool, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, false
	}
	if format != nil && *format != "" {
		return parseStrptime(s, *format)
	}
	if dt, aware, ok := parseFromISOFormat(strings.ReplaceAll(s, "Z", "+00:00")); ok {
		return dt, aware, true
	}
	for _, f := range datetimeCandidates {
		if dt, aware, ok := parseStrptime(s, f); ok {
			return dt, aware, true
		}
	}
	return time.Time{}, false, false
}

// LocalizeNaive 把 naive 时间按 tz_offset 本地化后转 UTC；已带时区（Location 非 UTC）原样保留。
// 解析器内部用带 aware 标志的 localizeParsed 区分显式 +00:00 与 naive。
func LocalizeNaive(dt time.Time, tzOffsetMinutes *int) time.Time {
	if dt.Location() != time.UTC {
		return dt
	}
	return localizeParsed(dt, false, tzOffsetMinutes)
}

func localizeParsed(dt time.Time, aware bool, tzOffsetMinutes *int) time.Time {
	if aware {
		return dt
	}
	y, mo, d := dt.Date()
	h, mi, sec := dt.Clock()
	nsec := dt.Nanosecond()
	if tzOffsetMinutes == nil {
		return time.Date(y, mo, d, h, mi, sec, nsec, time.UTC)
	}
	loc := time.FixedZone("", *tzOffsetMinutes*60)
	return time.Date(y, mo, d, h, mi, sec, nsec, loc).UTC()
}

func daysInMonth(year, month int) int {
	return time.Date(year, time.Month(month+1), 0, 0, 0, 0, 0, time.UTC).Day()
}

func validDate(year, month, day int) bool {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return false
	}
	return day <= daysInMonth(year, month)
}

func validTime(hour, minute, second int) bool {
	return hour >= 0 && hour <= 23 && minute >= 0 && minute <= 59 && second >= 0 && second <= 59
}

func fixedLocation(offsetSeconds int) *time.Location {
	if offsetSeconds == 0 {
		return time.FixedZone("UTC", 0)
	}
	return time.FixedZone("", offsetSeconds)
}

// parseStrptime 实现 transform 需要的 Python datetime.strptime 子集。
func parseStrptime(input, format string) (time.Time, bool, bool) {
	type fields struct {
		year, month, day     int
		hour, minute, second int
		micro                int
		offset               int
		hasOffset            bool
		hour12               int
		hasHour12            bool
		ampm                 string
		hasYear, hasMonth    bool
		hasDay               bool
		hasHour, hasMinute   bool
		hasSecond            bool
		hour24               int
	}
	f := fields{year: 1900, month: 1, day: 1}
	pos := 0
	readInt := func(minDigits, maxDigits int) (int, bool) {
		start := pos
		for pos < len(input) && pos-start < maxDigits && input[pos] >= '0' && input[pos] <= '9' {
			pos++
		}
		n := pos - start
		if n < minDigits {
			pos = start
			return 0, false
		}
		v, err := strconv.Atoi(input[start:pos])
		if err != nil {
			pos = start
			return 0, false
		}
		return v, true
	}
	readDigitsExact := func(n int) (int, bool) {
		start := pos
		if pos+n > len(input) {
			return 0, false
		}
		for i := pos; i < pos+n; i++ {
			if input[i] < '0' || input[i] > '9' {
				return 0, false
			}
		}
		v, _ := strconv.Atoi(input[start : start+n])
		pos += n
		return v, true
	}
	readOffset := func() (int, bool) {
		if pos >= len(input) {
			return 0, false
		}
		ch := input[pos]
		if ch == 'Z' || ch == 'z' {
			pos++
			return 0, true
		}
		if ch != '+' && ch != '-' {
			return 0, false
		}
		sign := 1
		if ch == '-' {
			sign = -1
		}
		pos++
		hh, ok := readDigitsExact(2)
		if !ok || hh > 23 {
			return 0, false
		}
		mm, ss, fracMicro := 0, 0, 0
		// 可选 ':' 或直接数字
		hasColon := false
		if pos < len(input) && input[pos] == ':' {
			hasColon = true
			pos++
		}
		if pos+2 <= len(input) && isDigits(input[pos:pos+2]) {
			mm, _ = readDigitsExact(2)
			if mm > 59 {
				return 0, false
			}
			// 秒可选
			if hasColon {
				if pos < len(input) && input[pos] == ':' {
					pos++
					if pos+2 <= len(input) && isDigits(input[pos:pos+2]) {
						ss, _ = readDigitsExact(2)
						if ss > 59 {
							return 0, false
						}
						if pos < len(input) && (input[pos] == '.' || input[pos] == ',') {
							pos++
							start := pos
							for pos < len(input) && input[pos] >= '0' && input[pos] <= '9' && pos-start < 6 {
								pos++
							}
							digits := input[start:pos]
							if digits != "" {
								for len(digits) < 6 {
									digits += "0"
								}
								fracMicro, _ = strconv.Atoi(digits)
							}
						}
					}
				}
			} else {
				if pos+2 <= len(input) && isDigits(input[pos:pos+2]) {
					ss, _ = readDigitsExact(2)
					if ss > 59 {
						return 0, false
					}
				}
			}
		}
		total := sign * (hh*3600 + mm*60 + ss)
		_ = fracMicro
		if total <= -24*3600 || total >= 24*3600 {
			return 0, false
		}
		return total, true
	}

	runes := []rune(format)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '%' {
			if i+1 >= len(runes) {
				return time.Time{}, false, false
			}
			i++
			dir := runes[i]
			switch dir {
			case '%':
				if pos >= len(input) || input[pos] != '%' {
					return time.Time{}, false, false
				}
				pos++
			case 'Y':
				v, ok := readDigitsExact(4)
				if !ok {
					return time.Time{}, false, false
				}
				f.year, f.hasYear = v, true
			case 'y':
				v, ok := readDigitsExact(2)
				if !ok {
					return time.Time{}, false, false
				}
				if v < 69 {
					v += 2000
				} else {
					v += 1900
				}
				f.year, f.hasYear = v, true
			case 'm':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.month, f.hasMonth = v, true
			case 'd':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.day, f.hasDay = v, true
			case 'H':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.hour, f.hour24, f.hasHour = v, v, true
			case 'I':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.hour12, f.hasHour12 = v, true
			case 'M':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.minute, f.hasMinute = v, true
			case 'S':
				v, ok := readInt(1, 2)
				if !ok {
					return time.Time{}, false, false
				}
				f.second, f.hasSecond = v, true
			case 'f':
				start := pos
				for pos < len(input) && pos-start < 6 && input[pos] >= '0' && input[pos] <= '9' {
					pos++
				}
				n := pos - start
				if n == 0 {
					return time.Time{}, false, false
				}
				digits := input[start:pos]
				for len(digits) < 6 {
					digits += "0"
				}
				f.micro, _ = strconv.Atoi(digits)
			case 'z':
				off, ok := readOffset()
				if !ok {
					return time.Time{}, false, false
				}
				f.offset, f.hasOffset = off, true
			case 'p':
				if pos+2 > len(input) {
					return time.Time{}, false, false
				}
				ap := strings.ToUpper(input[pos : pos+2])
				if ap != "AM" && ap != "PM" {
					return time.Time{}, false, false
				}
				f.ampm = ap
				pos += 2
			case 'b', 'B':
				months := []string{"january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december"}
				matched := 0
				low := strings.ToLower(input[pos:])
				for idx, name := range months {
					cand := name
					if dir == 'b' {
						cand = name[:3]
					}
					if strings.HasPrefix(low, cand) && len(cand) > matched {
						matched = len(cand)
						f.month = idx + 1
						f.hasMonth = true
					}
				}
				if matched == 0 {
					return time.Time{}, false, false
				}
				pos += matched
			case 'j':
				v, ok := readInt(1, 3)
				if !ok {
					return time.Time{}, false, false
				}
				base := time.Date(f.year, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, v-1)
				f.month, f.day = int(base.Month()), base.Day()
				f.hasMonth, f.hasDay = true, true
			case 'w', 'u':
				if _, ok := readInt(1, 1); !ok {
					return time.Time{}, false, false
				}
			default:
				return time.Time{}, false, false
			}
			continue
		}
		if unicode.IsSpace(r) {
			// Python strptime 的空白匹配任意连续空白。
			matched := false
			for pos < len(input) && (input[pos] == ' ' || input[pos] == '\t' || input[pos] == '\n' || input[pos] == '\r' || unicode.IsSpace(rune(input[pos]))) {
				pos++
				matched = true
			}
			if !matched {
				return time.Time{}, false, false
			}
			continue
		}
		if pos >= len(input) {
			return time.Time{}, false, false
		}
		in := rune(input[pos])
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			if unicode.ToLower(in) != unicode.ToLower(r) {
				return time.Time{}, false, false
			}
		} else if in != r {
			return time.Time{}, false, false
		}
		pos++
	}
	if pos != len(input) {
		return time.Time{}, false, false
	}
	hour := f.hour
	if f.hasHour12 {
		if f.hour12 < 1 || f.hour12 > 12 {
			return time.Time{}, false, false
		}
		hour = f.hour12 % 12
		if f.ampm == "PM" {
			hour += 12
		}
	} else if f.ampm == "PM" && f.hasHour {
		// 罕见：%H 与 %p 混用，Python 会按 %p 调整小时。
		if hour < 12 {
			hour += 12
		}
	} else if f.ampm == "AM" && f.hasHour && hour == 12 {
		hour = 0
	}
	if !validDate(f.year, f.month, f.day) || !validTime(hour, f.minute, f.second) {
		return time.Time{}, false, false
	}
	if f.hasOffset {
		loc := fixedLocation(f.offset)
		return time.Date(f.year, time.Month(f.month), f.day, hour, f.minute, f.second, f.micro*1000, loc), true, true
	}
	return time.Date(f.year, time.Month(f.month), f.day, hour, f.minute, f.second, f.micro*1000, time.UTC), false, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseFromISOFormat 近似 Python 3.11+ datetime.fromisoformat。
func parseFromISOFormat(s string) (time.Time, bool, bool) {
	if s == "" {
		return time.Time{}, false, false
	}
	// 日期部分：扩展 YYYY-MM-DD 或 basic YYYYMMDD。
	if len(s) < 8 {
		return time.Time{}, false, false
	}
	var year, month, day int
	dateLen := 0
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if !isDigits(s[0:4]) || !isDigits(s[5:7]) || !isDigits(s[8:10]) {
			return time.Time{}, false, false
		}
		year, _ = strconv.Atoi(s[0:4])
		month, _ = strconv.Atoi(s[5:7])
		day, _ = strconv.Atoi(s[8:10])
		dateLen = 10
	} else if len(s) >= 8 && isDigits(s[0:8]) {
		year, _ = strconv.Atoi(s[0:4])
		month, _ = strconv.Atoi(s[4:6])
		day, _ = strconv.Atoi(s[6:8])
		dateLen = 8
	} else {
		return time.Time{}, false, false
	}
	if !validDate(year, month, day) {
		return time.Time{}, false, false
	}
	if len(s) == dateLen {
		return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC), false, true
	}
	// 分隔符：扩展日期可任意单字符；basic 日期需 T 或非数字分隔。
	sep := s[dateLen]
	if sep >= '0' && sep <= '9' {
		if dateLen == 10 {
			return time.Time{}, false, false
		}
		// basic 日期后紧跟时间不允许（除非 T 已被处理）。
		return time.Time{}, false, false
	}
	pos := dateLen + 1
	rest := s[pos:]
	if rest == "" {
		return time.Time{}, false, false
	}
	// basic 日期只接受 T/空格 以避免把纯数字误判；扩展日期接受任意分隔符。
	if dateLen == 8 && sep != 'T' && sep != 't' && sep != ' ' {
		return time.Time{}, false, false
	}
	// 时间部分：HH 或 HH:MM[:SS[.f]] 或 HHMM(SS)... 或 HH:MM(:SS)。
	if len(rest) < 2 || !isDigits(rest[:2]) {
		return time.Time{}, false, false
	}
	hour, _ := strconv.Atoi(rest[:2])
	pos = 2
	rest = rest[pos:]
	var minute, second, micro int
	// 若下一位是 ':' / '.' / ',' / '+' / '-' / 结束 → 仅小时。
	basicTime := false
	if len(rest) > 0 && rest[0] != ':' && rest[0] != '.' && rest[0] != ',' && rest[0] != '+' && rest[0] != '-' && rest[0] != 'Z' && rest[0] != 'z' {
		basicTime = true
	}
	if len(rest) > 0 && (rest[0] == ':' || basicTime) {
		if rest[0] == ':' {
			rest = rest[1:]
			if len(rest) < 2 || !isDigits(rest[:2]) {
				return time.Time{}, false, false
			}
			minute, _ = strconv.Atoi(rest[:2])
			rest = rest[2:]
			if len(rest) > 0 && rest[0] == ':' {
				rest = rest[1:]
				if len(rest) < 2 || !isDigits(rest[:2]) {
					return time.Time{}, false, false
				}
				second, _ = strconv.Atoi(rest[:2])
				rest = rest[2:]
			}
		} else {
			if len(rest) < 2 || !isDigits(rest[:2]) {
				return time.Time{}, false, false
			}
			minute, _ = strconv.Atoi(rest[:2])
			rest = rest[2:]
			if len(rest) >= 2 && isDigits(rest[:2]) {
				second, _ = strconv.Atoi(rest[:2])
				rest = rest[2:]
			}
		}
	}
	if len(rest) > 0 && (rest[0] == '.' || rest[0] == ',') {
		rest = rest[1:]
		start := 0
		for start < len(rest) && rest[start] >= '0' && rest[start] <= '9' {
			start++
		}
		if start == 0 {
			return time.Time{}, false, false
		}
		digits := rest[:start]
		rest = rest[start:]
		if len(digits) > 6 {
			// Python fromisoformat 支持任意位小数，截断到微秒（不做四舍五入）。
			digits = digits[:6]
		}
		for len(digits) < 6 {
			digits += "0"
		}
		micro, _ = strconv.Atoi(digits)
	}
	offset := 0
	hasOffset := false
	if rest != "" {
		if rest == "Z" || rest == "z" {
			hasOffset = true
			rest = ""
		} else if rest[0] == '+' || rest[0] == '-' {
			sign := 1
			if rest[0] == '-' {
				sign = -1
			}
			rest = rest[1:]
			if len(rest) < 2 || !isDigits(rest[:2]) {
				return time.Time{}, false, false
			}
			oh, _ := strconv.Atoi(rest[:2])
			rest = rest[2:]
			om, os := 0, 0
			if len(rest) > 0 && rest[0] == ':' {
				rest = rest[1:]
				if len(rest) < 2 || !isDigits(rest[:2]) {
					return time.Time{}, false, false
				}
				om, _ = strconv.Atoi(rest[:2])
				rest = rest[2:]
				if len(rest) > 0 && rest[0] == ':' {
					rest = rest[1:]
					if len(rest) < 2 || !isDigits(rest[:2]) {
						return time.Time{}, false, false
					}
					os, _ = strconv.Atoi(rest[:2])
					rest = rest[2:]
				}
			} else if len(rest) >= 2 {
				if !isDigits(rest[:2]) {
					return time.Time{}, false, false
				}
				om, _ = strconv.Atoi(rest[:2])
				rest = rest[2:]
				if len(rest) >= 2 && isDigits(rest[:2]) {
					os, _ = strconv.Atoi(rest[:2])
					rest = rest[2:]
				}
			}
			if len(rest) > 0 && (rest[0] == '.' || rest[0] == ',') {
				rest = rest[1:]
				start := 0
				for start < len(rest) && rest[start] >= '0' && rest[start] <= '9' {
					start++
				}
				if start == 0 {
					return time.Time{}, false, false
				}
				rest = rest[start:]
			}
			if oh > 23 || om > 59 || os > 59 {
				return time.Time{}, false, false
			}
			offset = sign * (oh*3600 + om*60 + os)
			hasOffset = true
		} else {
			return time.Time{}, false, false
		}
	}
	if rest != "" || !validTime(hour, minute, second) {
		return time.Time{}, false, false
	}
	if hasOffset {
		return time.Date(year, time.Month(month), day, hour, minute, second, micro*1000, fixedLocation(offset)), true, true
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, micro*1000, time.UTC), false, true
}

// ApplyMapping 对齐 transformer.apply_mapping。
func ApplyMapping(rows []ParsedRow, mapping ImportFieldMapping) ([]ImportTransaction, []ImportError, []ParseWarning) {
	txs := make([]ImportTransaction, 0, len(rows))
	errorsList := make([]ImportError, 0)
	warnings := make([]ParseWarning, 0)
	if !mapping.RequiredComplete() {
		var missing []string
		if mapping.TxType == nil || *mapping.TxType == "" {
			missing = append(missing, "tx_type")
		}
		if mapping.Amount == nil || *mapping.Amount == "" {
			missing = append(missing, "amount")
		}
		if mapping.HappenedAt == nil || *mapping.HappenedAt == "" {
			missing = append(missing, "happened_at")
		}
		if mapping.CategoryName == nil || *mapping.CategoryName == "" {
			missing = append(missing, "category_name")
		}
		errorsList = append(errorsList, ImportError{
			Code:      "PARSE_MAPPING_INCOMPLETE",
			RowNumber: 0,
			Message:   "required mapping fields missing: " + strings.Join(missing, ", "),
		})
		return txs, errorsList, warnings
	}
	for _, row := range rows {
		tx, rerr := transformRow(row, mapping)
		if rerr != nil {
			field := rerr.fieldName
			errorsList = append(errorsList, ImportError{
				Code:      rerr.code,
				RowNumber: row.RowNumber,
				Message:   rerr.message,
				RawLine:   row.RawLine,
				FieldName: &field,
			})
			continue
		}
		if tx != nil {
			txs = append(txs, *tx)
		}
	}
	return txs, errorsList, warnings
}

func transformRow(row ParsedRow, mapping ImportFieldMapping) (*ImportTransaction, *rowError) {
	cells := row.Cells
	cell := func(col *string) string {
		if col == nil || *col == "" {
			return ""
		}
		return strings.TrimSpace(cells[*col])
	}
	rawType := cell(mapping.TxType)
	txType, ok := ParseTxType(rawType, mapping.ExpenseIsNegative)
	if !ok {
		return nil, &rowError{code: "PARSE_INVALID_FIELD", fieldName: "tx_type",
			message: fmt.Sprintf("unrecognized tx_type %s", pyReprString(rawType))}
	}
	rawAmount := cell(mapping.Amount)
	if rawAmount == "" {
		return nil, &rowError{code: "PARSE_MISSING_REQUIRED", fieldName: "amount", message: "amount is empty"}
	}
	amountDec, signImpliesExpense, err := ParseAmount(rawAmount, mapping.StripCurrencySymbols)
	if err != nil {
		return nil, &rowError{code: "PARSE_INVALID_FIELD", fieldName: "amount", message: err.Error()}
	}
	if mapping.ExpenseIsNegative && signImpliesExpense {
		txType = "expense"
	}
	amount := amountDec
	if mapping.ExpenseIsNegative {
		amount = amountDec.Abs()
	}
	if amount.IsNegative() && !mapping.ExpenseIsNegative {
		amount = amount.Abs()
		if txType != "transfer" {
			txType = "expense"
		}
	}

	rawDT := cell(mapping.HappenedAt)
	if rawDT == "" {
		return nil, &rowError{code: "PARSE_MISSING_REQUIRED", fieldName: "happened_at", message: "happened_at is empty"}
	}
	dt := ParseDatetime(rawDT, mapping.DatetimeFormat, mapping.TZOffsetMinutes)
	if dt == nil {
		return nil, &rowError{code: "PARSE_INVALID_FIELD", fieldName: "happened_at",
			message: fmt.Sprintf("could not parse datetime %s", pyReprString(rawDT))}
	}

	opt := func(col *string) *string {
		if col == nil || *col == "" {
			return nil
		}
		v := strings.TrimSpace(cells[*col])
		if v == "" {
			return nil
		}
		return &v
	}
	tagNames := make([]string, 0)
	for _, tagCol := range mapping.Tags {
		v := strings.TrimSpace(cells[tagCol])
		if v == "" {
			continue
		}
		for _, piece := range tagSplitRe.Split(v, -1) {
			piece = strings.TrimSpace(piece)
			if piece == "" {
				continue
			}
			dup := slices.Contains(tagNames, piece)
			if !dup {
				tagNames = append(tagNames, piece)
			}
		}
	}

	catValue := opt(mapping.CategoryName)
	subValue := opt(mapping.SubcategoryName)
	var txCategoryName, txParentName *string
	if subValue != nil {
		txCategoryName = subValue
		txParentName = catValue
	} else {
		txCategoryName = catValue
		txParentName = nil
	}

	var currencyCode *string
	if rawCurrency := opt(mapping.Currency); rawCurrency != nil && currencyISORe.MatchString(*rawCurrency) {
		upper := strings.ToUpper(*rawCurrency)
		currencyCode = &upper
	}

	return &ImportTransaction{
		TxType:             txType,
		Amount:             amount,
		HappenedAt:         *dt,
		CurrencyCode:       currencyCode,
		Note:               opt(mapping.Note),
		CategoryName:       txCategoryName,
		ParentCategoryName: txParentName,
		AccountName:        opt(mapping.AccountName),
		FromAccountName:    opt(mapping.FromAccountName),
		ToAccountName:      opt(mapping.ToAccountName),
		TagNames:           tagNames,
		SourceRowNumber:    row.RowNumber,
		SourceRawLine:      row.RawLine,
	}, nil
}
