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
	ScopeMonth = "month"
	ScopeYear  = "year"
	ScopeAll   = "all"

	MetricExpense = "expense"
	MetricIncome  = "income"
	MetricBalance = "balance"
)

var (
	ErrInvalidAnalyticsPeriod = errors.New("Invalid analytics period")
	ErrInvalidAnalyticsScope  = errors.New("Invalid analytics scope")
	ErrInvalidAnalyticsMetric = errors.New("Invalid analytics metric")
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

func (t Transaction) EffectiveAmount() float64 {
	if t.NativeAmount != nil {
		return *t.NativeAmount
	}
	return t.Amount
}

type WorkspaceAnalyticsOut struct {
	Summary       WorkspaceAnalyticsSummaryOut        `json:"summary"`
	Series        []WorkspaceAnalyticsSeriesItemOut   `json:"series"`
	CategoryRanks []WorkspaceAnalyticsCategoryRankOut `json:"category_ranks"`
	AnomalyMonths []WorkspaceAnalyticsAnomalyMonthOut `json:"anomaly_months"`
	Range         WorkspaceAnalyticsRangeOut          `json:"range"`
}

type WorkspaceAnalyticsSummaryOut struct {
	TransactionCount int     `json:"transaction_count"`
	IncomeTotal      float64 `json:"income_total"`
	ExpenseTotal     float64 `json:"expense_total"`
	Balance          float64 `json:"balance"`
	DistinctDays     int     `json:"distinct_days"`
	FirstTxAt        *string `json:"first_tx_at"`
	LastTxAt         *string `json:"last_tx_at"`
}

type WorkspaceAnalyticsSeriesItemOut struct {
	Bucket  string  `json:"bucket"`
	Expense float64 `json:"expense"`
	Income  float64 `json:"income"`
	Balance float64 `json:"balance"`
}

type WorkspaceAnalyticsCategoryRankOut struct {
	CategoryName string  `json:"category_name"`
	Total        float64 `json:"total"`
	TxCount      int     `json:"tx_count"`
}

type WorkspaceAnalyticsAnomalyAttributionOut struct {
	CategoryName string   `json:"category_name"`
	Amount       float64  `json:"amount"`
	MedianOthers float64  `json:"median_others"`
	Multiplier   *float64 `json:"multiplier"`
}

type WorkspaceAnalyticsAnomalyMonthOut struct {
	Bucket          string                                    `json:"bucket"`
	Expense         float64                                   `json:"expense"`
	Baseline        float64                                   `json:"baseline"`
	DeviationPct    float64                                   `json:"deviation_pct"`
	TopAttributions []WorkspaceAnalyticsAnomalyAttributionOut `json:"top_attributions"`
}

type WorkspaceAnalyticsRangeOut struct {
	Scope   string  `json:"scope"`
	Metric  string  `json:"metric"`
	Period  *string `json:"period"`
	StartAt *string `json:"start_at"`
	EndAt   *string `json:"end_at"`
}

type NetWorthHistoryOut struct {
	Series        []NetWorthHistorySeriesItemOut `json:"series"`
	MultiCurrency bool                           `json:"multi_currency"`
}

type NetWorthHistorySeriesItemOut struct {
	Bucket      string  `json:"bucket"`
	NetWorth    float64 `json:"net_worth"`
	Assets      float64 `json:"assets"`
	Liabilities float64 `json:"liabilities"`
}

type BudgetUsageItem struct {
	BudgetID string  `json:"budget_id"`
	Used     float64 `json:"used"`
}

type LedgerTotals struct {
	TransactionCount int
	IncomeTotal      float64
	ExpenseTotal     float64
	Balance          float64
	LatestHappenedAt *time.Time
}

type AccountStats struct {
	Count   int
	Income  float64
	Expense float64
	Balance float64
}

type TagStats struct {
	Count        int
	ExpenseTotal float64
	IncomeTotal  float64
}
