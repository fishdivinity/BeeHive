package sync

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

func pushAccountChange(t *testing.T, env *testEnv, syncID string, payload map[string]any, at time.Time) {
	t.Helper()
	resp, err := env.engine.Push(env.ctx, "u1", PushRequest{
		DeviceID: "d1",
		Changes: []PushChange{{
			EntityType: "account", EntitySyncID: syncID, Action: ActionUpsert,
			Payload: payload, UpdatedAt: at,
		}},
	})
	if err != nil {
		t.Fatalf("push account %s: %v", syncID, err)
	}
	if resp.Accepted != 1 || resp.Rejected != 0 {
		t.Fatalf("push account %s accepted=%d rejected=%d", syncID, resp.Accepted, resp.Rejected)
	}
}

func accountExclusionRow(t *testing.T, env *testEnv, syncID string) (exclude int, name string) {
	t.Helper()
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx,
			`SELECT exclude_from_total, name FROM user_account_projection WHERE user_id = 'u1' AND sync_id = ?`,
			syncID).Scan(&exclude, &name)
	}); err != nil {
		t.Fatalf("query account %s: %v", syncID, err)
	}
	return exclude, name
}

func fullAccountsBySyncID(t *testing.T, env *testEnv, userID string) map[string]map[string]any {
	t.Helper()
	resp, err := env.engine.Full(env.ctx, userID, "ext-exclude")
	if err != nil {
		t.Fatalf("full %s: %v", userID, err)
	}
	var doc struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(fullContent(t, resp)), &doc); err != nil {
		t.Fatalf("decode full content: %v", err)
	}
	out := make(map[string]map[string]any, len(doc.Accounts))
	for _, account := range doc.Accounts {
		id, _ := account["syncId"].(string)
		out[id] = account
	}
	return out
}

func TestSyncPushAccountExcludeFromTotalMerge(t *testing.T) {
	env := newTestEnv(t)
	base := env.now

	pushAccountChange(t, env, "acc-ex", map[string]any{
		"syncId": "acc-ex", "name": "个税", "type": "cash", "currency": "CNY", "excludeFromTotal": true,
	}, base)
	if exclude, _ := accountExclusionRow(t, env, "acc-ex"); exclude != 1 {
		t.Fatalf("initial exclude_from_total = %d, want 1", exclude)
	}

	// Old client partial update omits excludeFromTotal: keep true.
	pushAccountChange(t, env, "acc-ex", map[string]any{"syncId": "acc-ex", "name": "个税改名"}, base.Add(time.Second))
	exclude, name := accountExclusionRow(t, env, "acc-ex")
	if exclude != 1 || name != "个税改名" {
		t.Fatalf("partial update = exclude:%d name:%q, want 1 / 个税改名", exclude, name)
	}

	// Explicit false overrides.
	pushAccountChange(t, env, "acc-ex", map[string]any{"syncId": "acc-ex", "excludeFromTotal": false}, base.Add(2*time.Second))
	if exclude, _ := accountExclusionRow(t, env, "acc-ex"); exclude != 0 {
		t.Fatalf("explicit false exclude_from_total = %d, want 0", exclude)
	}

	// New account omitting the key defaults to false.
	pushAccountChange(t, env, "acc-default", map[string]any{
		"syncId": "acc-default", "name": "现金", "type": "cash", "currency": "CNY",
	}, base.Add(3*time.Second))
	if exclude, _ := accountExclusionRow(t, env, "acc-default"); exclude != 0 {
		t.Fatalf("new account exclude_from_total = %d, want 0", exclude)
	}

	// Pull passes new types and the flag through unchanged.
	pushAccountChange(t, env, "acc-deposit", map[string]any{
		"syncId": "acc-deposit", "name": "三年定存", "type": "deposit", "currency": "CNY",
		"initialBalance": 50000.0, "excludeFromTotal": true,
	}, base.Add(4*time.Second))
	pull, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	var pulled map[string]any
	for _, change := range pull.Changes {
		if change.EntityType == "account" && change.EntitySyncID == "acc-deposit" {
			pulled = change.Payload
		}
	}
	if pulled == nil {
		t.Fatal("pull missing acc-deposit change")
	}
	if pulled["type"] != "deposit" || pulled["excludeFromTotal"] != true {
		t.Fatalf("pulled payload = %v, want type=deposit excludeFromTotal=true", pulled)
	}
}

func TestFullSnapshotMasksNonOwnerInitialBalanceWithoutPoisoningCache(t *testing.T) {
	env := newTestEnv(t)
	seedLedger(t, env, "l1", "u1", "ext-exclude")
	seedUserAndDevice(t, env, "u2", "u2@example.com", "u2-dev", env.now)
	seedLedgerMember(t, env, "l1", "u2", "editor", env.now)
	seedLedgerChange(t, env, "l1", "ext-exclude", env.now)

	pushUserChange(t, env, "u1", "d1", "account", "acc-secret", map[string]any{
		"syncId": "acc-secret", "name": "私房存款", "type": "deposit", "currency": "CNY",
		"initialBalance": 123456.0, "hidden": false, "excludeFromTotal": true,
	}, env.now.Add(time.Second))
	pushUserChange(t, env, "u1", "d1", "account", "acc-shared", map[string]any{
		"syncId": "acc-shared", "name": "家用卡", "type": "bank_card", "currency": "CNY",
		"initialBalance": 8888.0,
	}, env.now.Add(2*time.Second))

	assertOwner := func(accounts map[string]map[string]any) {
		t.Helper()
		secret := accounts["acc-secret"]
		if secret == nil || secret["initialBalance"] != 123456.0 {
			t.Fatalf("owner acc-secret = %v, want initialBalance=123456", secret)
		}
		shared := accounts["acc-shared"]
		if shared == nil || shared["initialBalance"] != 8888.0 {
			t.Fatalf("owner acc-shared = %v, want initialBalance=8888", shared)
		}
	}
	assertEditor := func(accounts map[string]map[string]any) {
		t.Helper()
		secret := accounts["acc-secret"]
		if secret == nil || secret["initialBalance"] != 0.0 {
			t.Fatalf("editor acc-secret = %v, want masked initialBalance=0", secret)
		}
		if secret["hidden"] != false || secret["excludeFromTotal"] != true {
			t.Fatalf("editor acc-secret flags changed: %v", secret)
		}
		shared := accounts["acc-shared"]
		if shared == nil || shared["initialBalance"] != 0.0 {
			t.Fatalf("editor acc-shared = %v, want masked initialBalance=0", shared)
		}
		if _, present := shared["excludeFromTotal"]; !present {
			t.Fatalf("editor acc-shared missing excludeFromTotal key: %v", shared)
		}
		if shared["excludeFromTotal"] != false || shared["hidden"] != false {
			t.Fatalf("editor acc-shared flags wrong: %v", shared)
		}
	}

	// Order 1: cold cache, editor first, then owner hits the same cache entry.
	assertEditor(fullAccountsBySyncID(t, env, "u2"))
	assertOwner(fullAccountsBySyncID(t, env, "u1"))

	// Order 2: clear cache; owner first, editor second, owner third.
	env.engine.snapshotCache.clear()
	assertOwner(fullAccountsBySyncID(t, env, "u1"))
	assertEditor(fullAccountsBySyncID(t, env, "u2"))
	assertOwner(fullAccountsBySyncID(t, env, "u1"))

	// The cached raw content must still carry the owner's initial balances.
	accounts := fullAccountsBySyncID(t, env, "u1")
	if accounts["acc-secret"]["excludeFromTotal"] != true {
		t.Fatalf("owner full lost excludeFromTotal: %v", accounts["acc-secret"])
	}
}
