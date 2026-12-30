package sync

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestSnapshotCacheByteBudgetEvictsLRU(t *testing.T) {
	c := newSnapshotCacheWithLimits(10, 12, 12)
	c.put("l1", "u1", 1, 1, "123456")
	c.put("l2", "u1", 1, 1, "abcdef")
	c.put("l3", "u1", 1, 1, "zz")
	if c.len() != 2 || c.bytes != 8 {
		t.Fatalf("len=%d bytes=%d, want 2 and 8", c.len(), c.bytes)
	}
	if _, _, _, ok := c.get("l1", "u1", 1); ok {
		t.Fatal("oldest entry must be evicted by byte budget")
	}
	if _, owner, _, ok := c.get("l2", "u1", 1); !ok || owner != "abcdef" {
		t.Fatalf("l2 lookup = %q, %v", owner, ok)
	}
}

func TestSnapshotCacheSkipsOversizedEntryAndDropsOldVersion(t *testing.T) {
	c := newSnapshotCacheWithLimits(10, 32, 8)
	c.put("l1", "u1", 1, 1, "12345678")
	if c.len() != 1 {
		t.Fatalf("len=%d want 1", c.len())
	}
	c.put("l1", "u1", 2, 2, "too-large")
	if c.len() != 0 || c.bytes != 0 {
		t.Fatalf("oversized replacement left old entry: len=%d bytes=%d", c.len(), c.bytes)
	}
	c.put("l2", "u1", 1, 1, "too-large")
	if c.len() != 0 {
		t.Fatalf("oversized entry was cached")
	}
}

func TestSnapshotCacheStoresMaskedCopySeparately(t *testing.T) {
	c := newSnapshotCacheWithLimits(4, 64, 64)
	c.put("l1", "u1", 7, 11, "owner")
	c.putMasked("l1", "u1", 7, 11, "masked")
	changeID, owner, masked, ok := c.get("l1", "u1", 7)
	if !ok || changeID != 11 || owner != "owner" || masked != "masked" {
		t.Fatalf("get = (%d, %q, %q, %v)", changeID, owner, masked, ok)
	}
	c.putMasked("l1", "u1", 8, 12, "stale")
	if _, _, gotMasked, _ := c.get("l1", "u1", 7); gotMasked != "masked" {
		t.Fatalf("stale masked write changed entry: %q", gotMasked)
	}
	// 同账本新版本只改变 owner，旧 masked 必须清零。
	c.put("l1", "u1", 8, 12, "owner-v8")
	if _, _, gotMasked, _ := c.get("l1", "u1", 8); gotMasked != "" {
		t.Fatalf("new version kept stale masked content")
	}
}

func TestSnapshotCacheIsolatesOwnerAtSameVersion(t *testing.T) {
	c := newSnapshotCacheWithLimits(4, 256, 256)
	c.put("l1", "owner-a", 7, 11, "a-owner")
	c.putMasked("l1", "owner-a", 7, 11, "a-masked")
	if cid, owner, masked, ok := c.get("l1", "owner-a", 7); !ok || cid != 11 || owner != "a-owner" || masked != "a-masked" {
		t.Fatalf("owner-a lookup = (%d, %q, %q, %v)", cid, owner, masked, ok)
	}
	// 同 version 的另一 owner 不能命中；旧 owner 条目被丢弃。
	c.putMasked("l1", "owner-b", 7, 11, "b-masked-for-a")
	if _, _, masked, _ := c.get("l1", "owner-a", 7); masked != "a-masked" {
		t.Fatalf("wrong-owner masked write changed a entry: %q", masked)
	}
	if _, owner, masked, ok := c.get("l1", "owner-b", 7); ok {
		t.Fatalf("owner-b hit owner-a cache: owner=%q masked=%q", owner, masked)
	}
	// 新 owner 同 version 重建后，脱敏副本也仅属于新 owner。
	c.put("l1", "owner-b", 7, 11, "b-owner")
	c.putMasked("l1", "owner-b", 7, 11, "b-masked")
	if cid, owner, masked, ok := c.get("l1", "owner-b", 7); !ok || cid != 11 || owner != "b-owner" || masked != "b-masked" {
		t.Fatalf("owner-b lookup = (%d, %q, %q, %v)", cid, owner, masked, ok)
	}
	if cid, owner, masked, ok := c.get("l1", "owner-a", 7); ok {
		t.Fatalf("owner-a hit owner-b cache: cid=%d owner=%q masked=%q", cid, owner, masked)
	}
	// 所有权转回旧 owner 时即使版本更低，也必须替换当前条目，不能保留新 owner 数据。
	c.put("l1", "owner-a", 5, 9, "a-owner-v5")
	if cid, owner, masked, ok := c.get("l1", "owner-a", 5); !ok || cid != 9 || owner != "a-owner-v5" || masked != "" {
		t.Fatalf("owner-a v5 lookup = (%d, %q, %q, %v)", cid, owner, masked, ok)
	}
	if c.len() != 1 || c.bytes != len("a-owner-v5") {
		t.Fatalf("cache len=%d bytes=%d, want 1/%d", c.len(), c.bytes, len("a-owner-v5"))
	}
}

func TestSnapshotCacheRemoveLedgerIsTargeted(t *testing.T) {
	c := newSnapshotCacheWithLimits(4, 256, 256)
	c.put("l1", "u1", 1, 1, "l1-body")
	c.put("l2", "u1", 1, 1, "l2-body")
	if !c.removeLedger("l1") {
		t.Fatal("removeLedger(l1) = false")
	}
	if c.removeLedger("l1") || c.removeLedger("missing") {
		t.Fatal("removeLedger removed nonexistent entry")
	}
	if _, owner, _, ok := c.get("l2", "u1", 1); !ok || owner != "l2-body" {
		t.Fatalf("l2 affected by l1 removal: %q %v", owner, ok)
	}
	if c.len() != 1 {
		t.Fatalf("len=%d, want 1", c.len())
	}
}

func TestFullDoesNotBlockBehindOpenWriter(t *testing.T) {
	env := newTestEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	ledgerID := "l1"
	appendTestChange(t, env, &store.Change{
		Seq: 1, Scope: ScopeLedger, ScopeKey: ledgerID, LedgerID: &ledgerID, UserID: "u1",
		EntityType: "ledger_snapshot", EntitySyncID: "ledger-a", Action: ActionUpsert,
		Payload: []byte(`{"content":"{}"}`), UpdatedAt: env.now.Add(-time.Minute),
	})
	env.push("d1", txChange(ledgerID, "tx-full", ActionUpsert, "2026-12-20T11:59:00Z",
		map[string]any{"syncId": "tx-full", "type": "expense", "amount": 12.5, "happenedAt": "2026-12-20T11:59:00Z"}))

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(env.ctx, `INSERT INTO users(id,email,password_hash,created_at)
				VALUES ('hold-user','hold@example.com','x','2026-12-20T12:00:00.000000+00:00')`); err != nil {
				return err
			}
			close(writeStarted)
			<-releaseWrite
			return context.Canceled
		})
	}()
	select {
	case <-writeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not acquire the write connection")
	}

	fullDone := make(chan error, 1)
	var resp *FullResponse
	go func() {
		var err error
		resp, err = env.engine.Full(context.Background(), "u1", "ext-l1")
		fullDone <- err
	}()
	select {
	case err := <-fullDone:
		if err != nil {
			close(releaseWrite)
			t.Fatalf("Full failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releaseWrite)
		t.Fatal("Full blocked behind an open write transaction")
	}
	close(releaseWrite)
	if err := <-writeDone; err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("writer tx error = %v, want context.Canceled", err)
	}
	if resp == nil || resp.Snapshot == nil || !strings.Contains(resp.Snapshot.Payload["content"].(string), "ledgerSyncId") {
		t.Fatalf("unexpected snapshot response: %+v", resp)
	}
}
