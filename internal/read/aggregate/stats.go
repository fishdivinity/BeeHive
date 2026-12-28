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
	out := make(map[string]AccountStats)
	transferNet := make(map[string]float64)
	for _, tx := range transactions {
		switch tx.TxType {
		case "income", "expense":
			if tx.AccountSyncID == "" {
				continue
			}
			stat := out[tx.AccountSyncID]
			stat.Count++
			if tx.TxType == "income" {
				stat.Income += tx.Amount
			} else {
				stat.Expense += tx.Amount
			}
			out[tx.AccountSyncID] = stat
		case "transfer":
			if tx.FromAccountSyncID != "" {
				stat := out[tx.FromAccountSyncID]
				stat.Count++
				out[tx.FromAccountSyncID] = stat
				transferNet[tx.FromAccountSyncID] -= tx.Amount
			}
			if tx.ToAccountSyncID != "" {
				stat := out[tx.ToAccountSyncID]
				stat.Count++
				out[tx.ToAccountSyncID] = stat
				transferNet[tx.ToAccountSyncID] += tx.Amount
			}
		}
	}
	for id, stat := range out {
		stat.Balance = stat.Income - stat.Expense + transferNet[id]
		out[id] = stat
	}
	return out
}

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
	byID := make(map[string]TagStats, len(tags))
	nameToID := make(map[string]string, len(tags))
	for _, tag := range tags {
		if tag.ID == "" {
			continue
		}
		byID[tag.ID] = TagStats{}
		name := strings.TrimSpace(tag.Name)
		if name != "" {
			nameToID[strings.ToLower(name)] = tag.ID
		}
	}
	for _, tx := range transactions {
		if tx.ExcludeFromStats {
			continue
		}
		matched := make(map[string]struct{})
		if tx.TagSyncIDsJSON != "" {
			var rawIDs []any
			if err := json.Unmarshal([]byte(tx.TagSyncIDsJSON), &rawIDs); err == nil {
				for _, raw := range rawIDs {
					id := strings.TrimSpace(stringifyAnything(raw))
					if _, ok := byID[id]; ok {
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
				if id, ok := nameToID[key]; ok {
					matched[id] = struct{}{}
				}
			}
		}
		amount := tx.EffectiveAmount()
		for id := range matched {
			stat := byID[id]
			stat.Count++
			if tx.TxType == "expense" {
				stat.ExpenseTotal += amount
			} else if tx.TxType == "income" {
				stat.IncomeTotal += amount
			}
			byID[id] = stat
		}
	}
	return byID
}
