package importdata

import (
	"encoding/json"
	"fmt"
	"time"
)

// SourceFormat 只有 beecount / generic 两种。
const (
	SourceBeecount       = "beecount"
	SourceGeneric        = "generic"
	DefaultDedupStrategy = "skip_duplicates"
	MaxFileBytes         = 10 * 1024 * 1024
	MaxRowCount          = 50_000
	// CSV 解析资源上限：列数对齐 XLSX；单元格上限覆盖 5 万行 ×20 列 + 表头；
	// 单字段 64KiB、单记录 1MiB 远高于正常账单字段，同时避免在构造行前放大。
	MaxCSVColumns     = 256
	MaxCSVCells       = 1 << 20
	MaxCSVFieldBytes  = 64 << 10
	MaxCSVRecordBytes = 1 << 20
	TokenTTL          = 30 * time.Minute
	// 导入 token 缓存预算：单条记录按展开后的 ImportData 与映射元数据估算。
	// 全局 128MiB 与单用户 128MiB；每用户只保留一个 active token，
	// 因此每用户条数上限由结构本身保证，并发用户共享全局预算。
	MaxTokenCacheBytes   = 128 << 20
	MaxTokenUserBytes    = 128 << 20
	MaxTokenCacheEntries = 64
	TokenCleanupInterval = time.Minute
)

// ImportFieldMapping 对齐 services/import_data/schema.py:ImportFieldMapping。
type ImportFieldMapping struct {
	TxType               *string  `json:"tx_type"`
	Amount               *string  `json:"amount"`
	HappenedAt           *string  `json:"happened_at"`
	CategoryName         *string  `json:"category_name"`
	SubcategoryName      *string  `json:"subcategory_name"`
	AccountName          *string  `json:"account_name"`
	FromAccountName      *string  `json:"from_account_name"`
	ToAccountName        *string  `json:"to_account_name"`
	Note                 *string  `json:"note"`
	Currency             *string  `json:"currency"`
	Tags                 []string `json:"tags"`
	DatetimeFormat       *string  `json:"datetime_format"`
	StripCurrencySymbols bool     `json:"strip_currency_symbols"`
	ExpenseIsNegative    bool     `json:"expense_is_negative"`
	TZOffsetMinutes      *int     `json:"tz_offset_minutes"`
}

// RequiredComplete 对齐 required_complete 属性。
func (m ImportFieldMapping) RequiredComplete() bool {
	nonEmpty := func(p *string) bool { return p != nil && *p != "" }
	return nonEmpty(m.TxType) && nonEmpty(m.Amount) && nonEmpty(m.HappenedAt) && nonEmpty(m.CategoryName)
}

// FieldMappingPayload 对齐 Pydantic FieldMappingPayload（preview 可编辑字段）。
type FieldMappingPayload struct {
	TxType               *string  `json:"tx_type"`
	Amount               *string  `json:"amount"`
	HappenedAt           *string  `json:"happened_at"`
	CategoryName         *string  `json:"category_name"`
	SubcategoryName      *string  `json:"subcategory_name"`
	AccountName          *string  `json:"account_name"`
	FromAccountName      *string  `json:"from_account_name"`
	ToAccountName        *string  `json:"to_account_name"`
	Note                 *string  `json:"note"`
	Currency             *string  `json:"currency"`
	Tags                 []string `json:"tags"`
	DatetimeFormat       *string  `json:"datetime_format"`
	StripCurrencySymbols *bool    `json:"strip_currency_symbols"`
	ExpenseIsNegative    *bool    `json:"expense_is_negative"`
	TZOffsetMinutes      *int     `json:"tz_offset_minutes"`
}

// PreviewRequest 对齐 upstream PreviewRequest（字段均可选；null 与缺省同义）。
type PreviewRequest struct {
	Mapping        *FieldMappingPayload `json:"mapping"`
	TargetLedgerID *string              `json:"target_ledger_id"`
	DedupStrategy  *string              `json:"dedup_strategy"`
	AutoTagNames   *[]string            `json:"auto_tag_names"`
}

// DecodePreviewRequest 解析 preview JSON body；dedup_strategy 仅接受两个字面量。
func DecodePreviewRequest(data []byte) (*PreviewRequest, error) {
	var req PreviewRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	if req.DedupStrategy != nil && *req.DedupStrategy != "skip_duplicates" && *req.DedupStrategy != "insert_all" {
		return nil, fmt.Errorf("dedup_strategy must be skip_duplicates or insert_all")
	}
	return &req, nil
}

// ToInternal 应用 Pydantic 默认值：tags=[]、strip_currency_symbols=true、expense_is_negative=false。
func (p FieldMappingPayload) ToInternal() ImportFieldMapping {
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	strip := true
	if p.StripCurrencySymbols != nil {
		strip = *p.StripCurrencySymbols
	}
	expenseNeg := false
	if p.ExpenseIsNegative != nil {
		expenseNeg = *p.ExpenseIsNegative
	}
	return ImportFieldMapping{
		TxType:               p.TxType,
		Amount:               p.Amount,
		HappenedAt:           p.HappenedAt,
		CategoryName:         p.CategoryName,
		SubcategoryName:      p.SubcategoryName,
		AccountName:          p.AccountName,
		FromAccountName:      p.FromAccountName,
		ToAccountName:        p.ToAccountName,
		Note:                 p.Note,
		Currency:             p.Currency,
		Tags:                 append([]string{}, tags...),
		DatetimeFormat:       p.DatetimeFormat,
		StripCurrencySymbols: strip,
		ExpenseIsNegative:    expenseNeg,
		TZOffsetMinutes:      p.TZOffsetMinutes,
	}
}

// DecodeFieldMappingJSON 解析 preview 的 mapping 对象（未知字段忽略，默认值同上游）。
func DecodeFieldMappingJSON(data []byte) (ImportFieldMapping, error) {
	var payload FieldMappingPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return ImportFieldMapping{}, err
	}
	return payload.ToInternal(), nil
}

// MappingPayload 是 mapping 响应形态（15 键，顺序与 _mapping_to_payload 一致）。
type MappingPayload struct {
	TxType               *string  `json:"tx_type"`
	Amount               *string  `json:"amount"`
	HappenedAt           *string  `json:"happened_at"`
	CategoryName         *string  `json:"category_name"`
	SubcategoryName      *string  `json:"subcategory_name"`
	AccountName          *string  `json:"account_name"`
	FromAccountName      *string  `json:"from_account_name"`
	ToAccountName        *string  `json:"to_account_name"`
	Note                 *string  `json:"note"`
	Currency             *string  `json:"currency"`
	Tags                 []string `json:"tags"`
	DatetimeFormat       *string  `json:"datetime_format"`
	StripCurrencySymbols bool     `json:"strip_currency_symbols"`
	ExpenseIsNegative    bool     `json:"expense_is_negative"`
	TZOffsetMinutes      *int     `json:"tz_offset_minutes"`
}

// MappingToPayload 对齐 endpoints._mapping_to_payload。
func MappingToPayload(m ImportFieldMapping) MappingPayload {
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	return MappingPayload{
		TxType:               m.TxType,
		Amount:               m.Amount,
		HappenedAt:           m.HappenedAt,
		CategoryName:         m.CategoryName,
		SubcategoryName:      m.SubcategoryName,
		AccountName:          m.AccountName,
		FromAccountName:      m.FromAccountName,
		ToAccountName:        m.ToAccountName,
		Note:                 m.Note,
		Currency:             m.Currency,
		Tags:                 append([]string{}, tags...),
		DatetimeFormat:       m.DatetimeFormat,
		StripCurrencySymbols: m.StripCurrencySymbols,
		ExpenseIsNegative:    m.ExpenseIsNegative,
		TZOffsetMinutes:      m.TZOffsetMinutes,
	}
}

// ParseWarning 对齐 schema.ParseWarning。
type ParseWarning struct {
	Code      string `json:"code"`
	RowNumber int    `json:"row_number"`
	Message   string `json:"message"`
	RawLine   string `json:"raw_line,omitempty"`
}

// ImportError 对齐 schema.ImportError。
type ImportError struct {
	Code      string  `json:"code"`
	RowNumber int     `json:"row_number"`
	Message   string  `json:"message"`
	RawLine   string  `json:"raw_line,omitempty"`
	FieldName *string `json:"field_name"`
}

// ParsedRow 对齐 schema.ParsedRow。
type ParsedRow struct {
	RowNumber int
	Cells     map[string]string
	RawLine   string
}

// ImportTransaction 对齐 schema.ImportTransaction。
type ImportTransaction struct {
	TxType             string
	Amount             Decimal
	HappenedAt         time.Time
	CurrencyCode       *string
	Note               *string
	CategoryName       *string
	ParentCategoryName *string
	AccountName        *string
	FromAccountName    *string
	ToAccountName      *string
	TagNames           []string
	SourceRowNumber    int
	SourceRawLine      string
}

// ImportData 对齐 schema.ImportData。
type ImportData struct {
	SourceFormat     string
	Headers          []string
	Rows             []ParsedRow
	SuggestedMapping ImportFieldMapping
	ParseWarnings    []ParseWarning
}

// FormatISO 对齐 Python aware datetime.isoformat()（UTC 输出 +00:00，微秒非零时 6 位）。
func FormatISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if ns := t.Nanosecond(); ns != 0 {
		base += fmt.Sprintf(".%06d", ns/1000)
	}
	_, offset := t.Zone()
	if offset == 0 {
		return base + "+00:00"
	}
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hh := offset / 3600
	mm := (offset % 3600) / 60
	ss := offset % 60
	if ss != 0 {
		return fmt.Sprintf("%s%s%02d:%02d:%02d", base, sign, hh, mm, ss)
	}
	return fmt.Sprintf("%s%s%02d:%02d", base, sign, hh, mm)
}

// TxPayload 对齐 endpoints._tx_to_payload（11 键，不含 currency_code）。
type TxPayload struct {
	TxType             string   `json:"tx_type"`
	Amount             string   `json:"amount"`
	HappenedAt         string   `json:"happened_at"`
	Note               *string  `json:"note"`
	CategoryName       *string  `json:"category_name"`
	ParentCategoryName *string  `json:"parent_category_name"`
	AccountName        *string  `json:"account_name"`
	FromAccountName    *string  `json:"from_account_name"`
	ToAccountName      *string  `json:"to_account_name"`
	TagNames           []string `json:"tag_names"`
	SourceRowNumber    int      `json:"source_row_number"`
}

// TxToPayload 转换一笔交易为 sample_transactions 元素。
func TxToPayload(tx ImportTransaction) TxPayload {
	tags := tx.TagNames
	if tags == nil {
		tags = []string{}
	}
	return TxPayload{
		TxType:             tx.TxType,
		Amount:             tx.Amount.String(),
		HappenedAt:         FormatISO(tx.HappenedAt),
		Note:               tx.Note,
		CategoryName:       tx.CategoryName,
		ParentCategoryName: tx.ParentCategoryName,
		AccountName:        tx.AccountName,
		FromAccountName:    tx.FromAccountName,
		ToAccountName:      tx.ToAccountName,
		TagNames:           append([]string{}, tags...),
		SourceRowNumber:    tx.SourceRowNumber,
	}
}

// ImportSummary 对齐 ImportSummary Pydantic 模型（12 键）。
type ImportSummary struct {
	ImportToken        string              `json:"import_token"`
	ExpiresAt          time.Time           `json:"expires_at"`
	SourceFormat       string              `json:"source_format"`
	Headers            []string            `json:"headers"`
	SuggestedMapping   MappingPayload      `json:"suggested_mapping"`
	CurrentMapping     MappingPayload      `json:"current_mapping"`
	TargetLedgerID     *string             `json:"target_ledger_id"`
	DedupStrategy      string              `json:"dedup_strategy"`
	AutoTagNames       []string            `json:"auto_tag_names"`
	Stats              StatsPayload        `json:"stats"`
	SampleRows         []map[string]string `json:"sample_rows"`
	SampleTransactions []TxPayload         `json:"sample_transactions"`
}
