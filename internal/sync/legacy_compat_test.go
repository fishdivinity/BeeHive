package sync

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

func TestWireEventSeparatedFromProjectionMaterialization(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now.Add(-time.Minute).Format(time.RFC3339)
	first := env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert",
		UpdatedAt: env.now.Add(-10 * time.Second),
		Payload: map[string]any{
			"syncId": "tx1", "type": "expense", "amount": 10.0, "happenedAt": ts,
			"note": "full", "accountId": "acc1", "accountName": "Acct",
			"attachments": []any{}, "excludeFromStats": true,
		},
	})
	if first.Accepted != 1 {
		t.Fatalf("first push = %+v", first)
	}
	// 局部 upsert：wire 仅保留客户端原始键 + 交易身份注入；投影必须 merge 旧字段。
	partial := PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert",
		UpdatedAt: env.now.Add(-9 * time.Second),
		Payload:   map[string]any{"amount": 20.0},
	}
	second := env.push("d1", partial)
	if second.Accepted != 1 {
		t.Fatalf("partial push = %+v", second)
	}
	var raw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log WHERE seq = 2`).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatal(err)
	}
	if _, leaked := wire["note"]; leaked {
		t.Fatalf("wire event leaked old projection field note: %s", raw)
	}
	if _, leaked := wire["accountId"]; leaked {
		t.Fatalf("wire event leaked old projection field accountId: %s", raw)
	}
	if _, leaked := wire["syncId"]; leaked {
		t.Fatalf("wire event must not inject syncId: %s", raw)
	}
	if wire["amount"].(float64) != 20 || wire["updatedByUserId"] != "u1" || wire["createdByUserId"] != "u1" {
		t.Fatalf("wire event must keep original + identity injection only: %s", raw)
	}
	// pull 同样只吐 wire event。
	pull, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(pull.Changes) != 1 {
		t.Fatalf("pull change = %+v", pull.Changes)
	}
	if amount, ok := pull.Changes[0].Payload["amount"].(json.Number); !ok || amount.String() != "20.0" {
		t.Fatalf("pull amount numeric type = %#v, want json.Number 20.0", pull.Changes[0].Payload["amount"])
	}
	if _, leaked := pull.Changes[0].Payload["note"]; leaked {
		t.Fatalf("pull leaked merged field: %+v", pull.Changes[0].Payload)
	}
	// 投影物化得到合并后的完整状态。
	var note, accountID, attachments string
	var amount float64
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `
			SELECT amount, COALESCE(note, ''), COALESCE(account_sync_id, ''), COALESCE(attachments_json, '')
			FROM read_tx_projection WHERE ledger_id = (SELECT id FROM ledgers WHERE external_id='L1')
			AND sync_id = 'tx1'`).Scan(&amount, &note, &accountID, &attachments)
	}); err != nil {
		t.Fatal(err)
	}
	if amount != 20 || note != "full" || accountID != "acc1" || attachments != "[]" {
		t.Fatalf("projection after partial = amount=%v note=%q account=%q attachments=%q", amount, note, accountID, attachments)
	}
	// 同事件重放（无 operation_id 的 LWW 相等）：accepted 且不开新行、投影一致。
	replay := env.push("d1", partial)
	if replay.Accepted != 1 || replay.Rejected != 0 {
		t.Fatalf("same event replay = %+v", replay)
	}
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		var amount2 float64
		var note2 string
		if err := tx.QueryRowContext(env.ctx, `SELECT amount, note FROM read_tx_projection WHERE sync_id='tx1'`).Scan(&amount2, &note2); err != nil {
			return err
		}
		if amount2 != 20 || note2 != "full" {
			t.Fatalf("projection changed on replay: %v %q", amount2, note2)
		}
		var count int
		if err := tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log`).Scan(&count); err != nil {
			return err
		}
		if count != 2 {
			t.Fatalf("replay wrote %d changes", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// changed_fields：wire 事件必须完整展开，winner 也要是完整物化态。
	changedPush := PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert",
		ChangedFields: []string{"amount"}, Payload: map[string]any{"amount": 30.0},
		UpdatedAt: env.now.Add(-8 * time.Second),
	}
	changedResp := env.push("d1", changedPush)
	if changedResp.Accepted != 1 || len(changedResp.Results) != 1 || changedResp.Results[0].Winner == nil {
		t.Fatalf("changed_fields push = %+v", changedResp)
	}
	winner := changedResp.Results[0].Winner.Payload
	if winner["amount"].(float64) != 30 || winner["note"] != "full" || winner["accountId"] != "acc1" {
		t.Fatalf("winner incomplete: %+v", winner)
	}
	var changedRaw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log WHERE seq = 3`).Scan(&changedRaw)
	}); err != nil {
		t.Fatal(err)
	}
	var expanded map[string]any
	_ = json.Unmarshal([]byte(changedRaw), &expanded)
	if expanded["amount"].(float64) != 30 || expanded["note"] != "full" || expanded["accountId"] != "acc1" {
		t.Fatalf("changed_fields wire event must be expanded: %s", changedRaw)
	}

	// 三态原样保留：空串/null/空数组进 wire，不被折叠。
	tri := PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert",
		UpdatedAt: env.now.Add(-7 * time.Second),
		Payload:   map[string]any{"note": nil, "accountId": "", "attachments": []any{}},
	}
	env.push("d1", tri)
	var triRaw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log WHERE seq = 4`).Scan(&triRaw)
	}); err != nil {
		t.Fatal(err)
	}
	var triWire map[string]json.RawMessage
	if err := json.Unmarshal([]byte(triRaw), &triWire); err != nil {
		t.Fatal(err)
	}
	if string(triWire["note"]) != "null" || string(triWire["accountId"]) != `""` || string(triWire["attachments"]) != "[]" {
		t.Fatalf("tri-state wire altered: %s", triRaw)
	}
	if _, has := triWire["syncId"]; has {
		t.Fatalf("tri-state wire got injected syncId: %s", triRaw)
	}
	var projNote sql.NullString
	var projAccount string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT note, account_sync_id FROM read_tx_projection WHERE sync_id='tx1'`).Scan(&projNote, &projAccount)
	}); err != nil {
		t.Fatal(err)
	}
	if projNote.Valid || projAccount != "" {
		t.Fatalf("tri-state projection = note valid=%v %q account=%q", projNote.Valid, projNote.String, projAccount)
	}

	// delete 不 merge：wire 只保留客户端 delete payload + 交易身份注入。
	env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "delete",
		UpdatedAt: env.now.Add(-6 * time.Second), Payload: map[string]any{"note": "deleted"},
	})
	var delRaw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT payload FROM change_log WHERE seq = 5`).Scan(&delRaw)
	}); err != nil {
		t.Fatal(err)
	}
	var delWire map[string]any
	_ = json.Unmarshal([]byte(delRaw), &delWire)
	if delWire["note"] != "deleted" {
		t.Fatalf("delete payload lost: %s", delRaw)
	}
	for _, leaked := range []string{"amount", "accountId", "attachments", "syncId"} {
		if _, has := delWire[leaked]; has {
			t.Fatalf("delete merged leaked field %s: %s", leaked, delRaw)
		}
	}
	var rowCount int
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM read_tx_projection WHERE sync_id='tx1'`).Scan(&rowCount)
	}); err != nil {
		t.Fatal(err)
	}
	if rowCount != 0 {
		t.Fatalf("delete left projection rows: %d", rowCount)
	}
}

func TestCategoryLegacyCompatibilityStrict(t *testing.T) {
	env := newTestEnv(t)
	at := env.now.Add(-30 * time.Second)
	pushCat := func(syncID string, payload map[string]any) *PushResponse {
		at = at.Add(time.Second)
		if payload == nil {
			payload = map[string]any{}
		}
		if _, ok := payload["syncId"]; !ok {
			payload["syncId"] = syncID
		}
		return env.push("d1", PushChange{
			EntityType: "category", EntitySyncID: syncID, Action: "upsert",
			Payload: payload, UpdatedAt: at,
		})
	}
	catRow := func(syncID string) (parentID sql.NullString, parentName sql.NullString, level sql.NullInt64) {
		t.Helper()
		if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(env.ctx, `
				SELECT parent_sync_id, parent_name, level FROM user_category_projection
				WHERE user_id = 'u1' AND sync_id = ?`, syncID).Scan(&parentID, &parentName, &level)
		}); err != nil {
			t.Fatalf("read category %s: %v", syncID, err)
		}
		return
	}
	pushCat("c-food", map[string]any{"name": "Food", "kind": "expense", "level": 1})
	pushCat("c-uniq", map[string]any{"name": "Uniq", "kind": "expense", "level": 1})
	pushCat("c-dup1", map[string]any{"name": "Dup", "kind": "expense", "level": 1})
	pushCat("c-dup2", map[string]any{"name": "Dup", "kind": "expense", "level": 1})
	pushCat("c-inc", map[string]any{"name": "IncomeOnly", "kind": "income", "level": 1})
	pushCat("child1", map[string]any{
		"name": "Child", "kind": "expense", "level": 2,
		"parentSyncId": "c-food", "parentName": "Food",
	})

	// 父节点改名（旧客户端按名兼容要能命中改名后的唯一 root）。
	pushCat("c-food", map[string]any{"name": "FoodNew", "kind": "expense", "level": 1})
	if id, name, _ := catRow("child1"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("rename cascade child = %q %q", id.String, name.String)
	}

	// 显式 parentSyncId="" 但合并后仍继承可唯一解析的 parentName：新校验以
	// parentName 解析父级并规范化（issue #126 后 L2 必须有合法父级）。
	pushCat("child1", map[string]any{"name": "Child", "kind": "expense", "level": 2, "parentSyncId": ""})
	if id, name, _ := catRow("child1"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("explicit empty parentSyncId falls back to inherited parentName: id=%v name=%q", id, name.String)
	}

	// 旧客户端不带 parentSyncId、带 parentName：唯一命中改名后的 root。
	pushCat("child1", map[string]any{"name": "Child", "kind": "expense", "level": 2, "parentName": "FoodNew"})
	if id, name, _ := catRow("child1"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("legacy parentName resolution = %q %q", id.String, name.String)
	}

	// 空白 parentName 但合并后 level!=1：保留旧 ID。
	pushCat("child1", map[string]any{"level": 2, "parentName": ""})
	if id, _, _ := catRow("child1"); id.String != "c-food" {
		t.Fatalf("level!=1 blank parentName must preserve old id, got %q", id.String)
	}
	// 空白 parentName 且合并后 level==1：升根。
	pushCat("child1", map[string]any{"level": 1, "parentName": " "})
	if id, _, _ := catRow("child1"); !id.Valid || id.String != "" {
		t.Fatalf("level==1 blank parentName must promote root, got %v", id)
	}
	// 恢复为 c-food 子节点，测试 null parentName 保留旧 ID。
	pushCat("child1", map[string]any{"level": 2, "parentSyncId": "c-food"})
	if id, name, _ := catRow("child1"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("restore child1 = %q %q", id.String, name.String)
	}
	pushCat("child1", map[string]any{"parentName": nil})
	if id, name, _ := catRow("child1"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("null parentName must preserve old id/name: %q %q", id.String, name.String)
	}

	// 重名 root：旧客户端兼容不猜，保留旧 ID。
	pushCat("child1", map[string]any{"parentName": "Dup"})
	if id, _, _ := catRow("child1"); id.String != "c-food" {
		t.Fatalf("ambiguous parentName must preserve old id, got %q", id.String)
	}
	// 不同 kind 不命中：income root 存在不影响 expense 解析。
	pushCat("child1", map[string]any{"parentName": "IncomeOnly"})
	if id, _, _ := catRow("child1"); id.String != "c-food" {
		t.Fatalf("different kind must preserve old id, got %q", id.String)
	}
	// 显式非空 parentSyncId 仍按 ID 回填当前名字（即使 payload 带陈旧 parentName）。
	pushCat("child1", map[string]any{"parentSyncId": "c-uniq", "parentName": "Stale"})
	if id, name, _ := catRow("child1"); id.String != "c-uniq" || name.String != "Uniq" {
		t.Fatalf("explicit parentSyncId backfill = %q %q", id.String, name.String)
	}

	// 新行唯一父名：resolve 并回填；不唯一/不同kind/无匹配 -> NULL。
	pushCat("child-new", map[string]any{"name": "NewChild", "kind": "expense", "level": 2, "parentName": "Uniq"})
	if id, name, _ := catRow("child-new"); id.String != "c-uniq" || name.String != "Uniq" {
		t.Fatalf("new row unique parentName = %q %q", id.String, name.String)
	}
	pushCat("child-dup", map[string]any{"name": "DupChild", "kind": "expense", "level": 2, "parentName": "Dup"})
	if id, _, _ := catRow("child-dup"); id.Valid {
		t.Fatalf("new row ambiguous parentName should be NULL, got %q", id.String)
	}
	// 新行（无 merge 可继承）L2 无合法父级：按 #126 拒绝 invalid_category_parent，不落行。
	expectNoCat := func(syncID string, payload map[string]any) {
		t.Helper()
		res := pushCat(syncID, payload)
		if res.Accepted != 0 || res.Rejected != 1 || res.Results[0].Reason != ReasonInvalidCategoryParent {
			t.Fatalf("%s = %+v want rejected invalid_category_parent", syncID, res)
		}
		var count int
		if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM user_category_projection WHERE user_id='u1' AND sync_id=?`, syncID).Scan(&count)
		}); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rejected but projection row written", syncID)
		}
	}
	expectNoCat("child-miss", map[string]any{"name": "MissChild", "kind": "expense", "level": 2, "parentName": "NoSuch"})
	expectNoCat("child-kind", map[string]any{"name": "KindChild", "kind": "expense", "level": 2, "parentName": "IncomeOnly"})
	// 新行显式空 parentSyncId + 无匹配 parentName：父级缺失，拒绝。
	expectNoCat("child-empty", map[string]any{
		"name": "EmptyChild", "kind": "expense", "level": 2,
		"parentSyncId": "", "parentName": "StaleName",
	})
	// 新行只带 parentSyncId（无 parentName）也能按 ID 回填名字。
	pushCat("child-id", map[string]any{"name": "IdChild", "kind": "expense", "level": 2, "parentSyncId": "c-food"})
	if id, name, _ := catRow("child-id"); id.String != "c-food" || name.String != "FoodNew" {
		t.Fatalf("new row explicit id backfill = %q %q", id.String, name.String)
	}
}
