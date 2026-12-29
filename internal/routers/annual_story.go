package routers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"

	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
)

var (
	errAnnualEmptyYear   = errors.New("年度统计期尚无数据")
	errAnnualProblem     = errors.New("年度报告数据无效")
	errAnnualInvalidZone = errors.New("无效时区")
)

// annualStoryBounds 是账本统计年的边界。统计年从给定年份 1 月的 month_start_day 起算，
// 到次年同一天为止；上一年比较期按同一月起始日截断。
type annualStoryBounds struct {
	previousStart time.Time
	previousEnd   time.Time
	start         time.Time
	cutoff        time.Time
	stop          time.Time
}

func annualDaysInMonth(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func annualDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func annualStoryBoundsAt(year, startDay int, loc *time.Location, now time.Time) (annualStoryBounds, error) {
	if startDay < 1 || startDay > 28 || year <= 1900 || year >= 9998 {
		return annualStoryBounds{}, errAnnualProblem
	}
	start := time.Date(year, time.January, startDay, 0, 0, 0, 0, loc)
	stop := time.Date(year+1, time.January, startDay, 0, 0, 0, 0, loc)
	cutoff := stop
	if localNow := now.In(loc); localNow.Before(stop) {
		cutoff = localNow
	}
	if !cutoff.After(start) {
		return annualStoryBounds{}, errAnnualEmptyYear
	}
	previousStart := time.Date(year-1, time.January, startDay, 0, 0, 0, 0, loc)
	lastDay := annualDaysInMonth(cutoff.Year()-1, int(cutoff.Month()))
	previousDay := min(cutoff.Day(), lastDay)
	previousEnd := time.Date(
		cutoff.Year()-1, cutoff.Month(), previousDay,
		cutoff.Hour(), cutoff.Minute(), cutoff.Second(), cutoff.Nanosecond(), loc,
	)
	return annualStoryBounds{
		previousStart: previousStart,
		previousEnd:   previousEnd,
		start:         start,
		cutoff:        cutoff,
		stop:          stop,
	}, nil
}

// annualMoneyMinor 按币种小数位做 HALF_UP 取整。值来自 SQLite REAL，
// 先按 Python Decimal(str(value)) 的十进制展开再做精确有理数运算，避免二进制尾差。
func annualMoneyMinor(value float64, scale int64) (int64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1e15 {
		return 0, errAnnualProblem
	}
	number, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	if !ok {
		return 0, errAnnualProblem
	}
	number.Mul(number, big.NewRat(scale, 1))
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(number.Num(), number.Denom(), remainder)
	// 金额已限定为非负，HALF_UP 即“余数达到一半就进位”。
	remainder.Lsh(remainder, 1)
	if remainder.Cmp(number.Denom()) >= 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return 0, errAnnualProblem
	}
	return quotient.Int64(), nil
}

// annualSumCap 只用于把溢出累加器饱和到远超安全精度的值；
// 结果仍会经过 2^52 的安全精度检查并报错，饱和不会改变成功路径的数值。
const annualSumCap = int64(1) << 53

const annualMaxSafeSum = int64(1) << 52

func annualAddCap(left, right int64) int64 {
	if left >= annualSumCap || right >= annualSumCap || left > annualSumCap-right {
		return annualSumCap
	}
	return left + right
}

func annualCurrencyDigits(currency string) int {
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 3
	case "CLF", "UYW":
		return 4
	default:
		return 2
	}
}

func annualScale(digits int) int64 {
	scale := int64(1)
	for range digits {
		scale *= 10
	}
	return scale
}

func annualSafeLabel(text string) string {
	var builder strings.Builder
	for _, r := range text {
		if unicode.IsPrint(r) {
			builder.WriteRune(r)
		}
	}
	clean := strings.TrimSpace(builder.String())
	if runes := []rune(clean); len(runes) > 16 {
		clean = string(runes[:16])
	}
	if clean == "" {
		return "未分类"
	}
	return clean
}

type annualStoryCategory struct {
	Name  string `json:"name"`
	Minor string `json:"minor"`
	Count int64  `json:"count"`
}

type annualGroup struct {
	minor int64
	count int64
}

func annualExpenseBreakdown(groups map[string]annualGroup) []annualStoryCategory {
	type orderedGroup struct {
		name  string
		minor int64
		count int64
	}
	ordered := make([]orderedGroup, 0, len(groups))
	for name, group := range groups {
		ordered = append(ordered, orderedGroup{name: name, minor: group.minor, count: group.count})
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].minor != ordered[j].minor {
			return ordered[i].minor > ordered[j].minor
		}
		return ordered[i].name < ordered[j].name
	})
	if len(ordered) > 5 {
		combined := orderedGroup{name: "其余分类"}
		for _, entry := range ordered[4:] {
			combined.minor = annualAddCap(combined.minor, entry.minor)
			combined.count += entry.count
		}
		ordered = append(ordered[:4], combined)
	}
	out := make([]annualStoryCategory, 0, len(ordered))
	for _, entry := range ordered {
		out = append(out, annualStoryCategory{
			Name:  annualSafeLabel(entry.name),
			Minor: strconv.FormatInt(entry.minor, 10),
			Count: entry.count,
		})
	}
	return out
}

type annualCategoryRow struct {
	syncID           string
	name             string
	nameTrim         string
	kindRaw          sql.NullString
	kindTrim         string
	level            sql.NullInt64
	parentSyncIDTrim string
	parentNameRaw    string
	parentNameTrim   string
}

func annualLevelOrOne(level sql.NullInt64) int {
	if !level.Valid || level.Int64 == 0 {
		return 1
	}
	return int(level.Int64)
}

func annualLevelIsTwo(level sql.NullInt64) bool {
	return level.Valid && level.Int64 == 2
}

func annualNullStringsEqual(left, right sql.NullString) bool {
	if left.Valid != right.Valid {
		return false
	}
	return !left.Valid || left.String == right.String
}

type annualNameKind struct {
	name string
	kind string
}

type annualCategoryHierarchy struct {
	bySyncID       map[string]*annualCategoryRow
	byNameKind     map[annualNameKind]*annualCategoryRow
	byName         map[string][]*annualCategoryRow
	parentBySyncID map[string]*annualCategoryRow
}

func buildAnnualCategoryHierarchy(rows []annualCategoryRow) annualCategoryHierarchy {
	hierarchy := annualCategoryHierarchy{
		bySyncID:       make(map[string]*annualCategoryRow, len(rows)),
		byNameKind:     make(map[annualNameKind]*annualCategoryRow, len(rows)),
		byName:         make(map[string][]*annualCategoryRow, len(rows)),
		parentBySyncID: make(map[string]*annualCategoryRow),
	}
	rootsByNameKind := make(map[annualNameKind][]*annualCategoryRow)
	for i := range rows {
		row := &rows[i]
		if row.syncID != "" {
			hierarchy.bySyncID[row.syncID] = row
		}
		if row.nameTrim == "" {
			continue
		}
		if row.kindTrim != "" {
			key := annualNameKind{name: row.nameTrim, kind: row.kindTrim}
			if _, exists := hierarchy.byNameKind[key]; !exists {
				hierarchy.byNameKind[key] = row
			}
			if annualLevelOrOne(row.level) == 1 && row.parentSyncIDTrim == "" {
				rootsByNameKind[key] = append(rootsByNameKind[key], row)
			}
		}
		hierarchy.byName[row.nameTrim] = append(hierarchy.byName[row.nameTrim], row)
	}
	for i := range rows {
		row := &rows[i]
		if row.syncID == "" || !annualLevelIsTwo(row.level) {
			continue
		}
		var parent *annualCategoryRow
		if row.parentSyncIDTrim != "" && row.parentSyncIDTrim != row.syncID {
			if candidate := hierarchy.bySyncID[row.parentSyncIDTrim]; candidate != nil &&
				annualLevelOrOne(candidate.level) == 1 &&
				annualNullStringsEqual(candidate.kindRaw, row.kindRaw) {
				parent = candidate
			}
		}
		if parent == nil && row.parentNameTrim != "" && row.kindTrim != "" {
			key := annualNameKind{name: row.parentNameTrim, kind: row.kindTrim}
			var matches []*annualCategoryRow
			for _, candidate := range rootsByNameKind[key] {
				if candidate.syncID != row.syncID {
					matches = append(matches, candidate)
				}
			}
			if len(matches) == 1 {
				parent = matches[0]
			}
		}
		if parent != nil {
			hierarchy.parentBySyncID[row.syncID] = parent
		}
	}
	return hierarchy
}

func (h *annualCategoryHierarchy) resolveTxCategory(syncID, name, kind string) (*annualCategoryRow, *annualCategoryRow) {
	var category *annualCategoryRow
	if sid := strings.TrimSpace(syncID); sid != "" {
		category = h.bySyncID[sid]
	} else {
		name = strings.TrimSpace(name)
		kind = strings.TrimSpace(kind)
		if name != "" && kind != "" {
			category = h.byNameKind[annualNameKind{name: name, kind: kind}]
		}
		if category == nil && name != "" {
			if matches := h.byName[name]; len(matches) == 1 {
				category = matches[0]
			}
		}
	}
	if category == nil {
		return nil, nil
	}
	return category, h.parentBySyncID[category.syncID]
}

func annualCategoryLabel(hierarchy *annualCategoryHierarchy, txType string, syncID, name, kind sql.NullString) string {
	originalName := name.String
	kindArg := kind.String
	if kindArg == "" {
		kindArg = txType
	}
	category, parent := hierarchy.resolveTxCategory(syncID.String, originalName, kindArg)
	label := originalName
	if category != nil {
		switch {
		case parent != nil && parent.name != "":
			label = parent.name
		case annualLevelIsTwo(category.level) && category.parentNameRaw != "":
			label = category.parentNameRaw
		case category.name != "":
			label = category.name
		}
	}
	return label
}

type annualStoryRow struct {
	TxType           string
	Amount           float64
	NativeAmount     sql.NullFloat64
	CurrencyCode     sql.NullString
	HappenedAt       time.Time
	CategorySyncID   sql.NullString
	CategoryName     sql.NullString
	CategoryKind     sql.NullString
	ExcludeFromStats bool
}

type annualStoryPayload struct {
	Schema       int                   `json:"schema"`
	Source       string                `json:"source"`
	Year         int                   `json:"year"`
	Currency     string                `json:"currency"`
	Digits       int                   `json:"digits"`
	Zone         string                `json:"zone"`
	Start        string                `json:"start"`
	FirstDay     int                   `json:"firstDay"`
	Through      string                `json:"through"`
	FullYear     bool                  `json:"fullYear"`
	Missing      int                   `json:"missing"`
	Days         []int                 `json:"days"`
	Hours        []int                 `json:"hours"`
	Entries      int                   `json:"entries"`
	Active       int                   `json:"active"`
	IncomeCount  int                   `json:"incomeCount"`
	ExpenseCount int                   `json:"expenseCount"`
	MonthlyDays  []int                 `json:"monthlyDays"`
	MonthCount   int                   `json:"monthCount"`
	Months       [][]string            `json:"months"`
	Categories   []annualStoryCategory `json:"categories"`
	Totals       []string              `json:"totals"`
	Previous     []string              `json:"previous"`
}

type annualPreviewOut struct {
	Active  int `json:"active"`
	Entries int `json:"entries"`
}

type annualRollupState struct {
	currency      string
	digits        int
	scale         int64
	firstDay      int
	hierarchy     *annualCategoryHierarchy
	year          int
	zoneName      string
	loc           *time.Location
	bounds        annualStoryBounds
	totals        [12][2]int64
	previous      [2]int64
	previousCount int
	monthlyDays   []int
	startDate     time.Time
	daily         []int
	clock         []int
	groups        map[string]annualGroup
	incomeCount   int
	expenseCount  int
	missing       int
	missingPrior  int
}

func newAnnualRollupState(
	ledgerCurrency string,
	firstDay int,
	hierarchy *annualCategoryHierarchy,
	year int,
	zoneName string,
	loc *time.Location,
	bounds annualStoryBounds,
) (*annualRollupState, error) {
	currency := strings.ToUpper(ledgerCurrency)
	if len(currency) != 3 {
		return nil, errAnnualProblem
	}
	for i := range len(currency) {
		if currency[i] < 'A' || currency[i] > 'Z' {
			return nil, errAnnualProblem
		}
	}
	digits := annualCurrencyDigits(currency)
	startDate := annualDate(bounds.start)
	stopDate := annualDate(bounds.stop)
	return &annualRollupState{
		currency:    currency,
		digits:      digits,
		scale:       annualScale(digits),
		firstDay:    firstDay,
		hierarchy:   hierarchy,
		year:        year,
		zoneName:    zoneName,
		loc:         loc,
		bounds:      bounds,
		monthlyDays: make([]int, 12),
		startDate:   startDate,
		daily:       make([]int, int(stopDate.Sub(startDate)/(24*time.Hour))),
		clock:       make([]int, 24),
		groups:      make(map[string]annualGroup),
	}, nil
}

func (s *annualRollupState) add(row annualStoryRow) error {
	if (row.TxType != "income" && row.TxType != "expense") || row.ExcludeFromStats {
		return nil
	}
	at := row.HappenedAt.In(s.loc)
	earlier := !at.Before(s.bounds.previousStart) && at.Before(s.bounds.previousEnd)
	inYear := !at.Before(s.bounds.start) && at.Before(s.bounds.cutoff)
	if !earlier && !inYear {
		return nil
	}
	var value float64
	if row.NativeAmount.Valid {
		value = row.NativeAmount.Float64
	} else {
		code := row.CurrencyCode.String
		if !row.CurrencyCode.Valid || code == "" {
			code = s.currency
		}
		if strings.ToUpper(code) != s.currency {
			if earlier {
				s.missingPrior++
			} else {
				s.missing++
			}
			value = 0
		} else {
			value = row.Amount
		}
	}
	minor, err := annualMoneyMinor(value, s.scale)
	if err != nil {
		return err
	}
	kind := 0
	if row.TxType == "expense" {
		kind = 1
	}
	if earlier {
		s.previous[kind] = annualAddCap(s.previous[kind], minor)
		s.previousCount++
		return nil
	}
	month := (at.Year()-s.year)*12 + int(at.Month()) - 1
	if at.Day() < s.firstDay {
		month--
	}
	index := int(annualDate(at).Sub(s.startDate) / (24 * time.Hour))
	if month < 0 || month >= 12 || index < 0 || index >= len(s.daily) {
		return errAnnualProblem
	}
	if s.daily[index] == 0 {
		s.monthlyDays[month]++
	}
	s.daily[index]++
	s.totals[month][kind] = annualAddCap(s.totals[month][kind], minor)
	if kind == 1 {
		s.expenseCount++
		s.clock[at.Hour()]++
		label := annualCategoryLabel(s.hierarchy, row.TxType, row.CategorySyncID, row.CategoryName, row.CategoryKind)
		if label == "" {
			label = "未分类"
		}
		group := s.groups[label]
		group.minor = annualAddCap(group.minor, minor)
		group.count++
		s.groups[label] = group
	} else {
		s.incomeCount++
	}
	return nil
}

func (s *annualRollupState) finish() (annualStoryPayload, error) {
	currency := s.currency
	digits := s.digits
	firstDay := s.firstDay
	year := s.year
	zoneName := s.zoneName
	loc := s.loc
	bounds := s.bounds
	totals := s.totals
	previous := s.previous
	previousCount := s.previousCount
	monthlyDays := s.monthlyDays
	daily := s.daily
	clock := s.clock
	groups := s.groups
	incomeCount := s.incomeCount
	expenseCount := s.expenseCount
	missing := s.missing
	missingPrior := s.missingPrior
	entries := 0
	activeDays := 0
	for _, count := range daily {
		entries += count
		if count != 0 {
			activeDays++
		}
	}
	monthlyDayTotal := 0
	for _, count := range monthlyDays {
		monthlyDayTotal += count
	}
	clockTotal := 0
	for _, count := range clock {
		clockTotal += count
	}
	expenseTotal := int64(0)
	for _, pair := range totals {
		expenseTotal = annualAddCap(expenseTotal, pair[1])
	}
	groupTotal := int64(0)
	for _, group := range groups {
		groupTotal = annualAddCap(groupTotal, group.minor)
	}
	if entries != incomeCount+expenseCount ||
		monthlyDayTotal != activeDays ||
		clockTotal != expenseCount ||
		groupTotal != expenseTotal {
		return annualStoryPayload{}, errAnnualProblem
	}
	if entries == 0 {
		return annualStoryPayload{}, errAnnualEmptyYear
	}
	sums := [2]int64{}
	for _, pair := range totals {
		sums[0] = annualAddCap(sums[0], pair[0])
		sums[1] = annualAddCap(sums[1], pair[1])
	}
	if max(sums[0], sums[1], previous[0], previous[1]) > annualMaxSafeSum {
		return annualStoryPayload{}, errAnnualProblem
	}

	monthCount := 0
	for i := 1; i <= 12; i++ {
		monthStart := time.Date(year, time.Month(i), firstDay, 0, 0, 0, 0, loc)
		if monthStart.Before(bounds.cutoff) {
			monthCount++
		}
	}
	payload := annualStoryPayload{
		Schema:       1,
		Source:       "web",
		Year:         year,
		Currency:     currency,
		Digits:       digits,
		Zone:         zoneName,
		Start:        bounds.start.In(loc).Format("2006-01-02"),
		FirstDay:     firstDay,
		Through:      bounds.cutoff.Add(-time.Microsecond).In(loc).Format("2006-01-02"),
		FullYear:     bounds.cutoff.Equal(bounds.stop),
		Missing:      missing,
		Days:         daily,
		Hours:        clock,
		Entries:      entries,
		Active:       activeDays,
		IncomeCount:  incomeCount,
		ExpenseCount: expenseCount,
		MonthlyDays:  monthlyDays,
		MonthCount:   monthCount,
		Categories:   make([]annualStoryCategory, 0),
	}
	if missing == 0 {
		months := make([][]string, 12)
		for i := range 12 {
			months[i] = []string{
				strconv.FormatInt(totals[i][0], 10),
				strconv.FormatInt(totals[i][1], 10),
			}
		}
		payload.Months = months
		payload.Categories = annualExpenseBreakdown(groups)
		payload.Totals = []string{
			strconv.FormatInt(sums[0], 10),
			strconv.FormatInt(sums[1], 10),
		}
	}
	if previousCount > 0 && missing == 0 && missingPrior == 0 {
		payload.Previous = []string{
			strconv.FormatInt(previous[0], 10),
			strconv.FormatInt(previous[1], 10),
		}
	}
	return payload, nil
}

func annualRollup(
	rows []annualStoryRow,
	ledgerCurrency string,
	firstDay int,
	hierarchy *annualCategoryHierarchy,
	year int,
	zoneName string,
	loc *time.Location,
	bounds annualStoryBounds,
) (annualStoryPayload, error) {
	state, err := newAnnualRollupState(ledgerCurrency, firstDay, hierarchy, year, zoneName, loc, bounds)
	if err != nil {
		return annualStoryPayload{}, err
	}
	for _, row := range rows {
		if err := state.add(row); err != nil {
			return annualStoryPayload{}, err
		}
	}
	return state.finish()
}

type annualStoryLedger struct {
	ID            string
	OwnerID       string
	Currency      string
	MonthStartDay int
}

func loadAnnualStoryLedgerTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (annualStoryLedger, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT l.id, l.user_id, l.currency, l.month_start_day
		FROM ledgers l
		JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE l.external_id = ?
		ORDER BY l.created_at DESC, l.external_id ASC, l.id ASC`, userID, externalID)
	if err != nil {
		return annualStoryLedger{}, fmt.Errorf("查找年度故事账本：%w", err)
	}
	var candidates []annualStoryLedger
	for rows.Next() {
		var (
			ledger     annualStoryLedger
			currency   sql.NullString
			monthStart sql.NullInt64
		)
		if err := rows.Scan(&ledger.ID, &ledger.OwnerID, &currency, &monthStart); err != nil {
			_ = rows.Close()
			return annualStoryLedger{}, fmt.Errorf("扫描年度故事账本：%w", err)
		}
		ledger.Currency = currency.String
		if monthStart.Valid {
			ledger.MonthStartDay = int(monthStart.Int64)
		}
		candidates = append(candidates, ledger)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return annualStoryLedger{}, fmt.Errorf("读取年度故事账本：%w", err)
	}
	if err := rows.Close(); err != nil {
		return annualStoryLedger{}, fmt.Errorf("关闭年度故事账本游标：%w", err)
	}
	for _, ledger := range candidates {
		deleted, err := annualLedgerDeletedTx(ctx, tx, ledger.ID)
		if err != nil {
			return annualStoryLedger{}, err
		}
		if !deleted {
			return ledger, nil
		}
	}
	return annualStoryLedger{}, read.ErrLedgerNotFound
}

func annualLedgerDeletedTx(ctx context.Context, tx *sql.Tx, ledgerID string) (bool, error) {
	var action sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT action FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
		ORDER BY seq DESC LIMIT 1`, ledgerID).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读账本墓碑：%w", err)
	}
	return action.Valid && action.String == store.ActionDelete, nil
}

func loadAnnualCategoryHierarchyTx(ctx context.Context, tx *sql.Tx, ownerID string) (annualCategoryHierarchy, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, kind, level, parent_sync_id, parent_name
		FROM user_category_projection WHERE user_id = ?`, ownerID)
	if err != nil {
		return annualCategoryHierarchy{}, fmt.Errorf("查询年度分类：%w", err)
	}
	categories := make([]annualCategoryRow, 0)
	for rows.Next() {
		var (
			syncID, name, kind, parentSyncID, parentName sql.NullString
			level                                        sql.NullInt64
		)
		if err := rows.Scan(&syncID, &name, &kind, &level, &parentSyncID, &parentName); err != nil {
			_ = rows.Close()
			return annualCategoryHierarchy{}, fmt.Errorf("扫描年度分类：%w", err)
		}
		categories = append(categories, annualCategoryRow{
			syncID:           syncID.String,
			name:             name.String,
			nameTrim:         strings.TrimSpace(name.String),
			kindRaw:          kind,
			kindTrim:         strings.TrimSpace(kind.String),
			level:            level,
			parentSyncIDTrim: strings.TrimSpace(parentSyncID.String),
			parentNameRaw:    parentName.String,
			parentNameTrim:   strings.TrimSpace(parentName.String),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return annualCategoryHierarchy{}, fmt.Errorf("读取年度分类：%w", err)
	}
	if err := rows.Close(); err != nil {
		return annualCategoryHierarchy{}, fmt.Errorf("关闭年度分类游标：%w", err)
	}
	return buildAnnualCategoryHierarchy(categories), nil
}

func parseAnnualStoredTime(raw string) (time.Time, error) {
	if parsed, err := store.ParseTime(raw); err == nil {
		return parsed, nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析年度交易时间 %q", raw)
}

func loadAnnualStoryRowsTx(ctx context.Context, tx *sql.Tx, ledgerID string, bounds annualStoryBounds) ([]annualStoryRow, error) {
	out := make([]annualStoryRow, 0)
	err := streamAnnualStoryRowsTx(ctx, tx, ledgerID, bounds, func(row annualStoryRow) error {
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// streamAnnualStoryRowsTx 逐行消费年度交易，不把全年与同期交易同时留在内存里。
func streamAnnualStoryRowsTx(ctx context.Context, tx *sql.Tx, ledgerID string, bounds annualStoryBounds, fn func(annualStoryRow) error) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT tx_type, amount, native_amount, currency_code, happened_at,
			category_sync_id, category_name, category_kind, exclude_from_stats
		FROM read_tx_projection
		WHERE ledger_id = ? AND exclude_from_stats = 0 AND tx_type IN ('income', 'expense')
		  AND happened_at >= ? AND happened_at < ?`,
		ledgerID, store.FormatTime(bounds.previousStart), store.FormatTime(bounds.cutoff))
	if err != nil {
		return fmt.Errorf("查询年度交易：%w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			row           annualStoryRow
			happenedAtRaw string
			excluded      int64
		)
		if err := rows.Scan(
			&row.TxType, &row.Amount, &row.NativeAmount, &row.CurrencyCode, &happenedAtRaw,
			&row.CategorySyncID, &row.CategoryName, &row.CategoryKind, &excluded,
		); err != nil {
			return fmt.Errorf("扫描年度交易：%w", err)
		}
		parsed, err := parseAnnualStoredTime(happenedAtRaw)
		if err != nil {
			return err
		}
		row.HappenedAt = parsed
		row.ExcludeFromStats = excluded != 0
		if err := fn(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取年度交易：%w", err)
	}
	return nil
}

func loadAnnualStoryPreviewTx(
	ctx context.Context, tx *sql.Tx, ledgerID string, loc *time.Location, bounds annualStoryBounds,
) (*annualPreviewOut, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT happened_at FROM read_tx_projection
		WHERE ledger_id = ? AND exclude_from_stats = 0 AND tx_type IN ('income', 'expense')
		  AND happened_at >= ? AND happened_at < ?`,
		ledgerID, store.FormatTime(bounds.start), store.FormatTime(bounds.cutoff))
	if err != nil {
		return nil, fmt.Errorf("查询年度预览：%w", err)
	}
	type calendarDay struct {
		year  int
		month time.Month
		day   int
	}
	days := make(map[calendarDay]struct{})
	entries := 0
	for rows.Next() {
		var happenedAtRaw string
		if err := rows.Scan(&happenedAtRaw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描年度预览：%w", err)
		}
		parsed, err := parseAnnualStoredTime(happenedAtRaw)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		local := parsed.In(loc)
		days[calendarDay{year: local.Year(), month: local.Month(), day: local.Day()}] = struct{}{}
		entries++
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("读取年度预览：%w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭年度预览游标：%w", err)
	}
	if entries == 0 {
		return nil, nil
	}
	return &annualPreviewOut{Active: len(days), Entries: entries}, nil
}
