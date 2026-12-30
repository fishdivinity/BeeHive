// Package aggregate 是读路径的纯聚合层：输入已从数据库取出的投影行，输出契约定型的 DTO。
//
// 这里不打开数据库、不发 HTTP，也不依赖时钟 —— now 一律由调用方传入，
// 这样 analytics / 净值 / 预算周期在测试里可以钉死时间。
package aggregate

import (
	"errors"
	"time"
)

const (
	// ScopeMonth 表示按月范围聚合。
	ScopeMonth = "month"
	// ScopeYear 表示按年范围聚合。
	ScopeYear = "year"
	// ScopeAll 表示全部时间范围。
	ScopeAll = "all"

	// MetricExpense 表示支出指标。
	MetricExpense = "expense"
	// MetricIncome 表示收入指标。
	MetricIncome = "income"
	// MetricBalance 表示收支结余指标。
	MetricBalance = "balance"
)

var (
	// ErrInvalidAnalyticsPeriod 表示分析查询的周期不合法。
	ErrInvalidAnalyticsPeriod = errors.New("Invalid analytics period") //nolint:staticcheck // 错误文案与上游/契约保持一致
	// ErrInvalidAnalyticsScope 表示分析查询的范围不合法。
	ErrInvalidAnalyticsScope = errors.New("Invalid analytics scope") //nolint:staticcheck // 错误文案与上游/契约保持一致
	// ErrInvalidAnalyticsMetric 表示分析查询的指标不合法。
	ErrInvalidAnalyticsMetric = errors.New("Invalid analytics metric") //nolint:staticcheck // 错误文案与上游/契约保持一致
)

// Transaction 是聚合层需要的交易投影切片。Amount 是账本内原始金额，
// NativeAmount 为 nil 时统计规则回退到 Amount。
type Transaction struct {
	TxType            string
	Amount            float64
	NativeAmount      *float64
	HappenedAt        time.Time
	CategoryName      string
	CategorySyncID    string
	AccountSyncID     string
	FromAccountSyncID string
	ToAccountSyncID   string
	TagsCSV           string
	TagSyncIDsJSON    string
	ExcludeFromStats  bool
	ExcludeFromBudget bool
	CurrencyCode      string
}

// EffectiveAmount 返回统计金额：优先原始币种金额，否则使用账本金额。
func (t Transaction) EffectiveAmount() float64 {
	if t.NativeAmount != nil {
		return *t.NativeAmount
	}
	return t.Amount
}

// WorkspaceAnalyticsOut 是工作区分析的聚合结果。
type WorkspaceAnalyticsOut struct {
	Summary       WorkspaceAnalyticsSummaryOut        `json:"summary"`
	Series        []WorkspaceAnalyticsSeriesItemOut   `json:"series"`
	CategoryRanks []WorkspaceAnalyticsCategoryRankOut `json:"category_ranks"`
	AnomalyMonths []WorkspaceAnalyticsAnomalyMonthOut `json:"anomaly_months"`
	Range         WorkspaceAnalyticsRangeOut          `json:"range"`
}

// WorkspaceAnalyticsSummaryOut 是工作区分析的区间汇总。
type WorkspaceAnalyticsSummaryOut struct {
	TransactionCount int     `json:"transaction_count"`
	IncomeTotal      float64 `json:"income_total"`
	ExpenseTotal     float64 `json:"expense_total"`
	Balance          float64 `json:"balance"`
	DistinctDays     int     `json:"distinct_days"`
	FirstTxAt        *string `json:"first_tx_at"`
	LastTxAt         *string `json:"last_tx_at"`
}

// WorkspaceAnalyticsSeriesItemOut 是分析时间序列的一个分桶。
type WorkspaceAnalyticsSeriesItemOut struct {
	Bucket  string  `json:"bucket"`
	Expense float64 `json:"expense"`
	Income  float64 `json:"income"`
	Balance float64 `json:"balance"`
}

// WorkspaceAnalyticsCategoryRankOut 是分类排行项。
type WorkspaceAnalyticsCategoryRankOut struct {
	CategoryName string  `json:"category_name"`
	Total        float64 `json:"total"`
	TxCount      int     `json:"tx_count"`
}

// WorkspaceAnalyticsAnomalyAttributionOut 是异常月份中单个分类的偏离贡献。
type WorkspaceAnalyticsAnomalyAttributionOut struct {
	CategoryName string   `json:"category_name"`
	Amount       float64  `json:"amount"`
	MedianOthers float64  `json:"median_others"`
	Multiplier   *float64 `json:"multiplier"`
}

// WorkspaceAnalyticsAnomalyMonthOut 是支出异常月份及其基线偏差。
type WorkspaceAnalyticsAnomalyMonthOut struct {
	Bucket          string                                    `json:"bucket"`
	Expense         float64                                   `json:"expense"`
	Baseline        float64                                   `json:"baseline"`
	DeviationPct    float64                                   `json:"deviation_pct"`
	TopAttributions []WorkspaceAnalyticsAnomalyAttributionOut `json:"top_attributions"`
}

// WorkspaceAnalyticsRangeOut 是分析查询实际采用的参数范围。
type WorkspaceAnalyticsRangeOut struct {
	Scope   string  `json:"scope"`
	Metric  string  `json:"metric"`
	Period  *string `json:"period"`
	StartAt *string `json:"start_at"`
	EndAt   *string `json:"end_at"`
}

// NetWorthHistoryOut 是净值历史聚合结果。
type NetWorthHistoryOut struct {
	Series        []NetWorthHistorySeriesItemOut `json:"series"`
	MultiCurrency bool                           `json:"multi_currency"`
}

// NetWorthHistorySeriesItemOut 是净值历史中的一个月份。
type NetWorthHistorySeriesItemOut struct {
	Bucket      string  `json:"bucket"`
	NetWorth    float64 `json:"net_worth"`
	Assets      float64 `json:"assets"`
	Liabilities float64 `json:"liabilities"`
}

// BudgetUsageItem 是单个预算的已用金额。
type BudgetUsageItem struct {
	BudgetID string  `json:"budget_id"`
	Used     float64 `json:"used"`
}

// LedgerTotals 是账本级的交易汇总。
type LedgerTotals struct {
	TransactionCount int
	IncomeTotal      float64
	ExpenseTotal     float64
	Balance          float64
	LatestHappenedAt *time.Time
}

// AccountStats 是单个账户的交易统计。
type AccountStats struct {
	Count   int
	Income  float64
	Expense float64
	Balance float64
}

// TagStats 是单个标签的交易统计。
type TagStats struct {
	Count        int
	ExpenseTotal float64
	IncomeTotal  float64
}
