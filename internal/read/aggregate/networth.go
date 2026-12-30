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

// ExchangeRateOverride 是用户配置的手动汇率覆盖。
type ExchangeRateOverride struct {
	BaseCurrency  string
	QuoteCurrency string
	Rate          string
}

// Account 是净值计算所用的账户初始信息。
type Account struct {
	SyncID         string
	AccountType    string
	Currency       string
	InitialBalance float64
}

// NetWorthInput 是净值历史聚合的输入。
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
	acc := NewNetWorthAccumulator(in)
	transactions := append([]Transaction(nil), in.Transactions...)
	sort.SliceStable(transactions, func(i, j int) bool {
		return transactions[i].HappenedAt.Before(transactions[j].HappenedAt)
	})
	for _, tx := range transactions {
		acc.Add(tx)
	}
	return acc.Finish()
}

// NetWorthAccumulator 按时间顺序逐条吸收交易并累计账户余额，避免把全部交易放入切片。
// Add 要求输入按 HappenedAt 升序（稳定顺序），与 BuildNetWorthHistory 的排序结果一致。
type NetWorthAccumulator struct {
	now             time.Time
	baseCurrency    string
	loc             *time.Location
	initByAccount   map[string]float64
	balances        map[string]float64
	isLiability     map[string]bool
	accountCurrency map[string]string
	currencies      map[string]struct{}
	rates           map[string]float64
	series          []NetWorthHistorySeriesItemOut
	lastBucket      string
}

// NewNetWorthAccumulator 根据账户与汇率设置初始化净值累加器。
func NewNetWorthAccumulator(in NetWorthInput) *NetWorthAccumulator {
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

	base := strings.ToUpper(strings.TrimSpace(in.BaseCurrency))
	if base == "" && len(currencies) == 1 {
		for currency := range currencies {
			base = currency
		}
	}
	rates := BuildRatesToBase(base, in.CachePayload, in.Overrides)
	balances := make(map[string]float64, len(initByAccount))
	maps.Copy(balances, initByAccount)
	return &NetWorthAccumulator{
		now:             in.Now,
		baseCurrency:    in.BaseCurrency,
		loc:             time.FixedZone("local", in.TZOffsetMinutes*60),
		initByAccount:   initByAccount,
		balances:        balances,
		isLiability:     isLiability,
		accountCurrency: accountCurrency,
		currencies:      currencies,
		rates:           rates,
		series:          make([]NetWorthHistorySeriesItemOut, 0),
	}
}

func (a *NetWorthAccumulator) apply(tx Transaction) {
	switch tx.TxType {
	case "income":
		if _, ok := a.balances[tx.AccountSyncID]; ok {
			a.balances[tx.AccountSyncID] += tx.Amount
		}
	case "expense":
		if _, ok := a.balances[tx.AccountSyncID]; ok {
			a.balances[tx.AccountSyncID] -= tx.Amount
		}
	case "transfer":
		fromAccount := tx.FromAccountSyncID
		if fromAccount == "" {
			fromAccount = tx.AccountSyncID
		}
		if _, ok := a.balances[fromAccount]; ok && fromAccount != "" {
			a.balances[fromAccount] -= tx.Amount
		}
		if tx.ToAccountSyncID != "" {
			if _, ok := a.balances[tx.ToAccountSyncID]; ok {
				a.balances[tx.ToAccountSyncID] += tx.Amount
			}
		}
	}
}

func (a *NetWorthAccumulator) netValues() (assets, liabilities float64) {
	for _, id := range sortedKeys(a.balances) {
		rate, ok := a.rates[a.accountCurrency[id]]
		if !ok {
			// 缺汇率的账户整条剔除，不能按 1.0 裸加。
			continue
		}
		valueBase := a.balances[id] * rate
		if a.isLiability[id] && valueBase <= 0 {
			liabilities += valueBase
		} else {
			assets += valueBase
		}
	}
	return assets, liabilities
}

// Add 在月份切换时结算净值并累计交易影响。
func (a *NetWorthAccumulator) Add(tx Transaction) {
	if a == nil || tx.HappenedAt.IsZero() {
		return
	}
	bucket := tx.HappenedAt.In(a.loc).Format("2006-01")
	if a.lastBucket != "" && bucket != a.lastBucket {
		assets, liabilities := a.netValues()
		a.series = append(a.series, NetWorthHistorySeriesItemOut{
			Bucket: a.lastBucket, NetWorth: assets + liabilities, Assets: assets, Liabilities: liabilities,
		})
	}
	a.apply(tx)
	a.lastBucket = bucket
}

// Finish 返回按月份排列的净值历史。
func (a *NetWorthAccumulator) Finish() NetWorthHistoryOut {
	if a == nil {
		return NetWorthHistoryOut{Series: []NetWorthHistorySeriesItemOut{}}
	}
	series := append([]NetWorthHistorySeriesItemOut(nil), a.series...)
	if a.lastBucket != "" {
		assets, liabilities := a.netValues()
		series = append(series, NetWorthHistorySeriesItemOut{
			Bucket: a.lastBucket, NetWorth: assets + liabilities, Assets: assets, Liabilities: liabilities,
		})
	}
	if len(series) == 0 && len(a.initByAccount) > 0 {
		assets, liabilities := a.netValues()
		series = append(series, NetWorthHistorySeriesItemOut{
			Bucket: a.now.UTC().Format("2006-01"), NetWorth: assets + liabilities,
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
		nowYM := a.now.In(a.loc).Format("2006-01")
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
	return NetWorthHistoryOut{Series: series, MultiCurrency: len(a.currencies) > 1}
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
