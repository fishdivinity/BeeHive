package importdata

import (
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// CategoryKey 是 (name, kind) 键（对齐 Python set[tuple[str,str]]）。
type CategoryKey struct {
	Name string
	Kind string
}

// DedupKey 是交易去重键 (type, amount-str, happened_at-iso)。
type DedupKey struct {
	TxType     string
	Amount     string
	HappenedAt string
}

// ExistingSets 对齐 build_existing_sets 的返回。
type ExistingSets struct {
	AccountNames map[string]struct{}
	CategoryKeys map[CategoryKey]struct{}
	TagNames     map[string]struct{}
	DedupKeys    map[DedupKey]struct{}
}

// EmptyExistingSets 返回空集合（target 未解析或无账本时用）。
func EmptyExistingSets() *ExistingSets {
	return &ExistingSets{
		AccountNames: map[string]struct{}{},
		CategoryKeys: map[CategoryKey]struct{}{},
		TagNames:     map[string]struct{}{},
		DedupKeys:    map[DedupKey]struct{}{},
	}
}

// DedupKeyFor 对齐 execute/stats 的去重键计算。
func DedupKeyFor(tx ImportTransaction) DedupKey {
	return DedupKey{
		TxType:     tx.TxType,
		Amount:     tx.Amount.String(),
		HappenedAt: FormatISO(tx.HappenedAt),
	}
}

func asAnySlice(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case []map[string]any:
		out := make([]any, len(t))
		for i, m := range t {
			out[i] = m
		}
		return out
	default:
		return nil
	}
}

func asStringMap(v any) (map[string]any, bool) {
	switch t := v.(type) {
	case map[string]any:
		return t, true
	case map[string]string:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = val
		}
		return out, true
	default:
		return nil, false
	}
}

func snapshotString(m map[string]any, key string) string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func snapshotAmountString(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return pythonFloatString(t), true
		}
		return pythonFloatString(t), true
	case float32:
		return pythonFloatString(float64(t)), true
	case int:
		return itoa(t), true
	case int64:
		return int64ToStr(t), true
	case int32:
		return itoa(int(t)), true
	default:
		return "", false
	}
}

func itoa(n int) string {
	return int64ToStr(int64(n))
}

func int64ToStr(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	var buf [24]byte
	i := len(buf)
	m := n
	if neg {
		m = -m
	}
	for m > 0 {
		i--
		buf[i] = byte('0' + m%10)
		m /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// BuildExistingSets 对齐 stats.build_existing_sets（snapshot 为 dict 形态）。
func BuildExistingSets(snapshot map[string]any) *ExistingSets {
	out := EmptyExistingSets()
	if snapshot == nil {
		return out
	}
	for _, raw := range asAnySlice(snapshot["accounts"]) {
		m, ok := asStringMap(raw)
		if !ok {
			continue
		}
		if name := snapshotString(m, "name"); name != "" {
			out.AccountNames[name] = struct{}{}
		}
	}
	for _, raw := range asAnySlice(snapshot["categories"]) {
		m, ok := asStringMap(raw)
		if !ok {
			continue
		}
		name := snapshotString(m, "name")
		kind := snapshotString(m, "kind")
		if name != "" && kind != "" {
			out.CategoryKeys[CategoryKey{Name: name, Kind: kind}] = struct{}{}
		}
	}
	for _, raw := range asAnySlice(snapshot["tags"]) {
		m, ok := asStringMap(raw)
		if !ok {
			continue
		}
		if name := snapshotString(m, "name"); name != "" {
			out.TagNames[name] = struct{}{}
		}
	}
	for _, raw := range asAnySlice(snapshot["items"]) {
		m, ok := asStringMap(raw)
		if !ok {
			continue
		}
		txType := snapshotString(m, "type")
		amt, amtOK := snapshotAmountString(m["amount"])
		when := snapshotString(m, "happenedAt")
		if txType == "" || !amtOK || when == "" {
			continue
		}
		out.DedupKeys[DedupKey{TxType: txType, Amount: amt, HappenedAt: when}] = struct{}{}
	}
	return out
}

// CountByType 对齐 stats.CountByType。
type CountByType struct {
	ExpenseCount  int
	ExpenseTotal  Decimal
	IncomeCount   int
	IncomeTotal   Decimal
	TransferCount int
}

// EntityDiff 对齐 stats.EntityDiff。
type EntityDiff struct {
	NewNames     []string
	MatchedNames []string
}

// ImportStats 对齐 stats.ImportStats。
type ImportStats struct {
	TotalRows         int
	TimeRangeStart    *time.Time
	TimeRangeEnd      *time.Time
	TotalSignedAmount Decimal
	ByType            CountByType
	Accounts          EntityDiff
	Categories        EntityDiff
	Tags              EntityDiff
	SkippedDedup      int
	ParseErrors       []ImportError
	ParseWarnings     []ParseWarning
}

// ByTypePayload 对齐 stats payload 的 by_type 对象。
type ByTypePayload struct {
	ExpenseCount  int    `json:"expense_count"`
	ExpenseTotal  string `json:"expense_total"`
	IncomeCount   int    `json:"income_count"`
	IncomeTotal   string `json:"income_total"`
	TransferCount int    `json:"transfer_count"`
}

// EntityDiffPayload 对齐 accounts/categories/tags 的 diff 对象。
type EntityDiffPayload struct {
	NewNames     []string `json:"new_names"`
	MatchedNames []string `json:"matched_names"`
}

// ParseErrorPayload 对齐 parse_errors 元素。
type ParseErrorPayload struct {
	Code      string  `json:"code"`
	RowNumber int     `json:"row_number"`
	Message   string  `json:"message"`
	FieldName *string `json:"field_name"`
}

// ParseWarningPayload 对齐 parse_warnings 元素。
type ParseWarningPayload struct {
	Code      string `json:"code"`
	RowNumber int    `json:"row_number"`
	Message   string `json:"message"`
}

// StatsPayload 对齐 ImportStats.to_payload() 的 13 个键。
type StatsPayload struct {
	TotalRows          int                   `json:"total_rows"`
	TimeRangeStart     *string               `json:"time_range_start"`
	TimeRangeEnd       *string               `json:"time_range_end"`
	TotalSignedAmount  string                `json:"total_signed_amount"`
	ByType             ByTypePayload         `json:"by_type"`
	Accounts           EntityDiffPayload     `json:"accounts"`
	Categories         EntityDiffPayload     `json:"categories"`
	Tags               EntityDiffPayload     `json:"tags"`
	SkippedDedup       int                   `json:"skipped_dedup"`
	ParseErrors        []ParseErrorPayload   `json:"parse_errors"`
	ParseErrorsTotal   int                   `json:"parse_errors_total"`
	ParseWarnings      []ParseWarningPayload `json:"parse_warnings"`
	ParseWarningsTotal int                   `json:"parse_warnings_total"`
}

func sortedStringSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ComputeStats 对齐 stats.compute_stats。
func ComputeStats(
	txs []ImportTransaction,
	parseErrors []ImportError,
	parseWarnings []ParseWarning,
	existing *ExistingSets,
	extraTagNames []string,
) *ImportStats {
	if existing == nil {
		existing = EmptyExistingSets()
	}
	byType := CountByType{ExpenseTotal: ZeroDecimal(), IncomeTotal: ZeroDecimal()}
	var timeMin, timeMax *time.Time
	totalSigned := ZeroDecimal()

	newAccounts := map[string]struct{}{}
	matchedAccounts := map[string]struct{}{}
	newCategories := map[CategoryKey]struct{}{}
	matchedCategories := map[CategoryKey]struct{}{}
	newTags := map[string]struct{}{}
	matchedTags := map[string]struct{}{}
	skippedDedup := 0

	for i := range txs {
		tx := txs[i]
		switch tx.TxType {
		case "expense":
			byType.ExpenseCount++
			byType.ExpenseTotal = byType.ExpenseTotal.Add(tx.Amount)
			totalSigned = totalSigned.Sub(tx.Amount)
		case "income":
			byType.IncomeCount++
			byType.IncomeTotal = byType.IncomeTotal.Add(tx.Amount)
			totalSigned = totalSigned.Add(tx.Amount)
		default:
			byType.TransferCount++
		}
		t := tx.HappenedAt
		if timeMin == nil || t.Before(*timeMin) {
			tt := t
			timeMin = &tt
		}
		if timeMax == nil || t.After(*timeMax) {
			tt := t
			timeMax = &tt
		}
		for _, p := range []*string{tx.AccountName, tx.FromAccountName, tx.ToAccountName} {
			if p == nil || *p == "" {
				continue
			}
			name := *p
			if _, ok := existing.AccountNames[name]; ok {
				matchedAccounts[name] = struct{}{}
			} else {
				newAccounts[name] = struct{}{}
			}
		}
		if tx.CategoryName != nil && *tx.CategoryName != "" && tx.TxType != "transfer" {
			key := CategoryKey{Name: *tx.CategoryName, Kind: tx.TxType}
			if _, ok := existing.CategoryKeys[key]; ok {
				matchedCategories[key] = struct{}{}
			} else {
				newCategories[key] = struct{}{}
			}
		}
		if tx.ParentCategoryName != nil && *tx.ParentCategoryName != "" && tx.TxType != "transfer" {
			key := CategoryKey{Name: *tx.ParentCategoryName, Kind: tx.TxType}
			if _, ok := existing.CategoryKeys[key]; ok {
				matchedCategories[key] = struct{}{}
			} else {
				newCategories[key] = struct{}{}
			}
		}
		for _, tag := range tx.TagNames {
			if _, ok := existing.TagNames[tag]; ok {
				matchedTags[tag] = struct{}{}
			} else {
				newTags[tag] = struct{}{}
			}
		}
		if _, ok := existing.DedupKeys[DedupKeyFor(tx)]; ok {
			skippedDedup++
		}
	}
	for _, tag := range extraTagNames {
		if _, ok := existing.TagNames[tag]; ok {
			matchedTags[tag] = struct{}{}
		} else {
			newTags[tag] = struct{}{}
		}
	}
	categoryNewNames := map[string]struct{}{}
	for k := range newCategories {
		categoryNewNames[k.Name] = struct{}{}
	}
	categoryMatchedNames := map[string]struct{}{}
	for k := range matchedCategories {
		categoryMatchedNames[k.Name] = struct{}{}
	}
	return &ImportStats{
		TotalRows:         len(txs),
		TimeRangeStart:    timeMin,
		TimeRangeEnd:      timeMax,
		TotalSignedAmount: totalSigned,
		ByType:            byType,
		Accounts: EntityDiff{
			NewNames:     sortedStringSet(newAccounts),
			MatchedNames: sortedStringSet(matchedAccounts),
		},
		Categories: EntityDiff{
			NewNames:     sortedStringSet(categoryNewNames),
			MatchedNames: sortedStringSet(categoryMatchedNames),
		},
		Tags: EntityDiff{
			NewNames:     sortedStringSet(newTags),
			MatchedNames: sortedStringSet(matchedTags),
		},
		SkippedDedup:  skippedDedup,
		ParseErrors:   append([]ImportError{}, parseErrors...),
		ParseWarnings: append([]ParseWarning{}, parseWarnings...),
	}
}

// ToPayload 对齐 ImportStats.to_payload()（errors/warnings 各截前 50 条 + total）。
func (s *ImportStats) ToPayload() StatsPayload {
	if s == nil {
		return StatsPayload{}
	}
	var start, end *string
	if s.TimeRangeStart != nil {
		v := FormatISO(*s.TimeRangeStart)
		start = &v
	}
	if s.TimeRangeEnd != nil {
		v := FormatISO(*s.TimeRangeEnd)
		end = &v
	}
	errorsOut := make([]ParseErrorPayload, 0, len(s.ParseErrors))
	for i, e := range s.ParseErrors {
		if i >= 50 {
			break
		}
		errorsOut = append(errorsOut, ParseErrorPayload{
			Code: e.Code, RowNumber: e.RowNumber, Message: e.Message, FieldName: e.FieldName,
		})
	}
	warningsOut := make([]ParseWarningPayload, 0, len(s.ParseWarnings))
	for i, w := range s.ParseWarnings {
		if i >= 50 {
			break
		}
		warningsOut = append(warningsOut, ParseWarningPayload{
			Code: w.Code, RowNumber: w.RowNumber, Message: w.Message,
		})
	}
	return StatsPayload{
		TotalRows:         s.TotalRows,
		TimeRangeStart:    start,
		TimeRangeEnd:      end,
		TotalSignedAmount: s.TotalSignedAmount.String(),
		ByType: ByTypePayload{
			ExpenseCount:  s.ByType.ExpenseCount,
			ExpenseTotal:  s.ByType.ExpenseTotal.String(),
			IncomeCount:   s.ByType.IncomeCount,
			IncomeTotal:   s.ByType.IncomeTotal.String(),
			TransferCount: s.ByType.TransferCount,
		},
		Accounts:           EntityDiffPayload{NewNames: copyNonNil(s.Accounts.NewNames), MatchedNames: copyNonNil(s.Accounts.MatchedNames)},
		Categories:         EntityDiffPayload{NewNames: copyNonNil(s.Categories.NewNames), MatchedNames: copyNonNil(s.Categories.MatchedNames)},
		Tags:               EntityDiffPayload{NewNames: copyNonNil(s.Tags.NewNames), MatchedNames: copyNonNil(s.Tags.MatchedNames)},
		SkippedDedup:       s.SkippedDedup,
		ParseErrors:        errorsOut,
		ParseErrorsTotal:   len(s.ParseErrors),
		ParseWarnings:      warningsOut,
		ParseWarningsTotal: len(s.ParseWarnings),
	}
}

func copyNonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return append([]string{}, in...)
}

// BuildSummary 对齐 endpoints._build_summary（纯计算，不触碰数据库）。
func BuildSummary(
	token string,
	expiresAt time.Time,
	data *ImportData,
	mapping ImportFieldMapping,
	targetLedgerExtID *string,
	dedupStrategy string,
	autoTagNames []string,
	existing *ExistingSets,
) *ImportSummary {
	if existing == nil {
		existing = EmptyExistingSets()
	}
	txs, errorsList, warnings := ApplyMapping(data.Rows, mapping)
	allWarnings := make([]ParseWarning, 0, len(data.ParseWarnings)+len(warnings))
	allWarnings = append(allWarnings, data.ParseWarnings...)
	allWarnings = append(allWarnings, warnings...)
	stats := ComputeStats(txs, errorsList, allWarnings, existing, autoTagNames)
	sampleRows := make([]map[string]string, 0, 5)
	for i, r := range data.Rows {
		if i >= 5 {
			break
		}
		cells := make(map[string]string, len(r.Cells))
		maps.Copy(cells, r.Cells)
		sampleRows = append(sampleRows, cells)
	}
	sampleTxs := make([]TxPayload, 0, 10)
	for i, tx := range txs {
		if i >= 10 {
			break
		}
		sampleTxs = append(sampleTxs, TxToPayload(tx))
	}
	headers := copyNonNil(data.Headers)
	tags := copyNonNil(autoTagNames)
	return &ImportSummary{
		ImportToken:        token,
		ExpiresAt:          expiresAt,
		SourceFormat:       data.SourceFormat,
		Headers:            headers,
		SuggestedMapping:   MappingToPayload(data.SuggestedMapping),
		CurrentMapping:     MappingToPayload(mapping),
		TargetLedgerID:     targetLedgerExtID,
		DedupStrategy:      dedupStrategy,
		AutoTagNames:       tags,
		Stats:              stats.ToPayload(),
		SampleRows:         sampleRows,
		SampleTransactions: sampleTxs,
	}
}

// CollectNewAccounts 对齐 endpoints._collect_new_accounts（按 tx 顺序，去重）。
func CollectNewAccounts(txs []ImportTransaction, existing map[string]struct{}) []string {
	seen := make([]string, 0)
	seenSet := map[string]struct{}{}
	for _, tx := range txs {
		for _, p := range []*string{tx.AccountName, tx.FromAccountName, tx.ToAccountName} {
			if p == nil || *p == "" {
				continue
			}
			name := *p
			if _, ok := existing[name]; ok {
				continue
			}
			if _, ok := seenSet[name]; ok {
				continue
			}
			seen = append(seen, name)
			seenSet[name] = struct{}{}
		}
	}
	return seen
}

// NewCategory 是 execute 时待创建分类（parent 先于 child 排列）。
type NewCategory struct {
	Name       string
	Kind       string
	ParentName *string
}

// CollectNewCategories 对齐 endpoints._collect_new_categories：
// 跳过 transfer；parents（无 parent 或仅有 parent 行）先于 children。
func CollectNewCategories(txs []ImportTransaction, existing map[CategoryKey]struct{}) []NewCategory {
	parents := make([]NewCategory, 0)
	children := make([]NewCategory, 0)
	seen := map[CategoryKey]struct{}{}
	for _, tx := range txs {
		if tx.TxType == "transfer" {
			continue
		}
		kind := tx.TxType
		if tx.ParentCategoryName != nil && *tx.ParentCategoryName != "" {
			key := CategoryKey{Name: *tx.ParentCategoryName, Kind: kind}
			if _, ok := existing[key]; !ok {
				if _, ok := seen[key]; !ok {
					parents = append(parents, NewCategory{Name: *tx.ParentCategoryName, Kind: kind})
					seen[key] = struct{}{}
				}
			}
		}
		if tx.CategoryName != nil && *tx.CategoryName != "" {
			key := CategoryKey{Name: *tx.CategoryName, Kind: kind}
			if _, ok := existing[key]; !ok {
				if _, ok := seen[key]; !ok {
					if tx.ParentCategoryName != nil && *tx.ParentCategoryName != "" {
						parent := *tx.ParentCategoryName
						children = append(children, NewCategory{Name: *tx.CategoryName, Kind: kind, ParentName: &parent})
					} else {
						parents = append(parents, NewCategory{Name: *tx.CategoryName, Kind: kind})
					}
					seen[key] = struct{}{}
				}
			}
		}
	}
	return append(parents, children...)
}

// CollectNewTags 对齐 endpoints._collect_new_tags：autoTags 先，再逐 tx 标签。
func CollectNewTags(txs []ImportTransaction, autoTags []string, existing map[string]struct{}) []string {
	seen := make([]string, 0)
	seenSet := map[string]struct{}{}
	add := func(list []string) {
		for _, name := range list {
			if name == "" {
				continue
			}
			if _, ok := existing[name]; ok {
				continue
			}
			if _, ok := seenSet[name]; ok {
				continue
			}
			seen = append(seen, name)
			seenSet[name] = struct{}{}
		}
	}
	add(autoTags)
	for _, tx := range txs {
		add(tx.TagNames)
	}
	return seen
}

// MergedTags 对齐 _build_tx_payload：userTags + (autoTags 中不在 userTags 的)。
func MergedTags(tags []string, autoTags []string) []string {
	user := append([]string{}, tags...)
	out := append([]string{}, tags...)
	for _, t := range autoTags {
		if t == "" {
			continue
		}
		dup := slices.Contains(user, t)
		if !dup {
			out = append(out, t)
		}
	}
	return out
}
