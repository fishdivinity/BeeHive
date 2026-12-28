package sync

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
)

func TestSyncPushStoresCanonicalBytesAndPullRoundTrips(t *testing.T) {
	env := newTestEnv(t)
	at := env.now.Add(-time.Minute).Format("2006-01-02T15:04:05+00:00")
	payloadFields := map[string]any{
		"syncId":      "tx-bytes",
		"type":        "expense",
		"amount":      json.Number("38.0"),
		"happenedAt":  at,
		"note":        "中文<&>",
		"tags":        []any{"a", "b"},
		"attachments": []any{},
	}
	resp := env.push("d1", txChange("L1", "tx-bytes", ActionUpsert,
		env.now.Add(-time.Second).Format(time.RFC3339), payloadFields))
	if resp.Accepted != 1 || resp.Rejected != 0 {
		t.Fatalf("push accepted=%d rejected=%d", resp.Accepted, resp.Rejected)
	}
	const wantStored = `{"amount": 38.0, "attachments": [], "createdByUserId": "u1", "happenedAt": "2026-12-20T11:59:00+00:00", "note": "\u4e2d\u6587<&>", "syncId": "tx-bytes", "tags": ["a", "b"], "type": "expense", "updatedByUserId": "u1"}`
	var changeRaw, entityRaw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log
			WHERE entity_type='transaction' AND entity_sync_id='tx-bytes' ORDER BY seq DESC LIMIT 1`).
			Scan(&changeRaw); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM entity
			WHERE entity_type='transaction' AND sync_id='tx-bytes'`).Scan(&entityRaw)
	}); err != nil {
		t.Fatalf("read stored payloads: %v", err)
	}
	if changeRaw != wantStored {
		t.Fatalf("change_log.payload bytes:\n got %s\nwant %s", changeRaw, wantStored)
	}
	if entityRaw != changeRaw {
		t.Fatalf("entity.payload != change_log.payload:\n entity %s\n change %s", entityRaw, changeRaw)
	}

	// 同一份字节经解码再编码后必须保持不变。
	view, err := payload.Identity().Decode([]byte(changeRaw))
	if err != nil {
		t.Fatalf("decode stored payload: %v", err)
	}
	reencoded, err := payload.Identity().Encode(view)
	if err != nil {
		t.Fatalf("encode decoded payload: %v", err)
	}
	if string(reencoded) != changeRaw {
		t.Fatalf("re-encoded bytes changed:\n got %s\nwant %s", reencoded, changeRaw)
	}

	pulled, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, Limit: 100})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	var got *ChangeDTO
	for i := range pulled.Changes {
		if pulled.Changes[i].EntityType == "transaction" && pulled.Changes[i].EntitySyncID == "tx-bytes" {
			got = &pulled.Changes[i]
			break
		}
	}
	if got == nil {
		t.Fatal("pulled changes missing tx-bytes")
	}
	pullView, err := payload.Identity().FromFields(got.Payload)
	if err != nil {
		t.Fatalf("pull view: %v", err)
	}
	pullRaw, err := payload.Identity().Encode(pullView)
	if err != nil {
		t.Fatalf("encode pulled payload: %v", err)
	}
	if string(pullRaw) != wantStored {
		t.Fatalf("pulled payload bytes:\n got %s\nwant %s", pullRaw, wantStored)
	}
}

func TestFullSnapshotContentBytesStableAcrossCacheAndRebuild(t *testing.T) {
	env := newTestEnv(t)
	otherLedger := "L2"
	env.push("d1", txChange("L1", "tx-full", ActionUpsert,
		env.now.Add(-time.Second).Format(time.RFC3339), map[string]any{
			"syncId": "tx-full", "type": "expense", "amount": 12.5,
			"happenedAt": env.now.Add(-time.Minute).Format("2006-01-02T15:04:05+00:00"),
			"note":       "快照中文", "tags": []any{"x", "y"},
		}))
	seedLedger(t, env, "lid-2", "u1", otherLedger)
	seedLedgerChange(t, env, "lid-2", otherLedger, env.now)

	contentOf := func(resp *FullResponse) string {
		t.Helper()
		if resp == nil || resp.Snapshot == nil {
			t.Fatal("missing snapshot")
		}
		content, ok := resp.Snapshot.Payload["content"].(string)
		if !ok {
			t.Fatalf("snapshot content is not string: %T", resp.Snapshot.Payload["content"])
		}
		return content
	}
	first, err := env.engine.Full(env.ctx, "u1", "L1")
	if err != nil {
		t.Fatalf("first full: %v", err)
	}
	second, err := env.engine.Full(env.ctx, "u1", "L1")
	if err != nil {
		t.Fatalf("cached full: %v", err)
	}
	fresh, err := New(env.store, WithClock(func() time.Time { return env.now }))
	if err != nil {
		t.Fatalf("fresh engine: %v", err)
	}
	rebuilt, err := fresh.Full(env.ctx, "u1", "L1")
	if err != nil {
		t.Fatalf("rebuilt full: %v", err)
	}
	firstContent, secondContent, rebuiltContent := contentOf(first), contentOf(second), contentOf(rebuilt)
	if firstContent != secondContent || firstContent != rebuiltContent {
		t.Fatalf("snapshot content bytes differ across cache/rebuild:\nfirst  %s\nsecond %s\nrebuilt %s",
			firstContent, secondContent, rebuiltContent)
	}
	if firstContent == "" {
		t.Fatal("empty snapshot content")
	}
	// 快照包装的 payload 字节同样不得依赖对象身份或可变共享 map。
	wrapView, err := payload.Identity().FromFields(first.Snapshot.Payload)
	if err != nil {
		t.Fatalf("snapshot wrapper view: %v", err)
	}
	wrapRaw, err := payload.Identity().Encode(wrapView)
	if err != nil {
		t.Fatalf("encode snapshot wrapper: %v", err)
	}
	if len(wrapRaw) == 0 {
		t.Fatal("empty encoded snapshot wrapper")
	}
}
