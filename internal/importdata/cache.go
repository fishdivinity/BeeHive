package importdata

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// TokenEntry 是导入缓存中的一条记录（对齐 cache._Entry）。
type TokenEntry struct {
	UserID         string
	Data           *ImportData
	Mapping        ImportFieldMapping
	TargetLedgerID *string
	DedupStrategy  string
	AutoTagNames   []string
	CreatedAt      time.Time
}

// ErrTokenCacheBudget 表示待保存的导入数据超过缓存预算。
var ErrTokenCacheBudget = errors.New("import token cache budget exceeded")

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMapping(m ImportFieldMapping) ImportFieldMapping {
	out := m
	out.TxType = cloneStringPtr(m.TxType)
	out.Amount = cloneStringPtr(m.Amount)
	out.HappenedAt = cloneStringPtr(m.HappenedAt)
	out.CategoryName = cloneStringPtr(m.CategoryName)
	out.SubcategoryName = cloneStringPtr(m.SubcategoryName)
	out.AccountName = cloneStringPtr(m.AccountName)
	out.FromAccountName = cloneStringPtr(m.FromAccountName)
	out.ToAccountName = cloneStringPtr(m.ToAccountName)
	out.Note = cloneStringPtr(m.Note)
	out.Currency = cloneStringPtr(m.Currency)
	out.Tags = append([]string{}, m.Tags...)
	out.DatetimeFormat = cloneStringPtr(m.DatetimeFormat)
	if m.TZOffsetMinutes != nil {
		v := *m.TZOffsetMinutes
		out.TZOffsetMinutes = &v
	}
	return out
}

func (e *TokenEntry) clone() *TokenEntry {
	if e == nil {
		return nil
	}
	out := &TokenEntry{
		UserID:         e.UserID,
		Data:           e.Data,
		Mapping:        cloneMapping(e.Mapping),
		TargetLedgerID: cloneStringPtr(e.TargetLedgerID),
		DedupStrategy:  e.DedupStrategy,
		AutoTagNames:   append([]string{}, e.AutoTagNames...),
		CreatedAt:      e.CreatedAt,
	}
	return out
}

const (
	tokenEntryBaseBytes = 512
	tokenRowBaseBytes   = 96
	tokenCellBaseBytes  = 40
)

func mappingSize(m ImportFieldMapping) int64 {
	var size int64
	for _, p := range []*string{
		m.TxType, m.Amount, m.HappenedAt, m.CategoryName, m.SubcategoryName,
		m.AccountName, m.FromAccountName, m.ToAccountName, m.Note, m.Currency, m.DatetimeFormat,
	} {
		if p != nil {
			size += int64(len(*p))
		}
	}
	for _, tag := range m.Tags {
		size += int64(len(tag)) + 16
	}
	if m.TZOffsetMinutes != nil {
		size += 8
	}
	return size
}

func tokenDataSize(d *ImportData) int64 {
	if d == nil {
		return 0
	}
	size := int64(256 + len(d.SourceFormat))
	for _, h := range d.Headers {
		size += int64(len(h)) + 16
	}
	size += mappingSize(d.SuggestedMapping)
	for _, row := range d.Rows {
		size += tokenRowBaseBytes + int64(len(row.RawLine))
		size += int64(len(row.Cells)) * tokenCellBaseBytes
		// 单元格键来自 Headers，字符串字节只在上方计一次；值单独计。
		for _, value := range row.Cells {
			size += int64(len(value))
		}
	}
	for _, w := range d.ParseWarnings {
		size += int64(64 + len(w.Code) + len(w.Message) + len(w.RawLine))
	}
	return size
}

func tokenEntrySize(entry *TokenEntry) int64 {
	if entry == nil {
		return 0
	}
	size := int64(tokenEntryBaseBytes + len(entry.UserID) + len(entry.DedupStrategy))
	if entry.TargetLedgerID != nil {
		size += int64(len(*entry.TargetLedgerID))
	}
	size += mappingSize(entry.Mapping)
	for _, tag := range entry.AutoTagNames {
		size += int64(len(tag)) + 16
	}
	return size + tokenDataSize(entry.Data)
}

// TokenCacheOptions 配置 TokenCache；零值字段取默认值。
type TokenCacheOptions struct {
	Now             func() time.Time
	TTL             time.Duration
	MaxBytes        int64
	MaxUserBytes    int64
	MaxEntries      int
	CleanupInterval time.Duration
}

// TokenCache 是进程内导入 token 缓存（30 分钟 TTL、单 user 一个 active token）。
// 全局与每用户都有字节预算和条数预算：超出全局预算时按创建时间淘汰最旧条目；
// 单条记录超过任一预算时直接拒绝，不写入也不驱逐已有记录。
type TokenCache struct {
	mu           sync.Mutex
	tokens       map[string]*TokenEntry
	userActive   map[string]string
	userBytes    map[string]int64
	sizes        map[string]int64
	totalBytes   int64
	ttl          time.Duration
	now          func() time.Time
	maxBytes     int64
	maxUserBytes int64
	maxEntries   int
	// newToken 可注入（测试 token 格式/碰撞）；默认 imp_ + uuid4hex[:24]。
	newToken func() string

	cleanupInterval time.Duration
	stopCh          chan struct{}
	doneCh          chan struct{}
	closeOnce       sync.Once
}

// NewTokenCache 构造 token 缓存；now 默认 time.Now（TTL 按调用时刻差计算）。
func NewTokenCache(now func() time.Time) *TokenCache {
	return NewTokenCacheWithOptions(TokenCacheOptions{Now: now})
}

// NewTokenCacheWithOptions 构造带自定义预算/清理周期的 token 缓存，并启动后台过期清理。
func NewTokenCacheWithOptions(opts TokenCacheOptions) *TokenCache {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = TokenTTL
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxTokenCacheBytes
	}
	maxUserBytes := opts.MaxUserBytes
	if maxUserBytes <= 0 {
		maxUserBytes = MaxTokenUserBytes
	}
	if maxUserBytes > maxBytes {
		maxUserBytes = maxBytes
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = MaxTokenCacheEntries
	}
	interval := opts.CleanupInterval
	if interval <= 0 {
		interval = TokenCleanupInterval
	}
	out := &TokenCache{
		tokens:          map[string]*TokenEntry{},
		userActive:      map[string]string{},
		userBytes:       map[string]int64{},
		sizes:           map[string]int64{},
		ttl:             ttl,
		now:             now,
		maxBytes:        maxBytes,
		maxUserBytes:    maxUserBytes,
		maxEntries:      maxEntries,
		cleanupInterval: interval,
		stopCh:          make(chan struct{}),
		doneCh:          make(chan struct{}),
		newToken: func() string {
			hex := strings.ReplaceAll(uuid.NewString(), "-", "")
			if len(hex) > 24 {
				hex = hex[:24]
			}
			return "imp_" + hex
		},
	}
	go out.runCleanup()
	return out
}

func (c *TokenCache) runCleanup() {
	defer close(c.doneCh)
	ticker := time.NewTicker(c.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.PurgeExpired()
		}
	}
}

// Close 停止后台过期清理；可重复调用。
func (c *TokenCache) Close() {
	c.closeOnce.Do(func() {
		close(c.stopCh)
		<-c.doneCh
	})
}

func (c *TokenCache) nowTime() time.Time { return c.now() }

// MaxBytes 返回全局字节预算。
func (c *TokenCache) MaxBytes() int64 { return c.maxBytes }

// UserByteLimit 返回每用户字节预算。
func (c *TokenCache) UserByteLimit() int64 { return c.maxUserBytes }

// EntryCount 返回当前缓存条目数（诊断/测试用）。
func (c *TokenCache) EntryCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tokens)
}

// BytesUsed 返回当前缓存记录的估算字节数（诊断/测试用）。
func (c *TokenCache) BytesUsed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

func (c *TokenCache) removeTokenLocked(token string, entry *TokenEntry) {
	delete(c.tokens, token)
	if c.userActive[entry.UserID] == token {
		delete(c.userActive, entry.UserID)
	}
	// 尺寸记录缺失只可能来自旧数据/内部错误；按当前条目估算兜底，避免账目漂移。
	size, ok := c.sizes[token]
	if !ok {
		size = tokenEntrySize(entry)
	}
	delete(c.sizes, token)
	c.totalBytes -= size
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	c.userBytes[entry.UserID] -= size
	if c.userBytes[entry.UserID] <= 0 {
		delete(c.userBytes, entry.UserID)
	}
}

func (c *TokenCache) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-c.ttl)
	for token, entry := range c.tokens {
		if entry.CreatedAt.Before(cutoff) {
			c.removeTokenLocked(token, entry)
		}
	}
}

// PurgeExpired 清理过期 token（测试/巡检可调）。
func (c *TokenCache) PurgeExpired() {
	c.mu.Lock()
	c.purgeExpiredLocked(c.nowTime())
	c.mu.Unlock()
}

// evictOldestLocked 淘汰除 skipUser 外创建时间最早的条目。
func (c *TokenCache) evictOldestLocked(skipUser string) bool {
	var oldestToken string
	var oldest *TokenEntry
	for token, entry := range c.tokens {
		if entry.UserID == skipUser {
			continue
		}
		if oldest == nil || entry.CreatedAt.Before(oldest.CreatedAt) ||
			(entry.CreatedAt.Equal(oldest.CreatedAt) && token < oldestToken) {
			oldest, oldestToken = entry, token
		}
	}
	if oldest == nil {
		return false
	}
	c.removeTokenLocked(oldestToken, oldest)
	return true
}

// SaveTokenData 对齐 cache.save_token_data：同 user 旧 active token 自动失效。
// 返回 (token, expires_at)；expires_at = now UTC 去微秒 + 30min。
// 单条记录超过每用户或全局预算时返回 ErrTokenCacheBudget 且不修改缓存。
func (c *TokenCache) SaveTokenData(
	userID string,
	data *ImportData,
	mapping ImportFieldMapping,
	targetLedgerID *string,
	dedupStrategy string,
	autoTagNames []string,
) (string, time.Time, error) {
	entry := &TokenEntry{
		UserID:         userID,
		Data:           data,
		Mapping:        cloneMapping(mapping),
		TargetLedgerID: cloneStringPtr(targetLedgerID),
		DedupStrategy:  dedupStrategy,
		AutoTagNames:   append([]string{}, autoTagNames...),
	}
	size := tokenEntrySize(entry)
	if size > c.maxUserBytes || size > c.maxBytes {
		return "", time.Time{}, fmt.Errorf("%w: entry needs %d bytes (per-user limit %d, global limit %d)", ErrTokenCacheBudget, size, c.maxUserBytes, c.maxBytes)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowTime()
	entry.CreatedAt = now
	c.purgeExpiredLocked(now)
	if old, ok := c.userActive[userID]; ok {
		if oldEntry, exists := c.tokens[old]; exists {
			c.removeTokenLocked(old, oldEntry)
		} else {
			delete(c.userActive, userID)
		}
	}
	for len(c.tokens) >= c.maxEntries || c.totalBytes+size > c.maxBytes {
		if !c.evictOldestLocked(userID) {
			break
		}
	}
	if len(c.tokens) >= c.maxEntries || c.totalBytes+size > c.maxBytes {
		return "", time.Time{}, fmt.Errorf("%w: cache_full", ErrTokenCacheBudget)
	}
	token := c.newToken()
	c.tokens[token] = entry
	c.userActive[userID] = token
	c.sizes[token] = size
	c.totalBytes += size
	c.userBytes[userID] += size
	expiresAt := now.UTC().Truncate(time.Second).Add(c.ttl)
	return token, expiresAt, nil
}

// GetTokenData 对齐 cache.get_token_data：校验归属，不刷新 TTL。
func (c *TokenCache) GetTokenData(token, userID string) *TokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purgeExpiredLocked(c.nowTime())
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return nil
	}
	return entry.clone()
}

// TokenUpdate 描述 preview 阶段对 token 的覆盖（对齐 update_token 的 None=保持）。
type TokenUpdate struct {
	Mapping        *ImportFieldMapping // nil = 保持
	TargetSet      bool
	TargetLedgerID *string // TargetSet=true 时生效（nil 清空/"" 覆盖空串）
	DedupStrategy  *string // nil = 保持
	AutoTagSet     bool
	AutoTagNames   []string // AutoTagSet=true 时可覆盖成空数组
}

// UpdateToken 对齐 cache.update_token；过期 token 不可更新。
func (c *TokenCache) UpdateToken(token, userID string, patch TokenUpdate) *TokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purgeExpiredLocked(c.nowTime())
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return nil
	}
	updated := entry.clone()
	if patch.Mapping != nil {
		updated.Mapping = cloneMapping(*patch.Mapping)
	}
	if patch.TargetSet {
		updated.TargetLedgerID = cloneStringPtr(patch.TargetLedgerID)
	}
	if patch.DedupStrategy != nil {
		updated.DedupStrategy = *patch.DedupStrategy
	}
	if patch.AutoTagSet {
		updated.AutoTagNames = append([]string{}, patch.AutoTagNames...)
	}
	newSize := tokenEntrySize(updated)
	if newSize > c.maxUserBytes || newSize > c.maxBytes {
		return nil
	}
	oldSize := c.sizes[token]
	delta := newSize - oldSize
	for c.totalBytes+delta > c.maxBytes {
		if !c.evictOldestLocked(userID) {
			return nil
		}
	}
	c.tokens[token] = updated
	c.sizes[token] = newSize
	c.totalBytes += delta
	c.userBytes[userID] += delta
	return updated.clone()
}

// ConsumeToken 对齐 cache.consume_token：成功后删除；归属不符时放回且不误删他人的记录。
func (c *TokenCache) ConsumeToken(token, userID string) *TokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purgeExpiredLocked(c.nowTime())
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return nil
	}
	c.removeTokenLocked(token, entry)
	return entry.clone()
}

// CancelToken 对齐 cache.cancel_token：仅本人可取消；过期 token 不可取消。
func (c *TokenCache) CancelToken(token, userID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purgeExpiredLocked(c.nowTime())
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return false
	}
	c.removeTokenLocked(token, entry)
	return true
}

// ClearAll 清空全部 token（测试用）。
func (c *TokenCache) ClearAll() {
	c.mu.Lock()
	c.tokens = map[string]*TokenEntry{}
	c.userActive = map[string]string{}
	c.userBytes = map[string]int64{}
	c.sizes = map[string]int64{}
	c.totalBytes = 0
	c.mu.Unlock()
}

// ExpiresAtFor 对齐 preview 每次返回的 expires_at（now UTC 去微秒 + 30min）。
func (c *TokenCache) ExpiresAtFor() time.Time {
	return c.nowTime().UTC().Truncate(time.Second).Add(c.ttl)
}
