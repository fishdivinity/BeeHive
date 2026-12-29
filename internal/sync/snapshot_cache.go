package sync

import (
	"container/list"
	"sync"
)

const (
	// 单个快照超过该值时只服务当前请求，不进入进程内缓存。128 条无字节上限的
	// 整账本文档足以把 1 GiB 实例拖入 OOM；这里把总预算锁在 64 MiB 内。
	defaultSnapshotCacheMaxBytes   = 64 << 20
	defaultSnapshotMaxEntryBytes   = 16 << 20
	defaultSnapshotCacheMaxEntries = 128
)

// snapshotCache 是 /sync/full 的进程内 LRU 快照缓存。
//
// 每个账本只保留一条 (version, owner, masked)。version = max(ledger_change_id,
// owner user-scope cursor)。命中要求 version 完全相等，不匹配时删除旧条目
// 交给调用方重建，避免同一账本多版本累积挤占容量。
//
// owner 与 masked 分开存放，非 owner 命中时绝不回退到 owner 内容；首个非
// owner 请求生成脱敏副本后缓存，后续同版本非 owner 不再整份解码重编码。
// 缓存按条数与总字节双重限额，且不持有调用方读取/解析快照时的锁。
type snapshotCache struct {
	mu           sync.Mutex
	max          int
	maxBytes     int
	maxEntrySize int
	bytes        int
	entries      map[string]*list.Element
	order        *list.List
}

type snapshotCacheEntry struct {
	ledgerID string
	version  int64
	changeID int64
	owner    string
	masked   string
}

func (e *snapshotCacheEntry) byteSize() int {
	if e == nil {
		return 0
	}
	return len(e.owner) + len(e.masked)
}

func newSnapshotCache(max int) *snapshotCache {
	return newSnapshotCacheWithLimits(max, defaultSnapshotCacheMaxBytes, defaultSnapshotMaxEntryBytes)
}

func newSnapshotCacheWithLimits(maxEntries, maxBytes, maxEntryBytes int) *snapshotCache {
	if maxEntries <= 0 {
		maxEntries = defaultSnapshotCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultSnapshotCacheMaxBytes
	}
	if maxEntryBytes <= 0 || maxEntryBytes > maxBytes {
		maxEntryBytes = maxBytes
	}
	return &snapshotCache{
		max:          maxEntries,
		maxBytes:     maxBytes,
		maxEntrySize: maxEntryBytes,
		entries:      map[string]*list.Element{},
		order:        list.New(),
	}
}

// get 返回同版本的 owner 内容与（若已生成）masked 内容；不复制字符串，
// 调用方只读。版本不匹配时删除旧条目，避免旧大对象长期滞留。
func (c *snapshotCache) get(ledgerID string, version int64) (changeID int64, owner, masked string, ok bool) {
	if c == nil {
		return 0, "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, found := c.entries[ledgerID]
	if !found {
		return 0, "", "", false
	}
	entry := el.Value.(*snapshotCacheEntry)
	if entry.version != version {
		c.removeElementLocked(el)
		return 0, "", "", false
	}
	c.order.MoveToFront(el)
	return entry.changeID, entry.owner, entry.masked, true
}

// put 写入 owner 视图。旧版本不会覆盖新版本；超过单条或总预算时不缓存。
func (c *snapshotCache) put(ledgerID string, version, changeID int64, owner string) {
	if c == nil || ledgerID == "" {
		return
	}
	if len(owner) > c.maxEntrySize {
		c.dropIfVersion(ledgerID, version)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, found := c.entries[ledgerID]; found {
		entry := el.Value.(*snapshotCacheEntry)
		if entry.version > version {
			return
		}
		c.bytes -= entry.byteSize()
		entry.version = version
		entry.changeID = changeID
		entry.owner = owner
		entry.masked = ""
		c.bytes += entry.byteSize()
		c.order.MoveToFront(el)
		c.evictLocked(el)
		return
	}
	entry := &snapshotCacheEntry{
		ledgerID: ledgerID,
		version:  version,
		changeID: changeID,
		owner:    owner,
	}
	el := c.order.PushFront(entry)
	c.entries[ledgerID] = el
	c.bytes += entry.byteSize()
	c.evictLocked(nil)
}

// putMasked 缓存同版本的脱敏副本；仅当 owner 条目仍存在且版本一致时生效。
func (c *snapshotCache) putMasked(ledgerID string, version, changeID int64, masked string) {
	if c == nil || ledgerID == "" || masked == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, found := c.entries[ledgerID]
	if !found {
		return
	}
	entry := el.Value.(*snapshotCacheEntry)
	if entry.version != version || entry.changeID != changeID || entry.masked != "" {
		return
	}
	if entry.byteSize()+len(masked) > c.maxEntrySize {
		return
	}
	c.bytes += len(masked)
	entry.masked = masked
	c.order.MoveToFront(el)
	c.evictLocked(el)
}

// dropIfVersion 在新版本过大不缓存时移除旧条目，避免继续占着旧版本的预算。
func (c *snapshotCache) dropIfVersion(ledgerID string, version int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, found := c.entries[ledgerID]
	if !found {
		return
	}
	if entry := el.Value.(*snapshotCacheEntry); entry.version <= version {
		c.removeElementLocked(el)
	}
}

func (c *snapshotCache) evictLocked(keep *list.Element) {
	for c.order.Len() > c.max || c.bytes > c.maxBytes {
		back := c.order.Back()
		if back == nil {
			return
		}
		if back == keep && c.order.Len() == 1 {
			c.removeElementLocked(back)
			return
		}
		c.removeElementLocked(back)
	}
}

func (c *snapshotCache) removeElementLocked(el *list.Element) {
	entry := el.Value.(*snapshotCacheEntry)
	c.bytes -= entry.byteSize()
	delete(c.entries, entry.ledgerID)
	c.order.Remove(el)
}

// clear 清空全部账本缓存条目。
func (c *snapshotCache) clear() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := c.order.Len()
	c.entries = map[string]*list.Element{}
	c.order.Init()
	c.bytes = 0
	return removed
}

func (c *snapshotCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// InvalidateLedgerSnapshots 在 restore 事务提交后让快照缓存失效。
// restore 会重建 owner 的 user-global 投影，影响该 owner 的所有账本及共享成员，
// 但不会推进 owner user-scope cursor；这里做 coarse owner-wide invalidation，
// 直接清空整个进程内缓存（restore 极少，成本可接受）。
func (e *Engine) InvalidateLedgerSnapshots(string) {
	if e == nil || e.snapshotCache == nil {
		return
	}
	e.snapshotCache.clear()
}
