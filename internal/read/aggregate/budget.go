package aggregate

import (
	"math"
	"sort"
	"time"
)

type Budget struct {
	SyncID         string
	Type           string
	CategorySyncID string
	Amount         float64
	Period         string
	StartDay       int
	Enabled        bool
}

type Category struct {
	SyncID       string
	Name         string
	Kind         string
	Level        int
	SortOrder    int
	ParentSyncID string
	ParentName   string
}

type BudgetUsageInput struct {
	Budgets       []Budget
	Categories    []Category
	Transactions  []Transaction
	MonthStartDay int
	Now           time.Time
}

// DedupeBudgets 复刻上游的重复数据处理：按 (type, category_sync_id) 去重，
// 同键取 sync_id 字典序最大的一行；category 预算缺 category_sync_id 直接丢弃。
// 返回结果按理论主键排序，保证跨驱动输出稳定。
func DedupeBudgets(budgets []Budget) []Budget {
	type key struct {
		kind string
		cat  string
	}
	dedup := make(map[key]Budget)
	for _, b := range budgets {
		btype := b.Type
		if btype == "" {
			btype = "total"
		}
		if btype == "category" && b.CategorySyncID == "" {
			continue
		}
		k := key{kind: btype, cat: b.CategorySyncID}
		current, ok := dedup[k]
		if !ok || current.SyncID < b.SyncID {
			b.Type = btype
			dedup[k] = b
		}
	}
	out := make([]Budget, 0, len(dedup))
	for _, b := range dedup {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		if out[i].CategorySyncID != out[j].CategorySyncID {
			return out[i].CategorySyncID < out[j].CategorySyncID
		}
		return out[i].SyncID < out[j].SyncID
	})
	return out
}

// CurrentPeriodRange 返回账本当前预算周期的 UTC [start, end)，按 month_start_day 切月。
func CurrentPeriodRange(monthStartDay int, now time.Time) (time.Time, time.Time) {
	day := ClampMonthStartDay(monthStartDay)
	utcNow := now.UTC()
	if utcNow.Day() >= day {
		start := time.Date(utcNow.Year(), utcNow.Month(), day, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	}
	end := time.Date(utcNow.Year(), utcNow.Month(), day, 0, 0, 0, 0, time.UTC)
	return end.AddDate(0, -1, 0), end
}

func splitCSVNames(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := make([]string, 0)
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i != len(raw) && raw[i] != ',' {
			continue
		}
		if i > start {
			// 与上游 _tags_list 一致：空白项丢弃，保留项内原字符（trim 两端空格）。
			part := trimSpace(raw[start:i])
			if part != "" {
				parts = append(parts, part)
			}
		}
		start = i + 1
	}
	return parts
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

// BuildBudgetUsage 计算每个去重后预算在当前账本周期内的已用金额。
func BuildBudgetUsage(in BudgetUsageInput) []BudgetUsageItem {
	budgets := DedupeBudgets(in.Budgets)
	start, end := CurrentPeriodRange(in.MonthStartDay, in.Now)
	children := make(map[string][]string)
	for _, category := range in.Categories {
		if category.ParentSyncID != "" {
			children[category.ParentSyncID] = append(children[category.ParentSyncID], category.SyncID)
		}
	}
	items := make([]BudgetUsageItem, 0, len(budgets))
	for _, budget := range budgets {
		categorySet := map[string]struct{}{}
		if budget.Type == "category" && budget.CategorySyncID != "" {
			categorySet[budget.CategorySyncID] = struct{}{}
			for _, childID := range children[budget.CategorySyncID] {
				categorySet[childID] = struct{}{}
			}
		}
		used := 0.0
		for _, tx := range in.Transactions {
			if tx.TxType != "expense" || tx.ExcludeFromBudget {
				continue
			}
			happened := tx.HappenedAt.UTC()
			if happened.Before(start) || !happened.Before(end) {
				continue
			}
			if budget.Type == "category" && budget.CategorySyncID != "" {
				if _, ok := categorySet[tx.CategorySyncID]; !ok {
					continue
				}
			}
			used += tx.EffectiveAmount()
		}
		items = append(items, BudgetUsageItem{BudgetID: budget.SyncID, Used: math.Abs(used)})
	}
	return items
}
