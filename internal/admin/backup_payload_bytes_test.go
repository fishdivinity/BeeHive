package admin

import (
	"context"
	"database/sql"
	"testing"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// TestBackupAndRestorePreserveCanonicalSnapshotBytes 锁住备份/上传/恢复的字节路径：
// 输入为保序的规范快照 JSON 时，backup_snapshots.snapshot_json 与恢复事件的
// change_log.payload 必须保持同一份字节，而不是被二次编码改写。
func TestBackupAndRestorePreserveCanonicalSnapshotBytes(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "budget-bytes@example.com", false, true)
	env.seedLedger("l1", "u1", "ext-l1")
	actor := &store.User{ID: "u1"}

	content := `{"ledgerSyncId": "ext-l1", "ledgerName": "Book", "currency": "CNY", "monthStartDay": 1, "count": 0, "items": [], "accounts": [], "categories": [], "tags": [], "budgets": []}`
	quotedContent, err := pyjson.Dumps(content)
	if err != nil {
		t.Fatalf("quote snapshot content: %v", err)
	}
	payload := []byte(`{"content": ` + string(quotedContent) + `, "metadata": {"source": "test"}}`)
	lid := "l1"
	actorID := "u1"
	if err := env.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.Append(ctx, tx, &store.Change{
			Scope: store.ScopeLedger, ScopeKey: lid, LedgerID: &lid, UserID: actorID,
			EntityType: "ledger_snapshot", EntitySyncID: "ext-l1", Action: store.ActionUpsert,
			Payload: payload, UpdatedAt: env.now, UpdatedByUserID: &actorID,
		})
	}); err != nil {
		t.Fatalf("seed snapshot change: %v", err)
	}

	backup, err := env.svc.CreateBackup(ctx, actor, "ext-l1", nil)
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	var backedUp string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT snapshot_json FROM backup_snapshots WHERE id = ?`, backup.SnapshotID).
		Scan(&backedUp); err != nil {
		t.Fatalf("read backup snapshot: %v", err)
	}
	if backedUp != string(payload) {
		t.Fatalf("CreateBackup rewrote snapshot bytes:\n got %s\nwant %s", backedUp, payload)
	}

	restored, err := env.svc.RestoreBackup(ctx, actor, backup.SnapshotID, nil)
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	var restoredPayload string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT payload FROM change_log WHERE seq = ?`, restored.ChangeID).
		Scan(&restoredPayload); err != nil {
		t.Fatalf("read restored change payload: %v", err)
	}
	if restoredPayload != string(payload) {
		t.Fatalf("RestoreBackup rewrote snapshot payload bytes:\n got %s\nwant %s", restoredPayload, payload)
	}

	uploaded, err := env.svc.UploadSnapshot(ctx, actor, "ext-l1", pyjson.Object{
		{Key: "content", Value: content},
		{Key: "metadata", Value: pyjson.Object{{Key: "source", Value: "upload"}}},
	}, nil, pyjson.Object{})
	if err != nil {
		t.Fatalf("UploadSnapshot: %v", err)
	}
	if uploaded.SnapshotID == nil {
		t.Fatal("UploadSnapshot returned no snapshot id")
	}
	var uploadedJSON string
	if err := env.st.DB().QueryRowContext(ctx, `SELECT snapshot_json FROM backup_snapshots WHERE id = ?`, *uploaded.SnapshotID).
		Scan(&uploadedJSON); err != nil {
		t.Fatalf("read uploaded snapshot: %v", err)
	}
	wantUploaded := `{"content": ` + string(quotedContent) + `, "metadata": {"source": "upload"}}`
	if uploadedJSON != wantUploaded {
		t.Fatalf("UploadSnapshot rewrote snapshot bytes:\n got %s\nwant %s", uploadedJSON, wantUploaded)
	}
}
