package sync

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// newMutableClockEnv 构造可使用可变 fake clock 的测试环境（默认 newTestEnv 的时钟不可推进）。
func newMutableClockEnv(t *testing.T) (*testEnv, *time.Time) {
	t.Helper()
	env := newTestEnv(t)
	now := env.now
	clock := &now
	eng, err := New(env.store, WithClock(func() time.Time { return *clock }))
	if err != nil {
		t.Fatalf("new engine with mutable clock: %v", err)
	}
	env.engine = eng
	return env, clock
}

func seedUserAndDevice(t *testing.T, env *testEnv, userID, email, deviceID string, at time.Time) {
	t.Helper()
	// 直接在 store 上执行单条语句（测试种子，无需业务校验）。
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
		VALUES (?, ?, 'x', 0, 1, ?)`, userID, email, store.FormatTime(at)); err != nil {
		t.Fatalf("seed user %s: %v", userID, err)
	}
	if deviceID != "" {
		if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO devices(id,user_id,name,platform,last_seen_at,created_at)
			VALUES (?, ?, ?, 'app', ?, ?)`, deviceID, userID, deviceID, store.FormatTime(at), store.FormatTime(at)); err != nil {
			t.Fatalf("seed device %s: %v", deviceID, err)
		}
	}
}

func seedLedgerMember(t *testing.T, env *testEnv, ledgerID, userID, role string, at time.Time) {
	t.Helper()
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
		VALUES (?, ?, ?, ?)`, ledgerID, userID, role, store.FormatTime(at)); err != nil {
		t.Fatalf("seed ledger member %s/%s: %v", ledgerID, userID, err)
	}
}

func seedLedgerChange(t *testing.T, env *testEnv, ledgerID, externalID string, at time.Time) int64 {
	t.Helper()
	owner := "u1"
	c := &store.Change{
		Scope: ScopeLedger, ScopeKey: ledgerID, LedgerID: &ledgerID, UserID: owner,
		EntityType: "ledger", EntitySyncID: externalID, Action: ActionUpsert,
		Payload: []byte(`{"ledgerName":"Book"}`), UpdatedAt: at,
		UpdatedByUserID: &owner,
	}
	return appendTestChange(t, env, c)
}

func pushUserChange(t *testing.T, env *testEnv, userID, deviceID, entityType, syncID string, payload map[string]any, at time.Time) {
	t.Helper()
	resp, err := env.engine.Push(env.ctx, userID, PushRequest{
		DeviceID: deviceID,
		Changes: []PushChange{{
			EntityType: entityType, EntitySyncID: syncID, Action: ActionUpsert,
			Payload: payload, UpdatedAt: at,
		}},
	})
	if err != nil {
		t.Fatalf("push %s/%s: %v", userID, syncID, err)
	}
	if resp.Accepted != 1 {
		t.Fatalf("push %s/%s accepted=%d rejected=%d: %+v", userID, syncID, resp.Accepted, resp.Rejected, resp)
	}
}

func fullContent(t *testing.T, resp *FullResponse) string {
	t.Helper()
	if resp == nil || resp.Snapshot == nil {
		t.Fatalf("missing snapshot: %+v", resp)
	}
	content, ok := resp.Snapshot.Payload["content"].(string)
	if !ok {
		t.Fatalf("snapshot payload content is not string: %#v", resp.Snapshot.Payload)
	}
	return content
}

func fullSectionNames(t *testing.T, resp *FullResponse, section string) []string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(fullContent(t, resp)), &doc); err != nil {
		t.Fatalf("decode full content: %v", err)
	}
	items, _ := doc[section].([]any)
	out := make([]string, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		name, _ := item["name"].(string)
		out = append(out, name)
	}
	return out
}

func containsString(list []string, want string) bool {
	return slices.Contains(list, want)
}

func TestFullSnapshotCacheOwnerUserScopeSharedEditor(t *testing.T) {
	env, clock := newMutableClockEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	seedUserAndDevice(t, env, "u2", "u2@example.com", "u2-dev", env.now)
	seedLedgerMember(t, env, "l1", "u2", "editor", env.now)
	seedLedgerChange(t, env, "l1", "ext-l1", env.now)

	// owner u1 的 user-global 投影：账户/分类/标签。
	pushUserChange(t, env, "u1", "d1", "account", "acc-1",
		map[string]any{"name": "现金", "type": "cash", "currency": "CNY", "initialBalance": 100}, env.now.Add(1*time.Second))
	pushUserChange(t, env, "u1", "d1", "category", "cat-1",
		map[string]any{"name": "餐饮", "kind": "expense", "level": 1, "sortOrder": 1}, env.now.Add(2*time.Second))
	pushUserChange(t, env, "u1", "d1", "tag", "tag-1",
		map[string]any{"name": "午餐", "color": "#FF0000"}, env.now.Add(3*time.Second))

	// editor u2 首次 Full：缓存未命中并构建 snapshot。
	u2Full1, err := env.engine.Full(env.ctx, "u2", "ext-l1")
	if err != nil {
		t.Fatalf("u2 full1: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Full1, "accounts"), "现金") ||
		!containsString(fullSectionNames(t, u2Full1, "categories"), "餐饮") ||
		!containsString(fullSectionNames(t, u2Full1, "tags"), "午餐") {
		t.Fatalf("u2 full1 content missing owner globals: %s", fullContent(t, u2Full1))
	}
	// latest_cursor 只含调用者自己的 user-scope 与可见账本 ledger-scope（上游 full.py:29-30），
	// owner u1 的 user-scope 变更不进入 editor u2 的 latest_cursor，但会进入缓存版本。
	if u2Full1.LatestCursor != 1 {
		t.Fatalf("u2 full1 latest_cursor = %d want 1 (ledger seq only)", u2Full1.LatestCursor)
	}

	// owner u1 依次改账户/分类/标签名（全部是 user-scope，不推进 ledger change_id）。
	*clock = clock.Add(10 * time.Second)
	pushUserChange(t, env, "u1", "d1", "account", "acc-1",
		map[string]any{"name": "新现金"}, env.now.Add(4*time.Second))
	u2Full2, err := env.engine.Full(env.ctx, "u2", "ext-l1")
	if err != nil {
		t.Fatalf("u2 full2: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Full2, "accounts"), "新现金") {
		t.Fatalf("editor did not see owner account rename: %s", fullContent(t, u2Full2))
	}
	if u2Full2.Snapshot.ChangeID != u2Full1.Snapshot.ChangeID {
		t.Fatalf("owner user-scope change must not advance snapshot change_id: got %d want %d",
			u2Full2.Snapshot.ChangeID, u2Full1.Snapshot.ChangeID)
	}

	*clock = clock.Add(10 * time.Second)
	pushUserChange(t, env, "u1", "d1", "category", "cat-1",
		map[string]any{"name": "新餐饮"}, env.now.Add(5*time.Second))
	u2Full3, err := env.engine.Full(env.ctx, "u2", "ext-l1")
	if err != nil {
		t.Fatalf("u2 full3: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Full3, "categories"), "新餐饮") {
		t.Fatalf("editor did not see owner category rename: %s", fullContent(t, u2Full3))
	}

	*clock = clock.Add(10 * time.Second)
	pushUserChange(t, env, "u1", "d1", "tag", "tag-1",
		map[string]any{"name": "新午餐"}, env.now.Add(6*time.Second))
	u2Full4, err := env.engine.Full(env.ctx, "u2", "ext-l1")
	if err != nil {
		t.Fatalf("u2 full4: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Full4, "tags"), "新午餐") {
		t.Fatalf("editor did not see owner tag rename: %s", fullContent(t, u2Full4))
	}
	if len(env.engine.snapshotCache.entries) != 1 {
		t.Fatalf("shared ledger cache entries = %d want 1", len(env.engine.snapshotCache.entries))
	}
	contentBeforeU2Change := fullContent(t, u2Full4)

	// editor u2 自己的 user-scope 变化只推进 u2 的 latest_cursor，不改变 owner 账本快照内容。
	*clock = clock.Add(10 * time.Second)
	pushUserChange(t, env, "u2", "u2-dev", "account", "u2-acc",
		map[string]any{"name": "u2私有账户", "type": "cash", "currency": "CNY"}, env.now.Add(7*time.Second))
	u2Full5, err := env.engine.Full(env.ctx, "u2", "ext-l1")
	if err != nil {
		t.Fatalf("u2 full5: %v", err)
	}
	if u2Full5.LatestCursor <= u2Full4.LatestCursor {
		t.Fatalf("u2 own user-scope change must advance latest_cursor: %d -> %d",
			u2Full4.LatestCursor, u2Full5.LatestCursor)
	}
	if fullContent(t, u2Full5) != contentBeforeU2Change {
		t.Fatalf("u2 own user-scope change contaminated owner ledger content:\n got=%s\nwant=%s",
			fullContent(t, u2Full5), contentBeforeU2Change)
	}
	if containsString(fullSectionNames(t, u2Full5, "accounts"), "u2私有账户") {
		t.Fatalf("u2 private account leaked into owner snapshot: %s", fullContent(t, u2Full5))
	}

	// owner u1 自己调用同样看到最新 owner globals。
	u1Full, err := env.engine.Full(env.ctx, "u1", "ext-l1")
	if err != nil {
		t.Fatalf("u1 full: %v", err)
	}
	if !containsString(fullSectionNames(t, u1Full, "accounts"), "新现金") ||
		!containsString(fullSectionNames(t, u1Full, "categories"), "新餐饮") ||
		!containsString(fullSectionNames(t, u1Full, "tags"), "新午餐") {
		t.Fatalf("owner full missing owner globals: %s", fullContent(t, u1Full))
	}
}

func TestFullSnapshotCacheRestoreClearsOwnerWideCache(t *testing.T) {
	env, clock := newMutableClockEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-l1")
	seedLedger(t, env, "l2", "u1", "ext-l2")
	seedUserAndDevice(t, env, "u2", "u2@example.com", "u2-dev", env.now)
	seedLedgerMember(t, env, "l2", "u2", "editor", env.now)
	seedLedgerChange(t, env, "l1", "ext-l1", env.now)
	seedLedgerChange(t, env, "l2", "ext-l2", env.now)
	pushUserChange(t, env, "u1", "d1", "account", "acc-1",
		map[string]any{"name": "旧账户", "type": "cash", "currency": "CNY"}, env.now.Add(1*time.Second))
	pushUserChange(t, env, "u1", "d1", "category", "cat-1",
		map[string]any{"name": "旧分类", "kind": "expense", "level": 1}, env.now.Add(2*time.Second))
	pushUserChange(t, env, "u1", "d1", "tag", "tag-1",
		map[string]any{"name": "旧标签", "color": "#111111"}, env.now.Add(3*time.Second))

	// 预热 l1 与 l2 两份缓存。
	if _, err := env.engine.Full(env.ctx, "u1", "ext-l1"); err != nil {
		t.Fatalf("u1 full l1: %v", err)
	}
	u2Before, err := env.engine.Full(env.ctx, "u2", "ext-l2")
	if err != nil {
		t.Fatalf("u2 full l2 before restore: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Before, "accounts"), "旧账户") {
		t.Fatalf("u2 l2 before restore missing old account: %s", fullContent(t, u2Before))
	}
	if len(env.engine.snapshotCache.entries) != 2 {
		t.Fatalf("cache entries before restore = %d want 2", len(env.engine.snapshotCache.entries))
	}

	// 模拟 restore l1 提交：重建 owner user-global 投影（只 upsert，不改 ledger 2 / 不推进
	// user-scope cursor），追加 l1 restore 事件，然后按回调 coarse 失效。
	*clock = clock.Add(10 * time.Second)
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE user_account_projection SET name='恢复账户' WHERE user_id='u1' AND sync_id='acc-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE user_category_projection SET name='恢复分类' WHERE user_id='u1' AND sync_id='cat-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE user_tag_projection SET name='恢复标签' WHERE user_id='u1' AND sync_id='tag-1'`); err != nil {
		t.Fatal(err)
	}
	l1 := "l1"
	u1 := "u1"
	restore := &store.Change{
		Scope: ScopeLedger, ScopeKey: "l1", LedgerID: &l1, UserID: u1,
		EntityType: "ledger_snapshot", EntitySyncID: "ledger_snapshot_restore",
		Action: ActionUpsert, Payload: []byte(`{"content":"{}"}`), UpdatedAt: *clock,
		UpdatedByUserID: &u1,
	}
	appendTestChange(t, env, restore)
	// restore 成功后回调传入 l1，但必须同时清掉 owner 其他账本 l2 的缓存。
	env.engine.InvalidateLedgerSnapshots("l1")
	if n := env.engine.snapshotCache.len(); n != 0 {
		t.Fatalf("restore invalidation must clear whole owner-wide cache, len=%d", n)
	}
	u2After, err := env.engine.Full(env.ctx, "u2", "ext-l2")
	if err != nil {
		t.Fatalf("u2 full l2 after restore: %v", err)
	}
	if !containsString(fullSectionNames(t, u2After, "accounts"), "恢复账户") ||
		!containsString(fullSectionNames(t, u2After, "categories"), "恢复分类") ||
		!containsString(fullSectionNames(t, u2After, "tags"), "恢复标签") {
		t.Fatalf("shared editor l2 cache stale after restore l1: %s", fullContent(t, u2After))
	}
	if u2After.Snapshot.UpdatedAt != formatTimestamp(*clock) {
		t.Fatalf("rebuilt snapshot updated_at = %s want %s", u2After.Snapshot.UpdatedAt, formatTimestamp(*clock))
	}

	// 新 Engine（无进程内缓存）看到最新投影，作为缓存命中/重建的对照。
	fresh, err := New(env.store, WithClock(func() time.Time { return *clock }))
	if err != nil {
		t.Fatal(err)
	}
	u2Fresh, err := fresh.Full(env.ctx, "u2", "ext-l2")
	if err != nil {
		t.Fatalf("fresh engine full: %v", err)
	}
	if !containsString(fullSectionNames(t, u2Fresh, "accounts"), "恢复账户") ||
		!containsString(fullSectionNames(t, u2Fresh, "categories"), "恢复分类") ||
		!containsString(fullSectionNames(t, u2Fresh, "tags"), "恢复标签") {
		t.Fatalf("fresh engine full mismatch: %s", fullContent(t, u2Fresh))
	}
}
