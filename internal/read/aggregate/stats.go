package aggregate

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SummarizeTransactions 复刻账本维度 _projection_totals 的收支/余额规则。
func SummarizeTransactions(transactions []Transaction) LedgerTotals {
	var out LedgerTotals
	for _, tx := range transactions {
		out.TransactionCount++
		effective := tx.EffectiveAmount()
		if out.LatestHappenedAt == nil || tx.HappenedAt.After(*out.LatestHappenedAt) {
			happened := tx.HappenedAt.UTC()
			out.LatestHappenedAt = &happened
		}
		switch tx.TxType {
		case "income":
			if !tx.ExcludeFromStats {
				out.IncomeTotal += effective
			}
			out.Balance += effective
		case "expense":
			if !tx.ExcludeFromStats {
				out.ExpenseTotal += effective
			}
			out.Balance -= effective
		}
	}
	return out
}

// AggregateAccountStats 复刻 /workspace/accounts 的账户统计：
// 收支按原始 amount 聚合，转账按 from 减、to 加并各自计一笔（count 也包含转账）。
func AggregateAccountStats(transactions []Transaction) map[string]AccountStats {
	acc := NewAccountStatsAccumulator()
	for _, tx := range transactions {
		acc.Add(tx)
	}
	return acc.Finish()
}

// AccountStatsAccumulator 逐条累加账户统计，允许读路径边查边算而不保留全部交易。
type AccountStatsAccumulator struct {
	out         map[string]AccountStats
	transferNet map[string]float64
}

// NewAccountStatsAccumulator 创建账户统计累加器。
func NewAccountStatsAccumulator() *AccountStatsAccumulator {
	return &AccountStatsAccumulator{
		out:         make(map[string]AccountStats),
		transferNet: make(map[string]float64),
	}
}

// Add 累加交易对账户统计与转账净额的影响。
func (a *AccountStatsAccumulator) Add(tx Transaction) {
	if a == nil {
		return
	}
	switch tx.TxType {
	case "income", "expense":
		if tx.AccountSyncID == "" {
			return
		}
		stat := a.out[tx.AccountSyncID]
		stat.Count++
		if tx.TxType == "income" {
			stat.Income += tx.Amount
		} else {
			stat.Expense += tx.Amount
		}
		a.out[tx.AccountSyncID] = stat
	case "transfer":
		if tx.FromAccountSyncID != "" {
			stat := a.out[tx.FromAccountSyncID]
			stat.Count++
			a.out[tx.FromAccountSyncID] = stat
			a.transferNet[tx.FromAccountSyncID] -= tx.Amount
		}
		if tx.ToAccountSyncID != "" {
			stat := a.out[tx.ToAccountSyncID]
			stat.Count++
			a.out[tx.ToAccountSyncID] = stat
			a.transferNet[tx.ToAccountSyncID] += tx.Amount
		}
	}
}

// Finish 返回每个账户的统计结果。
func (a *AccountStatsAccumulator) Finish() map[string]AccountStats {
	if a == nil {
		return map[string]AccountStats{}
	}
	for id, stat := range a.out {
		stat.Balance = stat.Income - stat.Expense + a.transferNet[id]
		a.out[id] = stat
	}
	return a.out
}

// TagRef 是标签统计所需的标签标识与名称。
type TagRef struct {
	ID   string
	Name string
}

func stringifyAnything(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%v", v)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// AggregateTagStats 复刻 /workspace/tags 的交易聚合：先按 tagIds 精确匹配，
// 一个都没匹配上时再按 tags_csv 的名称（大小写不敏感）回退。排除标记在聚合前过滤。
func AggregateTagStats(transactions []Transaction, tags []TagRef) map[string]TagStats {
	acc := NewTagStatsAccumulator(tags)
	for _, tx := range transactions {
		acc.Add(tx)
	}
	return acc.Finish()
}

// TagStatsAccumulator 逐条累加标签统计，交易过滤和回退规则与 AggregateTagStats 一致。
type TagStatsAccumulator struct {
	byID     map[string]TagStats
	nameToID map[string]string
}

// NewTagStatsAccumulator 用已知标签初始化统计累加器。
func NewTagStatsAccumulator(tags []TagRef) *TagStatsAccumulator {
	acc := &TagStatsAccumulator{
		byID:     make(map[string]TagStats, len(tags)),
		nameToID: make(map[string]string, len(tags)),
	}
	for _, tag := range tags {
		if tag.ID == "" {
			continue
		}
		acc.byID[tag.ID] = TagStats{}
		name := strings.TrimSpace(tag.Name)
		if name != "" {
			acc.nameToID[strings.ToLower(name)] = tag.ID
		}
	}
	return acc
}

// Add 根据交易标签匹配并累计统计。
func (a *TagStatsAccumulator) Add(tx Transaction) {
	if a == nil || tx.ExcludeFromStats {
		return
	}
	matched := make(map[string]struct{})
	if tx.TagSyncIDsJSON != "" {
		var rawIDs []any
		if err := json.Unmarshal([]byte(tx.TagSyncIDsJSON), &rawIDs); err == nil {
			for _, raw := range rawIDs {
				id := strings.TrimSpace(stringifyAnything(raw))
				if _, ok := a.byID[id]; ok {
					matched[id] = struct{}{}
				}
			}
		}
	}
	if len(matched) == 0 && tx.TagsCSV != "" {
		for part := range strings.SplitSeq(tx.TagsCSV, ",") {
			key := strings.ToLower(strings.TrimSpace(part))
			if key == "" {
				continue
			}
			if id, ok := a.nameToID[key]; ok {
				matched[id] = struct{}{}
			}
		}
	}
	amount := tx.EffectiveAmount()
	for id := range matched {
		stat := a.byID[id]
		stat.Count++
		switch tx.TxType {
		case "expense":
			stat.ExpenseTotal += amount
		case "income":
			stat.IncomeTotal += amount
		}
		a.byID[id] = stat
	}
}

// Finish 返回按标签标识索引的统计结果。
func (a *TagStatsAccumulator) Finish() map[string]TagStats {
	if a == nil {
		return map[string]TagStats{}
	}
	return a.byID
}
