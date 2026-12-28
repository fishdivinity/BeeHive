package importdata

import (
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

// TokenCache 是进程内导入 token 缓存（30 分钟 TTL、单 user 一个 active token）。
type TokenCache struct {
	mu         sync.Mutex
	tokens     map[string]*TokenEntry
	userActive map[string]string
	ttl        time.Duration
	now        func() time.Time
	// newToken 可注入（测试 token 格式/碰撞）；默认 imp_ + uuid4hex[:24]。
	newToken func() string
}

// NewTokenCache 构造 token 缓存；now 默认 time.Now（TTL 按调用时刻差计算）。
func NewTokenCache(now func() time.Time) *TokenCache {
	if now == nil {
		now = time.Now
	}
	return &TokenCache{
		tokens:     map[string]*TokenEntry{},
		userActive: map[string]string{},
		ttl:        TokenTTL,
		now:        now,
		newToken: func() string {
			hex := strings.ReplaceAll(uuid.NewString(), "-", "")
			if len(hex) > 24 {
				hex = hex[:24]
			}
			return "imp_" + hex
		},
	}
}

func (c *TokenCache) nowTime() time.Time { return c.now() }

func (c *TokenCache) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-c.ttl)
	for token, entry := range c.tokens {
		if entry.CreatedAt.Before(cutoff) {
			delete(c.tokens, token)
			if c.userActive[entry.UserID] == token {
				delete(c.userActive, entry.UserID)
			}
		}
	}
}

// PurgeExpired 清理过期 token（测试/巡检可调）。
func (c *TokenCache) PurgeExpired() {
	c.mu.Lock()
	c.purgeExpiredLocked(c.nowTime())
	c.mu.Unlock()
}

// SaveTokenData 对齐 cache.save_token_data：同 user 旧 active token 自动失效。
// 返回 (token, expires_at)；expires_at = now UTC 去微秒 + 30min。
func (c *TokenCache) SaveTokenData(
	userID string,
	data *ImportData,
	mapping ImportFieldMapping,
	targetLedgerID *string,
	dedupStrategy string,
	autoTagNames []string,
) (string, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowTime()
	c.purgeExpiredLocked(now)
	if old, ok := c.userActive[userID]; ok {
		delete(c.tokens, old)
	}
	token := c.newToken()
	entry := &TokenEntry{
		UserID:         userID,
		Data:           data,
		Mapping:        cloneMapping(mapping),
		TargetLedgerID: cloneStringPtr(targetLedgerID),
		DedupStrategy:  dedupStrategy,
		AutoTagNames:   append([]string{}, autoTagNames...),
		CreatedAt:      now,
	}
	c.tokens[token] = entry
	c.userActive[userID] = token
	expiresAt := now.UTC().Truncate(time.Second).Add(c.ttl)
	return token, expiresAt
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

// UpdateToken 对齐 cache.update_token。
func (c *TokenCache) UpdateToken(token, userID string, patch TokenUpdate) *TokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return nil
	}
	if patch.Mapping != nil {
		entry.Mapping = cloneMapping(*patch.Mapping)
	}
	if patch.TargetSet {
		entry.TargetLedgerID = cloneStringPtr(patch.TargetLedgerID)
	}
	if patch.DedupStrategy != nil {
		entry.DedupStrategy = *patch.DedupStrategy
	}
	if patch.AutoTagSet {
		entry.AutoTagNames = append([]string{}, patch.AutoTagNames...)
	}
	return entry.clone()
}

// ConsumeToken 对齐 cache.consume_token：成功后删除；归属不符时放回且不误删他人的记录。
func (c *TokenCache) ConsumeToken(token, userID string) *TokenEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.tokens[token]
	if !ok {
		return nil
	}
	if entry.UserID != userID {
		return nil
	}
	delete(c.tokens, token)
	if c.userActive[entry.UserID] == token {
		delete(c.userActive, entry.UserID)
	}
	return entry.clone()
}

// CancelToken 对齐 cache.cancel_token：仅本人可取消。
func (c *TokenCache) CancelToken(token, userID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.tokens[token]
	if !ok || entry.UserID != userID {
		return false
	}
	delete(c.tokens, token)
	if c.userActive[entry.UserID] == token {
		delete(c.userActive, entry.UserID)
	}
	return true
}

// ClearAll 清空全部 token（测试用）。
func (c *TokenCache) ClearAll() {
	c.mu.Lock()
	c.tokens = map[string]*TokenEntry{}
	c.userActive = map[string]string{}
	c.mu.Unlock()
}

// ExpiresAtFor 对齐 preview 每次返回的 expires_at（now UTC 去微秒 + 30min）。
func (c *TokenCache) ExpiresAtFor() time.Time {
	return c.nowTime().UTC().Truncate(time.Second).Add(c.ttl)
}
