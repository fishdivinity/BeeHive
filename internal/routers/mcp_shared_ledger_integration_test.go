package routers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

// mcpSharedSeed 建 owner/editor/viewer/outsider 四用户与共享账本 L01（owner+editor+viewer）。
// 邀请路由只允许 editor；viewer 成员按 store fixture 直接写入 ledger_members。
func mcpSharedSeed(t *testing.T) (env *sharedTestEnv, ownerToken, ownerID, editorToken, editorID, viewerToken, viewerID, outsiderToken, outsiderID string) {
	t.Helper()
	env = newSharedTestEnv(t, nil)
	ownerToken, ownerID = env.register("mcp-owner@example.com", "web")
	editorToken, editorID = env.register("mcp-editor@example.com", "web")
	viewerToken, viewerID = env.register("mcp-viewer@example.com", "web")
	outsiderToken, outsiderID = env.register("mcp-outsider@example.com", "web")
	env.createLedger(ownerToken, "L01", "Shared Book", "CNY", 1)
	env.addMember(ownerToken, "L01", editorToken)
	internalID := env.ledgerInternalID("L01", ownerID)
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id, user_id, role, invited_by, joined_at)
		VALUES (?, ?, 'viewer', ?, ?)`, internalID, viewerID, ownerID, store.FormatTime(env.now)); err != nil {
		t.Fatalf("seed viewer member: %v", err)
	}
	return env, ownerToken, ownerID, editorToken, editorID, viewerToken, viewerID, outsiderToken, outsiderID
}

func mcpSharedCreatePAT(t *testing.T, env *sharedTestEnv, token string) string {
	t.Helper()
	return env.createPAT(token, []string{"mcp:read", "mcp:write"})
}

func mcpSharedFindLedger(t *testing.T, env *sharedTestEnv, pat, ledgerID string) map[string]any {
	t.Helper()
	list := mcpToolOK(t, env, pat, "list_ledgers", nil)["result"].([]any)
	for _, raw := range list {
		item, _ := raw.(map[string]any)
		if item != nil && item["id"] == ledgerID {
			return item
		}
	}
	return nil
}

func mcpSharedWantErrContains(t *testing.T, env *sharedTestEnv, pat, tool string, args map[string]any, want string) {
	t.Helper()
	text := mcpToolErr(t, env, pat, tool, args)
	if !strings.Contains(text, want) {
		t.Fatalf("%s error = %q want substring %q", tool, text, want)
	}
}

func mcpSharedLedgerIDOf(t *testing.T, env *sharedTestEnv, externalID string) string {
	t.Helper()
	var id string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = ? LIMIT 1`, externalID).Scan(&id); err != nil {
		t.Fatalf("ledger internal id %s: %v", externalID, err)
	}
	return id
}

// TestMCPSharedLedgerPermissionMatrix 覆盖共享账本 owner/editor/viewer/非成员权限矩阵。
func TestMCPSharedLedgerPermissionMatrix(t *testing.T) {
	env, ownerToken, _, editorToken, _, viewerToken, _, outsiderToken, _ := mcpSharedSeed(t)
	ownerPAT := mcpSharedCreatePAT(t, env, ownerToken)
	editorPAT := mcpSharedCreatePAT(t, env, editorToken)
	viewerPAT := mcpSharedCreatePAT(t, env, viewerToken)
	outsiderPAT := mcpSharedCreatePAT(t, env, outsiderToken)

	// owner 建字典（owner-only）与 MCP 默认标签。
	mcpToolOK(t, env, ownerPAT, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Cash"}})
	mcpToolOK(t, env, ownerPAT, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})
	mcpToolOK(t, env, ownerPAT, "manage_tag", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "MCP", "color": "#00BCD4"}})

	// 读：owner/editor/viewer 均可读；非成员不可见且不泄露账本存在性。
	for name, pat := range map[string]string{"owner": ownerPAT, "editor": editorPAT, "viewer": viewerPAT} {
		if mcpSharedFindLedger(t, env, pat, "L01") == nil {
			t.Fatalf("%s list_ledgers missing L01", name)
		}
		if got := mcpToolOK(t, env, pat, "list_transactions", map[string]any{"ledger_id": "L01"}); got["total"] != float64(0) {
			t.Fatalf("%s list_transactions = %v", name, got)
		}
		ctxOut := mcpToolOK(t, env, pat, "get_bookkeeping_context", map[string]any{"ledger_id": "L01"})
		if ctxOut["selected_ledger_id"] != "L01" {
			t.Fatalf("%s get_bookkeeping_context = %v", name, ctxOut)
		}
		if got := mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01"}); got["total"] != float64(0) {
			t.Fatalf("%s list_attachments = %v", name, got)
		}
	}
	if mcpSharedFindLedger(t, env, outsiderPAT, "L01") != nil {
		t.Fatal("outsider list_ledgers must not include shared ledger L01")
	}
	mcpSharedWantErrContains(t, env, outsiderPAT, "get_bookkeeping_context", map[string]any{"ledger_id": "L01"}, "Ledger not found")
	if got := mcpToolOK(t, env, outsiderPAT, "list_transactions", map[string]any{"ledger_id": "L01"}); got["total"] != float64(0) || len(got["items"].([]any)) != 0 {
		t.Fatalf("outsider list_transactions should be empty, got %v", got)
	}
	mcpSharedWantErrContains(t, env, outsiderPAT, "list_attachments", map[string]any{"ledger_id": "L01"}, "Ledger not found")

	// 交易写：editor 可写；viewer 被写引擎角色校验拒绝（create 落 failed，update/delete 直接 isError）；
	// 非成员不泄露账本。
	created := mcpToolOK(t, env, editorPAT, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 12.5, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-02T00:00:00+00:00", "note": "by editor",
	})
	if created["status"] != "created" || created["sync_id"] == "" {
		t.Fatalf("editor create_transaction = %v", created)
	}
	syncID := created["sync_id"].(string)
	if got := unwrapMCPResult(mcpToolOK(t, env, viewerPAT, "get_transaction", map[string]any{"sync_id": syncID, "ledger_id": "L01"})); got["sync_id"] != syncID {
		t.Fatalf("viewer get_transaction = %v", got)
	}
	viewerCreate := mcpToolOK(t, env, viewerPAT, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 3.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-02T00:00:00+00:00", "note": "viewer attempt",
	})
	if viewerCreate["status"] != "failed" || viewerCreate["error"] == nil {
		t.Fatalf("viewer create_transaction should fail role check: %v", viewerCreate)
	}
	mcpSharedWantErrContains(t, env, viewerPAT, "update_transaction", map[string]any{
		"sync_id": syncID, "ledger_id": "L01", "note": "viewer edit",
	}, "Ledger not found")
	mcpSharedWantErrContains(t, env, viewerPAT, "delete_transaction", map[string]any{
		"sync_id": syncID, "ledger_id": "L01", "confirm": true,
	}, "Ledger not found")
	if got := mcpToolOK(t, env, editorPAT, "update_transaction", map[string]any{
		"sync_id": syncID, "ledger_id": "L01", "note": "editor edit",
	}); got["updated"] == nil {
		t.Fatalf("editor update_transaction = %v", got)
	}
	if got := mcpToolOK(t, env, editorPAT, "list_transactions", map[string]any{"ledger_id": "L01"}); got["total"] != float64(1) {
		t.Fatalf("transaction total after viewer attempts = %v want 1", got["total"])
	}
	second := mcpToolOK(t, env, editorPAT, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 4.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-03T00:00:00+00:00",
	})
	if got := mcpToolOK(t, env, editorPAT, "delete_transaction", map[string]any{
		"sync_id": second["sync_id"], "ledger_id": "L01", "confirm": true,
	}); got["status"] != "deleted" {
		t.Fatalf("editor delete_transaction = %v", got)
	}

	// owner-only 管理：editor/viewer → Insufficient ledger role；非成员 → Ledger not found。
	manageData := map[string]map[string]any{
		"manage_account":  {"name": "X"},
		"manage_category": {"name": "X", "kind": "expense"},
		"manage_tag":      {"name": "X"},
		"manage_budget":   {"type": "category", "category_id": "cat_placeholder", "amount": 1.0},
	}
	for _, tool := range []string{"manage_account", "manage_category", "manage_tag", "manage_budget"} {
		for name, pat := range map[string]string{"editor": editorPAT, "viewer": viewerPAT} {
			mcpSharedWantErrContains(t, env, pat, tool, map[string]any{
				"action": "create", "ledger_id": "L01",
				"data": manageData[tool],
			}, "Insufficient ledger role")
			_ = name
		}
		mcpSharedWantErrContains(t, env, outsiderPAT, tool, map[string]any{
			"action": "create", "ledger_id": "L01", "data": manageData[tool],
		}, "Ledger not found")
	}
	for name, pat := range map[string]string{"editor": editorPAT, "viewer": viewerPAT} {
		mcpSharedWantErrContains(t, env, pat, "manage_ledger", map[string]any{
			"action": "update", "ledger_id": "L01", "data": map[string]any{"ledger_name": "Hijack"},
		}, "Insufficient ledger role")
		mcpSharedWantErrContains(t, env, pat, "manage_ledger", map[string]any{
			"action": "delete", "ledger_id": "L01", "confirm": true,
		}, "Insufficient ledger role")
		_ = name
	}

	// 导入：editor 可 preview/execute；viewer preview/execute 拒绝；非成员不泄露。
	csvData := "date,amount,type,note\n2026-02-10,55.5,expense,shared import\n"
	uploaded := mcpToolOK(t, env, ownerPAT, "upload_attachment", map[string]any{
		"file_name": "shared.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte(csvData)), "ledger_id": "L01",
	})
	csvFile := uploaded["file_id"].(string)
	// editor 正例：共享账本 owner/editor 均可上传附件。
	if got := mcpToolOK(t, env, editorPAT, "upload_attachment", map[string]any{
		"file_name": "editor.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte(csvData)), "ledger_id": "L01",
	}); got["file_id"] == "" {
		t.Fatalf("editor upload_attachment = %v", got)
	}
	// viewer 拒绝：共享账本所有附件上传（含导入用附件）仅 owner/editor，且无行/文件副作用。
	attRowsBefore := dbCount(t, env.store.DB(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = ?`, mcpSharedLedgerIDOf(t, env, "L01"))
	attFilesBefore := countFilesUnder(t, env.cfg.AttachmentStorageDir)
	mcpSharedWantErrContains(t, env, viewerPAT, "upload_attachment", map[string]any{
		"file_name": "viewer.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte(csvData)), "ledger_id": "L01",
	}, "Insufficient ledger role")
	if got := dbCount(t, env.store.DB(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = ?`, mcpSharedLedgerIDOf(t, env, "L01")); got != attRowsBefore {
		t.Fatalf("attachment rows after viewer upload = %d want %d", got, attRowsBefore)
	}
	if got := dbCount(t, env.store.DB(), `SELECT COUNT(*) FROM attachment_files WHERE file_name = 'viewer.csv'`); got != 0 {
		t.Fatalf("viewer attachment rows = %d want 0", got)
	}
	if got := countFilesUnder(t, env.cfg.AttachmentStorageDir); got != attFilesBefore {
		t.Fatalf("attachment files after viewer upload = %d want %d", got, attFilesBefore)
	}
	// 非成员：按 _resolve_write_ledger 语义返回 ledger_not_found 状态字典，不泄露账本存在性。
	outsiderUpload := mcpToolOK(t, env, outsiderPAT, "upload_attachment", map[string]any{
		"file_name": "outsider.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte(csvData)), "ledger_id": "L01",
	})
	if outsiderUpload["status"] != "ledger_not_found" {
		t.Fatalf("outsider upload_attachment = %v want status=ledger_not_found", outsiderUpload)
	}
	mapping := map[string]any{"happened_at": "date", "amount": "amount", "tx_type": "type", "note": "note", "category_name": "Food"}
	mcpSharedWantErrContains(t, env, viewerPAT, "preview_import_file", map[string]any{
		"file_id": csvFile, "time_zone": "UTC", "mapping": mapping,
	}, "Insufficient ledger role")
	previewed := mcpToolOK(t, env, editorPAT, "preview_import_file", map[string]any{
		"file_id": csvFile, "time_zone": "UTC", "mapping": mapping,
	})
	if previewed["status"] != "ready" {
		t.Fatalf("editor preview_import_file = %v", previewed)
	}
	plan := previewed["plan"].(map[string]any)
	planID := plan["id"].(string)
	planRev := plan["revision"].(float64)
	mcpSharedWantErrContains(t, env, viewerPAT, "execute_import_plan", map[string]any{
		"plan_id": planID, "expected_revision": planRev, "confirm": true,
	}, "Insufficient ledger role")
	executed := mcpToolOK(t, env, editorPAT, "execute_import_plan", map[string]any{
		"plan_id": planID, "expected_revision": planRev, "confirm": true,
	})
	if executed["status"] != "completed" {
		t.Fatalf("editor execute_import_plan = %v", executed)
	}

	// 分类/周期规则写：editor 可写，viewer 拒绝。
	review := mcpToolOK(t, env, editorPAT, "save_review_item", map[string]any{
		"ledger_id": "L01", "data": map[string]any{"question": "editor review"},
	})
	if review["kind"] != "review_item" {
		t.Fatalf("editor save_review_item = %v", review)
	}
	mcpSharedWantErrContains(t, env, viewerPAT, "save_review_item", map[string]any{
		"ledger_id": "L01", "data": map[string]any{"question": "viewer review"},
	}, "Insufficient ledger role")
	ruleData := map[string]any{
		"name": "editor rule", "frequency": "daily", "interval": 1, "starts_at": "2026-01-01", "time_zone": "UTC",
		"enabled": true, "allow_backfill": true, "dst_policy": "skip",
		"transaction": map[string]any{"amount": 2.0, "tx_type": "expense", "category": "Food", "account": "Cash"},
	}
	rule := mcpToolOK(t, env, editorPAT, "manage_recurring_rule", map[string]any{
		"action": "create", "ledger_id": "L01", "data": ruleData, "confirm": true,
	})
	if rule["status"] != "active" {
		t.Fatalf("editor manage_recurring_rule = %v", rule)
	}
	mcpSharedWantErrContains(t, env, viewerPAT, "manage_recurring_rule", map[string]any{
		"action": "create", "ledger_id": "L01", "data": ruleData, "confirm": true,
	}, "Insufficient ledger role")
	mcpSharedWantErrContains(t, env, viewerPAT, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"}, "Insufficient ledger role")
	if got := mcpToolOK(t, env, editorPAT, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"}); len(got["results"].([]any)) == 0 {
		t.Fatalf("editor run_due_recurring_rules = %v", got)
	}
}

// TestMCPSharedLedgerBroadcastAndDelete 覆盖写后共享成员广播（含 owner 多连接）与删除账本广播。
func TestMCPSharedLedgerBroadcastAndDelete(t *testing.T) {
	env, ownerToken, ownerID, editorToken, editorID, viewerToken, viewerID, outsiderToken, _ := mcpSharedSeed(t)
	ownerPAT := mcpSharedCreatePAT(t, env, ownerToken)
	editorPAT := mcpSharedCreatePAT(t, env, editorToken)

	// 准备字典与 MCP 标签，避免后续交易触发 ensureMCPTag 额外广播。
	mcpToolOK(t, env, ownerPAT, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Cash"}})
	mcpToolOK(t, env, ownerPAT, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})
	mcpToolOK(t, env, ownerPAT, "manage_tag", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "MCP", "color": "#00BCD4"}})

	addr := startSharedListener(t, env.app)
	ownerWS := dialSharedWS(t, addr, ownerToken)
	defer func() { _ = ownerWS.conn.Close() }()
	ownerWS2 := dialSharedWS(t, addr, ownerToken)
	defer func() { _ = ownerWS2.conn.Close() }()
	editorWS := dialSharedWS(t, addr, editorToken)
	defer func() { _ = editorWS.conn.Close() }()
	viewerWS := dialSharedWS(t, addr, viewerToken)
	defer func() { _ = viewerWS.conn.Close() }()
	outsiderWS := dialSharedWS(t, addr, outsiderToken)
	defer func() { _ = outsiderWS.conn.Close() }()

	// 1) editor 写交易：owner（两连接）/editor/viewer 均收到 sync_change；非成员不收。
	mcpToolOK(t, env, editorPAT, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 5.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-02T00:00:00+00:00", "note": "broadcast",
	})
	for name, client := range map[string]*wsTestClient{"owner": ownerWS, "owner2": ownerWS2, "editor": editorWS, "viewer": viewerWS} {
		frame := readSharedFrame(t, client, "transaction sync_change "+name)
		if frame["type"] != "sync_change" || frame["ledgerId"] != "L01" {
			t.Fatalf("%s sync_change frame = %v", name, frame)
		}
		if cursor, _ := frame["serverCursor"].(float64); cursor <= 0 {
			t.Fatalf("%s sync_change serverCursor = %v", name, frame["serverCursor"])
		}
		if stamp, _ := frame["serverTimestamp"].(string); stamp == "" {
			t.Fatalf("%s sync_change serverTimestamp = %v", name, frame["serverTimestamp"])
		}
	}
	expectNoSharedFrame(t, outsiderWS, "transaction sync_change outsider")

	// 2) owner 写共享字典（account）：所有成员收到 sync_change；非 owner 成员额外收到 shared_resource_change。
	mcpToolOK(t, env, ownerPAT, "manage_account", map[string]any{
		"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "SharedAcc"},
	})
	ownerFrame := readSharedFrame(t, ownerWS, "owner account sync_change")
	if ownerFrame["type"] != "sync_change" || ownerFrame["ledgerId"] != "L01" {
		t.Fatalf("owner account frame = %v", ownerFrame)
	}
	readSharedFrame(t, ownerWS2, "owner2 account sync_change")
	for name, client := range map[string]*wsTestClient{"editor": editorWS, "viewer": viewerWS} {
		first := readSharedFrame(t, client, name+" account sync_change")
		second := readSharedFrame(t, client, name+" account shared_resource_change")
		if first["type"] != "sync_change" {
			t.Fatalf("%s first frame = %v want sync_change", name, first)
		}
		if second["type"] != "shared_resource_change" || second["ledgerId"] != "L01" ||
			second["resourceType"] != "account" || second["action"] != "upsert" {
			t.Fatalf("%s shared_resource_change = %v", name, second)
		}
		payload, _ := second["payload"].(map[string]any)
		if payload == nil || payload["syncId"] == "" {
			t.Fatalf("%s shared_resource_change payload = %v", name, second["payload"])
		}
	}
	expectNoSharedFrame(t, outsiderWS, "account broadcast outsider")

	// 3) 删除失败/未确认/非 owner 不广播。
	pending := mcpToolOK(t, env, ownerPAT, "manage_ledger", map[string]any{"action": "delete", "ledger_id": "L01"})
	if pending["status"] != "confirmation_required" {
		t.Fatalf("manage_ledger delete without confirm = %v", pending)
	}
	mcpSharedWantErrContains(t, env, editorPAT, "manage_ledger", map[string]any{
		"action": "delete", "ledger_id": "L01", "confirm": true,
	}, "Insufficient ledger role")
	mcpSharedWantErrContains(t, env, ownerPAT, "manage_ledger", map[string]any{
		"action": "delete", "ledger_id": "NOPE", "confirm": true,
	}, "Ledger not found")
	for name, client := range map[string]*wsTestClient{"owner": ownerWS, "owner2": ownerWS2, "editor": editorWS, "viewer": viewerWS} {
		expectNoSharedFrame(t, client, "failed/pending delete "+name)
	}

	// 4) owner 删除共享账本：owner 收到 sync_change + member_change(removed/ledger_deleted)；
	// editor/viewer 收到 member_change；非成员不收；owner 第二连接同收。
	deleted := mcpToolOK(t, env, ownerPAT, "manage_ledger", map[string]any{
		"action": "delete", "ledger_id": "L01", "confirm": true, "idempotency_key": "del-shared-L01",
	})
	if deleted["status"] != "completed" {
		t.Fatalf("owner manage_ledger delete = %v", deleted)
	}
	for name, client := range map[string]*wsTestClient{"owner": ownerWS, "owner2": ownerWS2} {
		syncFrame := readSharedFrame(t, client, name+" delete sync_change")
		if syncFrame["type"] != "sync_change" || syncFrame["ledgerId"] != "L01" {
			t.Fatalf("%s delete sync_change = %v", name, syncFrame)
		}
		memberFrame := readSharedFrame(t, client, name+" delete member_change")
		if memberFrame["type"] != "member_change" || memberFrame["ledgerId"] != "L01" ||
			memberFrame["changeType"] != "removed" || memberFrame["reason"] != "ledger_deleted" ||
			memberFrame["userId"] != ownerID {
			t.Fatalf("%s delete member_change = %v", name, memberFrame)
		}
	}
	for name, tc := range map[string]struct {
		client *wsTestClient
		userID string
	}{"editor": {editorWS, editorID}, "viewer": {viewerWS, viewerID}} {
		frame := readSharedFrame(t, tc.client, name+" delete member_change")
		if frame["type"] != "member_change" || frame["ledgerId"] != "L01" ||
			frame["changeType"] != "removed" || frame["reason"] != "ledger_deleted" ||
			frame["userId"] != tc.userID {
			t.Fatalf("%s delete member_change = %v", name, frame)
		}
		expectNoSharedFrame(t, tc.client, name+" delete extra frame")
	}
	expectNoSharedFrame(t, outsiderWS, "delete broadcast outsider")

	// 5) 同 key 重放不再广播（删除后 requireLedger 返回 Ledger not found，与上游一致）。
	mcpSharedWantErrContains(t, env, ownerPAT, "manage_ledger", map[string]any{
		"action": "delete", "ledger_id": "L01", "confirm": true, "idempotency_key": "del-shared-L01",
	}, "Ledger not found")
	for name, client := range map[string]*wsTestClient{"owner": ownerWS, "owner2": ownerWS2, "editor": editorWS, "viewer": viewerWS} {
		expectNoSharedFrame(t, client, "delete replay "+name)
	}

	// 6) 删除后 list_ledgers 不再返回、前成员/非成员不可再读。
	viewerPAT := mcpSharedCreatePAT(t, env, viewerToken)
	for name, pat := range map[string]string{"owner": ownerPAT, "editor": editorPAT, "viewer": viewerPAT} {
		if mcpSharedFindLedger(t, env, pat, "L01") != nil {
			t.Fatalf("%s list_ledgers still returns deleted L01", name)
		}
	}
	if got := mcpToolOK(t, env, editorPAT, "list_transactions", map[string]any{"ledger_id": "L01"}); got["total"] != float64(0) || len(got["items"].([]any)) != 0 {
		t.Fatalf("deleted ledger list_transactions should be empty, got %v", got)
	}
	mcpSharedWantErrContains(t, env, viewerPAT, "get_bookkeeping_context", map[string]any{"ledger_id": "L01"}, "Ledger not found")
}

// TestMCPRecurringNonUTCMonthEnd 验证非 UTC 月末周期规则预览、落库 next_due_at 与执行 happened_at。
func TestMCPRecurringNonUTCMonthEnd(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-recurring@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Recurring", "CNY", 1)

	data := map[string]any{
		"name": "month end", "frequency": "monthly", "interval": 1,
		"starts_at": "2026-01-31T09:00:00", "time_zone": "Asia/Shanghai",
		"enabled": true, "allow_backfill": true, "dst_policy": "skip",
		"transaction": map[string]any{"amount": 7.0, "tx_type": "expense"},
	}
	preview := mcpToolOK(t, env, pat, "manage_recurring_rule", map[string]any{
		"action": "create", "ledger_id": "L01", "data": data,
	})
	occ, _ := preview["next_occurrences"].([]any)
	wantLocal := []string{"2026-01-31T09:00:00+08:00", "2026-02-28T09:00:00+08:00", "2026-03-31T09:00:00+08:00"}
	if len(occ) != 5 {
		t.Fatalf("preview next_occurrences = %v", occ)
	}
	for i, want := range wantLocal {
		if occ[i] != want {
			t.Fatalf("preview next_occurrences[%d] = %v want %s", i, occ[i], want)
		}
	}
	saved := mcpToolOK(t, env, pat, "manage_recurring_rule", map[string]any{
		"action": "create", "ledger_id": "L01", "data": data, "confirm": true,
	})
	if saved["status"] != "active" {
		t.Fatalf("saved recurring rule = %v", saved)
	}
	if saved["next_due_at"] != "2026-01-31T01:00:00+00:00" {
		t.Fatalf("next_due_at = %v want 2026-01-31T01:00:00+00:00", saved["next_due_at"])
	}
	savedData, _ := saved["data"].(map[string]any)
	if savedData["anchor_local"] != "2026-01-31T09:00:00+08:00" {
		t.Fatalf("anchor_local = %v", savedData["anchor_local"])
	}

	env.now = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := range 2 {
		run := mcpToolOK(t, env, pat, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"})
		results, _ := run["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("run %d results = %v", i+1, run)
		}
		item, _ := results[0].(map[string]any)
		op, _ := item["operation"].(map[string]any)
		if op == nil || op["status"] != "created" {
			t.Fatalf("run %d outcome = %v", i+1, item)
		}
	}
	// 第三次到期：下一次到期 2026-03-31T01:00Z > now，不新增。
	third := mcpToolOK(t, env, pat, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"})
	if results, _ := third["results"].([]any); len(results) != 0 {
		t.Fatalf("third run results = %v want empty", third)
	}
	listed := mcpToolOK(t, env, pat, "list_transactions", map[string]any{"ledger_id": "L01"})
	if listed["total"] != float64(2) {
		t.Fatalf("transactions total = %v want 2", listed["total"])
	}
	got := map[string]bool{}
	for _, raw := range listed["items"].([]any) {
		item := raw.(map[string]any)
		got[item["happened_at"].(string)] = true
		if item["amount"] != 7.0 {
			t.Fatalf("recurring tx amount = %v", item["amount"])
		}
	}
	for _, want := range []string{"2026-01-31T01:00:00+00:00", "2026-02-28T01:00:00+00:00"} {
		if !got[want] {
			t.Fatalf("missing recurring happened_at %s in %v", want, got)
		}
	}
}

// TestMCPFailedRetryLostResponseAndErrorClear 覆盖 lost-response/失败后重试与 error 清空。
func TestMCPFailedRetryLostResponseAndErrorClear(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-retry@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Retry Book", "CNY", 1)
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Cash"}})
	mcpToolOK(t, env, pat, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})

	// --- lost-response：引擎已提交但响应丢失，operation 记为 failed/results=[] ---
	args := map[string]any{
		"ledger_id": "L01", "amount": 7.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-02T00:00:00+00:00", "idempotency_key": "stable-lost-response",
	}
	first := mcpToolOK(t, env, pat, "create_transaction", args)
	if first["status"] != "created" || first["operation_id"] == "" {
		t.Fatalf("first create_transaction = %v", first)
	}
	opID := first["operation_id"].(string)
	syncID := first["sync_id"].(string)
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE mcp_write_operations
		SET status = 'failed', results_json = '[]', error_json = '{"step":0,"code":"Error","retryable":true}',
		    lease_id = NULL, lease_until = NULL WHERE id = ?`, opID); err != nil {
		t.Fatalf("simulate lost response: %v", err)
	}
	second := mcpToolOK(t, env, pat, "create_transaction", args)
	if second["status"] != "created" || second["operation_id"] != opID || second["error"] != nil {
		t.Fatalf("lost-response replay = %v want created same op & error nil", second)
	}
	if second["sync_id"] != syncID {
		t.Fatalf("lost-response replay sync_id = %v want %s", second["sync_id"], syncID)
	}
	if total := mcpToolOK(t, env, pat, "list_transactions", map[string]any{"ledger_id": "L01"})["total"]; total != float64(1) {
		t.Fatalf("transactions after lost-response replay = %v want 1", total)
	}
	var errJSON *string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT error_json FROM mcp_write_operations WHERE id = ?`, opID).Scan(&errJSON); err != nil {
		t.Fatal(err)
	}
	if errJSON != nil && strings.TrimSpace(*errJSON) != "" {
		t.Fatalf("error_json after successful replay = %q want NULL", *errJSON)
	}
	// 同 key 换 amount → IDEMPOTENCY_CONFLICT。
	conflictText := mcpToolErr(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 8.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-02T00:00:00+00:00", "idempotency_key": "stable-lost-response",
	})
	if !strings.Contains(conflictText, "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("same key different amount error = %q", conflictText)
	}

	// --- failed→修正数据→retry_operation ---
	dup := mcpToolOK(t, env, pat, "manage_account", map[string]any{
		"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Dup"},
	})
	if dup["status"] != "completed" {
		t.Fatalf("seed Dup account = %v", dup)
	}
	failed := mcpToolOK(t, env, pat, "manage_account", map[string]any{
		"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Dup"},
		"idempotency_key": "dup-create",
	})
	if failed["status"] != "failed" || failed["completed_steps"] != float64(0) || failed["total_steps"] != float64(1) || failed["error"] == nil {
		t.Fatalf("duplicate account op = %v want failed with error", failed)
	}
	failedOpID := failed["operation_id"].(string)
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT error_json FROM mcp_write_operations WHERE id = ?`, failedOpID).Scan(&errJSON); err != nil {
		t.Fatal(err)
	}
	if errJSON == nil || strings.TrimSpace(*errJSON) == "" {
		t.Fatal("failed operation should persist error_json")
	}
	// 修正数据：删除同名账户。
	accounts := mcpToolOK(t, env, pat, "list_accounts", map[string]any{"ledger_id": "L01"})["result"].([]any)
	var dupID string
	for _, raw := range accounts {
		acc := raw.(map[string]any)
		if acc["name"] == "Dup" {
			dupID = acc["id"].(string)
		}
	}
	if dupID == "" {
		t.Fatalf("Dup account not found in %v", accounts)
	}
	if removed := mcpToolOK(t, env, pat, "manage_account", map[string]any{
		"action": "delete", "ledger_id": "L01", "account_id": dupID, "confirm": true,
	}); removed["status"] != "completed" {
		t.Fatalf("delete Dup = %v", removed)
	}
	retried := mcpToolOK(t, env, pat, "retry_operation", map[string]any{"operation_id": failedOpID})
	if retried["status"] != "completed" || retried["completed_steps"] != float64(1) ||
		retried["total_steps"] != float64(1) || retried["error"] != nil {
		t.Fatalf("retry_operation = %v want completed without error", retried)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT error_json FROM mcp_write_operations WHERE id = ?`, failedOpID).Scan(&errJSON); err != nil {
		t.Fatal(err)
	}
	if errJSON != nil && strings.TrimSpace(*errJSON) != "" {
		t.Fatalf("error_json after retry_operation = %q want NULL", *errJSON)
	}
	accounts = mcpToolOK(t, env, pat, "list_accounts", map[string]any{"ledger_id": "L01"})["result"].([]any)
	dupCount := 0
	for _, raw := range accounts {
		if raw.(map[string]any)["name"] == "Dup" {
			dupCount++
		}
	}
	if dupCount != 1 {
		t.Fatalf("Dup account count after retry = %d want 1", dupCount)
	}
}

// TestMCPRecurringRuleFailureDoesNotBlockOthers 对齐上游
// test_mcp_workflows.py:288-329：失败规则不阻塞其它规则，修正数据后下次调度续跑。
func TestMCPRecurringRuleFailureDoesNotBlockOthers(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-recurring-fail@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Recurring Fail", "CNY", 1)
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "RuleCash"}})
	makeRule := func(day int, tx map[string]any) map[string]any {
		t.Helper()
		data := map[string]any{
			"name": fmt.Sprintf("rule %d", day), "frequency": "daily", "interval": 1,
			"starts_at": fmt.Sprintf("2026-01-0%d", day), "time_zone": "UTC",
			"enabled": true, "allow_backfill": true, "dst_policy": "skip",
			"transaction": tx,
		}
		saved := mcpToolOK(t, env, pat, "manage_recurring_rule", map[string]any{
			"action": "create", "ledger_id": "L01", "data": data, "confirm": true,
		})
		if saved["status"] != "active" {
			t.Fatalf("create rule day %d = %v", day, saved)
		}
		return saved
	}
	rule1 := makeRule(1, map[string]any{"amount": 7.0, "tx_type": "expense", "account": "RuleCash"})
	rule2 := makeRule(2, map[string]any{"amount": 9.0, "tx_type": "expense"})

	// 删除 rule1 引用的账户 → rule1 失败，rule2 正常创建。
	accounts := mcpToolOK(t, env, pat, "list_accounts", map[string]any{"ledger_id": "L01"})["result"].([]any)
	var cashID string
	for _, raw := range accounts {
		acc := raw.(map[string]any)
		if acc["name"] == "RuleCash" {
			cashID = acc["id"].(string)
		}
	}
	if cashID == "" {
		t.Fatalf("RuleCash account missing in %v", accounts)
	}
	if removed := mcpToolOK(t, env, pat, "manage_account", map[string]any{
		"action": "delete", "ledger_id": "L01", "account_id": cashID, "confirm": true,
	}); removed["status"] != "completed" {
		t.Fatalf("delete RuleCash = %v", removed)
	}
	run := mcpToolOK(t, env, pat, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"})
	byRule := map[string]map[string]any{}
	for _, raw := range run["results"].([]any) {
		item := raw.(map[string]any)
		byRule[item["rule_id"].(string)] = item
	}
	failed := byRule[rule1["id"].(string)]
	if failed == nil || failed["status"] != "failed" || failed["error_code"] != "ValueError" {
		t.Fatalf("rule1 outcome = %v want failed ValueError", failed)
	}
	okItem := byRule[rule2["id"].(string)]
	if okItem == nil {
		t.Fatalf("rule2 missing from results: %v", run)
	}
	if op, _ := okItem["operation"].(map[string]any); op == nil || op["status"] != "created" {
		t.Fatalf("rule2 outcome = %v want created", okItem)
	}
	listed := mcpToolOK(t, env, pat, "list_transactions", map[string]any{"ledger_id": "L01"})
	if listed["total"] != float64(1) {
		t.Fatalf("after first run total = %v want 1", listed["total"])
	}
	// 修正数据：重建账户后下次调度 rule1 续跑成功（rule2 下一到期 01-03 > now 不再执行）。
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "RuleCash"}})
	run2 := mcpToolOK(t, env, pat, "run_due_recurring_rules", map[string]any{"ledger_id": "L01"})
	byRule = map[string]map[string]any{}
	for _, raw := range run2["results"].([]any) {
		item := raw.(map[string]any)
		byRule[item["rule_id"].(string)] = item
	}
	recovered := byRule[rule1["id"].(string)]
	if recovered == nil {
		t.Fatalf("rule1 not retried in second run: %v", run2)
	}
	if op, _ := recovered["operation"].(map[string]any); op == nil || op["status"] != "created" {
		t.Fatalf("rule1 recovered outcome = %v want created", recovered)
	}
	listed = mcpToolOK(t, env, pat, "list_transactions", map[string]any{"ledger_id": "L01"})
	if listed["total"] != float64(2) {
		t.Fatalf("after recovery total = %v want 2", listed["total"])
	}
	amounts := map[float64]bool{}
	for _, raw := range listed["items"].([]any) {
		amounts[raw.(map[string]any)["amount"].(float64)] = true
	}
	if !amounts[7.0] || !amounts[9.0] {
		t.Fatalf("recovered transactions amounts = %v want 7 and 9", amounts)
	}
}

// TestMCPUpdateTransactionSettlementAndUpdatedOrder 覆盖端到端比例保留与 updated 字段顺序。
func TestMCPUpdateTransactionSettlementAndUpdatedOrder(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-settlement@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Settlement Book", "CNY", 1)
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Cash"}})
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Cash2"}})
	mcpToolOK(t, env, pat, "manage_account", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "UsdCash", "currency": "USD"}})
	mcpToolOK(t, env, pat, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})

	// 无汇率缓存/无手动汇率。
	var rateCache, userRates int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM exchange_rate_cache`).Scan(&rateCache); err != nil {
		t.Fatal(err)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM user_exchange_rate_projection`).Scan(&userRates); err != nil {
		t.Fatal(err)
	}
	if rateCache != 0 || userRates != 0 {
		t.Fatalf("expected no rate cache, got cache=%d user=%d", rateCache, userRates)
	}

	created := mcpToolOK(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 50.0, "category": "Food", "account": "UsdCash",
		"currency": "USD", "native_amount": 100.0, "happened_at": "2026-01-02T00:00:00+00:00",
	})
	if created["status"] != "created" {
		t.Fatalf("create USD tx = %v", created)
	}
	txID := created["sync_id"].(string)

	// 改金额 50→100：按历史结算比例 100*100/50=200，不查汇率/不 1:1。
	updated := mcpToolOK(t, env, pat, "update_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01", "amount": 100.0})
	wantUpdated := []any{"amount", "currency_code", "native_amount"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order (preserve) = %v want %v", updated["updated"], wantUpdated)
	}
	got := unwrapMCPResult(mcpToolOK(t, env, pat, "get_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01"}))
	if got["amount"] != 100.0 || got["currency_code"] != "USD" || got["native_amount"] != 200.0 {
		t.Fatalf("tx after preserve-ratio update = %v want amount 100 currency USD native 200", got)
	}

	// 显式 native_amount=100：覆盖历史比例；currency 省略时回退已有 USD。
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01", "native_amount": 100.0})
	wantUpdated = []any{"currency_code", "native_amount"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order (explicit native) = %v want %v", updated["updated"], wantUpdated)
	}
	got = unwrapMCPResult(mcpToolOK(t, env, pat, "get_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01"}))
	if got["currency_code"] != "USD" || got["native_amount"] != 100.0 {
		t.Fatalf("tx after explicit native_amount = %v want USD/100", got)
	}

	// 显式 currency=EUR：走 buildCurrencyFields（无汇率 1:1）；与 create 同路径结果一致。
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01", "currency": "EUR"})
	wantUpdated = []any{"currency_code", "native_amount"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order (explicit currency) = %v want %v", updated["updated"], wantUpdated)
	}
	got = unwrapMCPResult(mcpToolOK(t, env, pat, "get_transaction", map[string]any{"sync_id": txID, "ledger_id": "L01"}))
	if got["currency_code"] != "EUR" || got["native_amount"] != 100.0 {
		t.Fatalf("tx after explicit currency EUR = %v want EUR/100", got)
	}
	createdEUR := mcpToolOK(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 100.0, "category": "Food", "account": "UsdCash",
		"currency": "EUR", "happened_at": "2026-01-03T00:00:00+00:00",
	})
	gotEUR := unwrapMCPResult(mcpToolOK(t, env, pat, "get_transaction", map[string]any{"sync_id": createdEUR["sync_id"], "ledger_id": "L01"}))
	if gotEUR["currency_code"] != got["currency_code"] || gotEUR["native_amount"] != got["native_amount"] {
		t.Fatalf("explicit currency update %v/%v != create path %v/%v", got["currency_code"], got["native_amount"], gotEUR["currency_code"], gotEUR["native_amount"])
	}

	// updated 顺序：{amount, account, currency}。
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{
		"sync_id": txID, "ledger_id": "L01", "amount": 50.0, "account": "Cash", "currency": "EUR",
	})
	wantUpdated = []any{"amount", "account_id", "account_name", "currency_code", "native_amount"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order {amount,account,currency} = %v want %v", updated["updated"], wantUpdated)
	}

	// updated 顺序：{amount, tags, note}；仅 {amount}。
	plain := mcpToolOK(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 10.0, "category": "Food", "account": "Cash",
		"happened_at": "2026-01-04T00:00:00+00:00",
	})
	plainID := plain["sync_id"].(string)
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{
		"sync_id": plainID, "ledger_id": "L01", "amount": 20.0, "tags": []any{"t1"}, "note": "n",
	})
	wantUpdated = []any{"amount", "note", "tags", "tag_ids"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order {amount,tags,note} = %v want %v", updated["updated"], wantUpdated)
	}
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{
		"sync_id": plainID, "ledger_id": "L01", "amount": 30.0,
	})
	if !jsonDeepEqualAny(updated["updated"], []any{"amount"}) {
		t.Fatalf("updated order {amount} = %v want [amount]", updated["updated"])
	}

	// updated 顺序：转账 {from_account, to_account, amount}。
	transfer := mcpToolOK(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 100.0, "tx_type": "transfer",
		"from_account": "Cash", "to_account": "Cash2", "happened_at": "2026-01-05T00:00:00+00:00",
	})
	if transfer["status"] != "created" {
		t.Fatalf("create transfer = %v", transfer)
	}
	updated = mcpToolOK(t, env, pat, "update_transaction", map[string]any{
		"sync_id": transfer["sync_id"], "ledger_id": "L01", "amount": 50.0,
		"from_account": "Cash", "to_account": "Cash2",
	})
	wantUpdated = []any{"amount", "from_account_id", "from_account_name", "to_account_id", "to_account_name", "currency_code"}
	if !jsonDeepEqualAny(updated["updated"], wantUpdated) {
		t.Fatalf("updated order transfer = %v want %v", updated["updated"], wantUpdated)
	}
}

func jsonDeepEqualAny(a, b any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	var x, y any
	_ = json.Unmarshal(ra, &x)
	_ = json.Unmarshal(rb, &y)
	return reflect.DeepEqual(x, y)
}

// TestMCPImportDatetimeFormats 覆盖日期解析（fromisoformat/候选表/显式 format/tz_offset）。
func TestMCPImportDatetimeFormats(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-datetime@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Import Book", "CNY", 1)
	mcpToolOK(t, env, pat, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})

	preview := func(source string, timeZone string, format *string, tzOffset *int) (map[string]any, bool, string) {
		t.Helper()
		csvData := "date,amount,type,note\n" + source + ",12.5,expense,row\n"
		fileID := mcpToolOK(t, env, pat, "upload_attachment", map[string]any{
			"file_name": "dates.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte(csvData)), "ledger_id": "L01",
		})["file_id"].(string)
		mapping := map[string]any{"happened_at": "date", "amount": "amount", "tx_type": "type", "note": "note", "category_name": "Food"}
		if format != nil {
			mapping["datetime_format"] = *format
		}
		if tzOffset != nil {
			mapping["tz_offset_minutes"] = *tzOffset
		}
		isErr, structured, text := mcpTool(t, env, pat, "preview_import_file", map[string]any{
			"file_id": fileID, "time_zone": timeZone, "mapping": mapping,
		})
		return structured, isErr, text
	}
	happenedOf := func(out map[string]any) string {
		t.Helper()
		plan, _ := out["plan"].(map[string]any)
		if plan == nil {
			t.Fatalf("preview missing plan: %v", out)
		}
		data, _ := plan["data"].(map[string]any)
		items, _ := data["items"].([]any)
		if len(items) == 0 {
			t.Fatalf("preview missing items: %v", plan)
		}
		item := items[0].(map[string]any)
		normalized, _ := item["normalized"].(map[string]any)
		if normalized == nil {
			t.Fatalf("preview item missing normalized: %v", item)
		}
		stamp, _ := normalized["happened_at"].(string)
		return stamp
	}
	okCases := []struct {
		name      string
		source    string
		timeZone  string
		format    *string
		tzOffset  *int
		wantStamp string
	}{
		{"auto slash", "2026/01/02 15:04:05", "Asia/Shanghai", nil, nil, "2026-01-02T07:04:05+00:00"},
		{"auto micro ISO naive", "2026-01-02T15:04:05.123456", "Asia/Shanghai", nil, nil, "2026-01-02T07:04:05.123456+00:00"},
		{"auto +0800 aware UTC zone", "2026-01-02T15:04:05+0800", "UTC", nil, nil, "2026-01-02T07:04:05+00:00"},
		{"auto +0800 aware Shanghai zone", "2026-01-02T15:04:05+0800", "Asia/Shanghai", nil, nil, "2026-01-02T07:04:05+00:00"},
		{"explicit d/m/Y", "02/01/2026 15:04", "Asia/Shanghai", new("%d/%m/%Y %H:%M"), nil, "2026-01-02T07:04:00+00:00"},
		{"explicit %f", "2026-01-02T15:04:05.123456", "Asia/Shanghai", new("%Y-%m-%dT%H:%M:%S.%f"), nil, "2026-01-02T07:04:05.123456+00:00"},
		{"explicit slash", "2026/01/02 15:04:05", "Asia/Shanghai", new("%Y/%m/%d %H:%M:%S"), nil, "2026-01-02T07:04:05+00:00"},
		{"explicit %z", "2026-01-02 15:04:05+0800", "UTC", new("%Y-%m-%d %H:%M:%S%z"), nil, "2026-01-02T07:04:05+00:00"},
		{"tz_offset skips recovery", "2026-01-02 15:04:05", "UTC", nil, new(480), "2026-01-02T07:04:05+00:00"},
	}
	for _, c := range okCases {
		out, isErr, text := preview(c.source, c.timeZone, c.format, c.tzOffset)
		if isErr {
			t.Fatalf("%s: unexpected tool error: %s", c.name, text)
		}
		if got := happenedOf(out); got != c.wantStamp {
			t.Fatalf("%s: happened_at = %s want %s", c.name, got, c.wantStamp)
		}
	}
	// aware +0800 结果不随配置 SCHEDULER_TIMEZONE 改变。
	env2 := newSharedTestEnv(t, func(c *config.Config) { c.SchedulerTimezone = "America/New_York" })
	tok2, _ := env2.register("mcp-datetime-tz@example.com", "web")
	pat2 := mcpSharedCreatePAT(t, env2, tok2)
	env2.createLedger(tok2, "L01", "Import TZ", "CNY", 1)
	mcpToolOK(t, env2, pat2, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})
	awareFile := mcpToolOK(t, env2, pat2, "upload_attachment", map[string]any{
		"file_name": "aware.csv", "content_base64": base64.StdEncoding.EncodeToString([]byte("date,amount,type,note\n2026-01-02T15:04:05+0800,12.5,expense,row\n")), "ledger_id": "L01",
	})["file_id"].(string)
	awareOut := mcpToolOK(t, env2, pat2, "preview_import_file", map[string]any{
		"file_id": awareFile, "time_zone": "Asia/Shanghai",
		"mapping": map[string]any{"happened_at": "date", "amount": "amount", "tx_type": "type", "note": "note", "category_name": "Food"},
	})
	awarePlan := awareOut["plan"].(map[string]any)
	awareItems := awarePlan["data"].(map[string]any)["items"].([]any)
	if got := awareItems[0].(map[string]any)["normalized"].(map[string]any)["happened_at"]; got != "2026-01-02T07:04:05+00:00" {
		t.Fatalf("aware import with SCHEDULER_TIMEZONE = %v want 2026-01-02T07:04:05+00:00", got)
	}

	// 显式 format 不匹配 → isError（不生成 plan）。
	var plansBefore, plansAfter int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_state_records WHERE kind = 'import_plan'`).Scan(&plansBefore); err != nil {
		t.Fatal(err)
	}
	_, isErr, text := preview("2026-01-02 15:04:05", "UTC", new("%d/%m/%Y"), nil)
	if !isErr || !strings.Contains(text, "does not match format") {
		t.Fatalf("format mismatch result isErr=%v text=%q", isErr, text)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_state_records WHERE kind = 'import_plan'`).Scan(&plansAfter); err != nil {
		t.Fatal(err)
	}
	if plansAfter != plansBefore {
		t.Fatalf("format mismatch created plan: before=%d after=%d", plansBefore, plansAfter)
	}
	// 无 format 且无法解析 → 保持 legacy 行为（mapping_or_data_errors，不新造工具错误）。
	out, isErr, text := preview("not-a-date", "UTC", nil, nil)
	if isErr {
		t.Fatalf("unparseable legacy value should not be tool error: %s", text)
	}
	if out["status"] != "mapping_or_data_errors" || out["plan"] != nil {
		t.Fatalf("unparseable legacy value = %v", out)
	}
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Fatalf("unparseable legacy value should report mapping errors: %v", out)
	}
}

// TestMCPListAttachmentsOrderAndMetadata 覆盖 ORDER BY happened_at DESC, sync_id ASC，
// first attachment 元数据取最新交易，去重/q/分页及 pending/missing 状态。
func TestMCPListAttachmentsOrderAndMetadata(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, ownerID := env.register("mcp-attachments@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "Gallery Book", "CNY", 1)
	internalID := env.ledgerInternalID("L01", ownerID)
	uploaded := mcpToolOK(t, env, pat, "upload_attachment", map[string]any{
		"file_name": "receipt.txt", "content_base64": base64.StdEncoding.EncodeToString([]byte("hello receipt")), "ledger_id": "L01",
	})
	fileID := uploaded["file_id"].(string)

	insertTx := func(syncID, happenedAt, attachmentsJSON string) {
		t.Helper()
		if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection(
			ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, attachments_json, tx_index, source_change_id)
			VALUES (?, ?, ?, 'expense', 1.0, ?, ?, ?, 0, 0)`,
			internalID, syncID, ownerID, happenedAt, "note "+syncID, attachmentsJSON); err != nil {
			t.Fatalf("insert tx %s: %v", syncID, err)
		}
	}
	newer := fmt.Sprintf(`[{"cloudFileId":%q,"fileName":"new-file.txt","originalName":"new-orig.txt"}]`, fileID)
	older := fmt.Sprintf(`[{"cloudFileId":%q,"fileName":"old-file.txt","originalName":"old-orig.txt"},{"cloudFileId":%q,"fileName":"dup-file.txt","originalName":"dup-orig.txt"}]`, fileID, fileID)
	insertTx("tx_b", "2026-02-02 00:00:00.000000", newer)
	insertTx("tx_a", "2026-02-01 00:00:00.000000", older)

	listed := mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01"})
	if listed["total"] != float64(1) || listed["transaction_total"] != float64(2) {
		t.Fatalf("list_attachments totals = %v", listed)
	}
	items := listed["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list_attachments items = %v", items)
	}
	item := items[0].(map[string]any)
	if item["key"] != fileID || item["status"] != "ready" || item["mime_type"] == nil {
		t.Fatalf("attachment item = %v", item)
	}
	if item["happened_at"] != "2026-02-02T00:00:00+00:00" {
		t.Fatalf("attachment happened_at = %v", item["happened_at"])
	}
	att := item["attachment"].(map[string]any)
	if att["originalName"] != "new-orig.txt" || att["fileName"] != "new-file.txt" {
		t.Fatalf("attachment metadata = %v want newest tx's ref", att)
	}
	txs := item["transactions"].([]any)
	if len(txs) != 2 {
		t.Fatalf("attachment transactions = %v want 2 distinct", txs)
	}
	if txs[0].(map[string]any)["id"] != "tx_b" || txs[1].(map[string]any)["id"] != "tx_a" {
		t.Fatalf("transactions order = %v want [tx_b, tx_a]", txs)
	}

	// 同 happened_at 时按 sync_id ASC（tx_a < tx_b），first attachment 取 tx_a 的 ref。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE read_tx_projection SET happened_at = '2026-02-02 00:00:00.000000' WHERE ledger_id = ? AND sync_id = 'tx_a'`, internalID); err != nil {
		t.Fatal(err)
	}
	listed = mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01"})
	item = listed["items"].([]any)[0].(map[string]any)
	att = item["attachment"].(map[string]any)
	if att["originalName"] != "old-orig.txt" || att["fileName"] != "old-file.txt" {
		t.Fatalf("same happened_at attachment = %v want tx_a ref", att)
	}
	txs = item["transactions"].([]any)
	if txs[0].(map[string]any)["id"] != "tx_a" || txs[1].(map[string]any)["id"] != "tx_b" {
		t.Fatalf("same happened_at transactions order = %v want [tx_a, tx_b]", txs)
	}

	// pending（无 cloudFileId）与 missing（cloudFileId 不在 attachment_files）。
	insertTx("tx_pending", "2026-02-03 00:00:00.000000", `[{"fileName":"pending.bin","originalName":"pending-orig.bin"}]`)
	insertTx("tx_missing", "2026-01-31 00:00:00.000000", `[{"cloudFileId":"missing-file-id","fileName":"missing.bin","originalName":"missing-orig.bin"}]`)
	listed = mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01"})
	if listed["total"] != float64(3) || listed["transaction_total"] != float64(4) {
		t.Fatalf("with pending/missing totals = %v", listed)
	}
	statusByKey := map[string]any{}
	for _, raw := range listed["items"].([]any) {
		m := raw.(map[string]any)
		statusByKey[m["key"].(string)] = m
	}
	pendingItem, ok := statusByKey["local:tx_pending:0"]
	if !ok || pendingItem.(map[string]any)["status"] != "pending" || pendingItem.(map[string]any)["mime_type"] != nil {
		t.Fatalf("pending item = %v", pendingItem)
	}
	missingItem, ok := statusByKey["missing-file-id"]
	if !ok || missingItem.(map[string]any)["status"] != "missing" || missingItem.(map[string]any)["mime_type"] != nil {
		t.Fatalf("missing item = %v", missingItem)
	}

	// q 过滤（匹配 new-orig.txt 仅 tx_b）：total/transaction_total 只计匹配项，组内仍含全部关联交易。
	matched := mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01", "q": "new-orig"})
	if matched["total"] != float64(1) || matched["transaction_total"] != float64(1) {
		t.Fatalf("q filter totals = %v", matched)
	}
	if len(matched["items"].([]any)[0].(map[string]any)["transactions"].([]any)) != 2 {
		t.Fatalf("q filter group transactions = %v", matched["items"])
	}
	// 分页 limit/offset。
	paged := mcpToolOK(t, env, pat, "list_attachments", map[string]any{"ledger_id": "L01", "limit": 1, "offset": 1})
	if paged["total"] != float64(3) || len(paged["items"].([]any)) != 1 || paged["limit"] != float64(1) || paged["offset"] != float64(1) {
		t.Fatalf("paged list_attachments = %v", paged)
	}
}

// TestMCPReadAttachmentMetadataTextAndDefaultFactory 覆盖文本块格式与 default_factory 空数组。
func TestMCPReadAttachmentMetadataTextAndDefaultFactory(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("mcp-attachment-meta@example.com", "web")
	pat := mcpSharedCreatePAT(t, env, ownerToken)
	env.createLedger(ownerToken, "L01", "L1 Book", "CNY", 1)
	catCreated := mcpToolOK(t, env, pat, "manage_category", map[string]any{"action": "create", "ledger_id": "L01", "data": map[string]any{"name": "Food", "kind": "expense"}})
	if catCreated["status"] != "completed" {
		t.Fatalf("seed Food category = %v", catCreated)
	}

	uploaded := mcpToolOK(t, env, pat, "upload_attachment", map[string]any{
		"file_name": "收据.txt", "content_base64": base64.StdEncoding.EncodeToString([]byte("hello")), "ledger_id": "L01",
	})
	fileID := uploaded["file_id"].(string)
	_, _, text := mcpTool(t, env, pat, "read_attachment", map[string]any{"file_id": fileID})
	wantMeta := fmt.Sprintf(`{"file_id": "%s", "ledger_id": "L01", "file_name": "%s", "mime_type": "%s", "size_bytes": 5, "sha256": "%s", "resource_uri": "beecount://attachments/%s"}`,
		fileID, uploaded["file_name"], uploaded["mime_type"], uploaded["sha256"], fileID)
	if text != wantMeta {
		t.Fatalf("read_attachment metadata text = %s\nwant %s", text, wantMeta)
	}

	// preview_import：省略 sources → items[0].sources == []，并持久化同形；非空 sources 不丢。
	planOut := mcpToolOK(t, env, pat, "preview_import", map[string]any{
		"ledger_id": "L01", "candidates": []any{map[string]any{"transaction": map[string]any{"amount": 987.65}}},
	})
	planID := planOut["id"].(string)
	planData := planOut["data"].(map[string]any)
	item := planData["items"].([]any)[0].(map[string]any)
	sources, ok := item["sources"].([]any)
	if !ok || len(sources) != 0 {
		t.Fatalf("preview_import item sources = %#v want []", item["sources"])
	}
	readBack := unwrapMCPResult(mcpToolOK(t, env, pat, "get_workflow_record", map[string]any{"record_id": planID}))
	readItem := readBack["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
	if s, ok := readItem["sources"].([]any); !ok || len(s) != 0 {
		t.Fatalf("persisted preview_import sources = %#v want []", readItem["sources"])
	}
	withSources := mcpToolOK(t, env, pat, "preview_import", map[string]any{
		"ledger_id": "L01", "candidates": []any{map[string]any{
			"transaction": map[string]any{"amount": 123.45},
			"sources":     []any{map[string]any{"source_system": "bank", "source_id": "s1"}},
		}},
	})
	src := withSources["data"].(map[string]any)["items"].([]any)[0].(map[string]any)["sources"].([]any)
	if len(src) != 1 || src[0].(map[string]any)["source_system"] != "bank" {
		t.Fatalf("preview_import non-empty sources = %v", src)
	}

	// save_review_item：省略 transaction_ids → data.transaction_ids == []；非空保留。
	review := mcpToolOK(t, env, pat, "save_review_item", map[string]any{
		"ledger_id": "L01", "data": map[string]any{"question": "Why?"},
	})
	reviewData := review["data"].(map[string]any)
	if ids, ok := reviewData["transaction_ids"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("save_review_item transaction_ids = %#v want []", reviewData["transaction_ids"])
	}
	reviewRead := unwrapMCPResult(mcpToolOK(t, env, pat, "get_workflow_record", map[string]any{"record_id": review["id"]}))
	if ids, ok := reviewRead["data"].(map[string]any)["transaction_ids"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("persisted review transaction_ids = %#v want []", reviewRead["data"])
	}
	createdTx := mcpToolOK(t, env, pat, "create_transaction", map[string]any{
		"ledger_id": "L01", "amount": 1.0, "category": "Food", "happened_at": "2026-01-02T00:00:00+00:00",
	})
	txID := createdTx["sync_id"].(string)
	reviewWith := mcpToolOK(t, env, pat, "save_review_item", map[string]any{
		"ledger_id": "L01", "data": map[string]any{"question": "Which?", "transaction_ids": []any{txID}},
	})
	if ids := reviewWith["data"].(map[string]any)["transaction_ids"].([]any); len(ids) != 1 || ids[0] != txID {
		t.Fatalf("save_review_item non-empty transaction_ids = %v", ids)
	}

	// save_classification_rule：省略 except_sync_ids → data.except_sync_ids == []；非空保留。
	cats := mcpToolOK(t, env, pat, "list_categories", map[string]any{"ledger_id": "L01"})["result"].([]any)
	catID := cats[0].(map[string]any)["id"].(string)
	rule := mcpToolOK(t, env, pat, "save_classification_rule", map[string]any{
		"ledger_id": "L01",
		"data": map[string]any{
			"name": "rule", "note_contains": "coffee", "tx_type": "expense", "category_id": catID, "confirmed": false,
		},
	})
	ruleData := rule["data"].(map[string]any)
	if ids, ok := ruleData["except_sync_ids"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("save_classification_rule except_sync_ids = %#v want []", ruleData["except_sync_ids"])
	}
	ruleWith := mcpToolOK(t, env, pat, "save_classification_rule", map[string]any{
		"ledger_id": "L01",
		"data": map[string]any{
			"name": "rule2", "note_contains": "tea", "tx_type": "expense", "category_id": catID,
			"confirmed": false, "except_sync_ids": []any{"tx-skip-1"},
		},
	})
	if ids := ruleWith["data"].(map[string]any)["except_sync_ids"].([]any); len(ids) != 1 || ids[0] != "tx-skip-1" {
		t.Fatalf("save_classification_rule non-empty except_sync_ids = %v", ids)
	}
}
