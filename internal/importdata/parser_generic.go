package importdata

import (
	"regexp"
	"strings"
)

// 对齐 upstream services/import_data/parsers/generic.py 的 fuzzy 别名正则。
var genericPatterns = map[string]*regexp.Regexp{
	"tx_type":           regexp.MustCompile(`(?i)^(类型|type|kind|收[/／]?支|收支)$`),
	"amount":            regexp.MustCompile(`(?i)(金额|amount|amt|价格|price|总金额|发生额|sum|total)`),
	"currency":          regexp.MustCompile(`(?i)^(币种|幣種|货币|貨幣|currency|currency\s*code)$`),
	"happened_at":       regexp.MustCompile(`(?i)(交易时间|交易创建时间|创建时间|发生时间|happened|时间|日期|date|when)`),
	"category_name":     regexp.MustCompile(`(?i)(分类|交易类型|类别|商品类目|主类目|顶级分类|父类|category|cat$)`),
	"subcategory_name":  regexp.MustCompile(`(?i)(二级分类|子分类|子类目|subcategory|sub.?cat)`),
	"account_name":      regexp.MustCompile(`(?i)(账户|账号|account|支付方式|付款方式|收[/／]?付款方式|来源|出处)`),
	"from_account_name": regexp.MustCompile(`(?i)(转出|from.?account|source.?account|出账)`),
	"to_account_name":   regexp.MustCompile(`(?i)(转入|to.?account|dest.?account|target.?account|入账)`),
	"note":              regexp.MustCompile(`(?i)(商品说明|商品|商家|对方|交易对方|备注|note|description|说明|memo)`),
	"tags":              regexp.MustCompile(`(?i)(标签|tag|label)`),
}

// GenericSniff 永远 false（让 beecount 优先；generic 是 fallback）。
func GenericSniff(string) bool { return false }

// GenericFindHeaderRow 对齐 GenericParser.find_header_row：
// 前 30 行里找第一个 >=3 列、且后续最多 10 行内同列数 >=5 行的行，默认 0。
func GenericFindHeaderRow(rows [][]string) int {
	if len(rows) == 0 {
		return -1
	}
	maxCheck := min(len(rows), 30)
	for i := range maxCheck {
		candCols := len(rows[i])
		if candCols < 3 {
			continue
		}
		checkEnd := min(i+10, len(rows))
		consistent := 0
		for j := i + 1; j < checkEnd; j++ {
			if len(rows[j]) == candCols {
				consistent++
			}
		}
		if consistent >= 5 {
			return i
		}
	}
	return 0
}

func genericMatch(headers []string, field string, taken map[string]struct{}) *string {
	pattern := genericPatterns[field]
	for _, h := range headers {
		if _, used := taken[h]; used {
			continue
		}
		if pattern.MatchString(h) {
			value := h
			return &value
		}
	}
	return nil
}

// GenericSuggestMapping 对齐 GenericParser.suggest_mapping（按字段顺序先到先得，tab 去重）。
func GenericSuggestMapping(headers []string) ImportFieldMapping {
	nonEmpty := make([]string, 0, len(headers))
	for _, h := range headers {
		if strings.TrimSpace(h) != "" {
			nonEmpty = append(nonEmpty, h)
		}
	}
	taken := map[string]struct{}{}
	grab := func(field string) *string {
		m := genericMatch(nonEmpty, field, taken)
		if m != nil {
			taken[*m] = struct{}{}
		}
		return m
	}
	mapping := ImportFieldMapping{
		TxType:               grab("tx_type"),
		Amount:               grab("amount"),
		Currency:             grab("currency"),
		HappenedAt:           grab("happened_at"),
		CategoryName:         grab("category_name"),
		SubcategoryName:      grab("subcategory_name"),
		AccountName:          grab("account_name"),
		FromAccountName:      grab("from_account_name"),
		ToAccountName:        grab("to_account_name"),
		Note:                 grab("note"),
		Tags:                 nonNilStrings(grab("tags")),
		DatetimeFormat:       nil,
		StripCurrencySymbols: true,
		ExpenseIsNegative:    false,
	}
	return mapping
}
