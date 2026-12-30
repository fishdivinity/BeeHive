package sync

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func seedAttachmentRow(t *testing.T, env *testEnv, id, ledgerID, userID, kind, name string, data []byte) string {
	t.Helper()
	dir := filepath.Join(env.root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create attachment dir: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write attachment file: %v", err)
	}
	var ledgerArg any
	if ledgerID != "" {
		ledgerArg = ledgerID
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO attachment_files
		(id,ledger_id,user_id,sha256,size_bytes,mime_type,file_name,storage_path,attachment_kind,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		id, ledgerArg, userID, strings.Repeat("0", 64), len(data), "image/png", name, path, kind, store.FormatTime(env.now)); err != nil {
		t.Fatalf("insert attachment row: %v", err)
	}
	return path
}

func TestSyncPushAttachmentGCAndPendingHold(t *testing.T) {
	env := newTestEnv(t)
	t0 := env.now

	// 首次 push 交易会自动建账本与成员。
	env.push("d1", txChange("LG", "tx-1", ActionUpsert, t0.Add(time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-1", "type": "expense", "amount": 1.0, "happenedAt": t0.Format(time.RFC3339), "note": "a",
	}))
	var ledgerID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id='LG'`).Scan(&ledgerID); err != nil {
		t.Fatalf("find ledger: %v", err)
	}

	// 1) 删除交易：投影无引用 → 删行并 unlink 物理文件（提交后）。
	f1Path := seedAttachmentRow(t, env, "f1", ledgerID, "u1", "transaction", "f1.png", []byte("f1"))
	env.push("d1", txChange("LG", "tx-1", ActionUpsert, t0.Add(2*time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-1", "type": "expense", "amount": 1.0, "happenedAt": t0.Format(time.RFC3339), "note": "with att",
		"attachments": []any{map[string]any{"cloudFileId": "f1", "fileName": "f1.png"}},
	}))
	env.push("d1", txChange("LG", "tx-1", ActionDelete, t0.Add(3*time.Second).Format(time.RFC3339), map[string]any{}))
	var cnt int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='f1'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("sync deleted tx attachment row count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(f1Path); !os.IsNotExist(err) {
		t.Fatalf("sync deleted tx attachment file still exists: %v", err)
	}

	// 2) 更新移除附件但新值仍含缺 cloudFileId 条目 → pending 保留 1 天；完整新值立即 GC。
	env.push("d1", txChange("LG", "tx-2", ActionUpsert, t0.Add(time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-2", "type": "expense", "amount": 2.0, "happenedAt": t0.Format(time.RFC3339),
	}))
	f2Path := seedAttachmentRow(t, env, "f2", ledgerID, "u1", "transaction", "f2.png", []byte("f2"))
	env.push("d1", txChange("LG", "tx-2", ActionUpsert, t0.Add(2*time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-2", "type": "expense", "amount": 2.0, "happenedAt": t0.Format(time.RFC3339),
		"attachments": []any{map[string]any{"cloudFileId": "f2", "fileName": "f2.png"}},
	}))
	env.push("d1", txChange("LG", "tx-2", ActionUpsert, t0.Add(3*time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-2", "type": "expense", "amount": 2.0, "happenedAt": t0.Format(time.RFC3339),
		"attachments": []any{map[string]any{"fileName": "draft.png"}},
	}))
	var pendingRaw, gcAfter sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE ledger_id=? AND sync_id='tx-2'`, ledgerID).Scan(&pendingRaw, &gcAfter); err != nil {
		t.Fatalf("read pending: %v", err)
	}
	// Python 基准：json.dumps({"f2": ["f2.png"]}) == {"f2": ["f2.png"]}。
	if !pendingRaw.Valid || pendingRaw.String != `{"f2": ["f2.png"]}` || !gcAfter.Valid {
		t.Fatalf("sync pending hold = %#v / %#v", pendingRaw, gcAfter)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='f2'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("held attachment count=%d err=%v", cnt, err)
	}
	// 新值完整（空数组）→ 清 pending 并删行/文件。
	env.push("d1", txChange("LG", "tx-2", ActionUpsert, t0.Add(4*time.Second).Format(time.RFC3339), map[string]any{
		"syncId": "tx-2", "type": "expense", "amount": 2.0, "happenedAt": t0.Format(time.RFC3339),
		"attachments": []any{},
	}))
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='f2'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("released attachment count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(f2Path); !os.IsNotExist(err) {
		t.Fatalf("released attachment file still exists: %v", err)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE ledger_id=? AND sync_id='tx-2'`, ledgerID).Scan(&pendingRaw, &gcAfter); err != nil {
		t.Fatalf("read projection after release: %v", err)
	}
	if pendingRaw.Valid || gcAfter.Valid {
		t.Fatalf("pending not cleared after release: %#v %#v", pendingRaw, gcAfter)
	}

	// 3) 分类图标：删除 category 时按 user scope GC。
	iconPath := seedAttachmentRow(t, env, "icon-1", "", "u1", "category_icon", "icon.png", []byte("icon"))
	catChange := func(action string, payload map[string]any) PushChange {
		return PushChange{
			EntityType: "category", EntitySyncID: "cat-1", Action: action,
			Payload: payload, UpdatedAt: env.now.Add(time.Second),
		}
	}
	env.push("d1", catChange(ActionUpsert, map[string]any{
		"syncId": "cat-1", "name": "Food", "kind": "expense", "iconCloudFileId": "icon-1",
	}))
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='icon-1'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("icon should remain while referenced count=%d err=%v", cnt, err)
	}
	delAt := env.now.Add(2 * time.Second)
	env.push("d1", PushChange{
		EntityType: "category", EntitySyncID: "cat-1", Action: ActionDelete,
		Payload: map[string]any{}, UpdatedAt: delAt,
	})
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='icon-1'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("icon row after category delete count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(iconPath); !os.IsNotExist(err) {
		t.Fatalf("icon file after category delete still exists: %v", err)
	}
}
