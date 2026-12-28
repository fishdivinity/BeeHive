package sync

import (
	"container/list"
	"sync"
)

// snapshotCache 是 /sync/full 的进程内 LRU 快照缓存（上限 128，对齐上游）。
//
// 每个账本只保留一条 (version, content)；version = max(ledger_change_id,
// owner user-scope cursor)。命中要求 version 完全相等，不匹配时删除旧条目
// 交给调用方重建，避免同一账本多版本累积挤占容量。
type snapshotCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]*list.Element
	order   *list.List
}

type snapshotCacheEntry struct {
	ledgerID string
	version  int64
	changeID int64
	content  string
}

func newSnapshotCache(max int) *snapshotCache {
	if max <= 0 {
		max = 128
	}
	return &snapshotCache{
		max:     max,
		entries: map[string]*list.Element{},
		order:   list.New(),
	}
}

func (c *snapshotCache) get(ledgerID string, version int64) (int64, string, bool) {
	if c == nil {
		return 0, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[ledgerID]
	if !ok {
		return 0, "", false
	}
	entry := el.Value.(*snapshotCacheEntry)
	if entry.version != version {
		delete(c.entries, ledgerID)
		c.order.Remove(el)
		return 0, "", false
	}
	c.order.MoveToFront(el)
	return entry.changeID, entry.content, true
}

func (c *snapshotCache) put(ledgerID string, version, changeID int64, content string) {
	if c == nil || ledgerID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[ledgerID]; ok {
		entry := el.Value.(*snapshotCacheEntry)
		entry.version = version
		entry.changeID = changeID
		entry.content = content
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&snapshotCacheEntry{
		ledgerID: ledgerID,
		version:  version,
		changeID: changeID,
		content:  content,
	})
	c.entries[ledgerID] = el
	for c.order.Len() > c.max {
		back := c.order.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*snapshotCacheEntry)
		delete(c.entries, entry.ledgerID)
		c.order.Remove(back)
	}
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
