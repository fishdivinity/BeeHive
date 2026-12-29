package rates

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// cacheCore 是读写路径共用的唯一缓存协调器：
// 读旧行 → TTL 判断 → per-base 锁 → 双检 → 锁内事务外抓取 → 写缓存/旧行回退。
type cacheCore struct {
	db  DBTX
	ttl time.Duration
	now func() time.Time

	locksMu    sync.Mutex
	baseLocks  map[string]*rateBaseLock
	failuresMu sync.Mutex
	failures   map[string]rateFailure
	refreshSem chan struct{}
}

type rateFailure struct {
	until time.Time
	err   error
}

type rateBaseLock struct {
	mu   sync.Mutex
	refs int
}

type cacheSnapshot struct {
	base      string
	rateDate  string
	source    string
	rates     map[string]string
	fetchedAt time.Time
}

type cacheFetch func(ctx context.Context, base string) (FetchedRates, error)

func newCacheCore(db DBTX, ttl time.Duration, now func() time.Time) *cacheCore {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &cacheCore{
		db:         db,
		ttl:        ttl,
		now:        now,
		baseLocks:  make(map[string]*rateBaseLock),
		failures:   make(map[string]rateFailure),
		refreshSem: make(chan struct{}, rateMaxRefreshConc),
	}
}

// get 返回缓存快照与 stale 标记；失败时保留旧行回退（stale=true），无旧行才报错。
func (c *cacheCore) get(ctx context.Context, base string, fetch cacheFetch) (cacheSnapshot, bool, error) {
	base = strings.ToUpper(strings.TrimSpace(base))
	if !validRateBase(base) {
		return cacheSnapshot{}, false, errors.New("exchange rate base must be 3-8 ASCII letters")
	}
	now := c.now().UTC()
	row, found, err := c.read(ctx, base)
	if err != nil {
		return cacheSnapshot{}, false, err
	}
	if found && row.fetchedAt.Add(c.ttl).After(now) {
		return row, false, nil
	}

	unlock := c.lockBase(base)
	defer unlock()

	// 双检：等锁期间可能已有别的请求刷新成功。
	row, found, err = c.read(ctx, base)
	if err != nil {
		return cacheSnapshot{}, false, err
	}
	if found && row.fetchedAt.Add(c.ttl).After(now) {
		return row, false, nil
	}
	if failedErr, failed := c.recentFailure(base, now); failed {
		if found {
			return row, true, nil
		}
		return cacheSnapshot{}, false, failedErr
	}

	if fetch == nil {
		if found {
			return row, true, nil
		}
		return cacheSnapshot{}, false, errors.New("exchange rate provider unavailable")
	}
	select {
	case c.refreshSem <- struct{}{}:
		defer func() { <-c.refreshSem }()
	case <-ctx.Done():
		return cacheSnapshot{}, false, ctx.Err()
	}
	fetched, err := fetch(ctx, base)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			c.recordFailure(base, err, now)
		}
		if found {
			return row, true, nil
		}
		return cacheSnapshot{}, false, err
	}
	c.clearFailure(base)
	fetched = normalizeFetched(fetched, now)
	if err := c.write(ctx, base, fetched, now); err != nil {
		return cacheSnapshot{}, false, err
	}
	return cacheSnapshot{
		base:      base,
		rateDate:  fetched.RateDate,
		source:    fetched.Source,
		rates:     canonicalRates(fetched.Rates),
		fetchedAt: now,
	}, false, nil
}

// lockBase 返回按 base 独占的锁释放函数；引用归零即从表里删除，
// 因此并发刷新按 base 精确单飞，等待者清理后也不会留下长期增长的锁对象。
func (c *cacheCore) lockBase(base string) func() {
	c.locksMu.Lock()
	lock := c.baseLocks[base]
	if lock == nil {
		lock = &rateBaseLock{}
		c.baseLocks[base] = lock
	}
	lock.refs++
	c.locksMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		c.locksMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(c.baseLocks, base)
		}
		c.locksMu.Unlock()
	}
}

func validRateBase(base string) bool {
	if len(base) < 3 || len(base) > 8 {
		return false
	}
	for i := 0; i < len(base); i++ {
		ch := base[i]
		if ch < 'A' || ch > 'Z' {
			return false
		}
	}
	return true
}

func (c *cacheCore) recentFailure(base string, now time.Time) (error, bool) {
	c.failuresMu.Lock()
	defer c.failuresMu.Unlock()
	f, ok := c.failures[base]
	if !ok {
		return nil, false
	}
	if !now.Before(f.until) {
		delete(c.failures, base)
		return nil, false
	}
	return f.err, true
}

func (c *cacheCore) recordFailure(base string, err error, now time.Time) {
	c.failuresMu.Lock()
	defer c.failuresMu.Unlock()
	if len(c.failures) >= rateMaxNegativeKeys {
		for key, failure := range c.failures {
			if !now.Before(failure.until) {
				delete(c.failures, key)
			}
		}
		for len(c.failures) >= rateMaxNegativeKeys {
			for key := range c.failures {
				delete(c.failures, key)
				break
			}
		}
	}
	c.failures[base] = rateFailure{until: now.Add(rateNegativeTTL), err: err}
}

func (c *cacheCore) clearFailure(base string) {
	c.failuresMu.Lock()
	defer c.failuresMu.Unlock()
	delete(c.failures, base)
}

func (c *cacheCore) read(ctx context.Context, base string) (cacheSnapshot, bool, error) {
	var row cacheSnapshot
	var payload, fetchedRaw string
	var found bool
	err := c.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			SELECT rate_date, source, payload_json, fetched_at FROM exchange_rate_cache
			WHERE base_currency = ? LIMIT 1`, base).Scan(&row.rateDate, &row.source, &payload, &fetchedRaw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return cacheSnapshot{}, false, fmt.Errorf("读取汇率缓存 %s：%w", base, err)
	}
	if !found {
		return cacheSnapshot{}, false, nil
	}
	ratesMap, err := decodeCachedRates(payload)
	if err != nil {
		return cacheSnapshot{}, false, fmt.Errorf("解析汇率缓存 %s：%w", base, err)
	}
	fetchedAt, err := parseCacheTime(fetchedRaw)
	if err != nil {
		return cacheSnapshot{}, false, fmt.Errorf("解析汇率缓存时间 %s：%w", base, err)
	}
	row.base = base
	row.rates = ratesMap
	row.fetchedAt = fetchedAt
	return row, true, nil
}

func (c *cacheCore) write(ctx context.Context, base string, fetched FetchedRates, now time.Time) error {
	payload, err := pyjson.Dumps(canonicalRates(fetched.Rates))
	if err != nil {
		return err
	}
	return c.db.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO exchange_rate_cache(base_currency, rate_date, source, payload_json, fetched_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(base_currency) DO UPDATE SET
				rate_date = excluded.rate_date,
				source = excluded.source,
				payload_json = excluded.payload_json,
				fetched_at = excluded.fetched_at`,
			base, fetched.RateDate, fetched.Source, string(payload), store.FormatTime(now))
		return err
	})
}

func normalizeFetched(fetched FetchedRates, now time.Time) FetchedRates {
	rateDate := strings.TrimSpace(fetched.RateDate)
	if rateDate == "" {
		rateDate = now.Format("2006-01-02")
	}
	source := strings.TrimSpace(fetched.Source)
	if source == "" {
		source = "provider"
	}
	fetched.RateDate = rateDate
	fetched.Source = source
	return fetched
}

// canonicalRates 对齐上游 _normalize：键大写、保留全部键值（不过滤 <=0）。
func canonicalRates(rates map[string]string) map[string]string {
	out := make(map[string]string, len(rates))
	for key, value := range rates {
		out[strings.ToUpper(key)] = value
	}
	return out
}

func decodeCachedRates(raw string) (map[string]string, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return nil, errors.New("payload is not an object")
	}
	out := make(map[string]string, len(payload))
	for key, value := range payload {
		out[strings.ToUpper(strings.TrimSpace(key))] = stringifyValue(value)
	}
	return out, nil
}

func parseCacheTime(raw string) (time.Time, error) {
	if parsed, err := store.ParseTime(raw); err == nil {
		return parsed.UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间 %q", raw)
}

func cloneRates(rates map[string]string) map[string]string {
	out := make(map[string]string, len(rates))
	maps.Copy(out, rates)
	return out
}

// floats 复刻 routers/write/ledgers.py:202-209：逐项 float 解析，只保留 >0。
func (s cacheSnapshot) floats() map[string]float64 {
	out := make(map[string]float64, len(s.rates))
	for key, raw := range s.rates {
		value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			continue
		}
		if value > 0 {
			out[strings.ToUpper(strings.TrimSpace(key))] = value
		}
	}
	return out
}
