package aggregate

import (
	"encoding/json"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ExchangeRateOverride struct {
	BaseCurrency  string
	QuoteCurrency string
	Rate          string
}

type Account struct {
	SyncID         string
	AccountType    string
	Currency       string
	InitialBalance float64
}

type NetWorthInput struct {
	Now             time.Time
	TZOffsetMinutes int
	BaseCurrency    string
	CachePayload    map[string]any
	Overrides       []ExchangeRateOverride
	Accounts        []Account
	Transactions    []Transaction
}

func numericValue(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// BuildRatesToBase 复刻汇率折算表：
//   - base 自身恒为 1；
//   - 自动缓存 payload 是「1 base = x quote」，取倒数 1/x；
//   - 手动 override 的 rate 直接覆盖自动汇率，且覆盖后写者胜；
//   - 非正数/非法值忽略。
func BuildRatesToBase(
	base string,
	cachePayload map[string]any,
	overrides []ExchangeRateOverride,
) map[string]float64 {
	base = strings.ToUpper(strings.TrimSpace(base))
	rates := make(map[string]float64)
	if base == "" {
		return rates
	}
	rates[base] = 1.0
	for quote, raw := range cachePayload {
		value, ok := numericValue(raw)
		if !ok || value <= 0 {
			continue
		}
		rates[strings.ToUpper(strings.TrimSpace(quote))] = 1.0 / value
	}
	for _, override := range overrides {
		if !strings.EqualFold(strings.TrimSpace(override.BaseCurrency), base) {
			continue
		}
		value, ok := numericValue(override.Rate)
		if !ok || value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		rates[strings.ToUpper(strings.TrimSpace(override.QuoteCurrency))] = value
	}
	return rates
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// BuildNetWorthHistory 复刻 /workspace/net-worth-history：按账户初始余额与交易累计余额，
// 折算到主币种，输出按月序列，缺失月份用上月末值前向填充。
func BuildNetWorthHistory(in NetWorthInput) NetWorthHistoryOut {
	initByAccount := make(map[string]float64, len(in.Accounts))
	isLiability := make(map[string]bool, len(in.Accounts))
	accountCurrency := make(map[string]string, len(in.Accounts))
	currencies := make(map[string]struct{})
	for _, account := range in.Accounts {
		currency := strings.ToUpper(strings.TrimSpace(account.Currency))
		if currency == "" {
			currency = "CNY"
		}
		initByAccount[account.SyncID] = account.InitialBalance
		isLiability[account.SyncID] = account.AccountType == "credit_card" || account.AccountType == "loan"
		accountCurrency[account.SyncID] = currency
		currencies[currency] = struct{}{}
	}
	multiCurrency := len(currencies) > 1

	base := strings.ToUpper(strings.TrimSpace(in.BaseCurrency))
	if base == "" && len(currencies) == 1 {
		for currency := range currencies {
			base = currency
		}
	}
	rates := BuildRatesToBase(base, in.CachePayload, in.Overrides)

	loc := time.FixedZone("local", in.TZOffsetMinutes*60)
	transactions := append([]Transaction(nil), in.Transactions...)
	sort.SliceStable(transactions, func(i, j int) bool {
		return transactions[i].HappenedAt.Before(transactions[j].HappenedAt)
	})

	balances := make(map[string]float64, len(initByAccount))
	maps.Copy(balances, initByAccount)
	apply := func(tx Transaction) {
		switch tx.TxType {
		case "income":
			if _, ok := balances[tx.AccountSyncID]; ok {
				balances[tx.AccountSyncID] += tx.Amount
			}
		case "expense":
			if _, ok := balances[tx.AccountSyncID]; ok {
				balances[tx.AccountSyncID] -= tx.Amount
			}
		case "transfer":
			fromAccount := tx.FromAccountSyncID
			if fromAccount == "" {
				fromAccount = tx.AccountSyncID
			}
			if _, ok := balances[fromAccount]; ok && fromAccount != "" {
				balances[fromAccount] -= tx.Amount
			}
			if tx.ToAccountSyncID != "" {
				if _, ok := balances[tx.ToAccountSyncID]; ok {
					balances[tx.ToAccountSyncID] += tx.Amount
				}
			}
		}
	}
	netValues := func() (assets, liabilities float64) {
		for _, id := range sortedKeys(balances) {
			rate, ok := rates[accountCurrency[id]]
			if !ok {
				// 缺汇率的账户整条剔除，不能按 1.0 裸加。
				continue
			}
			valueBase := balances[id] * rate
			if isLiability[id] && valueBase <= 0 {
				liabilities += valueBase
			} else {
				assets += valueBase
			}
		}
		return assets, liabilities
	}

	series := make([]NetWorthHistorySeriesItemOut, 0)
	lastBucket := ""
	for _, tx := range transactions {
		if tx.HappenedAt.IsZero() {
			continue
		}
		bucket := tx.HappenedAt.In(loc).Format("2006-01")
		if lastBucket != "" && bucket != lastBucket {
			assets, liabilities := netValues()
			series = append(series, NetWorthHistorySeriesItemOut{
				Bucket: lastBucket, NetWorth: assets + liabilities, Assets: assets, Liabilities: liabilities,
			})
		}
		apply(tx)
		lastBucket = bucket
	}
	if lastBucket != "" {
		assets, liabilities := netValues()
		series = append(series, NetWorthHistorySeriesItemOut{
			Bucket: lastBucket, NetWorth: assets + liabilities, Assets: assets, Liabilities: liabilities,
		})
	}
	if len(series) == 0 && len(initByAccount) > 0 {
		assets, liabilities := netValues()
		series = append(series, NetWorthHistorySeriesItemOut{
			Bucket: in.Now.UTC().Format("2006-01"), NetWorth: assets + liabilities,
			Assets: assets, Liabilities: liabilities,
		})
	}
	if len(series) > 0 {
		sparse := make(map[string]NetWorthHistorySeriesItemOut, len(series))
		for _, point := range series {
			sparse[point.Bucket] = point
		}
		startYear, startMonth := parseYearMonth(series[0].Bucket)
		endYear, endMonth := parseYearMonth(series[len(series)-1].Bucket)
		nowYM := in.Now.In(loc).Format("2006-01")
		if nowYM > formatYearMonth(endYear, endMonth) {
			endYear, endMonth = parseYearMonth(nowYM)
		}
		filled := make([]NetWorthHistorySeriesItemOut, 0)
		var (
			prev     NetWorthHistorySeriesItemOut
			havePrev bool
		)
		for y, m := startYear, startMonth; y < endYear || (y == endYear && m <= endMonth); {
			bucket := formatYearMonth(y, m)
			if point, ok := sparse[bucket]; ok {
				prev = point
				havePrev = true
				filled = append(filled, point)
			} else if havePrev {
				filled = append(filled, NetWorthHistorySeriesItemOut{
					Bucket: bucket, NetWorth: prev.NetWorth, Assets: prev.Assets, Liabilities: prev.Liabilities,
				})
			}
			m++
			if m > 12 {
				m = 1
				y++
			}
		}
		series = filled
	}
	return NetWorthHistoryOut{Series: series, MultiCurrency: multiCurrency}
}

func parseYearMonth(value string) (int, int) {
	year, _ := strconv.Atoi(value[:4])
	month, _ := strconv.Atoi(value[5:7])
	return year, month
}

func formatYearMonth(year, month int) string {
	return strconv.Itoa(year) + "-" + leftPad2(month)
}

func leftPad2(value int) string {
	if value < 10 {
		return "0" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}
