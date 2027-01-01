package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// sharedLedgerState 是单个账本的可比较快照，用于断言被拒写入没有副作用。
type sharedLedgerState struct {
	changeCount int
	maxSeq      int64
	entityCount int
	txRows      string
	budgetRows  string
	ledgerRows  string
}

// sharedLedgerGlobalState 捕获全局变更序、取号器与幂等回执状态。
type sharedLedgerGlobalState struct {
	changeCount  int
	maxSeq       int64
	seqValue     int64
	receiptCount int
	receipts     string
}

func queryJoinedLines(t *testing.T, env *testEnv, query string, args ...any) string {
	t.Helper()
	rows, err := env.store.DB().QueryContext(env.ctx, query, args...)
	if err != nil {
		t.Fatalf("查询行：%v", err)
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("读取行：%v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历行：%v", err)
	}
	return strings.Join(lines, "\n")
}

func countTableRows(t *testing.T, env *testEnv, query string, args ...any) int {
	t.Helper()
	var n int
	if err := env.store.DB().QueryRowContext(env.ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("统计行数：%v", err)
	}
	return n
}

func receiptExists(t *testing.T, env *testEnv, deviceID, operationID string) bool {
	t.Helper()
	return countTableRows(t, env,
		`SELECT COUNT(*) FROM sync_operation_receipts WHERE device_id = ? AND operation_id = ?`,
		deviceID, operationID) > 0
}

func captureSharedLedgerState(t *testing.T, env *testEnv, ledgerID string) sharedLedgerState {
	t.Helper()
	var s sharedLedgerState
	if err := env.store.DB().QueryRowContext(env.ctx,
		`SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM change_log WHERE scope = ? AND ledger_id = ?`,
		ScopeLedger, ledgerID).Scan(&s.changeCount, &s.maxSeq); err != nil {
		t.Fatalf("读账本 %s 变更状态：%v", ledgerID, err)
	}
	s.entityCount = countTableRows(t, env, `SELECT COUNT(*) FROM entity WHERE scope_key = ?`, ledgerID)
	s.txRows = queryJoinedLines(t, env,
		`SELECT sync_id || '|' || COALESCE(CAST(amount AS TEXT), '') || '|' || COALESCE(note, '')
		 FROM read_tx_projection WHERE ledger_id = ? ORDER BY sync_id`, ledgerID)
	s.budgetRows = queryJoinedLines(t, env,
		`SELECT sync_id || '|' || COALESCE(CAST(amount AS TEXT), '') || '|' || enabled
		 FROM read_budget_projection WHERE ledger_id = ? ORDER BY sync_id`, ledgerID)
	s.ledgerRows = queryJoinedLines(t, env,
		`SELECT COALESCE(name, '') || '|' || COALESCE(currency, '') || '|' || month_start_day
		 FROM ledgers WHERE id = ?`, ledgerID)
	return s
}

func captureSharedLedgerGlobalState(t *testing.T, env *testEnv) sharedLedgerGlobalState {
	t.Helper()
	var s sharedLedgerGlobalState
	if err := env.store.DB().QueryRowContext(env.ctx,
		`SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM change_log`).Scan(&s.changeCount, &s.maxSeq); err != nil {
		t.Fatalf("读全局变更状态：%v", err)
	}
	if err := env.store.DB().QueryRowContext(env.ctx,
		`SELECT COALESCE((SELECT value FROM seq_counter WHERE name = ?), 0)`, store.SeqChangeLog).Scan(&s.seqValue); err != nil {
		t.Fatalf("读取号器：%v", err)
	}
	s.receiptCount = countTableRows(t, env, `SELECT COUNT(*) FROM sync_operation_receipts`)
	s.receipts = queryJoinedLines(t, env,
		`SELECT device_id || '|' || operation_id || '|' || change_id || '|' ||
		        COALESCE(ledger_id, '') || '|' || entity_type || '|' || entity_sync_id || '|' || action
		 FROM sync_operation_receipts ORDER BY device_id, operation_id`)
	return s
}

func pushAsUser(t *testing.T, env *testEnv, userID, deviceID string, changes ...PushChange) *PushResponse {
	t.Helper()
	resp, err := env.engine.Push(env.ctx, userID, PushRequest{
		DeviceID: deviceID, Changes: changes, ReturnResults: true,
	})
	if err != nil {
		t.Fatalf("以 %s/%s 推送：%v", userID, deviceID, err)
	}
	if resp.Accepted+resp.Rejected != len(changes) {
		t.Fatalf("计数不守恒：accepted=%d rejected=%d len=%d",
			resp.Accepted, resp.Rejected, len(changes))
	}
	return resp
}

func ledgerChange(ledgerExternalID, entityType, syncID, action string, at time.Time, payload map[string]any, opID string) PushChange {
	c := PushChange{
		LedgerID: new(ledgerExternalID), EntityType: entityType, EntitySyncID: syncID,
		Action: action, Payload: payload, UpdatedAt: at,
	}
	if opID != "" {
		c.OperationID = new(opID)
	}
	return c
}

func assertRejectedItems(t *testing.T, resp *PushResponse, wantReasons []string) {
	t.Helper()
	if resp.Accepted != 0 || resp.Rejected != len(wantReasons) {
		t.Fatalf("期望全部拒绝：accepted=%d rejected=%d 项数=%d", resp.Accepted, resp.Rejected, len(wantReasons))
	}
	if resp.ConflictCount != 0 || len(resp.ConflictSamples) != 0 {
		t.Fatalf("角色拒绝不应计为冲突：conflict_count=%d samples=%+v", resp.ConflictCount, resp.ConflictSamples)
	}
	if len(resp.TouchedLedgers) != 0 || resp.TouchedUserGlobal ||
		len(resp.SharedEvents) != 0 || len(resp.SharedResourceTypes) != 0 {
		t.Fatalf("被拒项不应触发广播：ledgers=%+v user=%v types=%v events=%+v",
			resp.TouchedLedgers, resp.TouchedUserGlobal, resp.SharedResourceTypes, resp.SharedEvents)
	}
	if len(resp.Results) != len(wantReasons) {
		t.Fatalf("results 长度=%d，期望 %d", len(resp.Results), len(wantReasons))
	}
	for i, want := range wantReasons {
		got := resp.Results[i]
		if got.Status != "rejected" || got.Reason != want || got.ChangeID != nil || got.Winner != nil {
			t.Fatalf("results[%d]=%+v，期望 rejected reason=%q 且无 change_id/winner", i, got, want)
		}
	}
}

func assertLedgerStateUnchanged(t *testing.T, env *testEnv, ledgerID string, want sharedLedgerState) {
	t.Helper()
	if got := captureSharedLedgerState(t, env, ledgerID); got != want {
		t.Fatalf("账本 %s 状态发生变化：before=%+v after=%+v", ledgerID, want, got)
	}
}

func assertGlobalStateUnchanged(t *testing.T, env *testEnv, want sharedLedgerGlobalState) {
	t.Helper()
	if got := captureSharedLedgerGlobalState(t, env); got != want {
		t.Fatalf("全局同步状态发生变化：before=%+v after=%+v", want, got)
	}
}

// TestSharedLedgerWriteRoleMatrix 覆盖共享账本的写入角色矩阵：
// viewer/未知角色对 transaction/budget 的 upsert/delete 逐项拒绝，owner/editor 正常写入；
// ledger/ledger_snapshot 对非 owner 保留 ledger_owner_required；user-global 不受影响。
func TestSharedLedgerWriteRoleMatrix(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx
	ts := env.now
	const (
		l1   = "l1"
		l2   = "l2"
		ext1 = "shared-l1"
		ext2 = "shared-l2"
	)
	txPayload := func(amount float64, note string, at time.Time) map[string]any {
		return map[string]any{
			"type": "expense", "amount": amount, "happenedAt": at.Format(time.RFC3339), "note": note,
		}
	}

	seedLedger(t, env, l1, "u1", ext1)
	seedLedger(t, env, l2, "u1", ext2)
	seedUserAndDevice(t, env, "u2", "viewer@example.com", "vd2", ts)
	seedUserAndDevice(t, env, "u3", "editor@example.com", "ed3", ts)
	seedUserAndDevice(t, env, "u4", "guest@example.com", "gd4", ts)
	seedLedgerMember(t, env, l1, "u2", "viewer", ts.Add(time.Second))
	seedLedgerMember(t, env, l1, "u3", "editor", ts.Add(time.Second))
	seedLedgerMember(t, env, l2, "u3", "viewer", ts.Add(time.Second))
	seedLedgerMember(t, env, l1, "u4", "guest", ts.Add(time.Second))

	// owner 通过正常 push 预置两个账本的既有数据。
	seedResp := pushAsUser(t, env, "u1", "d1",
		ledgerChange(ext1, "transaction", "tx-seed", ActionUpsert, ts.Add(-time.Minute), txPayload(50, "seed", ts), ""),
		ledgerChange(ext1, "budget", "b-seed", ActionUpsert, ts.Add(-time.Minute), map[string]any{
			"type": "total", "amount": 300.0, "period": "monthly", "startDay": 1, "enabled": true,
		}, ""),
		ledgerChange(ext2, "transaction", "tx-l2-seed", ActionUpsert, ts.Add(-time.Minute), txPayload(20, "l2 seed", ts), ""),
		ledgerChange(ext2, "budget", "b-l2-seed", ActionUpsert, ts.Add(-time.Minute), map[string]any{
			"type": "total", "amount": 200.0, "period": "monthly", "startDay": 1, "enabled": true,
		}, ""),
	)
	if seedResp.Accepted != 4 || seedResp.Rejected != 0 || len(seedResp.TouchedLedgers) != 2 {
		t.Fatalf("owner 初始写入应全部成功并触碰两个账本：accepted=%d rejected=%d ledgers=%+v results=%+v",
			seedResp.Accepted, seedResp.Rejected, seedResp.TouchedLedgers, seedResp.Results)
	}

	l1Baseline := captureSharedLedgerState(t, env, l1)
	l2Baseline := captureSharedLedgerState(t, env, l2)
	globalBaseline := captureSharedLedgerGlobalState(t, env)

	// viewer 对共享账本 transaction/budget 的 upsert 与 delete 全部逐项拒绝，零副作用。
	viewerOps := []string{
		"op-viewer-tx-upsert", "op-viewer-tx-delete",
		"op-viewer-budget-upsert", "op-viewer-budget-delete",
	}
	viewerChanges := []PushChange{
		ledgerChange(ext1, "transaction", "tx-seed", ActionUpsert, ts, txPayload(999, "viewer edit", ts), viewerOps[0]),
		ledgerChange(ext1, "transaction", "tx-seed", ActionDelete, ts, map[string]any{}, viewerOps[1]),
		ledgerChange(ext1, "budget", "b-seed", ActionUpsert, ts, map[string]any{
			"type": "total", "amount": 999.0, "period": "monthly", "startDay": 1, "enabled": false,
		}, viewerOps[2]),
		ledgerChange(ext1, "budget", "b-seed", ActionDelete, ts, map[string]any{}, viewerOps[3]),
	}
	// 首次与同 operation_id 重试都必须逐项拒绝，不留下回执供后续幂等命中。
	viewerWantReasons := []string{
		ReasonViewerWriteForbidden, ReasonViewerWriteForbidden,
		ReasonViewerWriteForbidden, ReasonViewerWriteForbidden,
	}
	for attempt := 0; attempt < 2; attempt++ {
		resp := pushAsUser(t, env, "u2", "vd2", viewerChanges...)
		assertRejectedItems(t, resp, viewerWantReasons)
		assertGlobalStateUnchanged(t, env, globalBaseline)
		assertLedgerStateUnchanged(t, env, l1, l1Baseline)
		assertLedgerStateUnchanged(t, env, l2, l2Baseline)
		for _, op := range viewerOps {
			if receiptExists(t, env, "vd2", op) {
				t.Fatalf("viewer 被拒写入不应产生回执：op=%s", op)
			}
		}
	}

	// 历史回执重放同样不放行：角色检查先于回执 replay 分支。
	var txSeedSeq int64
	if err := env.store.DB().QueryRowContext(ctx,
		`SELECT MAX(seq) FROM change_log WHERE ledger_id = ? AND entity_type = 'transaction' AND entity_sync_id = 'tx-seed'`,
		l1).Scan(&txSeedSeq); err != nil {
		t.Fatalf("读 tx-seed 序号：%v", err)
	}
	if _, err := env.store.DB().ExecContext(ctx,
		`INSERT INTO sync_operation_receipts(device_id, operation_id, change_id, ledger_id, entity_type, entity_sync_id, action)
		 VALUES ('vd2', 'op-viewer-legacy', ?, ?, 'transaction', 'tx-seed', 'upsert')`, txSeedSeq, l1); err != nil {
		t.Fatalf("seed 历史回执：%v", err)
	}
	legacyGlobal := captureSharedLedgerGlobalState(t, env)
	legacyL1 := captureSharedLedgerState(t, env, l1)
	legacyResp := pushAsUser(t, env, "u2", "vd2",
		ledgerChange(ext1, "transaction", "tx-seed", ActionUpsert, ts, txPayload(777, "viewer legacy replay", ts), "op-viewer-legacy"),
	)
	assertRejectedItems(t, legacyResp, []string{ReasonViewerWriteForbidden})
	assertGlobalStateUnchanged(t, env, legacyGlobal)
	assertLedgerStateUnchanged(t, env, l1, legacyL1)

	// 未知角色 fail-closed：账本域实体走新 reason，ledger 仍走既有 owner reason。
	guestResp := pushAsUser(t, env, "u4", "gd4",
		ledgerChange(ext1, "transaction", "tx-guest", ActionUpsert, ts, txPayload(1, "guest", ts), "op-guest-tx"),
		ledgerChange(ext1, "ledger", ext1, ActionUpsert, ts, map[string]any{"ledgerName": "Guest Rename"}, "op-guest-ledger"),
	)
	assertRejectedItems(t, guestResp, []string{ReasonViewerWriteForbidden, ReasonLedgerOwnerRequired})
	assertGlobalStateUnchanged(t, env, legacyGlobal)
	assertLedgerStateUnchanged(t, env, l1, legacyL1)

	// editor 在 l1 可写 transaction/budget；在自己是 viewer 的 l2 被逐项拒绝且不影响 l1 项。
	editorAcceptedOps := []string{"op-editor-tx", "op-editor-budget"}
	editorRejectedOps := []string{"op-editor-l2-tx", "op-editor-l2-budget"}
	editorResp := pushAsUser(t, env, "u3", "ed3",
		ledgerChange(ext1, "transaction", "tx-editor", ActionUpsert, ts.Add(time.Second), txPayload(75, "editor", ts), editorAcceptedOps[0]),
		ledgerChange(ext1, "budget", "b-editor", ActionUpsert, ts.Add(time.Second), map[string]any{
			"type": "total", "amount": 900.0, "period": "monthly", "startDay": 1, "enabled": false,
		}, editorAcceptedOps[1]),
		ledgerChange(ext2, "transaction", "tx-l2-viewer-attempt", ActionUpsert, ts.Add(time.Second), txPayload(999, "editor is viewer here", ts), editorRejectedOps[0]),
		ledgerChange(ext2, "budget", "b-l2-seed", ActionDelete, ts.Add(time.Second), map[string]any{}, editorRejectedOps[1]),
	)
	if editorResp.Accepted != 2 || editorResp.Rejected != 2 || editorResp.ConflictCount != 0 {
		t.Fatalf("editor 混合批量结果异常：accepted=%d rejected=%d conflicts=%d results=%+v",
			editorResp.Accepted, editorResp.Rejected, editorResp.ConflictCount, editorResp.Results)
	}
	for i := 0; i < 2; i++ {
		r := editorResp.Results[i]
		if r.Status != "accepted" || r.ChangeID == nil || r.Reason != "" {
			t.Fatalf("editor 本账本 results[%d]=%+v，期望 accepted 且有 change_id", i, r)
		}
	}
	for i := 2; i < 4; i++ {
		r := editorResp.Results[i]
		if r.Status != "rejected" || r.Reason != ReasonViewerWriteForbidden || r.ChangeID != nil || r.Winner != nil {
			t.Fatalf("editor 作为 viewer 的 results[%d]=%+v，期望 viewer_write_forbidden", i, r)
		}
	}
	if len(editorResp.TouchedLedgers) != 1 || editorResp.TouchedLedgers[0].InternalID != l1 || editorResp.TouchedLedgers[0].ExternalID != ext1 {
		t.Fatalf("editor 批量只应触碰 l1：%+v", editorResp.TouchedLedgers)
	}
	if editorResp.TouchedUserGlobal || len(editorResp.SharedEvents) != 0 || len(editorResp.SharedResourceTypes) != 0 {
		t.Fatalf("账本写入不应触发 user-global 广播：%+v", editorResp)
	}
	assertLedgerStateUnchanged(t, env, l2, l2Baseline)

	var txAmount float64
	var txNote string
	if err := env.store.DB().QueryRowContext(ctx,
		`SELECT amount, note FROM read_tx_projection WHERE ledger_id = ? AND sync_id = 'tx-editor'`, l1).Scan(&txAmount, &txNote); err != nil {
		t.Fatalf("读 editor transaction 投影：%v", err)
	}
	if txAmount != 75 || txNote != "editor" {
		t.Fatalf("editor transaction 投影异常：amount=%v note=%q", txAmount, txNote)
	}
	var budgetAmount float64
	var budgetEnabled int
	if err := env.store.DB().QueryRowContext(ctx,
		`SELECT amount, enabled FROM read_budget_projection WHERE ledger_id = ? AND sync_id = 'b-editor'`, l1).Scan(&budgetAmount, &budgetEnabled); err != nil {
		t.Fatalf("读 editor budget 投影：%v", err)
	}
	if budgetAmount != 900 || budgetEnabled != 0 {
		t.Fatalf("editor budget 投影异常：amount=%v enabled=%d", budgetAmount, budgetEnabled)
	}
	if n := countTableRows(t, env,
		`SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND updated_by_device_id = 'ed3' AND action = ? AND entity_sync_id IN ('tx-editor', 'b-editor')`,
		l1, ActionUpsert); n != 2 {
		t.Fatalf("editor 写入的 change_log 行数=%d，期望 2", n)
	}
	if n := countTableRows(t, env, `SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND updated_by_device_id = 'ed3'`, l2); n != 0 {
		t.Fatalf("editor 在 l2 被拒却留下 change_log 行：%d", n)
	}
	for _, op := range editorAcceptedOps {
		if !receiptExists(t, env, "ed3", op) {
			t.Fatalf("editor 成功写入应有回执：op=%s", op)
		}
	}
	for _, op := range editorRejectedOps {
		if receiptExists(t, env, "ed3", op) {
			t.Fatalf("editor 在 l2 被拒不应产生回执：op=%s", op)
		}
	}

	// editor 删除共享账本的 transaction/budget 同样成功。
	editorDeleteResp := pushAsUser(t, env, "u3", "ed3",
		ledgerChange(ext1, "transaction", "tx-editor", ActionDelete, ts.Add(2*time.Second), map[string]any{}, "op-editor-tx-delete"),
		ledgerChange(ext1, "budget", "b-editor", ActionDelete, ts.Add(2*time.Second), map[string]any{}, "op-editor-budget-delete"),
	)
	if editorDeleteResp.Accepted != 2 || editorDeleteResp.Rejected != 0 {
		t.Fatalf("editor 删除应成功：accepted=%d rejected=%d results=%+v",
			editorDeleteResp.Accepted, editorDeleteResp.Rejected, editorDeleteResp.Results)
	}
	if got := queryJoinedLines(t, env, `SELECT sync_id FROM read_tx_projection WHERE ledger_id = ? ORDER BY sync_id`, l1); got != "tx-seed" {
		t.Fatalf("editor 删除后 transaction 投影=%q，期望仅 tx-seed", got)
	}
	if got := queryJoinedLines(t, env, `SELECT sync_id FROM read_budget_projection WHERE ledger_id = ? ORDER BY sync_id`, l1); got != "b-seed" {
		t.Fatalf("editor 删除后 budget 投影=%q，期望仅 b-seed", got)
	}
	if n := countTableRows(t, env,
		`SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND updated_by_device_id = 'ed3' AND action = ? AND entity_sync_id IN ('tx-editor', 'b-editor')`,
		l1, ActionDelete); n != 2 {
		t.Fatalf("editor 删除的 change_log 行数=%d，期望 2", n)
	}
	assertLedgerStateUnchanged(t, env, l2, l2Baseline)
	l1AfterEditor := captureSharedLedgerState(t, env, l1)
	globalAfterEditor := captureSharedLedgerGlobalState(t, env)

	// editor/viewer 写 ledger 与 ledger_snapshot 仍返回既有 ledger_owner_required。
	editorLedgerResp := pushAsUser(t, env, "u3", "ed3",
		ledgerChange(ext1, "ledger", ext1, ActionUpsert, ts.Add(3*time.Second), map[string]any{
			"ledgerName": "Editor Rename", "currency": "EUR", "monthStartDay": 10,
		}, "op-editor-ledger"),
		ledgerChange(ext1, "ledger_snapshot", "ledger_snapshot_restore", ActionUpsert, ts.Add(3*time.Second), map[string]any{"content": "{}"}, "op-editor-snapshot"),
	)
	assertRejectedItems(t, editorLedgerResp, []string{ReasonLedgerOwnerRequired, ReasonLedgerOwnerRequired})
	assertGlobalStateUnchanged(t, env, globalAfterEditor)
	assertLedgerStateUnchanged(t, env, l1, l1AfterEditor)

	viewerLedgerResp := pushAsUser(t, env, "u2", "vd2",
		ledgerChange(ext1, "ledger", ext1, ActionUpsert, ts.Add(3*time.Second), map[string]any{
			"ledgerName": "Viewer Rename", "currency": "GBP", "monthStartDay": 20,
		}, "op-viewer-ledger"),
		ledgerChange(ext1, "ledger_snapshot", "ledger_snapshot_restore", ActionUpsert, ts.Add(3*time.Second), map[string]any{"content": "{}"}, "op-viewer-snapshot"),
	)
	assertRejectedItems(t, viewerLedgerResp, []string{ReasonLedgerOwnerRequired, ReasonLedgerOwnerRequired})
	assertGlobalStateUnchanged(t, env, globalAfterEditor)
	assertLedgerStateUnchanged(t, env, l1, l1AfterEditor)

	// owner 写 ledger 与 ledger_snapshot 成功，并更新账本元信息。
	ownerLedgerResp := pushAsUser(t, env, "u1", "d1",
		ledgerChange(ext1, "ledger", ext1, ActionUpsert, ts.Add(4*time.Second), map[string]any{
			"ledgerName": "Owner Book", "currency": "USD", "monthStartDay": 15,
		}, ""),
		ledgerChange(ext1, "ledger_snapshot", "ledger_snapshot_restore", ActionUpsert, ts.Add(4*time.Second), map[string]any{"content": "{\"transactions\":[]}"}, ""),
	)
	if ownerLedgerResp.Accepted != 2 || ownerLedgerResp.Rejected != 0 {
		t.Fatalf("owner 写 ledger/snapshot 应成功：accepted=%d rejected=%d results=%+v",
			ownerLedgerResp.Accepted, ownerLedgerResp.Rejected, ownerLedgerResp.Results)
	}
	var ledgerName, ledgerCurrency string
	var ledgerMonthStart int
	if err := env.store.DB().QueryRowContext(ctx,
		`SELECT COALESCE(name, ''), COALESCE(currency, ''), month_start_day FROM ledgers WHERE id = ?`, l1).
		Scan(&ledgerName, &ledgerCurrency, &ledgerMonthStart); err != nil {
		t.Fatalf("读账本元信息：%v", err)
	}
	if ledgerName != "Owner Book" || ledgerCurrency != "USD" || ledgerMonthStart != 15 {
		t.Fatalf("owner ledger 写入未生效：name=%q currency=%q month_start_day=%d",
			ledgerName, ledgerCurrency, ledgerMonthStart)
	}
	if n := countTableRows(t, env,
		`SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND user_id = 'u1' AND updated_by_device_id = 'd1' AND action = ? AND entity_type = 'ledger' AND entity_sync_id = ?`,
		l1, ActionUpsert, ext1); n != 1 {
		t.Fatalf("owner ledger change_log 行数=%d，期望 1", n)
	}
	if n := countTableRows(t, env,
		`SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND user_id = 'u1' AND updated_by_device_id = 'd1' AND action = ? AND entity_type = 'ledger_snapshot'`,
		l1, ActionUpsert); n != 1 {
		t.Fatalf("owner ledger_snapshot change_log 行数=%d，期望 1", n)
	}
	l1AfterOwner := captureSharedLedgerState(t, env, l1)
	globalAfterOwner := captureSharedLedgerGlobalState(t, env)

	// viewer 自有 user-global 实体照常写入；同批的共享账本写入仍被逐项拒绝。
	viewerMixedRejected := []string{"op-viewer-mixed-tx", "op-viewer-mixed-budget"}
	viewerMixedAccepted := []string{"op-viewer-account", "op-viewer-category", "op-viewer-tag", "op-viewer-rate"}
	mixedResp := pushAsUser(t, env, "u2", "vd2",
		ledgerChange(ext1, "transaction", "tx-viewer-mixed", ActionUpsert, ts.Add(5*time.Second), txPayload(999, "viewer mixed", ts), viewerMixedRejected[0]),
		ledgerChange(ext1, "budget", "b-seed", ActionDelete, ts.Add(5*time.Second), map[string]any{}, viewerMixedRejected[1]),
		ledgerChange(ext1, "account", "acc-viewer", ActionUpsert, ts.Add(5*time.Second), map[string]any{
			"name": "Viewer Cash", "type": "cash", "currency": "CNY",
		}, viewerMixedAccepted[0]),
		ledgerChange(ext1, "category", "cat-viewer", ActionUpsert, ts.Add(5*time.Second), map[string]any{
			"name": "Viewer Category", "kind": "expense",
		}, viewerMixedAccepted[1]),
		ledgerChange(ext1, "tag", "tag-viewer", ActionUpsert, ts.Add(5*time.Second), map[string]any{
			"name": "Viewer Tag", "color": "#FF0000",
		}, viewerMixedAccepted[2]),
		ledgerChange(ext1, "exchange_rate_override", "rate-viewer", ActionUpsert, ts.Add(5*time.Second), map[string]any{
			"baseCurrency": "USD", "quoteCurrency": "CNY", "rate": "7.2", "updatedAt": ts.Format(time.RFC3339),
		}, viewerMixedAccepted[3]),
	)
	if mixedResp.Accepted != 4 || mixedResp.Rejected != 2 || mixedResp.ConflictCount != 0 {
		t.Fatalf("混合批量结果异常：accepted=%d rejected=%d conflicts=%d results=%+v",
			mixedResp.Accepted, mixedResp.Rejected, mixedResp.ConflictCount, mixedResp.Results)
	}
	for i := 0; i < 2; i++ {
		r := mixedResp.Results[i]
		if r.Status != "rejected" || r.Reason != ReasonViewerWriteForbidden || r.ChangeID != nil || r.Winner != nil {
			t.Fatalf("混合批量 viewer 项 results[%d]=%+v，期望 viewer_write_forbidden", i, r)
		}
	}
	for i := 2; i < 6; i++ {
		r := mixedResp.Results[i]
		if r.Status != "accepted" || r.ChangeID == nil || r.Reason != "" {
			t.Fatalf("混合批量 user-global 项 results[%d]=%+v，期望 accepted", i, r)
		}
	}
	if len(mixedResp.TouchedLedgers) != 0 {
		t.Fatalf("viewer 被拒项不应触碰账本广播：%+v", mixedResp.TouchedLedgers)
	}
	if !mixedResp.TouchedUserGlobal || len(mixedResp.SharedEvents) != 3 ||
		strings.Join(mixedResp.SharedResourceTypes, ",") != "account,category,tag" {
		t.Fatalf("user-global 广播状态异常：user=%v types=%v events=%+v",
			mixedResp.TouchedUserGlobal, mixedResp.SharedResourceTypes, mixedResp.SharedEvents)
	}
	assertLedgerStateUnchanged(t, env, l1, l1AfterOwner)
	for _, tc := range []struct{ table, syncID string }{
		{"user_account_projection", "acc-viewer"},
		{"user_category_projection", "cat-viewer"},
		{"user_tag_projection", "tag-viewer"},
		{"user_exchange_rate_projection", "rate-viewer"},
	} {
		if n := countTableRows(t, env,
			`SELECT COUNT(*) FROM `+tc.table+` WHERE user_id = 'u2' AND sync_id = ?`, tc.syncID); n != 1 {
			t.Fatalf("viewer 自有 %s 投影行数=%d，期望 1", tc.table, n)
		}
	}
	afterMixed := captureSharedLedgerGlobalState(t, env)
	if afterMixed.changeCount != globalAfterOwner.changeCount+4 ||
		afterMixed.maxSeq != globalAfterOwner.maxSeq+4 ||
		afterMixed.seqValue != globalAfterOwner.seqValue+4 ||
		afterMixed.receiptCount != globalAfterOwner.receiptCount+4 {
		t.Fatalf("user-global 成功项未按预期推进序号/回执：before=%+v after=%+v", globalAfterOwner, afterMixed)
	}
	if n := countTableRows(t, env, `SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND user_id = 'u2'`, l1); n != 0 {
		t.Fatalf("viewer 不应在共享账本 change_log 留行：%d", n)
	}
	for _, op := range viewerMixedRejected {
		if receiptExists(t, env, "vd2", op) {
			t.Fatalf("viewer 被拒项不应产生回执：op=%s", op)
		}
	}
	for _, op := range viewerMixedAccepted {
		if !receiptExists(t, env, "vd2", op) {
			t.Fatalf("viewer 自有 user-global 写入应有回执：op=%s", op)
		}
	}
}
