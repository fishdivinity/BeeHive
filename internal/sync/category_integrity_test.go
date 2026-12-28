package sync

import (
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type categoryPusher struct {
	env *testEnv
	seq int
}

func newCategoryPusher(env *testEnv) *categoryPusher {
	return &categoryPusher{env: env}
}

func (p *categoryPusher) pushAction(syncID, action string, payload map[string]any, opID *string) *PushResponse {
	p.seq++
	body := cloneMap(payload)
	if body == nil {
		body = map[string]any{}
	}
	if _, ok := body["syncId"]; !ok {
		body["syncId"] = syncID
	}
	// 单调递增且不超过 now+5s clamp，避免同秒同设备被当成 legacy 幂等回放。
	updatedAt := p.env.now.Add(-time.Hour + time.Duration(p.seq)*time.Second)
	return p.env.push("d1", PushChange{
		EntityType: "category", EntitySyncID: syncID, Action: action,
		Payload: body, UpdatedAt: updatedAt, OperationID: opID,
	})
}

func (p *categoryPusher) push(syncID string, payload map[string]any) *PushResponse {
	return p.pushAction(syncID, "upsert", payload, nil)
}

func (p *categoryPusher) pushOp(syncID string, payload map[string]any, opID string) *PushResponse {
	return p.pushAction(syncID, "upsert", payload, &opID)
}

type categoryRow struct {
	name, kind, parentID, parentName, icon sql.NullString
	level                                  sql.NullInt64
}

func queryCategoryRow(t *testing.T, env *testEnv, syncID string) (categoryRow, bool) {
	t.Helper()
	var row categoryRow
	err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `
			SELECT name, kind, level, parent_sync_id, parent_name, icon
			FROM user_category_projection WHERE user_id = 'u1' AND sync_id = ?`, syncID).
			Scan(&row.name, &row.kind, &row.level, &row.parentID, &row.parentName, &row.icon)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return row, false
	}
	if err != nil {
		t.Fatalf("read category %s: %v", syncID, err)
	}
	return row, true
}

func countCategoryChanges(t *testing.T, env *testEnv, syncID string) int {
	t.Helper()
	var n int
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `
			SELECT COUNT(*) FROM change_log
			WHERE scope = 'user' AND entity_type = 'category' AND entity_sync_id = ?`, syncID).Scan(&n)
	}); err != nil {
		t.Fatalf("count changes %s: %v", syncID, err)
	}
	return n
}

func lastCategoryChangePayload(t *testing.T, env *testEnv, syncID string) map[string]any {
	t.Helper()
	var raw string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `
			SELECT payload FROM change_log
			WHERE scope = 'user' AND entity_type = 'category' AND entity_sync_id = ?
			ORDER BY seq DESC LIMIT 1`, syncID).Scan(&raw)
	}); err != nil {
		t.Fatalf("last change payload %s: %v", syncID, err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode payload %s: %v (%s)", syncID, err, raw)
	}
	return out
}

func assertCategoryRejected(t *testing.T, resp *PushResponse, reason string) {
	t.Helper()
	if resp.Accepted != 0 || resp.Rejected != 1 || len(resp.Results) != 1 {
		t.Fatalf("reject counts = %+v want rejected=1", resp)
	}
	item := resp.Results[0]
	if item.Status != "rejected" || item.Reason != reason || item.ChangeID != nil || item.Winner != nil {
		t.Fatalf("reject result = %+v want status=rejected reason=%s", item, reason)
	}
	if resp.ConflictCount != 0 || len(resp.ConflictSamples) != 0 {
		t.Fatalf("invalid category must be rejected, not conflict: %+v", resp)
	}
}

func assertParentCleared(t *testing.T, row categoryRow) {
	t.Helper()
	if row.parentID.Valid && row.parentID.String != "" {
		t.Fatalf("parent_sync_id = %q want empty/null", row.parentID.String)
	}
	if row.parentName.Valid && row.parentName.String != "" {
		t.Fatalf("parent_name = %q want empty/null", row.parentName.String)
	}
}

func TestCategoryPushRejectsInvalidPayloads(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)

	if resp := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 1}); resp.Accepted != 1 {
		t.Fatalf("seed cat_food: %+v", resp)
	}
	if resp := p.push("cat_income", map[string]any{"name": "收入父级", "kind": "income", "level": 1}); resp.Accepted != 1 {
		t.Fatalf("seed cat_income: %+v", resp)
	}
	if resp := p.push("cat_child", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food"}); resp.Accepted != 1 {
		t.Fatalf("seed cat_child: %+v", resp)
	}

	cases := []struct {
		syncID  string
		payload map[string]any
		reason  string
	}{
		{"cat_empty", map[string]any{"name": "", "kind": "expense", "level": 1}, ReasonInvalidCategoryName},
		{"cat_blank", map[string]any{"name": "   ", "kind": "expense", "level": 1}, ReasonInvalidCategoryName},
		{"cat_noname", map[string]any{"kind": "expense", "level": 1}, ReasonInvalidCategoryName},
		{"cat_badkind", map[string]any{"name": "坏类型", "kind": "bogus", "level": 1}, ReasonInvalidCategoryKind},
		{"cat_lvl3", map[string]any{"name": "三级", "kind": "expense", "level": 3}, ReasonInvalidCategoryLevel},
		{"cat_lvlbool", map[string]any{"name": "布尔", "kind": "expense", "level": true}, ReasonInvalidCategoryLevel},
		{"cat_lvlstr", map[string]any{"name": "字串", "kind": "expense", "level": "abc"}, ReasonInvalidCategoryLevel},
		{"cat_l1_parent", map[string]any{"name": "一级带父", "kind": "expense", "level": 1, "parentSyncId": "cat_food"}, ReasonInvalidCategoryParent},
		{"cat_l1_name", map[string]any{"name": "一级带名", "kind": "expense", "level": 1, "parentName": "餐饮"}, ReasonInvalidCategoryParent},
		{"cat_orphan", map[string]any{"name": "外卖", "kind": "expense", "level": 2}, ReasonInvalidCategoryParent},
		{"cat_unknown", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "missing"}, ReasonInvalidCategoryParent},
		{"cat_wrongkind", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_income"}, ReasonInvalidCategoryParent},
		{"cat_nested", map[string]any{"name": "夜宵", "kind": "expense", "level": 2, "parentSyncId": "cat_child"}, ReasonInvalidCategoryParent},
	}
	for _, tc := range cases {
		before := countCategoryChanges(t, env, tc.syncID)
		resp := p.push(tc.syncID, tc.payload)
		assertCategoryRejected(t, resp, tc.reason)
		if got := countCategoryChanges(t, env, tc.syncID); got != before {
			t.Fatalf("%s rejected but wrote %d change_log rows", tc.syncID, got-before)
		}
		if _, ok := queryCategoryRow(t, env, tc.syncID); ok {
			t.Fatalf("%s rejected but projection row exists", tc.syncID)
		}
	}
	// 已有 root 把自己当父级：没有子分类也要被拒，理由 invalid_category_parent。
	before := countCategoryChanges(t, env, "cat_income")
	self := p.push("cat_income", map[string]any{"name": "收入父级", "kind": "income", "level": 2, "parentSyncId": "cat_income"})
	assertCategoryRejected(t, self, ReasonInvalidCategoryParent)
	if got := countCategoryChanges(t, env, "cat_income"); got != before {
		t.Fatalf("self-parent reject wrote change_log: %d -> %d", before, got)
	}
	if row, ok := queryCategoryRow(t, env, "cat_income"); !ok || row.level.Int64 != 1 || row.kind.String != "income" || row.parentID.String != "" {
		t.Fatalf("cat_income polluted after self-parent reject: %+v ok=%v", row, ok)
	}
	// 自指更新被拒后原 root 行未被污染。
	row, ok := queryCategoryRow(t, env, "cat_food")
	if !ok || row.level.Int64 != 1 || row.parentID.String != "" || row.kind.String != "expense" {
		t.Fatalf("cat_food polluted after rejected self-parent update: %+v ok=%v", row, ok)
	}
}

func TestCategoryPushChildrenGuard(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)
	if resp := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 1}); resp.Accepted != 1 {
		t.Fatalf("seed food: %+v", resp)
	}
	if resp := p.push("cat_other", map[string]any{"name": "生活", "kind": "expense", "level": 1}); resp.Accepted != 1 {
		t.Fatalf("seed other: %+v", resp)
	}
	if resp := p.push("cat_delivery", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food"}); resp.Accepted != 1 {
		t.Fatalf("seed child: %+v", resp)
	}

	before := countCategoryChanges(t, env, "cat_food")
	demote := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 2, "parentSyncId": "cat_other"})
	assertCategoryRejected(t, demote, ReasonInvalidCategoryParent)
	retype := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "income", "level": 1})
	assertCategoryRejected(t, retype, ReasonInvalidCategoryParent)
	if got := countCategoryChanges(t, env, "cat_food"); got != before {
		t.Fatalf("children-guard rejects wrote change_log: %d -> %d", before, got)
	}
	row, ok := queryCategoryRow(t, env, "cat_food")
	if !ok || row.kind.String != "expense" || row.level.Int64 != 1 {
		t.Fatalf("parent mutated after rejected demote/retype: %+v ok=%v", row, ok)
	}
}

func TestCategoryPushValidHierarchyCanonicalizes(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)
	if resp := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 1}); resp.Accepted != 1 {
		t.Fatalf("seed food: %+v", resp)
	}
	resp := p.push("cat_delivery", map[string]any{
		"name": "外卖", "kind": "expense", "level": 2,
		"parentSyncId": "cat_food", "parentName": "写错的父级名",
	})
	if resp.Accepted != 1 {
		t.Fatalf("valid child rejected: %+v", resp)
	}
	row, ok := queryCategoryRow(t, env, "cat_delivery")
	if !ok || row.parentID.String != "cat_food" || row.parentName.String != "餐饮" || row.level.Int64 != 2 {
		t.Fatalf("child projection = %+v ok=%v", row, ok)
	}
	wire := lastCategoryChangePayload(t, env, "cat_delivery")
	if wire["parentSyncId"] != "cat_food" || wire["parentName"] != "餐饮" {
		t.Fatalf("child wire payload not canonicalized: %v", wire)
	}

	// 只带 parentName：唯一命中一级分类并回填稳定 ID 与真实名称。
	byName := p.push("cat_coffee", map[string]any{
		"name": "咖啡", "kind": "expense", "level": 2, "parentName": "餐饮",
	})
	if byName.Accepted != 1 {
		t.Fatalf("valid by-name child rejected: %+v", byName)
	}
	row, _ = queryCategoryRow(t, env, "cat_coffee")
	if row.parentID.String != "cat_food" || row.parentName.String != "餐饮" {
		t.Fatalf("by-name child projection = %+v", row)
	}

	// 局部更新只带 name：merge 继承 kind/level/parent，不能被误拒或丢父/图标。
	partial := p.push("cat_delivery", map[string]any{"name": "外卖2"})
	if partial.Accepted != 1 {
		t.Fatalf("partial child update rejected: %+v", partial)
	}
	row, _ = queryCategoryRow(t, env, "cat_delivery")
	if row.name.String != "外卖2" || row.level.Int64 != 2 || row.parentID.String != "cat_food" || row.parentName.String != "餐饮" {
		t.Fatalf("partial child update = %+v", row)
	}
	wire = lastCategoryChangePayload(t, env, "cat_delivery")
	if _, has := wire["icon"]; has {
		t.Fatalf("partial update without icon must not add icon key to wire: %v", wire)
	}

	// 同名一级分类歧义：不猜也不拒绝，保留 parentName 且不写 parentSyncId。
	if r := p.push("cat_dup1", map[string]any{"name": "同名", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("seed dup1: %+v", r)
	}
	if r := p.push("cat_dup2", map[string]any{"name": "同名", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("seed dup2: %+v", r)
	}
	ambiguous := p.push("cat_amb", map[string]any{
		"name": "歧义子类", "kind": "expense", "level": 2, "parentName": "同名",
	})
	if ambiguous.Accepted != 1 {
		t.Fatalf("ambiguous parentName must be accepted without guessing: %+v", ambiguous)
	}
	row, ok = queryCategoryRow(t, env, "cat_amb")
	if !ok || row.parentID.Valid && row.parentID.String != "" || row.parentName.String != "同名" {
		t.Fatalf("ambiguous child row = %+v ok=%v", row, ok)
	}
}

func TestCategoryPushRootCleanupAndPromotion(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)
	if r := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("seed food: %+v", r)
	}
	if r := p.push("cat_other", map[string]any{"name": "生活", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("seed other: %+v", r)
	}
	if r := p.push("cat_child", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food"}); r.Accepted != 1 {
		t.Fatalf("seed child: %+v", r)
	}

	// L2 → L1：不带父字段也必须清空旧父（merge 根级清理 + 校验 L1 无父）。
	if r := p.push("cat_child", map[string]any{"name": "外卖", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("promote child rejected: %+v", r)
	}
	row, _ := queryCategoryRow(t, env, "cat_child")
	if row.level.Int64 != 1 {
		t.Fatalf("promoted level = %d", row.level.Int64)
	}
	assertParentCleared(t, row)

	// 已存在的 root 带陈旧父字段也按 merge 后 level==1 清空，不应拒绝旧客户端脏负载。
	if r := p.push("cat_food", map[string]any{
		"name": "餐饮", "kind": "expense", "level": 1,
		"parentSyncId": "cat_other", "parentName": "陈旧父名",
	}); r.Accepted != 1 {
		t.Fatalf("root with stale parent fields should normalize to root: %+v", r)
	}
	row, _ = queryCategoryRow(t, env, "cat_food")
	if row.level.Int64 != 1 {
		t.Fatalf("root level = %d", row.level.Int64)
	}
	assertParentCleared(t, row)

	// 回头把 root 作为子节点时，L2 仍必须解析到合法 root（防止把旧值当清空后永远无边）。
	if r := p.push("cat_child", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food"}); r.Accepted != 1 {
		t.Fatalf("reparent rejected: %+v", r)
	}
	// 显式 parentSyncId="" + 继承旧 parentName：新校验按 parentName 唯一解析回父（上游 #126 语义）。
	if r := p.push("cat_child", map[string]any{"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": ""}); r.Accepted != 1 {
		t.Fatalf("explicit empty parent with inherited parentName rejected: %+v", r)
	}
	row, _ = queryCategoryRow(t, env, "cat_child")
	if row.parentID.String != "cat_food" || row.parentName.String != "餐饮" {
		t.Fatalf("explicit empty parent should resolve inherited parentName: %+v", row)
	}
}

func TestCategoryPushReplayAndDeleteConflictWinOverValidation(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)
	if r := p.push("cat_food", map[string]any{"name": "餐饮", "kind": "expense", "level": 1}); r.Accepted != 1 {
		t.Fatalf("seed food: %+v", r)
	}
	first := p.pushOp("cat_delivery", map[string]any{
		"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food",
	}, "op-create-child-1")
	if first.Accepted != 1 || first.Results[0].Status != "accepted" || first.Results[0].ChangeID == nil {
		t.Fatalf("first child create = %+v", first)
	}
	firstChangeID := *first.Results[0].ChangeID

	// 父分类删掉；原 operation_id 重放必须命中幂等回执，不被非法分类校验拦截。
	if r := p.pushAction("cat_food", "delete", map[string]any{}, nil); r.Accepted != 1 {
		t.Fatalf("delete parent: %+v", r)
	}
	replay := p.pushOp("cat_delivery", map[string]any{
		"name": "外卖", "kind": "expense", "level": 2, "parentSyncId": "cat_food",
	}, "op-create-child-1")
	if replay.Accepted != 1 || replay.Rejected != 0 || len(replay.Results) != 1 ||
		replay.Results[0].Status != "accepted" || replay.Results[0].ChangeID == nil ||
		*replay.Results[0].ChangeID != firstChangeID {
		t.Fatalf("operation replay = %+v want accepted change_id=%d", replay, firstChangeID)
	}

	// 已删分类的局部更新（无 name）：必须先走 entity_deleted 冲突并带 winner，
	// 不能被提前判成 invalid_category_name。
	before := countCategoryChanges(t, env, "cat_food")
	late := p.push("cat_food", map[string]any{"icon": "restaurant"})
	if late.Accepted != 0 || late.Rejected != 1 || late.ConflictCount != 1 || len(late.ConflictSamples) != 1 ||
		late.ConflictSamples[0].Reason != ReasonEntityDeleted {
		t.Fatalf("deleted category update = %+v", late)
	}
	item := late.Results[0]
	if item.Status != "conflict" || item.Reason != ReasonEntityDeleted || item.Winner == nil {
		t.Fatalf("deleted category result = %+v", item)
	}
	if got := countCategoryChanges(t, env, "cat_food"); got != before {
		t.Fatalf("conflict must not write change_log: %d -> %d", before, got)
	}
}

func TestCategoryApplySideSkipsInvalidAndMaterialIcon(t *testing.T) {
	env := newTestEnv(t)
	apply := func(syncID string, payload map[string]any) error {
		return env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
			handler := userUpsertDispatch["category"]
			return handler(env.ctx, tx, env.engine, nil, "u1", 1, syncID, payload, env.now)
		})
	}
	if err := apply("bad_apply", map[string]any{"syncId": "bad_apply", "name": "", "kind": "expense", "level": 1}); err != nil {
		t.Fatalf("apply invalid: %v", err)
	}
	if _, ok := queryCategoryRow(t, env, "bad_apply"); ok {
		t.Fatal("apply-side invalid category polluted projection")
	}

	if err := apply("apply_med", map[string]any{
		"syncId": "apply_med", "name": "医疗", "kind": "expense", "level": 1,
		"iconType": "material", "icon": nil,
	}); err != nil {
		t.Fatalf("apply material: %v", err)
	}
	row, ok := queryCategoryRow(t, env, "apply_med")
	if !ok || row.icon.String != "medical_services" {
		t.Fatalf("apply material icon = %+v ok=%v", row, ok)
	}

	if err := apply("apply_custom", map[string]any{
		"syncId": "apply_custom", "name": "医院", "kind": "expense", "level": 1,
		"iconType": "custom", "icon": nil,
	}); err != nil {
		t.Fatalf("apply custom: %v", err)
	}
	row, _ = queryCategoryRow(t, env, "apply_custom")
	if row.icon.Valid {
		t.Fatalf("apply custom icon must stay NULL, got %q", row.icon.String)
	}
	if err := apply("apply_comm", map[string]any{
		"syncId": "apply_comm", "name": "医院社区", "kind": "expense", "level": 1,
		"iconType": "community", "icon": nil,
	}); err != nil {
		t.Fatalf("apply community: %v", err)
	}
	row, _ = queryCategoryRow(t, env, "apply_comm")
	if row.icon.Valid {
		t.Fatalf("apply community icon must stay NULL, got %q", row.icon.String)
	}
}

func TestCategoryPushMaterialIconBackfill(t *testing.T) {
	env := newTestEnv(t)
	p := newCategoryPusher(env)

	// 1) 新分类 Material 空 icon → 事件与投影都补默认图标。
	if r := p.push("cat_med", map[string]any{
		"name": "医疗", "kind": "expense", "level": 1, "iconType": "material", "icon": nil,
	}); r.Accepted != 1 {
		t.Fatalf("push material category: %+v", r)
	}
	wire := lastCategoryChangePayload(t, env, "cat_med")
	if wire["icon"] != "medical_services" {
		t.Fatalf("push wire icon = %v want medical_services", wire["icon"])
	}
	row, _ := queryCategoryRow(t, env, "cat_med")
	if row.icon.String != "medical_services" {
		t.Fatalf("push projection icon = %q", row.icon.String)
	}

	// 2) 显式图标后做不带 icon 的局部更新：保留显式图标，事件里不补 icon 键。
	if r := p.push("cat_med", map[string]any{"name": "医疗", "kind": "expense", "level": 1, "icon": "local_hospital"}); r.Accepted != 1 {
		t.Fatalf("push explicit icon: %+v", r)
	}
	if r := p.push("cat_med", map[string]any{"name": "医疗健康"}); r.Accepted != 1 {
		t.Fatalf("partial update: %+v", r)
	}
	row, _ = queryCategoryRow(t, env, "cat_med")
	if row.icon.String != "local_hospital" {
		t.Fatalf("partial update overwrote explicit icon: %q", row.icon.String)
	}
	wire = lastCategoryChangePayload(t, env, "cat_med")
	if _, has := wire["icon"]; has {
		t.Fatalf("partial update wire should not contain icon: %v", wire)
	}

	// 3) custom / community 空 icon 不被 Material 默认值覆盖。
	for _, tc := range []struct {
		syncID, name, iconType string
	}{
		{"cat_custom", "医疗自定义", "custom"},
		{"cat_comm", "医院社区", "community"},
	} {
		payload := map[string]any{
			"name": tc.name, "kind": "expense", "level": 1, "iconType": tc.iconType, "icon": nil,
		}
		if tc.iconType == "custom" {
			payload["iconCloudFileId"] = "cf-1"
		}
		if r := p.push(tc.syncID, payload); r.Accepted != 1 {
			t.Fatalf("push %s: %+v", tc.iconType, r)
		}
		row, _ := queryCategoryRow(t, env, tc.syncID)
		if row.icon.Valid {
			t.Fatalf("%s icon must stay NULL, got %q", tc.iconType, row.icon.String)
		}
		wire := lastCategoryChangePayload(t, env, tc.syncID)
		if wire["icon"] != nil {
			t.Fatalf("%s wire icon = %v want nil", tc.iconType, wire["icon"])
		}
	}

	// 4) Material 空白 icon 按名称回退，未知名称落 circle。
	if r := p.push("cat_blank_icon", map[string]any{
		"name": "未知分类", "kind": "expense", "level": 1, "iconType": "material", "icon": "   ",
	}); r.Accepted != 1 {
		t.Fatalf("push blank icon: %+v", r)
	}
	row, _ = queryCategoryRow(t, env, "cat_blank_icon")
	if row.icon.String != "circle" {
		t.Fatalf("blank icon default = %q want circle", row.icon.String)
	}
	wire = lastCategoryChangePayload(t, env, "cat_blank_icon")
	if wire["icon"] != "circle" {
		t.Fatalf("blank icon wire = %v want circle", wire["icon"])
	}
}
