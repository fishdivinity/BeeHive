package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// HTTP 集成：共享账本 editor 的 /sync/full 缓存必须跟踪 owner user-scope 版本；
// restore l1 重建 owner user-global 投影后，即使请求只失效 l1，l2 的共享成员缓存也
// 必须失效并看到恢复后的账户/分类/标签。失败 restore 不触发失效。
func TestFullCacheSharedEditorRestoreInvalidatesOtherLedgerCacheHTTP(t *testing.T) {
	env := newAdminTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("cache-restore-owner@example.com", "web")
	editorTok, _, editorID := env.register("cache-restore-editor@example.com", "app")
	nowStr := store.FormatTime(env.now)
	for _, row := range []struct{ id, ext, name string }{
		{"l1", "EXT-L1", "L1"},
		{"l2", "EXT-L2", "L2"},
	} {
		env.exec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			VALUES (?,?,?,?, 'CNY',1,?)`, row.id, ownerID, row.ext, row.name, nowStr)
	}
	env.exec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l2',?,'editor',?)`, editorID, nowStr)
	env.exec(`INSERT INTO user_account_projection(user_id,sync_id,name,account_type,currency,initial_balance,hidden)
		VALUES (?, 'acc-1', '旧账户', 'cash', 'CNY', 100, 0)`, ownerID)
	env.exec(`INSERT INTO user_category_projection(user_id,sync_id,name,kind,level,sort_order)
		VALUES (?, 'cat-1', '旧分类', 'expense', 1, 1)`, ownerID)
	env.exec(`INSERT INTO user_tag_projection(user_id,sync_id,name,color)
		VALUES (?, 'tag-1', '旧标签', '#111111')`, ownerID)
	ctx := context.Background()
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		for _, pair := range [][2]string{{"l1", "EXT-L1"}, {"l2", "EXT-L2"}} {
			lid := pair[0]
			if err := store.Append(ctx, tx, &store.Change{
				Scope: "ledger", ScopeKey: lid, LedgerID: &lid, UserID: ownerID,
				EntityType: "ledger", EntitySyncID: pair[1], Action: "upsert",
				Payload: []byte(`{"ledgerName":"Book"}`), UpdatedAt: env.now.Add(-time.Minute),
				UpdatedByUserID: &ownerID,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed ledger changes: %v", err)
	}
	bearer := func(tok string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok}
	}
	fullContent := func(tok string) string {
		t.Helper()
		status, body, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=EXT-L2", nil, bearer(tok))
		if status != http.StatusOK {
			t.Fatalf("full l2 = %d %s", status, raw)
		}
		snap, ok := body["snapshot"].(map[string]any)
		if !ok {
			t.Fatalf("missing snapshot: %s", raw)
		}
		payload := snap["payload"].(map[string]any)
		content, _ := payload["content"].(string)
		return content
	}
	// 预热 l1 与 l2（editor u2 读取 l2 走 owner 投影）。
	if status, _, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=EXT-L1", nil, bearer(ownerTok)); status != http.StatusOK {
		t.Fatalf("full l1 = %d %s", status, raw)
	}
	before := fullContent(editorTok)
	for _, want := range []string{`"name": "旧账户"`, `"name": "旧分类"`, `"name": "旧标签"`} {
		if !strings.Contains(before, want) {
			t.Fatalf("editor l2 before restore missing %s: %s", want, before)
		}
	}
	// 失败 restore（快照不存在）不触发失效回调；缓存与投影保持可用。
	if status, _, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/admin/backups/restore",
		map[string]any{"snapshot_id": "missing"}, bearer(ownerTok)); status != http.StatusNotFound {
		t.Fatalf("failed restore = %d want 404: %s", status, raw)
	}
	if afterFail := fullContent(editorTok); afterFail != before {
		t.Fatalf("failed restore changed full cache/content:\n got=%s\nwant=%s", afterFail, before)
	}
	// 真实 restore l1：快照重建 owner user-global 投影（账户/分类/标签改名）。
	restoreContent := `{"ledgerSyncId": "EXT-L1", "ledgerName": "L1", "currency": "CNY", "monthStartDay": 1, "count": 0, "items": [], "accounts": [{"syncId": "acc-1", "name": "恢复账户", "type": "cash", "currency": "CNY", "initialBalance": 100.0, "hidden": false}], "categories": [{"syncId": "cat-1", "name": "恢复分类", "kind": "expense", "level": 1, "sortOrder": 1}], "tags": [{"syncId": "tag-1", "name": "恢复标签", "color": "#111111"}], "budgets": []}`
	snapshotJSON, err := json.Marshal(map[string]any{
		"content":  restoreContent,
		"metadata": map[string]any{"source": "test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	env.exec(`INSERT INTO backup_snapshots(id,user_id,ledger_id,snapshot_json,note,created_at)
		VALUES ('snap-l1', ?, 'l1', ?, NULL, ?)`, ownerID, string(snapshotJSON), nowStr)
	status, restored, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/admin/backups/restore",
		map[string]any{"snapshot_id": "snap-l1"}, bearer(ownerTok))
	if status != http.StatusOK || restored["restored"] != true {
		t.Fatalf("restore l1 = %d %s", status, raw)
	}
	if got := env.scalarString(`SELECT name FROM user_account_projection WHERE user_id=? AND sync_id='acc-1'`, ownerID); got != "恢复账户" {
		t.Fatalf("restored account name = %q", got)
	}
	after := fullContent(editorTok)
	for _, want := range []string{`"name": "恢复账户"`, `"name": "恢复分类"`, `"name": "恢复标签"`} {
		if !strings.Contains(after, want) {
			t.Fatalf("editor l2 after restore l1 missing %s: %s", want, after)
		}
	}
	for _, old := range []string{`"name": "旧账户"`, `"name": "旧分类"`, `"name": "旧标签"`} {
		if strings.Contains(after, old) {
			t.Fatalf("editor l2 after restore l1 still has %s: %s", old, after)
		}
	}
}
