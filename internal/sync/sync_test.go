package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/store"
)

type testEnv struct {
	t      *testing.T
	ctx    context.Context
	store  *store.Store
	engine *Engine
	now    time.Time
	root   string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	path := t.TempDir() + "/sync.db"
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u1','u1@example.com','x',0,1,?)`, store.FormatTime(now)); err != nil {
			return err
		}
		for _, d := range []string{"d1", "d2", "zzz"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id,user_id,name,platform,last_seen_at,created_at)
				VALUES (?, 'u1', ?, 'app', ?, ?)`, d, d, store.FormatTime(now), store.FormatTime(now)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed identity: %v", err)
	}
	clockNow := now
	root := t.TempDir()
	eng, err := New(st, WithClock(func() time.Time { return clockNow }), WithAttachmentStorageRoot(root))
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return &testEnv{t: t, ctx: ctx, store: st, engine: eng, now: now, root: root}
}

func (env *testEnv) push(device string, changes ...PushChange) *PushResponse {
	env.t.Helper()
	resp, err := env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: device, Changes: changes, ReturnResults: true})
	if err != nil {
		env.t.Fatalf("push failed: %v", err)
	}
	if resp.Accepted+resp.Rejected != len(changes) {
		env.t.Fatalf("count equation broken: accepted=%d rejected=%d len=%d",
			resp.Accepted, resp.Rejected, len(changes))
	}
	if resp.ConflictCount > resp.Rejected {
		env.t.Fatalf("conflict_count=%d > rejected=%d", resp.ConflictCount, resp.Rejected)
	}
	if len(resp.ConflictSamples) > MaxConflictSamples {
		env.t.Fatalf("too many conflict samples: %d", len(resp.ConflictSamples))
	}
	return resp
}

func txChange(ledger, syncID, action, deviceUpdatedAt string, payload map[string]any) PushChange {
	tm, err := time.Parse(time.RFC3339, deviceUpdatedAt)
	if err != nil {
		panic(err)
	}
	return PushChange{
		LedgerID: new(ledger), EntityType: "transaction", EntitySyncID: syncID,
		Action: action, Payload: payload, UpdatedAt: tm,
	}
}

func TestDispatchValidationMatchesGeneratedSpecs(t *testing.T) {
	if err := ValidateDispatch(); err != nil {
		t.Fatalf("ValidateDispatch: %v", err)
	}
	lu := keysOfUpsert(ledgerUpsertDispatch)
	ld := keysOfDelete(ledgerDeleteDispatch)
	uu := keysOfUpsert(userUpsertDispatch)
	ud := keysOfDelete(userDeleteDispatch)
	if err := validateDispatchKeys(contract.MergeSpecs, lu, ld, uu, ud); err != nil {
		t.Fatalf("valid dispatch rejected: %v", err)
	}
	missing := keysOfUpsert(ledgerUpsertDispatch)
	delete(missing, "transaction")
	if err := validateDispatchKeys(contract.MergeSpecs, missing, ld, uu, ud); err == nil {
		t.Fatal("missing dispatch key must fail validation")
	}
	extra := keysOfUpsert(ledgerUpsertDispatch)
	extra["ghost"] = true
	if err := validateDispatchKeys(contract.MergeSpecs, extra, ld, uu, ud); err == nil {
		t.Fatal("extra dispatch key must fail validation")
	}
}

func TestClampAndLWWPureReasons(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if got := ClampIncoming(now.Add(time.Hour), now); !got.Equal(now.Add(5 * time.Second)) {
		t.Fatalf("clamp = %v", got)
	}
	if got := ClampIncoming(now.Add(-time.Minute), now); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("past time must pass: %v", got)
	}
	base := &store.Change{Seq: 7, Action: ActionUpsert, UpdatedAt: now, UpdatedByDeviceID: new("d2")}

	cases := []struct {
		name string
		in   LWWInput
		want LWWDecision
	}{
		{"older", LWWInput{Existing: base, IncomingUpdatedAt: now.Add(-time.Second), IncomingDeviceID: "d9", Action: ActionUpsert, EntityType: "transaction"}, LWWDecision{OutcomeConflict, ReasonLWWRejectedOlderChange}},
		{"tie lower device", LWWInput{Existing: base, IncomingUpdatedAt: now, IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction"}, LWWDecision{OutcomeConflict, ReasonLWWRejectedOlderChange}},
		{"tie higher device", LWWInput{Existing: base, IncomingUpdatedAt: now, IncomingDeviceID: "d9", Action: ActionUpsert, EntityType: "transaction"}, LWWDecision{OutcomeAccept, ""}},
		{"replay", LWWInput{Existing: base, IncomingUpdatedAt: now, IncomingDeviceID: "d2", Action: ActionUpsert, EntityType: "transaction"}, LWWDecision{OutcomeReplay, ""}},
		{"op id same tuple writes", LWWInput{Existing: base, IncomingUpdatedAt: now, IncomingDeviceID: "d2", Action: ActionUpsert, EntityType: "transaction", OperationID: "op"}, LWWDecision{OutcomeAccept, ""}},
		{"entity deleted", LWWInput{Existing: &store.Change{Seq: 9, Action: ActionDelete, UpdatedAt: now}, IncomingUpdatedAt: now.Add(time.Minute), IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction"}, LWWDecision{OutcomeConflict, ReasonEntityDeleted}},
		{"restored snapshot", LWWInput{Existing: &store.Change{Seq: 9, Action: ActionDelete, UpdatedAt: now}, IncomingUpdatedAt: now.Add(time.Minute), IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction", Payload: map[string]any{"restoredSnapshot": true}, RestoreAfterChangeID: new(int64(9))}, LWWDecision{OutcomeConflict, ReasonRestoreDeletedTransaction}},
		{"restore version mismatch", LWWInput{Existing: &store.Change{Seq: 9, Action: ActionDelete, UpdatedAt: now}, IncomingUpdatedAt: now.Add(time.Minute), IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction", RestoreAfterChangeID: new(int64(8))}, LWWDecision{OutcomeConflict, ReasonRestoreVersionMismatch}},
		{"restore ok", LWWInput{Existing: &store.Change{Seq: 9, Action: ActionDelete, UpdatedAt: now}, IncomingUpdatedAt: now.Add(time.Minute), IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction", RestoreAfterChangeID: new(int64(9))}, LWWDecision{OutcomeAccept, ""}},
		{"moved", LWWInput{Existing: base, IncomingUpdatedAt: now.Add(time.Minute), IncomingDeviceID: "d1", Action: ActionUpsert, EntityType: "transaction", TransactionMoved: true}, LWWDecision{OutcomeConflict, ReasonTransactionMoved}},
	}
	for _, c := range cases {
		if got := DecideLWW(c.in); got != c.want {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
	for _, reason := range []string{
		ReasonMissingLedger, ReasonLedgerUnavailable, ReasonLedgerOwnerRequired,
		ReasonOperationIdentityMismatch, ReasonTransactionMoved, ReasonRestoreVersionMismatch,
		ReasonEntityDeleted, ReasonRestoreDeletedTransaction, ReasonLWWRejectedOlderChange,
	} {
		if reason == "" {
			t.Errorf("empty reason")
		}
	}
}

func TestPushPullFullRealPath(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx
	ts := env.now.Format(time.RFC3339)

	first := env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert", UpdatedAt: env.now,
			Payload: map[string]any{
				"type": "expense", "amount": 100.0, "happenedAt": ts,
				"note": "coffee", "accountId": "acc1", "accountName": "Cash",
				"tags": []any{"a"}, "tagIds": []any{"t1"},
				"attachments":      []any{map[string]any{"cloudFileId": "f1"}},
				"excludeFromStats": true, "currencyCode": "USD", "nativeAmount": 10.0,
			},
		},
	)
	if first.Accepted != 1 || first.ServerCursor != 1 {
		t.Fatalf("first push: %+v", first)
	}

	second := env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert", UpdatedAt: env.now.Add(time.Millisecond),
			Payload: map[string]any{"amount": 200.0},
		},
	)
	if second.Accepted != 1 {
		t.Fatalf("second push: %+v", second)
	}

	third := env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert", UpdatedAt: env.now.Add(2 * time.Millisecond),
			Payload: map[string]any{"note": nil, "tags": nil, "tagIds": []any{}, "attachments": []any{}},
		},
	)
	if third.Accepted != 1 {
		t.Fatalf("third push: %+v", third)
	}

	// 第四笔：显式空串 accountId 必须保留为空串，且改名级联先于重写。
	env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "account", EntitySyncID: "acc1", Action: "upsert", UpdatedAt: env.now,
			Payload: map[string]any{"name": "Old", "type": "cash", "currency": "CNY", "hidden": true},
		},
	)
	env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "account", EntitySyncID: "acc1", Action: "upsert", UpdatedAt: env.now.Add(time.Second),
			Payload: map[string]any{"name": "New"},
		},
	)
	env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx2", Action: "upsert", UpdatedAt: env.now.Add(time.Second),
			Payload: map[string]any{"type": "expense", "amount": 5.0, "happenedAt": ts, "accountId": "", "accountName": "New"},
		},
	)
	env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "budget", EntitySyncID: "b1", Action: "upsert", UpdatedAt: env.now.Add(time.Second),
			Payload: map[string]any{"type": "total", "amount": 500.0, "period": "monthly", "startDay": 5, "enabled": false},
		},
	)

	var (
		amount        float64
		nativeAmount  sql.NullFloat64
		note          sql.NullString
		tagsCSV       sql.NullString
		tagIDs        sql.NullString
		attachments   sql.NullString
		excludeStats  int
		excludeBudget int
		accountSyncID sql.NullString
		accountName   sql.NullString
		hidden        int
		budgetEnabled int
	)
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT amount, native_amount, note, tags_csv, tag_sync_ids_json,
			attachments_json, exclude_from_stats, exclude_from_budget, account_sync_id
			FROM read_tx_projection WHERE sync_id = 'tx1'`).Scan(
			&amount, &nativeAmount, &note, &tagsCSV, &tagIDs, &attachments, &excludeStats, &excludeBudget, &accountSyncID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT account_name FROM read_tx_projection WHERE sync_id = 'tx2'`).Scan(&accountName); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT hidden FROM user_account_projection WHERE sync_id = 'acc1'`).Scan(&hidden); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT enabled FROM read_budget_projection WHERE sync_id = 'b1'`).Scan(&budgetEnabled)
	}); err != nil {
		t.Fatalf("read projections: %v", err)
	}
	if amount != 200 || !nativeAmount.Valid || nativeAmount.Float64 != 20 {
		t.Fatalf("amount/native mismatch: %v %+v", amount, nativeAmount)
	}
	if note.Valid || tagsCSV.Valid || tagIDs.Valid {
		t.Fatalf("explicit clears failed: note=%+v tags=%+v tagIds=%+v", note, tagsCSV, tagIDs)
	}
	if !attachments.Valid || attachments.String != "[]" {
		t.Fatalf("attachments empty array must stay [] not NULL: %+v", attachments)
	}
	if excludeStats != 1 || excludeBudget != 0 {
		t.Fatalf("exclude flags lost: stats=%d budget=%d", excludeStats, excludeBudget)
	}
	if hidden != 1 {
		t.Fatalf("hidden lost after partial account update: %d", hidden)
	}
	if budgetEnabled != 0 {
		t.Fatalf("budget enabled flag lost: %d", budgetEnabled)
	}
	_ = accountSyncID
	if !accountName.Valid || accountName.String != "New" {
		t.Fatalf("rename cascade did not update tx2: %+v", accountName)
	}
	// 显式空串 accountId 的投影行必须是空串而不是 NULL。
	var emptyAccount sql.NullString
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT account_sync_id FROM read_tx_projection WHERE sync_id = 'tx2'`).Scan(&emptyAccount)
	}); err != nil {
		t.Fatal(err)
	}
	if !emptyAccount.Valid || emptyAccount.String != "" {
		t.Fatalf("accountId \"\" was normalized: %+v", emptyAccount)
	}

	pull, err := env.engine.Pull(ctx, PullRequest{UserID: "u1", Since: 0})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if pull.HasMore || len(pull.Changes) != 7 {
		t.Fatalf("pull changes=%d hasMore=%v", len(pull.Changes), pull.HasMore)
	}
	var sawSentinel bool
	for _, c := range pull.Changes {
		if c.Scope == ScopeUser && c.LedgerID != UserGlobalSentinel {
			t.Fatalf("user change ledger sentinel missing: %+v", c)
		}
		if c.Scope == ScopeUser && c.LedgerID == UserGlobalSentinel {
			sawSentinel = true
		}
		if c.Scope == ScopeLedger && c.LedgerID != "L1" {
			t.Fatalf("ledger id wrong: %+v", c)
		}
		if _, err := time.Parse(time.RFC3339, c.UpdatedAt); err != nil {
			t.Fatalf("updated_at not RFC3339: %q", c.UpdatedAt)
		}
	}
	if !sawSentinel {
		t.Fatal("expected user-global sentinel in pull")
	}

	full, err := env.engine.Full(ctx, "u1", "L1")
	if err != nil {
		t.Fatalf("full: %v", err)
	}
	if full.Snapshot == nil || full.LatestCursor != pull.ServerCursor {
		t.Fatalf("full snapshot=%v latest=%d pullCursor=%d", full.Snapshot, full.LatestCursor, pull.ServerCursor)
	}
	content, ok := full.Snapshot.Payload["content"].(string)
	if !ok {
		t.Fatalf("full payload.content must be JSON string: %#v", full.Snapshot.Payload)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(content), &snap); err != nil {
		t.Fatalf("full content invalid json: %v", err)
	}
	if int(snap["count"].(float64)) != 2 {
		t.Fatalf("snapshot count=%v", snap["count"])
	}
	items := snap["items"].([]any)
	var tx1, tx2 map[string]any
	for _, it := range items {
		m := it.(map[string]any)
		switch m["syncId"] {
		case "tx1":
			tx1 = m
		case "tx2":
			tx2 = m
		}
	}
	if tx1 == nil || tx2 == nil {
		t.Fatalf("snapshot items missing: %#v", snap["items"])
	}
	// 投影保留 "[]"（C.9），但 /sync/full 对齐 snapshot_builder.py:126-130，
	// 空 attachment 列表不输出 attachments 键。
	if _, exists := tx1["attachments"]; exists {
		t.Fatalf("full snapshot must omit empty attachments key: %#v", tx1)
	}
	if tx1["excludeFromStats"] != true || tx1["excludeFromBudget"] != false {
		t.Fatalf("full snapshot flags wrong: %#v", tx1)
	}
	accs := snap["accounts"].([]any)
	hiddenSeen := false
	for _, a := range accs {
		m := a.(map[string]any)
		if _, ok := m["hidden"]; !ok {
			t.Fatalf("account hidden key must be unconditional: %#v", m)
		}
		if m["syncId"] == "acc1" && m["hidden"] == true {
			hiddenSeen = true
		}
	}
	if !hiddenSeen {
		t.Fatalf("hidden account state missing: %#v", accs)
	}
	budgets := snap["budgets"].([]any)
	if len(budgets) != 1 || budgets[0].(map[string]any)["ledgerSyncId"] != "L1" {
		t.Fatalf("budget missing ledgerSyncId: %#v", budgets)
	}
	if budgets[0].(map[string]any)["enabled"] != false {
		t.Fatalf("budget enabled must be emitted unconditionally: %#v", budgets[0])
	}
}

// 上游 routers/sync/full.py:72 用 json.dumps(cached, ensure_ascii=False)：
// 默认分隔符 ", " / ": "、不转义非 ASCII/HTML、浮点按 Python repr。
func TestFullSnapshotContentUsesPythonJSON(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx
	ts := env.now.Format(time.RFC3339)
	env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert", UpdatedAt: env.now,
		Payload: map[string]any{"type": "expense", "amount": 12.0, "happenedAt": ts, "note": "中文<&>"},
	})
	full, err := env.engine.Full(ctx, "u1", "L1")
	if err != nil {
		t.Fatal(err)
	}
	if full.Snapshot == nil {
		t.Fatal("snapshot missing")
	}
	content, _ := full.Snapshot.Payload["content"].(string)
	for _, want := range []string{
		`"count": 1`, `"accounts": []`, `"items": [`,
		`"amount": 12.0`, `"note": "中文<&>"`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("full content missing %q: %s", want, content)
		}
	}
}

func TestLWWClockClampTieAndRejectPreservesData(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now.Add(time.Hour)
	payload1 := map[string]any{"type": "expense", "amount": 10.0, "happenedAt": env.now.Format(time.RFC3339)}
	p1 := env.push("d1", txChange("L1", "t1", "upsert", ts.Format(time.RFC3339), payload1))
	if p1.Accepted != 1 {
		t.Fatalf("d1 initial: %+v", p1)
	}
	var storedUpdated string
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT updated_at FROM change_log WHERE seq = 1`).Scan(&storedUpdated)
	}); err != nil {
		t.Fatal(err)
	}
	if storedUpdated != store.FormatTime(env.now.Add(5*time.Second)) {
		t.Fatalf("future clock not clamped: %s", storedUpdated)
	}

	payload2 := map[string]any{"type": "expense", "amount": 20.0, "happenedAt": env.now.Format(time.RFC3339)}
	p2 := env.push("zzz", txChange("L1", "t1", "upsert", ts.Format(time.RFC3339), payload2))
	if p2.Accepted != 1 {
		t.Fatalf("higher device tie must win: %+v", p2)
	}
	payload3 := map[string]any{"type": "expense", "amount": 30.0, "happenedAt": env.now.Format(time.RFC3339)}
	p3 := env.push("d1", txChange("L1", "t1", "upsert", ts.Format(time.RFC3339), payload3))
	if p3.Rejected != 1 || p3.ConflictCount != 1 || len(p3.ConflictSamples) != 1 ||
		p3.ConflictSamples[0].Reason != ReasonLWWRejectedOlderChange {
		t.Fatalf("lower device tie must be rejected/conflict: %+v", p3)
	}
	var amount float64
	var changeCount int
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `SELECT amount FROM read_tx_projection WHERE sync_id='t1'`).Scan(&amount); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log WHERE entity_sync_id='t1'`).Scan(&changeCount)
	}); err != nil {
		t.Fatal(err)
	}
	if amount != 20 || changeCount != 2 {
		t.Fatalf("rejected change altered state: amount=%v count=%d", amount, changeCount)
	}
	// 同元组重放不新增行。
	replay := env.push("zzz", txChange("L1", "t1", "upsert", ts.Format(time.RFC3339), payload2))
	if replay.Accepted != 1 || replay.Results[0].ChangeID == nil || *replay.Results[0].ChangeID != 2 {
		t.Fatalf("legacy replay wrong: %+v", replay)
	}
}

func TestEntityDeletedRestoreAndRejectedReasons(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now
	env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "upsert", UpdatedAt: ts,
		Payload: map[string]any{"type": "expense", "amount": 1.0, "happenedAt": ts.Format(time.RFC3339)},
	})
	del := env.push("d1", PushChange{LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "delete", UpdatedAt: ts.Add(time.Second), Payload: map[string]any{}})
	if del.Accepted != 1 || del.Results[0].ChangeID == nil {
		t.Fatalf("delete failed: %+v", del)
	}
	deleteSeq := *del.Results[0].ChangeID

	late := env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "upsert", UpdatedAt: ts.Add(2 * time.Second),
		Payload: map[string]any{"type": "expense", "amount": 2.0, "happenedAt": ts.Format(time.RFC3339)},
	})
	if late.ConflictCount != 1 || late.Rejected != 1 || late.ConflictSamples[0].Reason != ReasonEntityDeleted {
		t.Fatalf("entity_deleted missing: %+v", late)
	}
	restoredSnapshot := env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "upsert", UpdatedAt: ts.Add(3 * time.Second),
		Payload: map[string]any{"type": "expense", "amount": 3.0, "happenedAt": ts.Format(time.RFC3339), "restoredSnapshot": true}, RestoreAfterChangeID: new(deleteSeq),
	})
	if restoredSnapshot.ConflictSamples[0].Reason != ReasonRestoreDeletedTransaction {
		t.Fatalf("restore_deleted_transaction missing: %+v", restoredSnapshot)
	}
	wrong := env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "upsert", UpdatedAt: ts.Add(4 * time.Second),
		Payload: map[string]any{"type": "expense", "amount": 4.0, "happenedAt": ts.Format(time.RFC3339)}, RestoreAfterChangeID: new(int64(1)),
	})
	if wrong.Rejected != 1 || wrong.ConflictCount != 0 || wrong.Results[0].Reason != ReasonRestoreVersionMismatch {
		t.Fatalf("restore_version_mismatch wrong: %+v", wrong)
	}
	ok := env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx", Action: "upsert", UpdatedAt: ts.Add(5 * time.Second),
		Payload: map[string]any{"type": "expense", "amount": 5.0, "happenedAt": ts.Format(time.RFC3339)}, RestoreAfterChangeID: new(deleteSeq),
	})
	if ok.Accepted != 1 {
		t.Fatalf("explicit restore should be accepted: %+v", ok)
	}
	var deleted int
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT deleted FROM entity WHERE sync_id='tx'`).Scan(&deleted)
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf("entity should be live after restore, deleted=%d", deleted)
	}
}

func TestResultsEquationsOperationIDAndSamples(t *testing.T) {
	env := newTestEnv(t)
	payload := map[string]any{"type": "expense", "amount": 1.0, "happenedAt": env.now.Format(time.RFC3339)}
	op1 := PushChange{LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "T1", Action: "upsert", UpdatedAt: env.now, Payload: payload, OperationID: new("op1")}
	first := env.push("d1", op1)
	if first.Accepted != 1 || first.Results[0].Status != "accepted" || *first.Results[0].ChangeID != 1 {
		t.Fatalf("first op: %+v", first)
	}
	replay := env.push("d1", op1)
	if replay.Accepted != 1 || replay.Rejected != 0 || *replay.Results[0].ChangeID != 1 {
		t.Fatalf("op replay: %+v", replay)
	}
	var count int
	_ = env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log WHERE entity_sync_id='T1'`).Scan(&count)
	})
	if count != 1 {
		t.Fatalf("replay inserted duplicate change: %d", count)
	}
	mismatch := op1
	mismatch.EntitySyncID = "T2"
	mm := env.push("d1", mismatch)
	if mm.Rejected != 1 || mm.Results[0].Reason != ReasonOperationIdentityMismatch {
		t.Fatalf("identity mismatch not rejected: %+v", mm)
	}
	missing := PushChange{EntityType: "transaction", EntitySyncID: "x", Action: "upsert", UpdatedAt: env.now, Payload: payload}
	missingLedger := env.push("d1", missing)
	if missingLedger.Rejected != 1 || missingLedger.Results[0].Reason != ReasonMissingLedger {
		t.Fatalf("missing_ledger: %+v", missingLedger)
	}

	var many []PushChange
	for i := range 22 {
		many = append(many, PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "T1", Action: "upsert",
			UpdatedAt: env.now.Add(-time.Duration(i+1) * time.Second), Payload: payload,
		})
	}
	conflicts := env.push("d1", many...)
	if conflicts.Rejected != 22 || conflicts.ConflictCount != 22 || len(conflicts.ConflictSamples) != 20 {
		t.Fatalf("sample cap/count mismatch: %+v", conflicts)
	}
	for _, r := range conflicts.Results {
		if r.Status != "conflict" || r.Reason != ReasonLWWRejectedOlderChange {
			t.Fatalf("unexpected conflict result: %+v", r)
		}
	}
}

func TestUnknownAndMalformedPayloadRejectedWithoutWrites(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: "d1", Changes: []PushChange{{
		EntityType: "ghost", EntitySyncID: "x", Action: "upsert", Payload: map[string]any{}, UpdatedAt: env.now,
	}}})
	if !errors.Is(err, ErrUnknownEntity) {
		t.Fatalf("unknown entity err=%v", err)
	}
	_, err = env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: "d1", Changes: []PushChange{{
		LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "x", Action: "upsert",
		Payload: map[string]any{"syncId": 123}, UpdatedAt: env.now,
	}}})
	if !errors.Is(err, ErrMalformedPayload) {
		t.Fatalf("malformed payload err=%v", err)
	}
	_, err = env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: "bad", Changes: nil})
	if !errors.Is(err, ErrInvalidDevice) {
		t.Fatalf("invalid device err=%v", err)
	}
	var count int
	_ = env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log`).Scan(&count)
	})
	if count != 0 {
		t.Fatalf("rejected requests wrote %d changes", count)
	}
}

func TestConcurrentSameLedgerSerializesSeq(t *testing.T) {
	env := newTestEnv(t)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ch := PushChange{
				LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: fmt.Sprintf("tx-%d", i),
				Action: "upsert", UpdatedAt: env.now.Add(-time.Duration(i) * time.Second),
				Payload: map[string]any{"type": "expense", "amount": float64(i + 1), "happenedAt": env.now.Format(time.RFC3339)},
			}
			_, err := env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: "d1", Changes: []PushChange{ch}})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent push: %v", err)
		}
	}
	var count int
	var maxSeq, minSeq int64
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(env.ctx, `SELECT COUNT(*), MIN(seq), MAX(seq) FROM change_log`).Scan(&count, &minSeq, &maxSeq); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != n || minSeq != 1 || maxSeq != n {
		t.Fatalf("seq not contiguous/monotonic: count=%d min=%d max=%d", count, minSeq, maxSeq)
	}
}

func TestPullCursorDeviceRestoreAndScope(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now
	env.push("d1", txChange("L1", "tx1", "upsert", ts.Format(time.RFC3339), map[string]any{"type": "expense", "amount": 1.0, "happenedAt": ts.Format(time.RFC3339)}))
	env.push("d1", PushChange{
		LedgerID: new("L1"), EntityType: "category", EntitySyncID: "c1", Action: "upsert", UpdatedAt: ts.Add(time.Second),
		Payload: map[string]any{"name": "Food", "kind": "expense"},
	})

	// since=0 时恢复模式不排除本设备自己的变更，并写 sync_cursors（含 sentinel）。
	restore, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, DeviceID: new("d1")})
	if err != nil {
		t.Fatalf("restore pull: %v", err)
	}
	if len(restore.Changes) != 2 {
		t.Fatalf("restoring since=0 must include own changes: %+v", restore)
	}
	var cursorRows int
	if err := env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM sync_cursors WHERE user_id='u1' AND device_id='d1'`).Scan(&cursorRows)
	}); err != nil {
		t.Fatal(err)
	}
	if cursorRows != 2 {
		t.Fatalf("expected ledger + sentinel cursor rows, got %d", cursorRows)
	}
	// 增量模式排除本设备；d2 仍能看到。
	excl, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 1, DeviceID: new("d1")})
	if err != nil {
		t.Fatal(err)
	}
	if len(excl.Changes) != 0 {
		t.Fatalf("own change should be excluded incrementally: %+v", excl)
	}
	other, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 1, DeviceID: new("d2")})
	if err != nil {
		t.Fatal(err)
	}
	if len(other.Changes) != 1 || other.Changes[0].LedgerID != UserGlobalSentinel || other.Changes[0].Scope != ScopeUser {
		t.Fatalf("other device incremental: %+v", other)
	}
	// has_more 与 cursor 前进。
	page, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || len(page.Changes) != 1 || page.ServerCursor != 1 {
		t.Fatalf("page semantics: %+v", page)
	}
	if _, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, DeviceID: new("d1"), RestoreDeviceID: new("d2")}); !errors.Is(err, ErrDeviceConflict) {
		t.Fatalf("both device ids should conflict: %v", err)
	}
	if _, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, DeviceID: new("ghost")}); !errors.Is(err, ErrInvalidDevice) {
		t.Fatalf("invalid pull device: %v", err)
	}
}

func TestFullLatestCursorUnionAndInaccessibleLedger(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now
	env.push("d1",
		PushChange{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "tx1", Action: "upsert", UpdatedAt: ts,
			Payload: map[string]any{"type": "expense", "amount": 1.0, "happenedAt": ts.Format(time.RFC3339)},
		},
		PushChange{
			LedgerID: new("L2"), EntityType: "category", EntitySyncID: "c1", Action: "upsert", UpdatedAt: ts.Add(time.Second),
			Payload: map[string]any{"name": "Food", "kind": "expense"},
		},
	)
	full, err := env.engine.Full(env.ctx, "u1", "L1")
	if err != nil {
		t.Fatal(err)
	}
	if full.LatestCursor != 2 || full.Snapshot == nil || full.Snapshot.ChangeID != 1 {
		t.Fatalf("latest_cursor must include user-scope union: %+v snap=%+v", full, full.Snapshot)
	}
	missing, err := env.engine.Full(env.ctx, "u1", "nope")
	if err != nil {
		t.Fatal(err)
	}
	if missing.Snapshot != nil || missing.LatestCursor != 2 {
		t.Fatalf("inaccessible ledger should be nil snapshot with cursor: %+v", missing)
	}
	// ledger_snapshot delete 作为 tombstone。
	env.push("d1", PushChange{LedgerID: new("L1"), EntityType: "ledger_snapshot", EntitySyncID: "L1", Action: "delete", UpdatedAt: ts.Add(2 * time.Second), Payload: map[string]any{}})
	tomb, err := env.engine.Full(env.ctx, "u1", "L1")
	if err != nil {
		t.Fatal(err)
	}
	if tomb.Snapshot != nil {
		t.Fatalf("tombstoned ledger should return nil snapshot: %+v", tomb)
	}
}

func TestPushRollsBackWholeBatchOnError(t *testing.T) {
	env := newTestEnv(t)
	ts := env.now
	_, err := env.engine.Push(env.ctx, "u1", PushRequest{DeviceID: "d1", Changes: []PushChange{
		{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "ok", Action: "upsert", UpdatedAt: ts,
			Payload: map[string]any{"type": "expense", "amount": 1.0, "happenedAt": ts.Format(time.RFC3339)},
		},
		{
			LedgerID: new("L1"), EntityType: "transaction", EntitySyncID: "bad", Action: "upsert", UpdatedAt: ts,
			Payload: map[string]any{"attachments": "not-an-array"},
		},
	}})
	if !errors.Is(err, ErrMalformedPayload) {
		t.Fatalf("expected malformed payload error: %v", err)
	}
	var count int
	_ = env.store.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM change_log`).Scan(&count)
	})
	if count != 0 {
		t.Fatalf("failed batch left rows: %d", count)
	}
}
