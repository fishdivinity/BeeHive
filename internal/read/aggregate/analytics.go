package aggregate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

// ClampMonthStartDay 把账本起始日钳到 [1, 28]，NULL/0 回退到自然月。
func ClampMonthStartDay(value int) int {
	if value <= 0 {
		return 1
	}
	if value > 28 {
		return 28
	}
	return value
}

// AnalyticsRange 是解析后的 analytics 时间窗；Start/End 为 nil 表示 scope=all 无界。
// End 是独占边界，响应里的 range.end_at 由 BuildAnalytics 转成 End-1s。
type AnalyticsRange struct {
	Start         *time.Time
	End           *time.Time
	Period        *string
	MonthStartDay int
}

// ResolveAnalyticsRange 按本地时区与 month_start_day 计算周期标签和 UTC 时间窗。
func ResolveAnalyticsRange(
	scope, period string, now time.Time, tzOffsetMinutes, monthStartDay int,
) (AnalyticsRange, error) {
	day := ClampMonthStartDay(monthStartDay)
	loc := time.FixedZone("local", tzOffsetMinutes*60)
	nowLocal := now.In(loc)

	switch scope {
	case ScopeAll:
		return AnalyticsRange{MonthStartDay: day}, nil
	case ScopeMonth:
		target := strings.TrimSpace(period)
		if target == "" {
			defaultTarget := nowLocal
			if defaultTarget.Day() < day {
				first := time.Date(defaultTarget.Year(), defaultTarget.Month(), 1, 0, 0, 0, 0, loc)
				defaultTarget = first.AddDate(0, -1, 0)
			}
			target = defaultTarget.Format("2006-01")
		}
		yearPart, monthPart, ok := strings.Cut(target, "-")
		if !ok {
			return AnalyticsRange{}, ErrInvalidAnalyticsPeriod
		}
		year, errYear := strconv.Atoi(yearPart)
		month, errMonth := strconv.Atoi(monthPart)
		if errYear != nil || errMonth != nil || year < 1 || year > 9999 || month < 1 || month > 12 {
			return AnalyticsRange{}, ErrInvalidAnalyticsPeriod
		}
		startLocal := time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc)
		endLocal := startLocal.AddDate(0, 1, 0)
		start, end := startLocal.UTC(), endLocal.UTC()
		label := fmt.Sprintf("%04d-%02d", year, month)
		return AnalyticsRange{Start: &start, End: &end, Period: &label, MonthStartDay: day}, nil
	case ScopeYear:
		target := strings.TrimSpace(period)
		if target == "" {
			year := nowLocal.Year()
			if nowLocal.Month() == time.January && nowLocal.Day() < day {
				year--
			}
			if year < 1 || year > 9999 {
				return AnalyticsRange{}, ErrInvalidAnalyticsPeriod
			}
			target = strconv.Itoa(year)
		}
		year, err := strconv.Atoi(target)
		if err != nil || year < 1 || year > 9999 {
			return AnalyticsRange{}, ErrInvalidAnalyticsPeriod
		}
		startLocal := time.Date(year, time.January, day, 0, 0, 0, 0, loc)
		endLocal := time.Date(year+1, time.January, day, 0, 0, 0, 0, loc)
		start, end := startLocal.UTC(), endLocal.UTC()
		label := fmt.Sprintf("%04d", year)
		return AnalyticsRange{Start: &start, End: &end, Period: &label, MonthStartDay: day}, nil
	default:
		return AnalyticsRange{}, ErrInvalidAnalyticsScope
	}
}

// BucketKey 按本地时区和账本起始日把交易归入日桶（month）或周期标签月桶。
func BucketKey(scope string, happenedAt time.Time, tzOffsetMinutes, monthStartDay int) string {
	loc := time.FixedZone("local", tzOffsetMinutes*60)
	local := happenedAt.In(loc)
	if scope == ScopeMonth {
		return local.Format("2006-01-02")
	}
	day := ClampMonthStartDay(monthStartDay)
	if local.Day() >= day {
		return local.Format("2006-01")
	}
	prev := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0)
	return prev.Format("2006-01")
}

type AnalyticsInput struct {
	Scope           string
	Metric          string
	Period          string
	Now             time.Time
	TZOffsetMinutes int
	MonthStartDay   int
	NaturalMonth    bool
	Transactions    []Transaction
}

func formatOptionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := httpx.FormatTime(*t)
	return &s
}

func formatTime(t time.Time) string {
	return httpx.FormatTime(t)
}

func normalizeAnalyticsScopeMetric(scope, metric string) (string, string, error) {
	if scope == "" {
		scope = ScopeMonth
	}
	if metric == "" {
		metric = MetricExpense
	}
	switch scope {
	case ScopeMonth, ScopeYear, ScopeAll:
	default:
		return "", "", ErrInvalidAnalyticsScope
	}
	switch metric {
	case MetricExpense, MetricIncome, MetricBalance:
	default:
		return "", "", ErrInvalidAnalyticsMetric
	}
	return scope, metric, nil
}

// BuildAnalytics 复刻 /workspace/analytics：收支汇总、series、分类排行、年度异常月归因。
// 它自己解析一次范围并交给 BuildAnalyticsInRange，后者不再重复解析。
func BuildAnalytics(in AnalyticsInput) (WorkspaceAnalyticsOut, error) {
	scope, _, err := normalizeAnalyticsScopeMetric(in.Scope, in.Metric)
	if err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	monthStartDay := ClampMonthStartDay(in.MonthStartDay)
	if in.NaturalMonth {
		monthStartDay = 1
	}
	rr, err := ResolveAnalyticsRange(scope, in.Period, in.Now, in.TZOffsetMinutes, monthStartDay)
	if err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	return BuildAnalyticsInRange(in, rr)
}

// BuildAnalyticsInRange 消费已解析的范围：排除标记、时间窗与分桶只在 buildAnalyticsResolved 里过滤一次。
func BuildAnalyticsInRange(in AnalyticsInput, rr AnalyticsRange) (WorkspaceAnalyticsOut, error) {
	scope, metric, err := normalizeAnalyticsScopeMetric(in.Scope, in.Metric)
	if err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	return buildAnalyticsResolved(in, rr, scope, metric)
}

func buildAnalyticsResolved(in AnalyticsInput, rr AnalyticsRange, scope, metric string) (WorkspaceAnalyticsOut, error) {
	monthStartDay := ClampMonthStartDay(rr.MonthStartDay)
	loc := time.FixedZone("local", in.TZOffsetMinutes*60)
	seriesAcc := make(map[string]*WorkspaceAnalyticsSeriesItemOut)
	type catAcc struct {
		income  float64
		expense float64
		count   int
	}
	categoryMap := make(map[string]*catAcc)
	categoryByBucket := make(map[string]map[string]float64)
	distinctDays := make(map[string]struct{})

	var (
		transactionCount int
		incomeTotal      float64
		expenseTotal     float64
		firstTxAt        *time.Time
		lastTxAt         *time.Time
	)
	for _, tx := range in.Transactions {
		if tx.ExcludeFromStats {
			continue
		}
		happened := tx.HappenedAt.UTC()
		if rr.Start != nil && happened.Before(*rr.Start) {
			continue
		}
		if rr.End != nil && !happened.Before(*rr.End) {
			continue
		}
		amount := tx.EffectiveAmount()
		transactionCount++
		localTime := happened.In(loc)
		distinctDays[localTime.Format("2006-01-02")] = struct{}{}
		if firstTxAt == nil || happened.Before(*firstTxAt) {
			t := happened
			firstTxAt = &t
		}
		if lastTxAt == nil || happened.After(*lastTxAt) {
			t := happened
			lastTxAt = &t
		}
		bucket := BucketKey(scope, happened, in.TZOffsetMinutes, monthStartDay)
		slot := seriesAcc[bucket]
		if slot == nil {
			slot = &WorkspaceAnalyticsSeriesItemOut{Bucket: bucket}
			seriesAcc[bucket] = slot
		}
		switch tx.TxType {
		case "income":
			incomeTotal += amount
			slot.Income += amount
		case "expense":
			expenseTotal += amount
			slot.Expense += amount
		default:
			continue
		}
		category := strings.TrimSpace(tx.CategoryName)
		if category == "" {
			category = "Uncategorized"
		}
		cs := categoryMap[category]
		if cs == nil {
			cs = &catAcc{}
			categoryMap[category] = cs
		}
		cs.count++
		if tx.TxType == "income" {
			cs.income += amount
		} else {
			cs.expense += amount
			bm := categoryByBucket[bucket]
			if bm == nil {
				bm = make(map[string]float64)
				categoryByBucket[bucket] = bm
			}
			bm[category] += amount
		}
	}

	seriesKeys := make([]string, 0, len(seriesAcc))
	for bucket := range seriesAcc {
		seriesKeys = append(seriesKeys, bucket)
	}
	sort.Strings(seriesKeys)
	series := make([]WorkspaceAnalyticsSeriesItemOut, 0, len(seriesKeys))
	for _, bucket := range seriesKeys {
		slot := seriesAcc[bucket]
		slot.Balance = slot.Income - slot.Expense
		series = append(series, *slot)
	}

	categoryRanks := make([]WorkspaceAnalyticsCategoryRankOut, 0)
	if metric != MetricBalance {
		for name, values := range categoryMap {
			total := values.expense
			if metric == MetricIncome {
				total = values.income
			}
			if total > 0 {
				categoryRanks = append(categoryRanks, WorkspaceAnalyticsCategoryRankOut{
					CategoryName: name, Total: total, TxCount: values.count,
				})
			}
		}
		sort.Slice(categoryRanks, func(i, j int) bool {
			if categoryRanks[i].Total != categoryRanks[j].Total {
				return categoryRanks[i].Total > categoryRanks[j].Total
			}
			return categoryRanks[i].CategoryName < categoryRanks[j].CategoryName
		})
	}

	anomalyMonths := make([]WorkspaceAnalyticsAnomalyMonthOut, 0)
	if scope == ScopeYear {
		anomalyMonths = ComputeAnomalyMonths(series, categoryByBucket)
	}

	rangeOut := WorkspaceAnalyticsRangeOut{
		Scope:   scope,
		Metric:  metric,
		Period:  rr.Period,
		StartAt: formatOptionalTime(rr.Start),
	}
	if rr.End != nil {
		end := rr.End.Add(-time.Second)
		rangeOut.EndAt = formatOptionalTime(&end)
	}
	return WorkspaceAnalyticsOut{
		Summary: WorkspaceAnalyticsSummaryOut{
			TransactionCount: transactionCount,
			IncomeTotal:      incomeTotal,
			ExpenseTotal:     expenseTotal,
			Balance:          incomeTotal - expenseTotal,
			DistinctDays:     len(distinctDays),
			FirstTxAt:        formatOptionalTime(firstTxAt),
			LastTxAt:         formatOptionalTime(lastTxAt),
		},
		Series:        series,
		CategoryRanks: categoryRanks,
		AnomalyMonths: anomalyMonths,
		Range:         rangeOut,
	}, nil
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// ComputeAnomalyMonths 是年度 scope 的异常月与分类归因算法。
// 输入 categoryByBucket 只包含各桶的分类支出合计。
func ComputeAnomalyMonths(
	series []WorkspaceAnalyticsSeriesItemOut,
	categoryByBucket map[string]map[string]float64,
) []WorkspaceAnalyticsAnomalyMonthOut {
	const (
		deviationMultiplier = 1.2
		deviationAbsolute   = 200.0
		minMonths           = 3
		topAttributions     = 2
	)
	occurred := make([]WorkspaceAnalyticsSeriesItemOut, 0, len(series))
	for _, s := range series {
		if s.Expense > 0 {
			occurred = append(occurred, s)
		}
	}
	if len(occurred) < minMonths {
		return []WorkspaceAnalyticsAnomalyMonthOut{}
	}
	expenses := make([]float64, 0, len(occurred))
	for _, s := range occurred {
		expenses = append(expenses, s.Expense)
	}
	baseline := median(expenses)

	out := make([]WorkspaceAnalyticsAnomalyMonthOut, 0)
	for _, s := range occurred {
		if s.Expense <= baseline*deviationMultiplier {
			continue
		}
		if s.Expense-baseline <= deviationAbsolute {
			continue
		}
		otherBuckets := make([]string, 0, len(occurred)-1)
		for _, other := range occurred {
			if other.Bucket != s.Bucket {
				otherBuckets = append(otherBuckets, other.Bucket)
			}
		}
		type attribution struct {
			diff  float64
			value WorkspaceAnalyticsAnomalyAttributionOut
		}
		raw := make([]attribution, 0)
		for categoryName, categoryAmount := range categoryByBucket[s.Bucket] {
			others := make([]float64, 0, len(otherBuckets))
			for _, bucket := range otherBuckets {
				others = append(others, categoryByBucket[bucket][categoryName])
			}
			medianOthers := median(others)
			diff := categoryAmount - medianOthers
			if diff <= 0 {
				continue
			}
			value := WorkspaceAnalyticsAnomalyAttributionOut{
				CategoryName: categoryName,
				Amount:       categoryAmount,
				MedianOthers: medianOthers,
			}
			if medianOthers > 0 {
				multiplier := categoryAmount / medianOthers
				value.Multiplier = &multiplier
			}
			raw = append(raw, attribution{diff: diff, value: value})
		}
		sort.SliceStable(raw, func(i, j int) bool {
			if raw[i].diff != raw[j].diff {
				return raw[i].diff > raw[j].diff
			}
			return raw[i].value.CategoryName < raw[j].value.CategoryName
		})
		top := make([]WorkspaceAnalyticsAnomalyAttributionOut, 0, topAttributions)
		for i := 0; i < len(raw) && i < topAttributions; i++ {
			top = append(top, raw[i].value)
		}
		deviationPct := 0.0
		if baseline > 0 {
			deviationPct = (s.Expense - baseline) / baseline
		}
		out = append(out, WorkspaceAnalyticsAnomalyMonthOut{
			Bucket:          s.Bucket,
			Expense:         s.Expense,
			Baseline:        baseline,
			DeviationPct:    deviationPct,
			TopAttributions: top,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		di := out[i].Expense - out[i].Baseline
		dj := out[j].Expense - out[j].Baseline
		if di != dj {
			return di > dj
		}
		return out[i].Bucket < out[j].Bucket
	})
	return out
}
