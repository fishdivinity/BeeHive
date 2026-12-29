package sync

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func seedLedger(t *testing.T, env *testEnv, ledgerID, userID, externalID string) {
	t.Helper()
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(env.ctx, `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			VALUES (?,?,?,?, 'CNY',1,?)`, ledgerID, userID, externalID, "Book", store.FormatTime(env.now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(env.ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES (?,?,'owner',?)`,
			ledgerID, userID, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
}

func appendTestChange(t *testing.T, env *testEnv, c *store.Change) int64 {
	t.Helper()
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error { return store.Append(env.ctx, tx, c) }); err != nil {
		t.Fatalf("append change: %v", err)
	}
	return c.Seq
}

func TestPullNullDeviceVisibleAndActorEnrichment(t *testing.T) {
	env := newTestEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	base := env.now.Add(-10 * time.Minute)
	ledgerID := "l1"
	mk := func(seq int64, scope, scopeKey, entityType, syncID, action, payload string, device, actor *string, at time.Time) {
		user := "u1"
		c := &store.Change{
			Seq: seq, Scope: scope, ScopeKey: scopeKey, UserID: user,
			EntityType: entityType, EntitySyncID: syncID, Action: action,
			Payload: []byte(payload), UpdatedAt: at,
			UpdatedByDeviceID: device, UpdatedByUserID: actor,
		}
		if scope == ScopeLedger {
			c.LedgerID = &ledgerID
		}
		appendTestChange(t, env, c)
	}
	actor2 := "u2"
	mk(2, ScopeLedger, "l1", "transaction", "tx-1", ActionUpsert,
		`{"syncId":"tx-1","amount":1}`, nil, &actor2, base.Add(time.Minute))
	mk(3, ScopeLedger, "l1", "transaction", "tx-2", ActionUpsert,
		`{"syncId":"tx-2"}`, new("d1"), new("u1"), base.Add(2*time.Minute))
	mk(4, ScopeLedger, "l1", "transaction", "tx-3", ActionUpsert,
		`{"syncId":"tx-3"}`, new("d2"), new("row-actor"), base.Add(3*time.Minute))
	mk(5, ScopeUser, "u1", "category", "cat-1", ActionUpsert, `{}`, nil, new("u1"), base.Add(4*time.Minute))
	mk(6, ScopeLedger, "l1", "ledger_snapshot", "ledger_snapshot_restore", ActionUpsert,
		`{"content":"{}"}`, nil, new("u1"), base.Add(5*time.Minute))
	// tx-3 有投影行：/sync/pull 仅从 read_tx_projection 补齐交易 actor（对齐上游
	// pull.py:210-275），不使用 change_log.updated_by_user_id 的变更行回退。
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO read_tx_projection(
			ledger_id, sync_id, user_id, tx_type, amount, happened_at,
			created_by_user_id, last_edited_by_user_id)
			VALUES ('l1','tx-3','u1','expense',1,?,'u1','u2')`, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatalf("seed tx projection: %v", err)
	}

	// 普通增量 pull：d1 过滤掉同设备行，但 NULL 设备（服务端 restore）必须在流里。
	resp, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 1, DeviceID: new("d1"), Limit: 100})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if len(resp.Changes) != 4 {
		t.Fatalf("changes=%d want 4: %+v", len(resp.Changes), resp.Changes)
	}
	byID := map[int64]ChangeDTO{}
	for _, c := range resp.Changes {
		byID[c.ChangeID] = c
	}
	c2, ok := byID[2]
	if !ok {
		t.Fatalf("NULL-device row seq=2 missing from incremental pull: %+v", resp.Changes)
	}
	if c2.UpdatedByDeviceID != nil {
		t.Fatalf("seq=2 updated_by_device_id=%v want nil", *c2.UpdatedByDeviceID)
	}
	if _, exists := c2.Payload["updatedByUserId"]; exists {
		t.Fatalf("seq=2 must not get change-row actor fallback (no projection row): %v", c2.Payload)
	}
	if _, exists := c2.Payload["createdByUserId"]; exists {
		t.Fatalf("seq=2 must not get change-row actor fallback: %v", c2.Payload)
	}
	if _, ok := byID[3]; ok {
		t.Fatalf("same-device row seq=3 should be filtered")
	}
	if c4, ok := byID[4]; !ok || c4.UpdatedByDeviceID == nil || *c4.UpdatedByDeviceID != "d2" {
		t.Fatalf("seq=4 device should be d2: %+v", c4)
	} else {
		// 投影存在时从 read_tx_projection 补齐 creator/editor，且不取 change 行 actor。
		if got, _ := c4.Payload["createdByUserId"].(string); got != "u1" {
			t.Fatalf("seq=4 projection createdByUserId=%v want u1", c4.Payload["createdByUserId"])
		}
		if got, _ := c4.Payload["updatedByUserId"].(string); got != "u2" {
			t.Fatalf("seq=4 projection updatedByUserId=%v want u2", c4.Payload["updatedByUserId"])
		}
	}
	if c5, ok := byID[5]; !ok || c5.UpdatedByDeviceID != nil || c5.Scope != ScopeUser {
		t.Fatalf("seq=5 user-scope null device: %+v", c5)
	}
	if _, ok := byID[6]; !ok {
		t.Fatalf("restore snapshot NULL-device row missing")
	}
	// restore_device_id：不过滤设备，包含同设备行。
	restoreResp, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 1, RestoreDeviceID: new("d1"), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(restoreResp.Changes) != 5 {
		t.Fatalf("restore pull changes=%d want 5", len(restoreResp.Changes))
	}
}

func TestFullSnapshotCacheInvalidation(t *testing.T) {
	env, clock := newMutableClockEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	user := "u1"
	ledgerID := "l1"
	mkSnap := func(seq int64, action string, at time.Time) int64 {
		c := &store.Change{
			Seq: seq, Scope: ScopeLedger, ScopeKey: "l1", LedgerID: &ledgerID, UserID: user,
			EntityType: "ledger_snapshot", EntitySyncID: "ledger-a", Action: action,
			Payload: []byte(`{"content":"{}"}`), UpdatedAt: at,
			UpdatedByDeviceID: nil, UpdatedByUserID: &user,
		}
		return appendTestChange(t, env, c)
	}
	mkSnap(1, ActionUpsert, env.now.Add(-5*time.Minute))
	full1, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full1.Snapshot == nil {
		t.Fatalf("full1: %v %+v", err, full1)
	}
	full2, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full2.Snapshot == nil {
		t.Fatalf("full2: %v %+v", err, full2)
	}
	if full1.Snapshot == full2.Snapshot {
		t.Fatal("cache hit must still return a fresh FullSnapshot wrapper")
	}
	*clock = clock.Add(5 * time.Second)
	full2b, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full2b.Snapshot == nil {
		t.Fatalf("full2b: %v %+v", err, full2b)
	}
	if full2b.Snapshot == full2.Snapshot {
		t.Fatal("each Full response must allocate a new wrapper")
	}
	if full2b.Snapshot.UpdatedAt == full2.Snapshot.UpdatedAt || full2b.Snapshot.UpdatedAt != formatTimestamp(*clock) {
		t.Fatalf("cache hit must refresh updated_at: before=%s after=%s want=%s",
			full2.Snapshot.UpdatedAt, full2b.Snapshot.UpdatedAt, formatTimestamp(*clock))
	}
	if len(env.engine.snapshotCache.entries) != 1 {
		t.Fatalf("cache should keep one entry per ledger, got %d", len(env.engine.snapshotCache.entries))
	}
	originalContent, _ := full1.Snapshot.Payload["content"].(string)
	if originalContent == "" {
		t.Fatalf("snapshot content missing: %+v", full1.Snapshot.Payload)
	}
	// 命中不得暴露共享可变 payload：修改旧包装不影响后续响应。
	full1.Snapshot.Payload["content"] = "tampered"
	full2b.Snapshot.Payload["metadata"].(map[string]any)["source"] = "tampered"
	full2c, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full2c.Snapshot == nil {
		t.Fatalf("full2c: %v %+v", err, full2c)
	}
	if full2c.Snapshot.Payload["content"] != originalContent {
		t.Fatalf("cached content was shared/mutated: %+v", full2c.Snapshot.Payload)
	}
	if src, _ := full2c.Snapshot.Payload["metadata"].(map[string]any)["source"].(string); src != "lazy_rebuild" {
		t.Fatalf("cached metadata map was shared/mutated: %+v", full2c.Snapshot.Payload)
	}
	// 新事件改变 ledgerChangeID：旧键不再命中，返回新快照。
	mkSnap(2, ActionUpsert, env.now.Add(-4*time.Minute))
	full3, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full3.Snapshot == nil {
		t.Fatalf("full3: %v %+v", err, full3)
	}
	if full3.Snapshot == full1.Snapshot || full3.Snapshot.ChangeID != 2 {
		t.Fatalf("full3 should be rebuilt with change_id 2: %+v", full3.Snapshot)
	}
	if full3.Snapshot.Payload["content"] != originalContent {
		t.Fatalf("full3 did not rebuild content after version change: %+v", full3.Snapshot.Payload)
	}
	if len(env.engine.snapshotCache.entries) != 1 {
		t.Fatalf("version change must overwrite same ledger entry, got %d", len(env.engine.snapshotCache.entries))
	}
	// 显式失效（restore 提交后调用）：同 key 也重建。
	env.engine.InvalidateLedgerSnapshots("l1")
	full4, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || full4.Snapshot == nil {
		t.Fatalf("full4: %v %+v", err, full4)
	}
	if full4.Snapshot == full3.Snapshot {
		t.Fatal("invalidate should drop cached snapshot even when key unchanged")
	}
	if len(env.engine.snapshotCache.entries) == 0 {
		t.Fatal("full4 should repopulate cache")
	}
}

func TestFullSnapshotCacheConcurrentRestoreAndFull(t *testing.T) {
	env := newTestEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	user := "u1"
	ledgerID := "l1"
	c := &store.Change{
		Seq: 1, Scope: ScopeLedger, ScopeKey: "l1", LedgerID: &ledgerID, UserID: user,
		EntityType: "ledger_snapshot", EntitySyncID: "ledger-a", Action: ActionUpsert,
		Payload: []byte(`{"content":"{}"}`), UpdatedAt: env.now.Add(-time.Minute),
		UpdatedByUserID: &user,
	}
	appendTestChange(t, env, c)

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := env.engine.Full(env.ctx, "u1", "ext-l1")
				if err != nil {
					errCh <- err
					return
				}
				if resp.Snapshot == nil || resp.Snapshot.Payload == nil {
					errCh <- context.Canceled
					return
				}
			}
		})
	}
	// 模拟 restore：追加 ledger_snapshot_restore 事件并在提交后失效缓存。
	lastSeq := int64(1)
	for i := range 10 {
		lastSeq = int64(2 + i)
		if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
			cc := &store.Change{
				Scope: ScopeLedger, ScopeKey: "l1", LedgerID: &ledgerID, UserID: user,
				EntityType: "ledger_snapshot", EntitySyncID: "ledger_snapshot_restore", Action: ActionUpsert,
				Payload: []byte(`{"content":"{}"}`), UpdatedAt: env.now,
				UpdatedByUserID: &user,
			}
			return store.Append(env.ctx, tx, cc)
		}); err != nil {
			t.Fatal(err)
		}
		env.engine.InvalidateLedgerSnapshots("l1")
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent full failed: %v", err)
	}
	final, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil || final.Snapshot == nil || final.Snapshot.ChangeID != lastSeq {
		t.Fatalf("final full: err=%v snapshot=%+v want change_id=%d", err, final, lastSeq)
	}
}

func TestSnapshotCacheLRUEviction(t *testing.T) {
	c := newSnapshotCache(2)
	c.put("l1", "u1", 1, 1, "l1-v1")
	c.put("l2", "u1", 1, 1, "l2-v1")
	c.put("l3", "u1", 1, 1, "l3-v1")
	if c.len() != 2 {
		t.Fatalf("len=%d want 2", c.len())
	}
	if _, _, _, ok := c.get("l1", "u1", 1); ok {
		t.Fatal("oldest entry should be evicted")
	}
	// 同一 ledger 的旧版本被新版本覆盖，不会累积多键。
	c.put("l2", "u1", 2, 5, "l2-v2")
	if c.len() != 2 {
		t.Fatalf("same ledger overwrite should not grow cache, len=%d", c.len())
	}
	if _, _, _, ok := c.get("l2", "u1", 1); ok {
		t.Fatal("stale version must miss")
	}
	// 版本不匹配的 get 删除旧条目（上游 snapshot_cache.get 语义）。
	if c.len() != 1 {
		t.Fatalf("stale get should drop old entry, len=%d", c.len())
	}
	c.put("l2", "u1", 2, 5, "l2-v2")
	if cid, content, _, ok := c.get("l2", "u1", 2); !ok || cid != 5 || content != "l2-v2" {
		t.Fatalf("current version lookup = (%d,%q,%v)", cid, content, ok)
	}
	c.put("l3", "u1", 1, 3, "l3-v1")
	if n := c.clear(); n != 2 {
		t.Fatalf("invalidated=%d want 2", n)
	}
	if c.len() != 0 {
		t.Fatalf("cache should be empty after invalidation")
	}
}
