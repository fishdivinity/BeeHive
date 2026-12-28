package importdata

import "strings"

// 对齐 upstream services/import_data/parsers/beecount.py 的 11 组表头别名。
var beeCountHeaderAliases = map[string][]string{
	"tx_type":      {"type", "类型", "類型"},
	"category":     {"category", "分类", "分類"},
	"subcategory":  {"subcategory", "子分类", "子分類"},
	"amount":       {"amount", "金额", "金額"},
	"account":      {"account", "账户", "帳戶"},
	"from_account": {"from_account", "from account", "转出账户", "轉出帳戶"},
	"to_account":   {"to_account", "to account", "转入账户", "轉入帳戶"},
	"note":         {"note", "备注", "備註"},
	"time":         {"time", "时间", "時間"},
	"tags":         {"tags", "标签", "標籤"},
	"attachments":  {"attachments", "附件"},
}

// beeCountAliasOrder 固定 11 组遍历顺序（sniff 只计分，顺序不影响分值）。
var beeCountAliasOrder = []string{
	"tx_type", "category", "subcategory", "amount", "account",
	"from_account", "to_account", "note", "time", "tags", "attachments",
}

// BeeCountSniff 对齐 BeeCountParser.sniff：11 组里至少命中 8 组（sample 已小写）。
func BeeCountSniff(sampleLower string) bool {
	score := 0
	for _, group := range beeCountAliasOrder {
		for _, alias := range beeCountHeaderAliases[group] {
			if strings.Contains(sampleLower, strings.ToLower(alias)) {
				score++
				break
			}
		}
	}
	return score >= 8
}

// BeeCountFindHeaderRow 对齐 BeeCountParser.find_header_row：非空 rows 固定第 0 行。
func BeeCountFindHeaderRow(rows [][]string) int {
	if len(rows) == 0 {
		return -1
	}
	return 0
}

func normalizeHeader(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func columnFor(headers []string, aliases []string) *string {
	aliasSet := make(map[string]struct{}, len(aliases))
	for _, a := range aliases {
		aliasSet[strings.ToLower(a)] = struct{}{}
	}
	for _, h := range headers {
		if _, ok := aliasSet[normalizeHeader(h)]; ok {
			value := h
			return &value
		}
	}
	return nil
}

// BeeCountSuggestMapping 对齐 BeeCountParser.suggest_mapping。
func BeeCountSuggestMapping(headers []string) ImportFieldMapping {
	return ImportFieldMapping{
		TxType:               columnFor(headers, beeCountHeaderAliases["tx_type"]),
		Amount:               columnFor(headers, beeCountHeaderAliases["amount"]),
		HappenedAt:           columnFor(headers, beeCountHeaderAliases["time"]),
		CategoryName:         columnFor(headers, beeCountHeaderAliases["category"]),
		SubcategoryName:      columnFor(headers, beeCountHeaderAliases["subcategory"]),
		AccountName:          columnFor(headers, beeCountHeaderAliases["account"]),
		FromAccountName:      columnFor(headers, beeCountHeaderAliases["from_account"]),
		ToAccountName:        columnFor(headers, beeCountHeaderAliases["to_account"]),
		Note:                 columnFor(headers, beeCountHeaderAliases["note"]),
		Tags:                 nonNilStrings(columnFor(headers, beeCountHeaderAliases["tags"])),
		DatetimeFormat:       nil,
		StripCurrencySymbols: false,
		ExpenseIsNegative:    false,
	}
}

func nonNilStrings(p *string) []string {
	if p == nil {
		return []string{}
	}
	return []string{*p}
}
