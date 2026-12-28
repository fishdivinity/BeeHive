package backup

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronField 是解析后的一个 5 字段 cron 表达式字段。
type cronField struct {
	values map[int]bool
	// last 仅 day-of-month 支持 "last"。
	last bool
}

func (f cronField) matches(v int) bool {
	return f.values[v]
}

// CronExpr 是标准 5 字段 crontab 表达式（分 时 日 月 周）。
// 周字段遵循 APScheduler 约定：mon=0 … sun=6（不是 Vixie cron 的 sun=0）。
type CronExpr struct {
	raw     string
	minute  cronField
	hour    cronField
	day     cronField
	month   cronField
	weekday cronField
}

var monthNames = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}

var weekdayNames = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

func monthIndex(name string) int {
	for i, n := range monthNames {
		if n == name {
			return i + 1
		}
	}
	return 0
}

func weekdayIndex(name string) int {
	for i, n := range weekdayNames {
		if n == name {
			return i
		}
	}
	return -1
}

// pyReprString 近似 Python repr(str)，用于对齐 APScheduler 的 "Error validating expression {expr!r}"。
func pyReprString(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
}

func wrapValidate(expr string, err error) error {
	return fmt.Errorf("Error validating expression %s: %s", pyReprString(expr), err.Error())
}

// parseDigits 解析纯 ASCII 数字 token（APScheduler 正则 \d+，不接受 +5，溢出时显式报错）。
func parseDigits(tok string) (int, bool) {
	if tok == "" {
		return 0, false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, false
	}
	return v, true
}

func isLowerLetters(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// compileCronPart 按 APScheduler 3.11.2 BaseField.compile_expression 的编译器顺序解析单个逗号分段。
func compileCronPart(part, field string, min, max int, kind string, out *cronField) error {
	lower := strings.ToLower(part)

	// 1) AllExpression: \*(?:/(?P<step>\d+))?$
	if strings.HasPrefix(lower, "*") {
		rest := lower[1:]
		if rest == "" || (strings.HasPrefix(rest, "/") && isDigitsOnly(rest[1:])) {
			step := 0
			if strings.HasPrefix(rest, "/") {
				step, _ = strconv.Atoi(rest[1:])
				if step == 0 {
					return fmt.Errorf("Increment must be higher than 0")
				}
			}
			valueRange := max - min
			if step != 0 && step > valueRange {
				return wrapValidate(part, fmt.Errorf("the step value (%d) is higher than the total range of the expression (%d)", step, valueRange))
			}
			if step == 0 {
				step = 1
			}
			for v := min; v <= max; v += step {
				out.values[v] = true
			}
			return nil
		}
	}

	// 2) RangeExpression: (?P<first>\d+)(?:-(?P<last>\d+))?(?:/(?P<step>\d+))?$
	if first, last, step, lastSet, stepSet, ok := matchNumericRange(lower); ok {
		if stepSet && step == 0 {
			return fmt.Errorf("Increment must be higher than 0")
		}
		if !lastSet && !stepSet {
			last = first
			lastSet = true
		}
		if lastSet && first > last {
			return fmt.Errorf("The minimum value in a range must not be higher than the maximum")
		}
		// AllExpression.validate_range 先于 Range 边界校验。
		valueRange := max - min
		if stepSet && step > valueRange {
			return wrapValidate(part, fmt.Errorf("the step value (%d) is higher than the total range of the expression (%d)", step, valueRange))
		}
		if first < min {
			return wrapValidate(part, fmt.Errorf("the first value (%d) is lower than the minimum value (%d)", first, min))
		}
		if lastSet && last > max {
			return wrapValidate(part, fmt.Errorf("the last value (%d) is higher than the maximum value (%d)", last, max))
		}
		// Python: (self.last or MAX_VALUES[field]) - self.first —— last==0 被当成 falsy 用 MAX。
		effectiveLast := max
		if lastSet && last != 0 {
			effectiveLast = last
		}
		rangeEnd := effectiveLast
		if lastSet {
			rangeEnd = last
		}
		if stepSet && step > effectiveLast-first {
			return wrapValidate(part, fmt.Errorf("the step value (%d) is higher than the total range of the expression (%d)", step, effectiveLast-first))
		}
		stepVal := 1
		if stepSet {
			if step == 0 {
				return fmt.Errorf("Increment must be higher than 0")
			}
			stepVal = step
		}
		for v := first; v <= rangeEnd; v += stepVal {
			out.values[v] = true
		}
		return nil
	}

	// 3) 字段特有命名范围（MonthRangeExpression / WeekdayRangeExpression 无 $ 锚点，前缀匹配会覆盖 /step 与残余）。
	if kind == "month" || kind == "day_of_week" {
		first, last, lastSet, ok := matchNamedRange(lower)
		if ok {
			var firstNum, lastNum int
			if kind == "month" {
				firstNum = monthIndex(first)
				if firstNum == 0 {
					return fmt.Errorf("Invalid month name %q", first)
				}
				if lastSet {
					lastNum = monthIndex(last)
					if lastNum == 0 {
						return fmt.Errorf("Invalid month name %q", last)
					}
				}
			} else {
				firstNum = weekdayIndex(first)
				if firstNum < 0 {
					return fmt.Errorf("Invalid weekday name %q", first)
				}
				if lastSet {
					lastNum = weekdayIndex(last)
					if lastNum < 0 {
						return fmt.Errorf("Invalid weekday name %q", last)
					}
				}
			}
			if !lastSet {
				lastNum = firstNum
				lastSet = true
			}
			if firstNum > lastNum {
				return fmt.Errorf("The minimum value in a range must not be higher than the maximum")
			}
			if firstNum < min {
				return wrapValidate(part, fmt.Errorf("the first value (%d) is lower than the minimum value (%d)", firstNum, min))
			}
			if lastNum > max {
				return wrapValidate(part, fmt.Errorf("the last value (%d) is higher than the maximum value (%d)", lastNum, max))
			}
			for v := firstNum; v <= lastNum; v++ {
				out.values[v] = true
			}
			return nil
		}
	}

	// 4) DayOfMonthField 的 LastDayOfMonthExpression: re.compile(r"last", re.IGNORECASE) 无 $ 前缀匹配。
	if kind == "day" && strings.HasPrefix(lower, "last") {
		out.last = true
		return nil
	}

	return fmt.Errorf("Unrecognized expression %q for field %q", part, field)
}

func isDigitsOnly(s string) bool {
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

// matchNumericRange 匹配 `first[-last][/step]` 完整 token。
func matchNumericRange(s string) (first, last, step int, lastSet, stepSet, ok bool) {
	before, after, hasStep := strings.Cut(s, "/")
	base := s
	stepText := ""
	if hasStep {
		base = before
		stepText = after
		if !isDigitsOnly(stepText) {
			return
		}
		step, _ = strconv.Atoi(stepText)
		stepSet = true
	}
	if dash := strings.IndexByte(base, '-'); dash >= 0 {
		ft := base[:dash]
		lt := base[dash+1:]
		if !isDigitsOnly(ft) || !isDigitsOnly(lt) {
			return
		}
		first, _ = strconv.Atoi(ft)
		last, _ = strconv.Atoi(lt)
		lastSet = true
	} else {
		if !isDigitsOnly(base) {
			return
		}
		first, _ = strconv.Atoi(base)
	}
	return first, last, step, lastSet, stepSet, true
}

// matchNamedRange 匹配开头 `[a-z]+(-[a-z]+)?`（忽略其后残余）。
func matchNamedRange(s string) (first, last string, lastSet, ok bool) {
	i := 0
	for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
		i++
	}
	if i == 0 {
		return "", "", false, false
	}
	first = s[:i]
	if i < len(s) && s[i] == '-' {
		j := i + 1
		for j < len(s) && s[j] >= 'a' && s[j] <= 'z' {
			j++
		}
		if j > i+1 {
			last = s[i+1 : j]
			lastSet = true
		}
	}
	return first, last, lastSet, true
}

func parseCronFieldToken(expr, field string, min, max int, kind string) (cronField, error) {
	out := cronField{values: map[int]bool{}}
	if expr == "" {
		return out, fmt.Errorf("Unrecognized expression %q for field %q", "", field)
	}
	for part := range strings.SplitSeq(expr, ",") {
		if err := compileCronPart(part, field, min, max, kind, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// ParseCrontab 解析 5 字段 cron 表达式（对齐 APScheduler 3.11.2 CronTrigger.from_crontab）。
func ParseCrontab(expr string) (*CronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("Wrong number of fields; got %d, expected 5", len(fields))
	}
	c := &CronExpr{raw: expr}
	var err error
	// 校验顺序对齐 CronTrigger __init__ 的 FIELD_NAMES：month, day, day_of_week, hour, minute。
	if c.month, err = parseCronFieldToken(fields[3], "month", 1, 12, "month"); err != nil {
		return nil, err
	}
	if c.day, err = parseCronFieldToken(fields[2], "day", 1, 31, "day"); err != nil {
		return nil, err
	}
	if c.weekday, err = parseCronFieldToken(fields[4], "day_of_week", 0, 6, "day_of_week"); err != nil {
		return nil, err
	}
	if c.hour, err = parseCronFieldToken(fields[1], "hour", 0, 23, "hour"); err != nil {
		return nil, err
	}
	if c.minute, err = parseCronFieldToken(fields[0], "minute", 0, 59, "minute"); err != nil {
		return nil, err
	}
	return c, nil
}

func lastDayOfMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func (c *CronExpr) dayMatches(t time.Time) bool {
	domMatch := c.day.matches(t.Day()) || (c.day.last && t.Day() == lastDayOfMonth(t.Year(), t.Month()))
	// Go Weekday: Sunday=0..Saturday=6；APScheduler: Monday=0..Sunday=6。
	dow := (int(t.Weekday()) + 6) % 7
	dowMatch := c.weekday.matches(dow)
	// APScheduler CronTrigger：day 与 day_of_week 都受限时取交集（AND），与 Vixie cron 的 OR 不同。
	return domMatch && dowMatch
}

// Next 返回 >= after 的下一次触发时间（在 loc 时区计算并按分钟粒度对齐）。
// 无匹配（如 2 月 31 日）返回零值 false；搜索上限为公历 400 年周期。
func (c *CronExpr) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	local := after.In(loc)
	candidate := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, loc)
	if candidate.Before(after) {
		candidate = candidate.Add(time.Minute)
	}
	limit := after.AddDate(400, 0, 0)
	for candidate.Before(limit) {
		if !c.month.matches(int(candidate.Month())) {
			y, m, _ := candidate.Date()
			candidate = time.Date(y, m+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.dayMatches(candidate) {
			y, m, d := candidate.Date()
			candidate = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
			continue
		}
		if c.hour.matches(candidate.Hour()) && c.minute.matches(candidate.Minute()) {
			return candidate, true
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, false
}
