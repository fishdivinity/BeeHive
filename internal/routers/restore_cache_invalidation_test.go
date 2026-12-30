package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestAdminRestoreNullDeviceAndFullCacheInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore-invalidation.db")
	env := newSyncTestEnv(t, path)
	token, deviceID := syncRegister(t, env.app, "restore-admin@example.com", "app")
	// 同一账号再登录一个 web 会话：web token 持 ops_write（app token 没有），且是账本 owner。
	statusLogin, loginBody, rawLogin := authRequest(t, env.app, http.MethodPost, "/api/v1/auth/login", map[string]any{
		"email": "restore-admin@example.com", "password": "pw123456", "client_type": "web",
		"device_name": "web-login", "platform": "web", "app_version": "4.1.0",
	}, nil)
	if statusLogin != http.StatusOK {
		t.Fatalf("web login = %d %s", statusLogin, rawLogin)
	}
	adminToken := loginBody["access_token"].(string)
	var adminID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM users WHERE email=?`, "restore-admin@example.com").Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	pushTx := func(syncID string, amount float64) {
		t.Helper()
		body := map[string]any{
			"device_id":      deviceID,
			"return_results": true,
			"changes": []any{map[string]any{
				"operation_id":   "op-" + syncID,
				"ledger_id":      "L1",
				"entity_type":    "transaction",
				"entity_sync_id": syncID,
				"action":         "upsert",
				"payload": map[string]any{
					"syncId": syncID, "type": "expense", "amount": amount,
					"happenedAt": tsAt(env.now, -time.Minute), "note": "n",
				},
				"updated_at": tsAt(env.now, -time.Second),
			}},
		}
		status, pushed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", body, bearer(token))
		if status != http.StatusOK || pushed["accepted"].(float64) != 1 {
			t.Fatalf("push %s = %d %s", syncID, status, raw)
		}
	}
	fullItems := func() (items int, changeID float64) {
		t.Helper()
		status, parsed, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=L1", nil, bearer(token))
		if status != http.StatusOK {
			t.Fatalf("full = %d %s", status, raw)
		}
		snap, ok := parsed["snapshot"].(map[string]any)
		if !ok {
			t.Fatalf("full snapshot missing: %s", raw)
		}
		if _, present := snap["updated_by_device_id"]; !present || snap["updated_by_device_id"] != nil {
			t.Fatalf("full snapshot updated_by_device_id should be null: %v", snap)
		}
		payload := snap["payload"].(map[string]any)
		var content map[string]any
		if err := json.Unmarshal([]byte(payload["content"].(string)), &content); err != nil {
			t.Fatalf("content JSON: %v", err)
		}
		list, _ := content["items"].([]any)
		return len(list), snap["change_id"].(float64)
	}

	pushTx("tx1", 10.5)
	if n, _ := fullItems(); n != 1 {
		t.Fatalf("initial full items = %d want 1", n)
	}
	// 预热缓存后上传一个空快照并再写一笔交易，使 full 展示 2 条。
	status, snap, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/admin/backups/upload-snapshot",
		map[string]any{"ledger_id": "L1", "payload": map[string]any{"content": `{"items":[],"count":0}`}}, bearer(adminToken))
	if status != http.StatusOK {
		t.Fatalf("upload-snapshot = %d %s", status, raw)
	}
	snapID := snap["snapshot_id"].(string)
	pushTx("tx2", 20.0)
	if n, _ := fullItems(); n != 2 {
		t.Fatalf("after tx2 full items = %d want 2", n)
	}
	// restore（不传 device_id）：新 change_log 行 device=NULL、user=操作者，
	// 并且 /sync/full 的进程内缓存必须在提交后失效。
	status, restored, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/admin/backups/restore",
		map[string]any{"snapshot_id": snapID}, bearer(adminToken))
	if status != http.StatusOK || restored["restored"] != true {
		t.Fatalf("restore = %d %s", status, raw)
	}
	restoreSeq := int64(restored["change_id"].(float64))
	var d sql.NullString
	var a sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT updated_by_device_id, updated_by_user_id FROM change_log WHERE seq=?`, restoreSeq).Scan(&d, &a); err != nil {
		t.Fatal(err)
	}
	if d.Valid {
		t.Fatalf("restore device = %q want NULL", d.String)
	}
	if !a.Valid || a.String != adminID {
		t.Fatalf("restore actor = %v want %s", a, adminID)
	}
	// restore 后 full 必须是恢复后的空快照（不能命中 restore 前的缓存）。
	if n, _ := fullItems(); n != 0 {
		t.Fatalf("after restore full items = %d want 0 (stale cache?)", n)
	}
	// 增量 pull（带 device_id，since>0）仍须看到 NULL 设备的 restore 行；JSON 输出 null。
	status, pulled, raw := authRequest(t, env.app, http.MethodGet,
		fmt.Sprintf("/api/v1/sync/pull?since=%d&device_id=%s", restoreSeq-1, url.QueryEscape(deviceID)), nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("pull = %d %s", status, raw)
	}
	found := false
	for _, item := range pulled["changes"].([]any) {
		ch := item.(map[string]any)
		if int64(ch["change_id"].(float64)) == restoreSeq {
			found = true
			if ch["entity_type"] != "ledger_snapshot" {
				t.Fatalf("restore change entity_type = %v", ch["entity_type"])
			}
			v, ok := ch["updated_by_device_id"]
			if !ok || v != nil {
				t.Fatalf("pull restore change updated_by_device_id = %v (present=%v), want JSON null", v, ok)
			}
		}
	}
	if !found {
		t.Fatalf("NULL-device restore change missing from incremental pull: %s", raw)
	}
	// 引擎的 entity 表不因 restore 产生 NULL 设备问题；restore 不写 entity。
	var entities int
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM entity WHERE entity_sync_id='ledger_snapshot_restore'`).Scan(&entities)
	if entities != 0 {
		t.Fatalf("restore unexpectedly wrote entity rows: %d", entities)
	}
}

func TestRestoreInvalidatesSnapshotCacheOnlyAfterCommit(t *testing.T) {
	var called []string
	env := newAdminTestEnv(t, nil, WithAdminLedgerRestored(func(ledgerID string) {
		called = append(called, ledgerID)
	}))
	token, _, userID := env.register("cache-cb@example.com", "web")
	now := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-cb',?,'EXT-CB','Book','CNY',1,?)`, userID, now)
	env.exec(`INSERT INTO backup_snapshots(id,user_id,ledger_id,snapshot_json,note,created_at)
		VALUES ('snap-cb',?,'l-cb','{"content":"{\\"items\\":[]}"}',NULL,?)`, userID, now)
	// 失败的 restore（不存在快照）不触发回调。
	status, _, raw := env.send(token, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "missing"})
	if status != http.StatusNotFound {
		t.Fatalf("missing snapshot restore = %d %s", status, raw)
	}
	if len(called) != 0 {
		t.Fatalf("failed restore must not invalidate cache: %v", called)
	}
	status, body, raw := env.send(token, http.MethodPost, "/api/v1/admin/backups/restore", map[string]any{"snapshot_id": "snap-cb"})
	if status != http.StatusOK || body["restored"] != true {
		t.Fatalf("restore = %d %s", status, raw)
	}
	if len(called) != 1 || called[0] != "l-cb" {
		t.Fatalf("restore invalidation callback = %v want [l-cb]", called)
	}
	// 回调发生在提交之后：此时 change_log 已有 restore 行。
	if n := env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE ledger_id='l-cb' AND entity_type='ledger_snapshot' AND entity_sync_id='ledger_snapshot_restore'`); n != 1 {
		t.Fatalf("restore change rows = %d want 1", n)
	}
}
