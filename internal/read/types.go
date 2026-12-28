package read

import (
	"time"

	"github.com/fishdivinity/beehive/internal/read/aggregate"
)

type WorkspaceAnalyticsOut = aggregate.WorkspaceAnalyticsOut
type WorkspaceAnalyticsSummaryOut = aggregate.WorkspaceAnalyticsSummaryOut
type WorkspaceAnalyticsSeriesItemOut = aggregate.WorkspaceAnalyticsSeriesItemOut
type WorkspaceAnalyticsCategoryRankOut = aggregate.WorkspaceAnalyticsCategoryRankOut
type WorkspaceAnalyticsAnomalyAttributionOut = aggregate.WorkspaceAnalyticsAnomalyAttributionOut
type WorkspaceAnalyticsAnomalyMonthOut = aggregate.WorkspaceAnalyticsAnomalyMonthOut
type WorkspaceAnalyticsRangeOut = aggregate.WorkspaceAnalyticsRangeOut
type NetWorthHistoryOut = aggregate.NetWorthHistoryOut
type NetWorthHistorySeriesItemOut = aggregate.NetWorthHistorySeriesItemOut
type ReadBudgetUsageItemOut = aggregate.BudgetUsageItem

const (
	ScopeMonth = aggregate.ScopeMonth
	ScopeYear  = aggregate.ScopeYear
	ScopeAll   = aggregate.ScopeAll

	MetricExpense = aggregate.MetricExpense
	MetricIncome  = aggregate.MetricIncome
	MetricBalance = aggregate.MetricBalance
)

var (
	ErrInvalidAnalyticsPeriod = aggregate.ErrInvalidAnalyticsPeriod
	ErrInvalidAnalyticsScope  = aggregate.ErrInvalidAnalyticsScope
	ErrInvalidAnalyticsMetric = aggregate.ErrInvalidAnalyticsMetric
)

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

type ReadLedgerDetailOut struct {
	ReadLedgerOut
	SourceChangeID int64 `json:"source_change_id"`
}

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

type WorkspaceTransactionOut = ReadTransactionOut

type WorkspaceTransactionPageOut struct {
	Items  []WorkspaceTransactionOut `json:"items"`
	Total  int                       `json:"total"`
	Limit  int                       `json:"limit"`
	Offset int                       `json:"offset"`
}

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

type WorkspaceAccountOut struct {
	ReadAccountOut
	TxCount      int     `json:"tx_count"`
	IncomeTotal  float64 `json:"income_total"`
	ExpenseTotal float64 `json:"expense_total"`
	Balance      float64 `json:"balance"`
}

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

type WorkspaceCategoryOut struct {
	ReadCategoryOut
	TxCount int `json:"tx_count"`
}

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

type WorkspaceTagOut struct {
	ReadTagOut
	TxCount      int     `json:"tx_count"`
	ExpenseTotal float64 `json:"expense_total"`
	IncomeTotal  float64 `json:"income_total"`
}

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

type ReadBudgetUsageOut struct {
	Items []ReadBudgetUsageItemOut `json:"items"`
}

type ReadSummaryOut struct {
	LedgerID         string  `json:"ledger_id"`
	TransactionCount int     `json:"transaction_count"`
	IncomeTotal      float64 `json:"income_total"`
	ExpenseTotal     float64 `json:"expense_total"`
	Balance          float64 `json:"balance"`
	LatestHappenedAt *string `json:"latest_happened_at"`
}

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

type WorkspaceLedgerCountsOut struct {
	TxCount          int     `json:"tx_count"`
	DaysSinceFirstTx int     `json:"days_since_first_tx"`
	DistinctDays     int     `json:"distinct_days"`
	FirstTxAt        *string `json:"first_tx_at"`
}

type ExchangeRateOverrideOut struct {
	SyncID        string `json:"sync_id"`
	BaseCurrency  string `json:"base_currency"`
	QuoteCurrency string `json:"quote_currency"`
	Rate          string `json:"rate"`
	UpdatedAt     string `json:"updated_at"`
}

type LedgerTransactionFilter struct {
	TxType  string
	Q       string
	StartAt *time.Time
	EndAt   *time.Time
	Limit   *int
	Offset  int
}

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

type WorkspaceListFilter struct {
	LedgerID string
	UserID   string
	Q        string
	Limit    *int
	Offset   int
}

type AnalyticsFilter struct {
	Scope           string
	Metric          string
	Period          string
	LedgerID        string
	UserID          string
	TZOffsetMinutes int
	NaturalMonth    bool
}

type NetWorthFilter struct {
	LedgerID        string
	UserID          string
	TZOffsetMinutes int
}

type LedgerCountsFilter struct {
	LedgerID string
	UserID   string
}
