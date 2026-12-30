package read

import (
	"time"

	"github.com/fishdivinity/beehive/internal/read/aggregate"
)

type (
	// WorkspaceAnalyticsOut 是工作区分析结果的对外类型。
	WorkspaceAnalyticsOut = aggregate.WorkspaceAnalyticsOut
	// WorkspaceAnalyticsSummaryOut 是工作区分析汇总的对外类型。
	WorkspaceAnalyticsSummaryOut = aggregate.WorkspaceAnalyticsSummaryOut
	// WorkspaceAnalyticsSeriesItemOut 是分析时间序列项的对外类型。
	WorkspaceAnalyticsSeriesItemOut = aggregate.WorkspaceAnalyticsSeriesItemOut
	// WorkspaceAnalyticsCategoryRankOut 是分类排行的对外类型。
	WorkspaceAnalyticsCategoryRankOut = aggregate.WorkspaceAnalyticsCategoryRankOut
	// WorkspaceAnalyticsAnomalyAttributionOut 是异常归因项的对外类型。
	WorkspaceAnalyticsAnomalyAttributionOut = aggregate.WorkspaceAnalyticsAnomalyAttributionOut
	// WorkspaceAnalyticsAnomalyMonthOut 是异常月份项的对外类型。
	WorkspaceAnalyticsAnomalyMonthOut = aggregate.WorkspaceAnalyticsAnomalyMonthOut
	// WorkspaceAnalyticsRangeOut 是分析范围信息的对外类型。
	WorkspaceAnalyticsRangeOut = aggregate.WorkspaceAnalyticsRangeOut
	// NetWorthHistoryOut 是净值历史结果的对外类型。
	NetWorthHistoryOut = aggregate.NetWorthHistoryOut
	// NetWorthHistorySeriesItemOut 是净值历史序列项的对外类型。
	NetWorthHistorySeriesItemOut = aggregate.NetWorthHistorySeriesItemOut
	// ReadBudgetUsageItemOut 是预算使用项的对外类型。
	ReadBudgetUsageItemOut = aggregate.BudgetUsageItem
)

const (
	// ScopeMonth 表示按月范围聚合。
	ScopeMonth = aggregate.ScopeMonth
	// ScopeYear 表示按年范围聚合。
	ScopeYear = aggregate.ScopeYear
	// ScopeAll 表示全部时间范围。
	ScopeAll = aggregate.ScopeAll

	// MetricExpense 表示支出指标。
	MetricExpense = aggregate.MetricExpense
	// MetricIncome 表示收入指标。
	MetricIncome = aggregate.MetricIncome
	// MetricBalance 表示收支结余指标。
	MetricBalance = aggregate.MetricBalance
)

var (
	// ErrInvalidAnalyticsPeriod 表示分析查询的周期不合法。
	ErrInvalidAnalyticsPeriod = aggregate.ErrInvalidAnalyticsPeriod
	// ErrInvalidAnalyticsScope 表示分析查询的范围不合法。
	ErrInvalidAnalyticsScope = aggregate.ErrInvalidAnalyticsScope
	// ErrInvalidAnalyticsMetric 表示分析查询的指标不合法。
	ErrInvalidAnalyticsMetric = aggregate.ErrInvalidAnalyticsMetric
)

// ReadLedgerOut 是账本列表项。
type ReadLedgerOut struct {
	LedgerID         string  `json:"ledger_id"`
	LedgerName       string  `json:"ledger_name"`
	Currency         string  `json:"currency"`
	MonthStartDay    int     `json:"month_start_day"`
	TransactionCount int     `json:"transaction_count"`
	IncomeTotal      float64 `json:"income_total"`
	ExpenseTotal     float64 `json:"expense_total"`
	Balance          float64 `json:"balance"`
	ExportedAt       string  `json:"exported_at"`
	UpdatedAt        string  `json:"updated_at"`
	Role             string  `json:"role"`
	IsShared         bool    `json:"is_shared"`
	MemberCount      int     `json:"member_count"`
}

// ReadLedgerDetailOut 是附带源变更编号的账本详情。
type ReadLedgerDetailOut struct {
	ReadLedgerOut
	SourceChangeID int64 `json:"source_change_id"`
}

// ReadTransactionOut 是读路径的交易响应。
type ReadTransactionOut struct {
	ID                        string           `json:"id"`
	TxIndex                   int              `json:"tx_index"`
	TxType                    string           `json:"tx_type"`
	Amount                    float64          `json:"amount"`
	HappenedAt                string           `json:"happened_at"`
	Note                      *string          `json:"note"`
	CategoryName              *string          `json:"category_name"`
	CategoryKind              *string          `json:"category_kind"`
	AccountName               *string          `json:"account_name"`
	FromAccountName           *string          `json:"from_account_name"`
	ToAccountName             *string          `json:"to_account_name"`
	CategoryID                *string          `json:"category_id"`
	AccountID                 *string          `json:"account_id"`
	FromAccountID             *string          `json:"from_account_id"`
	ToAccountID               *string          `json:"to_account_id"`
	Tags                      *string          `json:"tags"`
	TagsList                  []string         `json:"tags_list"`
	TagIDs                    []string         `json:"tag_ids"`
	Attachments               []map[string]any `json:"attachments"`
	ExcludeFromStats          bool             `json:"exclude_from_stats"`
	ExcludeFromBudget         bool             `json:"exclude_from_budget"`
	CurrencyCode              *string          `json:"currency_code"`
	NativeAmount              *float64         `json:"native_amount"`
	LastChangeID              int64            `json:"last_change_id"`
	LedgerID                  *string          `json:"ledger_id"`
	LedgerName                *string          `json:"ledger_name"`
	CreatedByUserID           *string          `json:"created_by_user_id"`
	CreatedByEmail            *string          `json:"created_by_email"`
	CreatedByDisplayName      *string          `json:"created_by_display_name"`
	CreatedByAvatarURL        *string          `json:"created_by_avatar_url"`
	CreatedByAvatarVersion    *int             `json:"created_by_avatar_version"`
	LastEditedByUserID        *string          `json:"last_edited_by_user_id"`
	LastEditedByEmail         *string          `json:"last_edited_by_email"`
	LastEditedByDisplayName   *string          `json:"last_edited_by_display_name"`
	LastEditedByAvatarURL     *string          `json:"last_edited_by_avatar_url"`
	LastEditedByAvatarVersion *int             `json:"last_edited_by_avatar_version"`
}

// WorkspaceTransactionOut 是工作区交易项。
type WorkspaceTransactionOut = ReadTransactionOut

// WorkspaceTransactionPageOut 是工作区交易分页响应。
type WorkspaceTransactionPageOut struct {
	Items  []WorkspaceTransactionOut `json:"items"`
	Total  int                       `json:"total"`
	Limit  int                       `json:"limit"`
	Offset int                       `json:"offset"`
}

// ReadAccountOut 是读路径的账户响应。
type ReadAccountOut struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	AccountType      *string  `json:"account_type"`
	Currency         *string  `json:"currency"`
	InitialBalance   *float64 `json:"initial_balance"`
	LastChangeID     int64    `json:"last_change_id"`
	LedgerID         *string  `json:"ledger_id"`
	LedgerName       *string  `json:"ledger_name"`
	CreatedByUserID  *string  `json:"created_by_user_id"`
	CreatedByEmail   *string  `json:"created_by_email"`
	Note             *string  `json:"note"`
	CreditLimit      *float64 `json:"credit_limit"`
	BillingDay       *int     `json:"billing_day"`
	PaymentDueDay    *int     `json:"payment_due_day"`
	BillingDayRule   *string  `json:"billing_day_rule"`
	BankName         *string  `json:"bank_name"`
	CardLastFour     *string  `json:"card_last_four"`
	Hidden           bool     `json:"hidden"`
	ExcludeFromTotal bool     `json:"exclude_from_total"`
}

// WorkspaceAccountOut 是附带交易统计的工作区账户。
type WorkspaceAccountOut struct {
	ReadAccountOut
	TxCount      int     `json:"tx_count"`
	IncomeTotal  float64 `json:"income_total"`
	ExpenseTotal float64 `json:"expense_total"`
	Balance      float64 `json:"balance"`
}

// ReadCategoryOut 是读路径的分类响应。
type ReadCategoryOut struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Kind            string  `json:"kind"`
	Level           int     `json:"level"`
	SortOrder       int     `json:"sort_order"`
	Icon            *string `json:"icon"`
	IconType        *string `json:"icon_type"`
	CustomIconPath  *string `json:"custom_icon_path"`
	IconCloudFileID *string `json:"icon_cloud_file_id"`
	IconCloudSHA256 *string `json:"icon_cloud_sha256"`
	ParentName      *string `json:"parent_name"`
	ParentSyncID    *string `json:"parent_sync_id"`
	LastChangeID    int64   `json:"last_change_id"`
	LedgerID        *string `json:"ledger_id"`
	LedgerName      *string `json:"ledger_name"`
	CreatedByUserID *string `json:"created_by_user_id"`
	CreatedByEmail  *string `json:"created_by_email"`
}

// WorkspaceCategoryOut 是附带交易数的工作区分类。
type WorkspaceCategoryOut struct {
	ReadCategoryOut
	TxCount int `json:"tx_count"`
}

// ReadTagOut 是读路径的标签响应。
type ReadTagOut struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Color           *string `json:"color"`
	LastChangeID    int64   `json:"last_change_id"`
	LedgerID        *string `json:"ledger_id"`
	LedgerName      *string `json:"ledger_name"`
	CreatedByUserID *string `json:"created_by_user_id"`
	CreatedByEmail  *string `json:"created_by_email"`
}

// WorkspaceTagOut 是附带交易统计的工作区标签。
type WorkspaceTagOut struct {
	ReadTagOut
	TxCount      int     `json:"tx_count"`
	ExpenseTotal float64 `json:"expense_total"`
	IncomeTotal  float64 `json:"income_total"`
}

// ReadBudgetOut 是读路径的预算响应。
type ReadBudgetOut struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"`
	CategoryID   *string `json:"category_id"`
	CategoryName *string `json:"category_name"`
	Amount       float64 `json:"amount"`
	Period       string  `json:"period"`
	StartDay     int     `json:"start_day"`
	Enabled      bool    `json:"enabled"`
	LastChangeID int64   `json:"last_change_id"`
	LedgerID     *string `json:"ledger_id"`
	LedgerName   *string `json:"ledger_name"`
}

// ReadBudgetUsageOut 是预算使用情况响应。
type ReadBudgetUsageOut struct {
	Items []ReadBudgetUsageItemOut `json:"items"`
}

// ReadSummaryOut 是账本收支汇总响应。
type ReadSummaryOut struct {
	LedgerID         string  `json:"ledger_id"`
	TransactionCount int     `json:"transaction_count"`
	IncomeTotal      float64 `json:"income_total"`
	ExpenseTotal     float64 `json:"expense_total"`
	Balance          float64 `json:"balance"`
	LatestHappenedAt *string `json:"latest_happened_at"`
}

// LedgerStatsOut 是账本及可见范围的计数统计。
type LedgerStatsOut struct {
	TransactionCount        int `json:"transaction_count"`
	TransactionTotal        int `json:"transaction_total"`
	AttachmentCount         int `json:"attachment_count"`
	AttachmentTotal         int `json:"attachment_total"`
	CategoryAttachmentTotal int `json:"category_attachment_total"`
	BudgetCount             int `json:"budget_count"`
	BudgetTotal             int `json:"budget_total"`
	AccountCount            int `json:"account_count"`
	AccountTotal            int `json:"account_total"`
	CategoryCount           int `json:"category_count"`
	CategoryTotal           int `json:"category_total"`
	TagCount                int `json:"tag_count"`
	TagTotal                int `json:"tag_total"`
}

// WorkspaceLedgerCountsOut 是工作区交易数量与活跃天数统计。
type WorkspaceLedgerCountsOut struct {
	TxCount          int     `json:"tx_count"`
	DaysSinceFirstTx int     `json:"days_since_first_tx"`
	DistinctDays     int     `json:"distinct_days"`
	FirstTxAt        *string `json:"first_tx_at"`
}

// ExchangeRateOverrideOut 是汇率覆盖项。
type ExchangeRateOverrideOut struct {
	SyncID        string `json:"sync_id"`
	BaseCurrency  string `json:"base_currency"`
	QuoteCurrency string `json:"quote_currency"`
	Rate          string `json:"rate"`
	UpdatedAt     string `json:"updated_at"`
}

// LedgerTransactionFilter 是账本内交易查询的筛选条件。
type LedgerTransactionFilter struct {
	TxType  string
	Q       string
	StartAt *time.Time
	EndAt   *time.Time
	Limit   *int
	Offset  int
}

// WorkspaceTransactionFilter 是工作区交易查询的筛选条件。
type WorkspaceTransactionFilter struct {
	LedgerID       string
	UserID         string
	TxType         string
	AccountName    string
	Q              string
	TXSyncID       string
	TagSyncID      string
	CategorySyncID string
	AccountSyncID  string
	AmountMin      *float64
	AmountMax      *float64
	DateFrom       *time.Time
	DateTo         *time.Time
	TXIDs          []string
	Limit          *int
	Offset         int
}

// WorkspaceListFilter 是工作区账户、分类或标签列表的筛选条件。
type WorkspaceListFilter struct {
	LedgerID string
	UserID   string
	Q        string
	Limit    *int
	Offset   int
}

// AnalyticsFilter 是工作区分析查询的筛选条件。
type AnalyticsFilter struct {
	Scope           string
	Metric          string
	Period          string
	LedgerID        string
	UserID          string
	TZOffsetMinutes int
	NaturalMonth    bool
}

// NetWorthFilter 是净值历史查询的筛选条件。
type NetWorthFilter struct {
	LedgerID        string
	UserID          string
	TZOffsetMinutes int
}

// LedgerCountsFilter 是工作区计数查询的筛选条件。
type LedgerCountsFilter struct {
	LedgerID string
	UserID   string
}
