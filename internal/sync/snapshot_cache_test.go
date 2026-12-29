package sync

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestSnapshotCacheByteBudgetEvictsLRU(t *testing.T) {
	c := newSnapshotCacheWithLimits(10, 12, 12)
	c.put("l1", 1, 1, "123456")
	c.put("l2", 1, 1, "abcdef")
	c.put("l3", 1, 1, "zz")
	if c.len() != 2 || c.bytes != 8 {
		t.Fatalf("len=%d bytes=%d, want 2 and 8", c.len(), c.bytes)
	}
	if _, _, _, ok := c.get("l1", 1); ok {
		t.Fatal("oldest entry must be evicted by byte budget")
	}
	if _, owner, _, ok := c.get("l2", 1); !ok || owner != "abcdef" {
		t.Fatalf("l2 lookup = %q, %v", owner, ok)
	}
}

func TestSnapshotCacheSkipsOversizedEntryAndDropsOldVersion(t *testing.T) {
	c := newSnapshotCacheWithLimits(10, 32, 8)
	c.put("l1", 1, 1, "12345678")
	if c.len() != 1 {
		t.Fatalf("len=%d want 1", c.len())
	}
	c.put("l1", 2, 2, "too-large")
	if c.len() != 0 || c.bytes != 0 {
		t.Fatalf("oversized replacement left old entry: len=%d bytes=%d", c.len(), c.bytes)
	}
	c.put("l2", 1, 1, "too-large")
	if c.len() != 0 {
		t.Fatalf("oversized entry was cached")
	}
}

func TestSnapshotCacheStoresMaskedCopySeparately(t *testing.T) {
	c := newSnapshotCacheWithLimits(4, 64, 64)
	c.put("l1", 7, 11, "owner")
	c.putMasked("l1", 7, 11, "masked")
	changeID, owner, masked, ok := c.get("l1", 7)
	if !ok || changeID != 11 || owner != "owner" || masked != "masked" {
		t.Fatalf("get = (%d, %q, %q, %v)", changeID, owner, masked, ok)
	}
	c.putMasked("l1", 8, 12, "stale")
	if _, _, gotMasked, _ := c.get("l1", 7); gotMasked != "masked" {
		t.Fatalf("stale masked write changed entry: %q", gotMasked)
	}
	// 同账本新版本只改变 owner，旧 masked 必须清零。
	c.put("l1", 8, 12, "owner-v8")
	if _, _, gotMasked, _ := c.get("l1", 8); gotMasked != "" {
		t.Fatalf("new version kept stale masked content")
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
	<-writeDone
	if resp == nil || resp.Snapshot == nil || !strings.Contains(resp.Snapshot.Payload["content"].(string), "ledgerSyncId") {
		t.Fatalf("unexpected snapshot response: %+v", resp)
	}
}
