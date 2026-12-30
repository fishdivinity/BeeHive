package write

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	testUser1   = "u1"
	testUser2   = "u2"
	testLedger  = "L1"
	testLedgerI = "lid1"
)

type testEnv struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	eng  *Engine
	now  time.Time
	path string
}

func newTestEnv(t *testing.T, opts ...Option) *testEnv {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "write.db")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	env := &testEnv{t: t, ctx: ctx, st: st, now: now, path: path}
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		for _, u := range []string{testUser1, testUser2} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES (?, ?, 'x', 0, 1, ?)`, u, u+"@example.com", store.FormatTime(now)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			VALUES (?, ?, ?, 'L1', 'CNY', 1, ?)`, testLedgerI, testUser1, testLedger, store.FormatTime(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?, ?, 'owner', ?)`, testLedgerI, testUser1, store.FormatTime(now)); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	all := append([]Option{WithClock(func() time.Time { return env.now })}, opts...)
	eng, err := New(st, all...)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	env.eng = eng
	return env
}

func (e *testEnv) scope(key string) Scope {
	return Scope{
		UserID:           testUser1,
		DeviceID:         "d-web",
		LedgerExternalID: testLedger,
		IdempotencyKey:   key,
		Method:           "POST",
		Path:             "/api/v1/write/ledgers/L1/transactions",
	}
}

func (e *testEnv) createTx(key string, payload map[string]any) *CommitMeta {
	e.t.Helper()
	sc := e.scope(key)
	meta, err := e.eng.CreateTransaction(e.ctx, sc, payload)
	if err != nil {
		e.t.Fatalf("create tx: %v", err)
	}
	return meta
}

func txCreatePayload() map[string]any {
	return map[string]any{
		"tx_type":     "expense",
		"amount":      12.5,
		"happened_at": "2026-05-01T00:00:00+00:00",
		"note":        "coffee",
	}
}

// batchItem 构造与上游 BatchTransactionItem.model_dump(mode="json") 同形的完整条目。
func batchItem(overrides map[string]any) map[string]any {
	item := map[string]any{
		"tx_type":             "expense",
		"amount":              10.0,
		"happened_at":         "2026-05-06T12:30:00Z",
		"note":                nil,
		"category_name":       nil,
		"category_kind":       nil,
		"account_name":        nil,
		"from_account_name":   nil,
		"to_account_name":     nil,
		"category_id":         nil,
		"account_id":          nil,
		"from_account_id":     nil,
		"to_account_id":       nil,
		"tags":                nil,
		"currency_code":       nil,
		"native_amount":       nil,
		"tag_ids":             nil,
		"attachments":         nil,
		"exclude_from_stats":  false,
		"exclude_from_budget": false,
	}
	maps.Copy(item, overrides)
	return item
}

func batchCreateDTO(base int64, items []map[string]any, autoAI bool, extraTag, attach any, locale string) map[string]any {
	list := make([]any, len(items))
	for i, item := range items {
		list[i] = item
	}
	return map[string]any{
		"base_change_id":  base,
		"transactions":    list,
		"auto_ai_tag":     autoAI,
		"extra_tag_name":  extraTag,
		"attach_image_id": attach,
		"locale":          locale,
	}
}

func batchDeleteDTO(base int64, ids []string) map[string]any {
	list := make([]any, len(ids))
	for i, id := range ids {
		list[i] = id
	}
	return map[string]any{"tx_ids": list, "base_change_id": base}
}

func requireValidation(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func requireWriteConflict(t *testing.T, err error, latest int64) {
	t.Helper()
	var conflict *WriteConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, ErrWriteConflict) || conflict.LatestChangeID != latest {
		t.Fatalf("expected WriteConflict latest=%d, got %v", latest, err)
	}
}

func (e *testEnv) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(e.ctx, query, args...).Scan(&n)
	}); err != nil {
		e.t.Fatalf("count %q: %v", query, err)
	}
	return n
}

type changeRow struct {
	Seq        int64
	Scope      string
	EntityType string
	SyncID     string
	Action     string
	Payload    map[string]any
	RawPayload string
}

func (e *testEnv) changes() []changeRow {
	e.t.Helper()
	var out []changeRow
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(e.ctx, `SELECT seq, scope, entity_type, entity_sync_id, action, payload
			FROM change_log ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r changeRow
			if err := rows.Scan(&r.Seq, &r.Scope, &r.EntityType, &r.SyncID, &r.Action, &r.RawPayload); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(r.RawPayload), &r.Payload); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatalf("changes: %v", err)
	}
	return out
}

func (e *testEnv) txRow(ledgerID, syncID string) (map[string]any, int64, bool) {
	e.t.Helper()
	var (
		row  map[string]any
		seq  int64
		find bool
	)
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		var err error
		row, seq, find, err = readProjectionPayload(e.ctx, tx, txProjectionSpec(), ledgerID, syncID)
		return err
	}); err != nil {
		e.t.Fatalf("read tx row: %v", err)
	}
	return row, seq, find
}

func (e *testEnv) tagRow(userID, syncID string) (map[string]any, bool) {
	e.t.Helper()
	var (
		row  map[string]any
		find bool
	)
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		var err error
		row, _, find, err = readProjectionPayload(e.ctx, tx, tagProjectionSpec(), userID, syncID)
		return err
	}); err != nil {
		e.t.Fatalf("read tag row: %v", err)
	}
	return row, find
}

func TestCreateUpdateDeleteTransactionRealTx(t *testing.T) {
	env := newTestEnv(t)
	meta := env.createTx("", txCreatePayload())
	if meta.EntityID == nil || !strings.HasPrefix(*meta.EntityID, "tx_") || len(*meta.EntityID) != 15 {
		t.Fatalf("entity id = %v", meta.EntityID)
	}
	txID := *meta.EntityID
	if meta.LedgerID != testLedger || meta.NewChangeID == 0 || meta.IdempotencyReplayed {
		t.Fatalf("meta = %+v", meta)
	}
	row, _, found := env.txRow(testLedgerI, txID)
	if !found {
		t.Fatal("projection row missing after create")
	}
	if row["type"] != "expense" || row["amount"].(float64) != 12.5 || row["note"] != "coffee" ||
		row["excludeFromStats"] != false || row["excludeFromBudget"] != false ||
		row["createdByUserId"] != testUser1 {
		t.Fatalf("projection = %+v", row)
	}
	if env.count(`SELECT COUNT(*) FROM entity WHERE scope_key = ? AND entity_type='transaction' AND sync_id=?`, testLedgerI, txID) != 1 {
		t.Fatal("entity row missing")
	}
	changes := env.changes()
	if len(changes) != 1 || changes[0].Action != "upsert" || changes[0].Scope != "ledger" {
		t.Fatalf("changes = %+v", changes)
	}
	if v, ok := changes[0].Payload["note"]; !ok || v != "coffee" {
		t.Fatalf("wire event note = %v %v", v, ok)
	}
	if v, ok := changes[0].Payload["tags"]; !ok || v != "" {
		t.Fatalf("wire event must carry default tags: %+v", changes[0].Payload)
	}
	if _, ok := changes[0].Payload["tagIds"]; !ok {
		t.Fatalf("wire event must carry default tagIds: %+v", changes[0].Payload)
	}
	if v, ok := changes[0].Payload["fromAccountId"]; !ok || v != nil {
		t.Fatalf("non-transfer must explicitly null inactive fromAccountId: %+v", changes[0].Payload)
	}
	if _, hasAccount := changes[0].Payload["accountId"]; hasAccount {
		t.Fatalf("non-transfer must not add accountId: %+v", changes[0].Payload)
	}

	// update: absent 保留，出现 null 清空；tags/tag_ids/attachments 赋值。
	upd := map[string]any{
		"note":          nil,
		"amount":        20.0,
		"category_name": "Food",
		"tags":          []any{"lunch", "food", "lunch"},
		"tag_ids":       []any{"tag_a"},
		"attachments":   []any{map[string]any{"cloudFileId": "f1"}},
	}
	sc := env.scope("")
	sc.Method = "PATCH"
	sc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID
	updMeta, err := env.eng.UpdateTransaction(env.ctx, sc, txID, upd)
	if err != nil {
		t.Fatalf("update tx: %v", err)
	}
	if updMeta.NewChangeID <= meta.NewChangeID {
		t.Fatalf("update did not allocate new seq: %+v", updMeta)
	}
	row, seq, _ := env.txRow(testLedgerI, txID)
	if row["note"] != nil || row["amount"].(float64) != 20 || row["categoryName"] != "Food" {
		t.Fatalf("projection after update = %+v", row)
	}
	if row["tags"] != "lunch,food" || seq != updMeta.NewChangeID {
		t.Fatalf("tags/seq after update: tags=%v seq=%d meta=%d", row["tags"], seq, updMeta.NewChangeID)
	}
	ids, _ := row["tagIds"].([]any)
	if len(ids) != 1 || ids[0] != "tag_a" {
		t.Fatalf("tagIds = %#v", row["tagIds"])
	}
	atts, _ := row["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("attachments = %#v", row["attachments"])
	}

	// tags 三态：空数组清空 tags_csv；tag_ids:[] → SQL NULL；attachments:[] 保留 "[]"。
	upd2 := map[string]any{
		"tags":        []any{},
		"tag_ids":     []any{},
		"attachments": []any{},
	}
	sc.Path += "/2"
	if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, upd2); err != nil {
		t.Fatalf("update tx clear: %v", err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["tags"] != nil || row["tagIds"] != nil {
		t.Fatalf("tags/tagIds must clear: %+v", row)
	}
	attList, ok := row["attachments"].([]any)
	if !ok || len(attList) != 0 {
		t.Fatalf("attachments [] must stay empty array, got %#v", row["attachments"])
	}
	var rawTags, rawTagIDs, rawAtts sql.NullString
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT tags_csv, tag_sync_ids_json, attachments_json
			FROM read_tx_projection WHERE ledger_id=? AND sync_id=?`, testLedgerI, txID).Scan(&rawTags, &rawTagIDs, &rawAtts)
	}); err != nil {
		t.Fatal(err)
	}
	if rawTags.Valid || rawTagIDs.Valid {
		t.Fatalf("tags_csv/tag_sync_ids_json should be NULL: %v %v", rawTags, rawTagIDs)
	}
	if !rawAtts.Valid || rawAtts.String != "[]" {
		t.Fatalf("attachments_json should be [] not NULL: %v", rawAtts)
	}

	// attachments:null 清空投影但事件显式发 [] 让客户端清空本地附件。
	upd3 := map[string]any{"attachments": nil, "note": "kept?"}
	sc.Path += "/3"
	if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, upd3); err != nil {
		t.Fatalf("update tx null attachments: %v", err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["attachments"] != nil || row["note"] != "kept?" {
		t.Fatalf("attachments null must clear, note set: %+v", row)
	}
	last := env.changes()[len(env.changes())-1]
	if a, ok := last.Payload["attachments"].([]any); !ok || len(a) != 0 {
		t.Fatalf("wire event must clear attachments with []: %+v", last.Payload)
	}

	// delete: 投影消失，事件 payload {}，实体软删。
	sc.Path += "/4"
	delMeta, err := env.eng.DeleteTransaction(env.ctx, sc, txID, map[string]any{})
	if err != nil {
		t.Fatalf("delete tx: %v", err)
	}
	if _, _, found := env.txRow(testLedgerI, txID); found {
		t.Fatal("projection row still present after delete")
	}
	all := env.changes()
	del := all[len(all)-1]
	if del.Action != "delete" || del.Seq != delMeta.NewChangeID || len(del.Payload) != 0 {
		t.Fatalf("delete change = %+v", del)
	}
	if env.count(`SELECT COUNT(*) FROM entity WHERE scope_key=? AND entity_type='transaction' AND sync_id=? AND deleted=1`, testLedgerI, txID) != 1 {
		t.Fatal("entity not marked deleted")
	}
}

func TestIdempotencyReplayConflictScopeAndExpiry(t *testing.T) {
	env := newTestEnv(t)
	payload := txCreatePayload()
	first := env.createTx("key-1", payload)
	if first.IdempotencyReplayed {
		t.Fatal("first call must not be replay")
	}
	changesAfterFirst := len(env.changes())

	// 同 key + 同 hash → 回放，不产生第二条变更。
	replay := env.createTx("key-1", txCreatePayload())
	if !replay.IdempotencyReplayed || replay.NewChangeID != first.NewChangeID ||
		replay.ServerTimestamp != first.ServerTimestamp || replay.LedgerID != first.LedgerID ||
		*replay.EntityID != *first.EntityID {
		t.Fatalf("replay = %+v first = %+v", replay, first)
	}
	if len(env.changes()) != changesAfterFirst {
		t.Fatal("replay wrote another change")
	}
	if env.count(`SELECT COUNT(*) FROM read_tx_projection`) != 1 {
		t.Fatal("replay wrote another projection row")
	}

	// 同 key + 不同 payload → 409 sentinel。
	other := txCreatePayload()
	other["amount"] = 99.0
	if _, err := env.eng.CreateTransaction(env.ctx, env.scope("key-1"), other); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("different payload err = %v", err)
	}
	// 同 key + 同 payload + 不同 path → 不同指纹 → 409。
	sc := env.scope("key-1")
	sc.Path = "/api/v1/write/ledgers/L1/transactions?x=1"
	if _, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload()); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("different path err = %v", err)
	}
	// 同 key + 同 payload + 不同 method → 409。
	sc = env.scope("key-1")
	sc.Method = "PUT"
	if _, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload()); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("different method err = %v", err)
	}
	if len(env.changes()) != changesAfterFirst {
		t.Fatal("conflict paths must not write changes")
	}

	// 作用域：不同 device 同 key 是独立请求。
	sc = env.scope("key-1")
	sc.DeviceID = "d-other"
	otherDevice, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload())
	if err != nil {
		t.Fatalf("other device: %v", err)
	}
	if otherDevice.IdempotencyReplayed || otherDevice.NewChangeID == first.NewChangeID {
		t.Fatalf("other device should execute fresh: %+v", otherDevice)
	}

	// 24h 过期后同 key 可再次执行，且不复用旧回执。
	env.now = env.now.Add(24*time.Hour + time.Second)
	afterExpiry, err := env.eng.CreateTransaction(env.ctx, env.scope("key-1"), txCreatePayload())
	if err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if afterExpiry.IdempotencyReplayed || afterExpiry.NewChangeID <= otherDevice.NewChangeID {
		t.Fatalf("expired key should execute fresh: %+v", afterExpiry)
	}
	if got := env.count(`SELECT COUNT(*) FROM sync_push_idempotency WHERE idempotency_key='key-1'`); got != 1 {
		t.Fatalf("expired idempotency rows should be cleared, got %d", got)
	}
}

func TestIdempotencyPurgeIsLimitedPerWrite(t *testing.T) {
	env := newTestEnv(t)
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		old := store.FormatTime(env.now.Add(-48 * time.Hour))
		for i := range IdempotencyPurgeLimit + 5 {
			if _, err := tx.ExecContext(env.ctx, `
				INSERT INTO sync_push_idempotency(user_id, device_id, idempotency_key, request_hash,
					response_json, created_at, expires_at) VALUES (?, 'd-old', ?, 'h', '{}', ?, ?)`,
				testUser1, fmt.Sprintf("bulk-%03d", i), old, old); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.createTx("fresh-key", txCreatePayload())
	if got := env.count(`SELECT COUNT(*) FROM sync_push_idempotency WHERE expires_at < ?`, store.FormatTime(env.now)); got != 5 {
		t.Fatalf("one write should purge exactly %d expired rows, left %d", IdempotencyPurgeLimit, got)
	}
}

func TestConcurrentSameIdempotencyKey(t *testing.T) {
	env := newTestEnv(t)
	const workers = 8
	var wg sync.WaitGroup
	results := make([]*CommitMeta, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = env.eng.CreateTransaction(env.ctx, env.scope("concurrent-key"), txCreatePayload())
		}(i)
	}
	wg.Wait()
	fresh, replayed := 0, 0
	var firstID int64
	var entity string
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if results[i].IdempotencyReplayed {
			replayed++
		} else {
			fresh++
		}
		if firstID == 0 {
			firstID = results[i].NewChangeID
			entity = *results[i].EntityID
		}
		if results[i].NewChangeID != firstID || *results[i].EntityID != entity {
			t.Fatalf("workers diverged: %+v vs id=%d entity=%s", results[i], firstID, entity)
		}
	}
	if fresh != 1 || replayed != workers-1 {
		t.Fatalf("fresh=%d replayed=%d", fresh, replayed)
	}
	if env.count(`SELECT COUNT(*) FROM change_log`) != 1 {
		t.Fatalf("changes = %d", env.count(`SELECT COUNT(*) FROM change_log`))
	}
}

func TestTransactionFailureRollsBackEverythingAndKeepsKeyUsable(t *testing.T) {
	env := newTestEnv(t)
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `CREATE TRIGGER fail_entity BEFORE INSERT ON entity
			BEGIN SELECT RAISE(ABORT, 'boom'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.CreateTransaction(env.ctx, env.scope("rollback-key"), txCreatePayload()); err == nil {
		t.Fatal("expected failure from trigger")
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM change_log`,
		`SELECT COUNT(*) FROM read_tx_projection`,
		`SELECT COUNT(*) FROM entity`,
		`SELECT COUNT(*) FROM sync_push_idempotency`,
	} {
		if got := env.count(q); got != 0 {
			t.Fatalf("after rollback %q = %d", q, got)
		}
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `DROP TRIGGER fail_entity`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// 失败事务的回执必须已回滚，同 key 重试是一次全新成功，而非回放空结果。
	meta, err := env.eng.CreateTransaction(env.ctx, env.scope("rollback-key"), txCreatePayload())
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if meta.IdempotencyReplayed || meta.NewChangeID != 1 || env.count(`SELECT COUNT(*) FROM change_log`) != 1 {
		t.Fatalf("retry meta=%+v changes=%d", meta, env.count(`SELECT COUNT(*) FROM change_log`))
	}
	replay, err := env.eng.CreateTransaction(env.ctx, env.scope("rollback-key"), txCreatePayload())
	if err != nil || !replay.IdempotencyReplayed || replay.NewChangeID != 1 {
		t.Fatalf("replay after success = %+v err=%v", replay, err)
	}
}

func (e *testEnv) latestLedgerSeq() int64 {
	e.t.Helper()
	latest, err := func() (int64, error) {
		var v int64
		err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
			var err error
			v, err = latestLedgerChangeID(e.ctx, tx, testLedgerI)
			return err
		})
		return v, err
	}()
	if err != nil {
		e.t.Fatalf("latest seq: %v", err)
	}
	return latest
}

func TestStrictBaseMatrix(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.BaseChangeID = 999
	if _, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload()); err != nil {
		t.Fatalf("strict base must be off by default: %v", err)
	}
	strict, err := New(env.st, WithClock(func() time.Time { return env.now }), WithStrictBaseChangeID(true))
	if err != nil {
		t.Fatal(err)
	}
	base := env.latestLedgerSeq()
	if base == 0 {
		t.Fatal("latest ledger seq should be > 0 after tx create")
	}

	// 单笔交易 create/update/delete 不做 strict base 校验：陈旧 base 全部成功。
	txSc := env.scope("")
	txSc.BaseChangeID = 456
	txSc.Path = "/api/v1/write/ledgers/L1/transactions/stale"
	meta, err := strict.CreateTransaction(env.ctx, txSc, txCreatePayload())
	if err != nil {
		t.Fatalf("stale-base tx create must succeed: %v", err)
	}
	if meta.BaseChangeID != 456 {
		t.Fatalf("commit meta must echo base_change_id: %+v", meta)
	}
	txID := *meta.EntityID
	txSc.Method = "PATCH"
	txSc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID
	if _, err := strict.UpdateTransaction(env.ctx, txSc, txID, map[string]any{"note": "stale-ok"}); err != nil {
		t.Fatalf("stale-base tx update must succeed: %v", err)
	}
	txSc.Method = "DELETE"
	txSc.Path += "/delete"
	if _, err := strict.DeleteTransaction(env.ctx, txSc, txID, map[string]any{}); err != nil {
		t.Fatalf("stale-base tx delete must succeed: %v", err)
	}

	// tag create/update/delete 做 strict base 校验：陈旧 base 冲突。
	latest := env.latestLedgerSeq()
	tagSc := env.scope("")
	tagSc.Path = "/api/v1/write/ledgers/L1/tags"
	tagSc.BaseChangeID = latest - 1
	_, err = strict.CreateTag(env.ctx, tagSc, map[string]any{"name": "strict-tag"})
	requireWriteConflict(t, err, latest)
	tagSc.BaseChangeID = latest
	created, err := strict.CreateTag(env.ctx, tagSc, map[string]any{"name": "strict-tag"})
	if err != nil {
		t.Fatalf("tag create with matching base: %v", err)
	}
	tagID := *created.EntityID
	tagSc.Method = "PATCH"
	tagSc.Path = "/api/v1/write/ledgers/L1/tags/" + tagID
	tagSc.BaseChangeID = latest - 1
	_, err = strict.UpdateTag(env.ctx, tagSc, tagID, map[string]any{"name": "strict-tag2"})
	requireWriteConflict(t, err, latest)
	tagSc.Method = "DELETE"
	tagSc.Path = "/api/v1/write/ledgers/L1/tags/" + tagID
	_, err = strict.DeleteTag(env.ctx, tagSc, tagID)
	requireWriteConflict(t, err, latest)
	tagSc.BaseChangeID = latest
	if _, err := strict.UpdateTag(env.ctx, tagSc, tagID, map[string]any{"name": "strict-tag2"}); err != nil {
		t.Fatalf("tag update with matching base: %v", err)
	}
	if _, err := strict.DeleteTag(env.ctx, tagSc, tagID); err != nil {
		t.Fatalf("tag delete with matching base: %v", err)
	}

	// BatchCreate 做 strict base；BatchDelete 不做。
	batchSc := env.scope("")
	batchSc.Method = "POST"
	batchSc.Path = "/api/v1/write/ledgers/L1/transactions/batch"
	items := []map[string]any{batchItem(nil)}
	_, err = strict.BatchCreateTransactions(env.ctx, batchSc, batchCreateDTO(latest-1, items, false, nil, nil, "zh"))
	requireWriteConflict(t, err, latest)
	res, err := strict.BatchCreateTransactions(env.ctx, batchSc, batchCreateDTO(latest, items, false, nil, nil, "zh"))
	if err != nil {
		t.Fatalf("batch create with matching base: %v", err)
	}
	delSc := env.scope("")
	delSc.Method = "POST"
	delSc.Path = "/api/v1/write/ledgers/L1/transactions/batch/delete"
	dres, err := strict.BatchDeleteTransactions(env.ctx, delSc, batchDeleteDTO(999, res.CreatedSyncIDs))
	if err != nil {
		t.Fatalf("batch delete must ignore stale base: %v", err)
	}
	if len(dres.DeletedTxIDs) != 1 || dres.DeletedTxIDs[0] != res.CreatedSyncIDs[0] {
		t.Fatalf("batch delete stale-base result = %+v", dres)
	}
}

func TestTagRenameCascadeDeleteDetachAndOrdering(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.Path = "/api/v1/write/ledgers/L1/tags"
	t1Meta, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": "吃饭", "color": "#f00"})
	if err != nil {
		t.Fatal(err)
	}
	t2Meta, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": "吃饭AA"})
	if err != nil {
		t.Fatal(err)
	}
	t1, t2 := *t1Meta.EntityID, *t2Meta.EntityID
	if row, ok := env.tagRow(testUser1, t1); !ok || row["name"] != "吃饭" || row["color"] != "#f00" {
		t.Fatalf("tag row = %+v ok=%v", row, ok)
	}
	// 重名（不区分大小写）拒绝。
	sc.Path += "/dup"
	if _, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": "吃饭"}); err == nil {
		t.Fatal("duplicate tag name must be rejected")
	}

	payload := txCreatePayload()
	payload["tags"] = []any{"吃饭", "吃饭AA"}
	payload["tag_ids"] = []any{t1, t2}
	scTx := env.scope("")
	_ = scTx
	meta := env.createTx("", payload)
	txID := *meta.EntityID

	// rename 吃饭 → 饿了：按逗号分段精确替换，不误伤 吃饭AA；只重发受影响交易事件。
	upd := env.scope("")
	upd.Method = "PATCH"
	upd.Path = "/api/v1/write/ledgers/L1/tags/" + t1
	if _, err := env.eng.UpdateTag(env.ctx, upd, t1, map[string]any{"name": "饿了"}); err != nil {
		t.Fatalf("update tag: %v", err)
	}
	row, _, _ := env.txRow(testLedgerI, txID)
	if row["tags"] != "饿了,吃饭AA" {
		t.Fatalf("cascade tags_csv = %v", row["tags"])
	}
	ids, _ := row["tagIds"].([]any)
	if len(ids) != 2 || ids[0] != t1 || ids[1] != t2 {
		t.Fatalf("cascade must not touch tagIds: %#v", row["tagIds"])
	}
	changes := env.changes()
	// 前 3 条：tag1 创建、tag2 创建、交易创建；之后 tag1 改名事件，再交易补发。
	if changes[len(changes)-2].EntityType != "tag" || changes[len(changes)-2].SyncID != t1 ||
		changes[len(changes)-1].EntityType != "transaction" || changes[len(changes)-1].SyncID != txID {
		t.Fatalf("rename emission order = %+v", changes)
	}
	if changes[len(changes)-2].Seq >= changes[len(changes)-1].Seq {
		t.Fatal("tag change_seq must precede transaction change_seq")
	}
	if changes[len(changes)-1].Payload["tags"] != "饿了,吃饭AA" {
		t.Fatalf("tx re-emit payload tags = %v", changes[len(changes)-1].Payload["tags"])
	}

	// 删除 tag1：摘掉交易侧引用（tagIds 与 tags_csv），tag delete 事件先于交易补发。
	del := env.scope("")
	del.Method = "DELETE"
	del.Path = "/api/v1/write/ledgers/L1/tags/" + t1
	if _, err := env.eng.DeleteTag(env.ctx, del, t1); err != nil {
		t.Fatalf("delete tag: %v", err)
	}
	if _, ok := env.tagRow(testUser1, t1); ok {
		t.Fatal("tag projection row still present")
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["tags"] != "吃饭AA" {
		t.Fatalf("detach tags_csv = %v", row["tags"])
	}
	ids, _ = row["tagIds"].([]any)
	if len(ids) != 1 || ids[0] != t2 {
		t.Fatalf("detach tagIds = %#v", row["tagIds"])
	}
	changes = env.changes()
	lastTwo := changes[len(changes)-2:]
	if lastTwo[0].EntityType != "tag" || lastTwo[0].Action != "delete" || lastTwo[0].SyncID != t1 {
		t.Fatalf("tag delete event = %+v", lastTwo[0])
	}
	if lastTwo[1].EntityType != "transaction" || lastTwo[1].Action != "upsert" {
		t.Fatalf("tx re-emit after detach = %+v", lastTwo[1])
	}
	if lastTwo[1].Payload["tags"] != "吃饭AA" {
		t.Fatalf("tx re-emit tags = %v", lastTwo[1].Payload["tags"])
	}
	var rawIDs sql.NullString
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT tag_sync_ids_json FROM read_tx_projection WHERE ledger_id=? AND sync_id=?`,
			testLedgerI, txID).Scan(&rawIDs)
	}); err != nil {
		t.Fatal(err)
	}
	if !rawIDs.Valid || !strings.Contains(rawIDs.String, t2) || strings.Contains(rawIDs.String, t1) {
		t.Fatalf("tag_sync_ids_json after detach = %v", rawIDs)
	}
	if env.count(`SELECT COUNT(*) FROM entity WHERE scope_key=? AND entity_type='tag' AND sync_id=? AND deleted=1`, testUser1, t1) != 1 {
		t.Fatal("deleted tag entity not marked deleted")
	}

	// 旧数据（tag_sync_ids_json IS NULL，只靠 tags_csv 名字）也要摘除。
	sc.Path = "/api/v1/write/ledgers/L1/tags/legacy"
	legacyTag := env.scope("")
	legacyTag.Path = "/api/v1/write/ledgers/L1/tags"
	t3Meta, err := env.eng.CreateTag(env.ctx, legacyTag, map[string]any{"name": "辣"})
	if err != nil {
		t.Fatal(err)
	}
	t3 := *t3Meta.EntityID
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, tags_csv)
			VALUES (?, 'legacy-tx', ?, 'expense', 1, ?, '辣,甜')`, testLedgerI, testUser1, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	del2 := env.scope("")
	del2.Method = "DELETE"
	del2.Path = "/api/v1/write/ledgers/L1/tags/" + t3
	if _, err := env.eng.DeleteTag(env.ctx, del2, t3); err != nil {
		t.Fatalf("delete legacy tag: %v", err)
	}
	if row, _, ok := env.txRow(testLedgerI, "legacy-tx"); !ok || row["tags"] != "甜" || row["tagIds"] != nil {
		t.Fatalf("legacy detach row=%+v ok=%v", row, ok)
	}
}

func TestBatchCreateOrderLimitsAndRollback(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.Path = "/api/v1/write/ledgers/L1/transactions/batch"
	items := []map[string]any{
		batchItem(map[string]any{"note": "a", "tags": []any{"Food"}}),
		batchItem(map[string]any{"tx_type": "income", "amount": 20.0, "happened_at": "2026-05-06T13:30:00Z", "note": "b", "tags": []any{"AI记账"}}),
	}
	res, err := env.eng.BatchCreateTransactions(env.ctx, sc, batchCreateDTO(0, items, true, nil, nil, "zh"))
	if err != nil {
		t.Fatalf("batch create: %v", err)
	}
	if len(res.CreatedSyncIDs) != 2 || res.NewChangeID == 0 || res.IdempotencyReplayed {
		t.Fatalf("batch result = %+v", res)
	}
	changes := env.changes()
	if len(changes) != 4 {
		t.Fatalf("changes = %d: %+v", len(changes), changes)
	}
	// 顺序契约：自动/缺失 tag 先于 transaction。
	if changes[0].EntityType != "tag" || changes[1].EntityType != "tag" ||
		changes[2].EntityType != "transaction" || changes[3].EntityType != "transaction" {
		t.Fatalf("emission order = %v,%v,%v,%v", changes[0].EntityType, changes[1].EntityType,
			changes[2].EntityType, changes[3].EntityType)
	}
	for i, id := range res.CreatedSyncIDs {
		row, _, ok := env.txRow(testLedgerI, id)
		if !ok {
			t.Fatalf("tx %d missing", i)
		}
		ids, _ := row["tagIds"].([]any)
		// auto tag（AI记账）追加到每一笔：tx0 = Food + AI记账，tx1 = AI记账。
		wantTags := 2 - i
		if len(ids) != wantTags {
			t.Fatalf("tx %d tagIds = %#v (want %d)", i, row["tagIds"], wantTags)
		}
	}
	if env.count(`SELECT COUNT(*) FROM user_tag_projection WHERE user_id=?`, testUser1) != 2 {
		t.Fatal("expected 2 tags")
	}

	// 上限 1..50。
	_, err = env.eng.BatchCreateTransactions(env.ctx, sc, batchCreateDTO(0, nil, false, nil, nil, "zh"))
	requireValidation(t, err)
	tooMany := make([]map[string]any, MaxBatchCreateTransactions+1)
	for i := range tooMany {
		tooMany[i] = batchItem(map[string]any{"amount": 1.0})
	}
	_, err = env.eng.BatchCreateTransactions(env.ctx, sc, batchCreateDTO(0, tooMany, false, nil, nil, "zh"))
	requireValidation(t, err)

	// 残缺 DTO（缺 locale）拒绝，不做默认补齐。
	incomplete := batchCreateDTO(0, items, false, nil, nil, "zh")
	delete(incomplete, "locale")
	_, err = env.eng.BatchCreateTransactions(env.ctx, sc, incomplete)
	requireValidation(t, err)
	// 自造 auto_tags 键不能代替上游形状：缺 locale 仍拒绝。
	incompleteNoAuto := map[string]any{"transactions": items, "auto_tags": []string{"x"}}
	_, err = env.eng.BatchCreateTransactions(env.ctx, sc, incompleteNoAuto)
	requireValidation(t, err)

	// 第二条非法 → 整批回滚（包括先创建的 tag）。
	before := len(env.changes())
	bad := []map[string]any{
		batchItem(map[string]any{"amount": 1.0, "tags": []any{"RollbackTag"}}),
		batchItem(map[string]any{"tx_type": "bogus", "amount": 2.0}),
	}
	_, err = env.eng.BatchCreateTransactions(env.ctx, sc, batchCreateDTO(0, bad, false, nil, nil, "zh"))
	requireValidation(t, err)
	if len(env.changes()) != before || env.count(`SELECT COUNT(*) FROM user_tag_projection WHERE name='RollbackTag'`) != 0 {
		t.Fatal("failed batch must roll back tag and transaction writes")
	}
}

func TestBatchDeletePartialFailureLimitsAndStrictBaseBypass(t *testing.T) {
	env := newTestEnv(t)
	id1 := *env.createTx("", txCreatePayload()).EntityID
	id2 := *env.createTx("", txCreatePayload()).EntityID
	id3 := *env.createTx("", txCreatePayload()).EntityID

	strict, err := New(env.st, WithClock(func() time.Time { return env.now }), WithStrictBaseChangeID(true))
	if err != nil {
		t.Fatal(err)
	}
	sc := env.scope("")
	sc.Method = "POST"
	sc.Path = "/api/v1/write/ledgers/L1/transactions/batch/delete"
	res, err := strict.BatchDeleteTransactions(env.ctx, sc, batchDeleteDTO(999, []string{id1, "tx_missing", id1, id3}))
	if err != nil {
		t.Fatalf("batch delete: %v", err)
	}
	if res.BaseChangeID != 999 {
		t.Fatalf("base_change_id echo = %d", res.BaseChangeID)
	}
	if len(res.DeletedTxIDs) != 2 || res.DeletedTxIDs[0] != id1 || res.DeletedTxIDs[1] != id3 {
		t.Fatalf("deleted = %+v", res.DeletedTxIDs)
	}
	if len(res.Failed) != 1 || res.Failed[0].TxID != "tx_missing" || res.Failed[0].Reason != "not_found" {
		t.Fatalf("failed = %+v", res.Failed)
	}
	if _, _, ok := env.txRow(testLedgerI, id2); !ok {
		t.Fatal("surviving tx missing")
	}
	changes := env.changes()
	dels := 0
	for _, c := range changes {
		if c.Action == "delete" && c.EntityType == "transaction" {
			dels++
		}
	}
	if dels != 2 {
		t.Fatalf("delete changes = %d", dels)
	}
	_, err = env.eng.BatchDeleteTransactions(env.ctx, sc, batchDeleteDTO(0, nil))
	requireValidation(t, err)
	tooMany := make([]string, MaxBatchDeleteTransactions+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("tx_%d", i)
	}
	_, err = env.eng.BatchDeleteTransactions(env.ctx, sc, batchDeleteDTO(0, tooMany))
	requireValidation(t, err)
	// 缺 base_change_id 的 DTO 拒绝。
	noBase := batchDeleteDTO(0, []string{id2})
	delete(noBase, "base_change_id")
	_, err = env.eng.BatchDeleteTransactions(env.ctx, sc, noBase)
	requireValidation(t, err)
}

func TestLedgerAccessAndRequiredRoles(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.LedgerExternalID = "NOPE"
	if _, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload()); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("missing ledger err = %v", err)
	}
	// 把 u2 加为 editor。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?, ?, 'editor', ?)`, testLedgerI, testUser2, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	editor := Scope{
		UserID: testUser2, DeviceID: "d-ed", LedgerExternalID: testLedger,
		Method: "POST", Path: "/editor",
	}
	if _, err := env.eng.CreateTransaction(env.ctx, editor, txCreatePayload()); err != nil {
		t.Fatalf("editor without role restriction: %v", err)
	}
	editor.RequiredRoles = []string{"owner"}
	if _, err := env.eng.CreateTransaction(env.ctx, editor, txCreatePayload()); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("owner-only err = %v", err)
	}
	// 幂等作用域含 user_id：u2 用同 key 同 payload 是另一条独立请求。
	sc = env.scope("shared-key")
	if _, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload()); err != nil {
		t.Fatal(err)
	}
	sc.UserID = testUser2
	sc.DeviceID = "d-web"
	sc.RequiredRoles = []string{"owner", "editor"}
	meta, err := env.eng.CreateTransaction(env.ctx, sc, txCreatePayload())
	if err != nil || meta.IdempotencyReplayed {
		t.Fatalf("different user same key should execute fresh: %+v err=%v", meta, err)
	}
}

func TestExpectedRevisionConflict(t *testing.T) {
	env := newTestEnv(t)
	meta := env.createTx("", txCreatePayload())
	txID := *meta.EntityID
	sc := env.scope("")
	sc.Method = "PATCH"
	sc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID
	// 非法类型：bool/字符串/小数/负数都拒绝为 ValidationError，且不写入。
	for _, bad := range []any{true, "5", 1.5, float32(1.5), -1, -0.5, "-1", []any{}, map[string]any{}} {
		_, err := env.eng.UpdateTransaction(env.ctx, sc, txID, map[string]any{
			"expected_revision": bad,
			"amount":            1.0,
		})
		if err == nil {
			t.Fatalf("expected_revision=%#v should be rejected", bad)
		}
		requireValidation(t, err)
	}
	// null 与缺键忽略：正常写入。
	if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, map[string]any{
		"expected_revision": nil,
		"note":              "null-ignored",
	}); err != nil {
		t.Fatalf("null expected_revision: %v", err)
	}
	if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, map[string]any{
		"note": "missing-ignored",
	}); err != nil {
		t.Fatalf("missing expected_revision: %v", err)
	}
	_, currentSeq, ok := env.txRow(testLedgerI, txID)
	if !ok {
		t.Fatal("tx row missing")
	}
	// 合法非负整数但不相等 → RevisionConflict。
	_, err := env.eng.UpdateTransaction(env.ctx, sc, txID, map[string]any{
		"expected_revision": 12345,
		"amount":            1.0,
	})
	var revErr *RevisionConflictError
	if !errors.As(err, &revErr) || revErr.Current != currentSeq || revErr.Expected != 12345 {
		t.Fatalf("revision err = %v current=%d", err, currentSeq)
	}
	// 正确 revision 放行。
	if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, map[string]any{
		"expected_revision": currentSeq,
		"amount":            1.0,
	}); err != nil {
		t.Fatalf("correct revision: %v", err)
	}
	// 删除同样校验：非法值拒绝；合法不等 409；null 忽略后成功删除。
	delSc := env.scope("")
	delSc.Method = "DELETE"
	delSc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID
	_, err = env.eng.DeleteTransaction(env.ctx, delSc, txID, map[string]any{"expected_revision": "bad"})
	requireValidation(t, err)
	if _, _, ok := env.txRow(testLedgerI, txID); !ok {
		t.Fatal("invalid expected_revision must not delete")
	}
	_, nowSeq, _ := env.txRow(testLedgerI, txID)
	_, err = env.eng.DeleteTransaction(env.ctx, delSc, txID, map[string]any{"expected_revision": nowSeq + 1})
	if !errors.As(err, &revErr) || revErr.Current != nowSeq {
		t.Fatalf("delete stale revision err = %v", err)
	}
	if _, err := env.eng.DeleteTransaction(env.ctx, delSc, txID, map[string]any{"expected_revision": nil}); err != nil {
		t.Fatalf("delete with null expected_revision: %v", err)
	}
	if _, _, ok := env.txRow(testLedgerI, txID); ok {
		t.Fatal("tx should be deleted")
	}
}

func TestTransactionTagsPairedAndTriState(t *testing.T) {
	env := newTestEnv(t)
	create := txCreatePayload()
	create["note"] = "n"
	create["tags"] = []any{"a"}
	create["tag_ids"] = []any{"t1", "t2"}
	create["attachments"] = []any{map[string]any{"cloudFileId": "f1"}}
	txID := *env.createTx("", create).EntityID

	patch := func(payload map[string]any, path string) map[string]any {
		t.Helper()
		sc := env.scope("")
		sc.Method = "PATCH"
		sc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID + path
		if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, payload); err != nil {
			t.Fatalf("patch %s: %v", path, err)
		}
		return env.changes()[len(env.changes())-1].Payload
	}
	rowTags := func() (any, any) {
		t.Helper()
		row, _, _ := env.txRow(testLedgerI, txID)
		return row["tags"], row["tagIds"]
	}
	wireTags := func(w map[string]any) (any, any) {
		t.Helper()
		tags, okT := w["tags"]
		ids, okI := w["tagIds"]
		if !okT || !okI {
			t.Fatalf("wire must carry explicit tags/tagIds: %+v", w)
		}
		return tags, ids
	}

	// 只传 tag_ids:null → 同时清空 tags 与 tagIds；wire tags="" tagIds=[]。
	w := patch(map[string]any{"tag_ids": nil}, "/1")
	if tags, ids := rowTags(); tags != nil || ids != nil {
		t.Fatalf("tag_ids:null must clear both: tags=%v ids=%v", tags, ids)
	}
	if to, ti := wireTags(w); to != "" || len(ti.([]any)) != 0 {
		t.Fatalf("wire tag_ids:null = tags=%#v tagIds=%#v", to, ti)
	}

	// 只传 tags:["b"] → 写入 tags 并清空旧 tagIds。
	_ = patch(map[string]any{"tags": []any{"b"}}, "/2")
	// 重新种入 tagIds 供后续单边验证。
	_ = patch(map[string]any{"tags": []any{"b"}, "tag_ids": []any{"t9"}}, "/3")
	w = patch(map[string]any{"tags": []any{"c"}}, "/4")
	if tags, ids := rowTags(); tags != "c" || ids != nil {
		t.Fatalf("tags-only must clear tagIds: tags=%v ids=%v", tags, ids)
	}
	if to, ti := wireTags(w); to != "c" || len(ti.([]any)) != 0 {
		t.Fatalf("wire tags-only = tags=%#v tagIds=%#v", to, ti)
	}

	// 重新种入两侧，然后只传 tags:null → 清空两列。
	_ = patch(map[string]any{"tags": []any{"d"}, "tag_ids": []any{"t10"}}, "/5")
	w = patch(map[string]any{"tags": nil}, "/6")
	if tags, ids := rowTags(); tags != nil || ids != nil {
		t.Fatalf("tags:null must clear both: tags=%v ids=%v", tags, ids)
	}
	if to, ti := wireTags(w); to != "" || len(ti.([]any)) != 0 {
		t.Fatalf("wire tags:null = tags=%#v tagIds=%#v", to, ti)
	}

	// 只传 tag_ids:["t5"] → 写 ids 并清空 tags。
	w = patch(map[string]any{"tag_ids": []any{"t5"}}, "/7")
	if tags, ids := rowTags(); tags != nil || ids == nil {
		t.Fatalf("tag_ids-only must clear tags: tags=%v ids=%v", tags, ids)
	}
	if to, ti := wireTags(w); to != "" {
		t.Fatalf("wire tag_ids-only = tags=%#v tagIds=%#v", to, ti)
	}
	if got := w["tagIds"].([]any); len(got) != 1 || got[0] != "t5" {
		t.Fatalf("wire tag_ids-only ids = %#v", w["tagIds"])
	}

	// tag_ids:[] → 两列清空。
	w = patch(map[string]any{"tag_ids": []any{}}, "/8")
	if tags, ids := rowTags(); tags != nil || ids != nil {
		t.Fatalf("tag_ids:[] must clear both: tags=%v ids=%v", tags, ids)
	}
	if to, ti := wireTags(w); to != "" || len(ti.([]any)) != 0 {
		t.Fatalf("wire tag_ids:[] = tags=%#v tagIds=%#v", to, ti)
	}

	// 两侧缺：保留。
	_ = patch(map[string]any{"tags": []any{"c"}, "tag_ids": []any{"t8"}}, "/9")
	w = patch(map[string]any{"amount": 33.0}, "/10")
	if tags, ids := rowTags(); tags != "c" {
		t.Fatalf("absent tags/tag_ids must preserve tags, got %v", tags)
	} else {
		arr, ok := ids.([]any)
		if !ok || len(arr) != 1 || arr[0] != "t8" {
			t.Fatalf("absent tags/tag_ids must preserve ids, got %#v", ids)
		}
	}
	if to, ti := wireTags(w); to != "c" || len(ti.([]any)) != 1 {
		t.Fatalf("wire preserved = tags=%#v tagIds=%#v", to, ti)
	}
}

func TestBatchDeletePermissions(t *testing.T) {
	env := newTestEnv(t)
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?, ?, 'editor', ?)`, testLedgerI, testUser2, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	u1Tx := *env.createTx("", txCreatePayload()).EntityID
	u2Sc := Scope{
		UserID: testUser2, DeviceID: "d-u2", LedgerExternalID: testLedger,
		Method: "POST", Path: "/api/v1/write/ledgers/L1/transactions",
	}
	u2Meta, err := env.eng.CreateTransaction(env.ctx, u2Sc, txCreatePayload())
	if err != nil {
		t.Fatalf("u2 create tx: %v", err)
	}
	u2Tx := *u2Meta.EntityID

	// 没有 created_by_user_id 的历史行放行。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO read_tx_projection
			(ledger_id, sync_id, user_id, tx_type, amount, happened_at, created_by_user_id)
			VALUES (?, 'tx_creatorless', ?, 'expense', 1, ?, NULL)`,
			testLedgerI, testUser1, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	sc := env.scope("")
	sc.Method = "POST"
	sc.Path = "/api/v1/write/ledgers/L1/transactions/batch/delete"
	res, err := env.eng.BatchDeleteTransactions(env.ctx, sc,
		batchDeleteDTO(0, []string{u1Tx, u2Tx, "tx_creatorless"}))
	if err != nil {
		t.Fatalf("batch delete: %v", err)
	}
	if len(res.DeletedTxIDs) != 2 || res.DeletedTxIDs[0] != u1Tx || res.DeletedTxIDs[1] != "tx_creatorless" {
		t.Fatalf("deleted = %+v", res.DeletedTxIDs)
	}
	if len(res.Failed) != 1 || res.Failed[0].TxID != u2Tx || res.Failed[0].Reason != "permission_denied" ||
		res.Failed[0].Message != "write role forbidden: entity owner mismatch" {
		t.Fatalf("failed = %+v", res.Failed)
	}
	if _, _, ok := env.txRow(testLedgerI, u2Tx); !ok {
		t.Fatal("permission_denied tx must not be deleted")
	}
	// 被拒交易不应产生 delete 事件。
	for _, c := range env.changes() {
		if c.Action == "delete" && c.SyncID == u2Tx {
			t.Fatalf("permission_denied tx emitted delete change: %+v", c)
		}
	}
	// 单笔 DELETE 保持上游放行：u1 可以删 u2 创建的共享账本交易。
	delSc := env.scope("")
	delSc.Method = "DELETE"
	delSc.Path = "/api/v1/write/ledgers/L1/transactions/" + u2Tx
	if _, err := env.eng.DeleteTransaction(env.ctx, delSc, u2Tx, map[string]any{}); err != nil {
		t.Fatalf("single delete must stay permissive: %v", err)
	}
	if _, _, ok := env.txRow(testLedgerI, u2Tx); ok {
		t.Fatal("single delete did not remove tx")
	}
}

func TestTagNameRuneLimit(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.Path = "/api/v1/write/ledgers/L1/tags"
	name255 := strings.Repeat("中", 255)
	meta, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": name255})
	if err != nil {
		t.Fatalf("255 Chinese runes should be accepted: %v", err)
	}
	if row, ok := env.tagRow(testUser1, *meta.EntityID); !ok || row["name"] != name255 {
		t.Fatalf("255 Chinese stored name mismatch: len=%d ok=%v", len(row["name"].(string)), ok)
	}
	// 256 个中文字符拒绝，不截断。
	_, err = env.eng.CreateTag(env.ctx, sc, map[string]any{"name": strings.Repeat("中", 256)})
	requireValidation(t, err)
	// emoji 按 rune 计数：255 个 emoji 合法且 UTF-8 完整；256 拒绝。
	emoji255 := strings.Repeat("😀", 255)
	emojiMeta, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": emoji255})
	if err != nil {
		t.Fatalf("255 emoji runes should be accepted: %v", err)
	}
	if row, ok := env.tagRow(testUser1, *emojiMeta.EntityID); !ok || row["name"] != emoji255 || !strings.HasPrefix(row["name"].(string), "😀") {
		t.Fatalf("emoji name corrupted: ok=%v", ok)
	}
	_, err = env.eng.CreateTag(env.ctx, sc, map[string]any{"name": strings.Repeat("😀", 256)})
	requireValidation(t, err)
	// update 到 256 也拒绝，且原值不变。
	upd := env.scope("")
	upd.Method = "PATCH"
	upd.Path = "/api/v1/write/ledgers/L1/tags/" + *meta.EntityID
	_, err = env.eng.UpdateTag(env.ctx, upd, *meta.EntityID, map[string]any{"name": strings.Repeat("中", 256)})
	requireValidation(t, err)
	if row, _ := env.tagRow(testUser1, *meta.EntityID); row["name"] != name255 {
		t.Fatal("failed rename must not truncate stored name")
	}
}

func TestTagCoarseFilterRenameAndDetach(t *testing.T) {
	env := newTestEnv(t)
	sc := env.scope("")
	sc.Path = "/api/v1/write/ledgers/L1/tags"
	tagMeta, err := env.eng.CreateTag(env.ctx, sc, map[string]any{"name": "吃饭"})
	if err != nil {
		t.Fatal(err)
	}
	tagID := *tagMeta.EntityID
	insert := func(syncID string, tagsCSV, tagIDs any) {
		t.Helper()
		if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(env.ctx, `INSERT INTO read_tx_projection
				(ledger_id, sync_id, user_id, tx_type, amount, happened_at, tags_csv, tag_sync_ids_json)
				VALUES (?, ?, ?, 'expense', 1, ?, ?, ?)`,
				testLedgerI, syncID, testUser1, store.FormatTime(env.now), tagsCSV, tagIDs)
			return err
		}); err != nil {
			t.Fatalf("insert %s: %v", syncID, err)
		}
	}
	insert("row1-mixed-other-id", "吃饭,吃饭,保留", `["other"]`)
	insert("row2-target-id-csv-other", "保留", `["`+tagID+`","other"]`)
	insert("r3-ids-only", nil, `["`+tagID+`"]`)
	insert("r4-dup-empty-ids", "吃饭AA,吃饭,吃饭", nil)
	insert("r5-mis-hit", "吃饭AA", nil)
	insert("r6-csv-dup-nochange", "保留,保留", `["other"]`)

	fields := func(syncID string) (sql.NullString, sql.NullString) {
		t.Helper()
		var csv, ids sql.NullString
		if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(env.ctx, `SELECT tags_csv, tag_sync_ids_json
				FROM read_tx_projection WHERE ledger_id=? AND sync_id=?`, testLedgerI, syncID).Scan(&csv, &ids)
		}); err != nil {
			t.Fatalf("fields %s: %v", syncID, err)
		}
		return csv, ids
	}
	txEvents := func(syncID string) int {
		t.Helper()
		n := 0
		for _, c := range env.changes() {
			if c.EntityType == "transaction" && c.Action == "upsert" && c.SyncID == syncID {
				n++
			}
		}
		return n
	}
	upd := env.scope("")
	upd.Method = "PATCH"
	upd.Path = "/api/v1/write/ledgers/L1/tags/" + tagID
	if _, err := env.eng.UpdateTag(env.ctx, upd, tagID, map[string]any{"name": "饿了"}); err != nil {
		t.Fatalf("rename tag: %v", err)
	}
	csv, ids := fields("row1-mixed-other-id")
	// 显式 tag_sync_ids_json 非 NULL 时不做按名候选（上游一致）。
	if !csv.Valid || csv.String != "吃饭,吃饭,保留" {
		t.Fatalf("row1 rename csv = %v", csv)
	}
	if !ids.Valid || ids.String != `["other"]` {
		t.Fatalf("row1 rename must not touch ids: %v", ids)
	}
	if txEvents("row1-mixed-other-id") != 0 {
		t.Fatalf("row1 should not emit, got %d", txEvents("row1-mixed-other-id"))
	}
	csv, ids = fields("row2-target-id-csv-other")
	if csv.String != "保留" || !strings.Contains(ids.String, tagID) {
		t.Fatalf("row2 rename changed: csv=%v ids=%v", csv, ids)
	}
	if txEvents("row2-target-id-csv-other") != 0 {
		t.Fatal("row2 rename should not emit when csv has no old name")
	}
	csv, _ = fields("r3-ids-only")
	if csv.Valid {
		t.Fatalf("r3 csv = %v", csv)
	}
	if txEvents("r3-ids-only") != 0 {
		t.Fatal("r3 rename should not emit")
	}
	csv, _ = fields("r4-dup-empty-ids")
	if csv.String != "吃饭AA,饿了" {
		t.Fatalf("r4 rename dedupe/exact = %v", csv)
	}
	if txEvents("r4-dup-empty-ids") != 1 {
		t.Fatalf("r4 should emit once, got %d", txEvents("r4-dup-empty-ids"))
	}
	csv, _ = fields("r5-mis-hit")
	if csv.String != "吃饭AA" {
		t.Fatalf("r5 吃饭 must not touch 吃饭AA: %v", csv)
	}
	if txEvents("r5-mis-hit") != 0 {
		t.Fatal("r5 rename should not emit")
	}
	csv, _ = fields("r6-csv-dup-nochange")
	if csv.String != "保留,保留" || txEvents("r6-csv-dup-nochange") != 0 {
		t.Fatalf("r6 unchanged write leaked: csv=%v events=%d", csv, txEvents("r6-csv-dup-nochange"))
	}

	// 删除 tag：同时按 ids 数组与 csv 分段精确移除；空值落 NULL。
	del := env.scope("")
	del.Method = "DELETE"
	del.Path = "/api/v1/write/ledgers/L1/tags/" + tagID
	if _, err := env.eng.DeleteTag(env.ctx, del, tagID); err != nil {
		t.Fatalf("delete tag: %v", err)
	}
	csv, ids = fields("row1-mixed-other-id")
	if csv.String != "吃饭,吃饭,保留" || ids.String != `["other"]` {
		t.Fatalf("row1 detach = csv=%v ids=%v", csv, ids)
	}
	if txEvents("row1-mixed-other-id") != 0 {
		t.Fatalf("row1 detach event count = %d", txEvents("row1-mixed-other-id"))
	}
	csv, ids = fields("row2-target-id-csv-other")
	if csv.String != "保留" || ids.String != `["other"]` {
		t.Fatalf("row2 detach = csv=%v ids=%v", csv, ids)
	}
	if txEvents("row2-target-id-csv-other") != 1 {
		t.Fatalf("row2 detach event count = %d", txEvents("row2-target-id-csv-other"))
	}
	csv, ids = fields("r3-ids-only")
	if csv.Valid || ids.Valid {
		t.Fatalf("r3 detach must NULL both: csv=%v ids=%v", csv, ids)
	}
	if txEvents("r3-ids-only") != 1 {
		t.Fatalf("r3 detach event count = %d", txEvents("r3-ids-only"))
	}
	csv, ids = fields("r4-dup-empty-ids")
	if !csv.Valid || csv.String != "吃饭AA" || ids.Valid {
		t.Fatalf("r4 detach = csv=%v ids=%v", csv, ids)
	}
	if txEvents("r4-dup-empty-ids") != 2 {
		t.Fatalf("r4 detach event count = %d", txEvents("r4-dup-empty-ids"))
	}
	csv, _ = fields("r5-mis-hit")
	if csv.String != "吃饭AA" || txEvents("r5-mis-hit") != 0 {
		t.Fatalf("r5 detach leaked: csv=%v events=%d", csv, txEvents("r5-mis-hit"))
	}
	csv, _ = fields("r6-csv-dup-nochange")
	if csv.String != "保留,保留" || txEvents("r6-csv-dup-nochange") != 0 {
		t.Fatalf("r6 detach touched unrelated: csv=%v events=%d", csv, txEvents("r6-csv-dup-nochange"))
	}
}

func TestMCPIdempotencyTTLAndSharedExpiry(t *testing.T) {
	env := newTestEnv(t)
	t0 := env.now
	sc := env.scope("mcp:key-1")
	sc.DeviceID = "mcp-internal"
	payload := txCreatePayload()
	first, err := env.eng.CreateTransaction(env.ctx, sc, payload)
	if err != nil || first.IdempotencyReplayed {
		t.Fatalf("first mcp write: %+v err=%v", first, err)
	}
	// 25h 后普通回执已过期，但 mcp-internal + mcp: 前缀仍回放。
	env.now = t0.Add(25 * time.Hour)
	second, err := env.eng.CreateTransaction(env.ctx, sc, payload)
	if err != nil {
		t.Fatalf("mcp replay at 25h: %v", err)
	}
	if !second.IdempotencyReplayed || second.NewChangeID != first.NewChangeID {
		t.Fatalf("mcp at 25h should replay: %+v", second)
	}
	if env.count(`SELECT COUNT(*) FROM change_log`) != 1 {
		t.Fatalf("mcp replay wrote change: %d", env.count(`SELECT COUNT(*) FROM change_log`))
	}
	var expiresRaw string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT expires_at FROM sync_push_idempotency
			WHERE device_id='mcp-internal' AND idempotency_key='mcp:key-1'`).Scan(&expiresRaw)
	}); err != nil {
		t.Fatal(err)
	}
	expires, err := store.ParseTime(expiresRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(idempotencyExpiry("mcp-internal", "mcp:key-1", t0)) ||
		expires.Sub(t0) < MCPIdempotencyTTL {
		t.Fatalf("mcp expires_at = %v want %v", expires, t0.Add(MCPIdempotencyTTL))
	}
	// 超过 36500 天后过期重新执行。
	env.now = t0.Add(MCPIdempotencyTTL + time.Second)
	third, err := env.eng.CreateTransaction(env.ctx, sc, payload)
	if err != nil || third.IdempotencyReplayed || third.NewChangeID <= first.NewChangeID {
		t.Fatalf("mcp after long expiry should execute fresh: %+v err=%v", third, err)
	}

	// 非 mcp: 前缀的 mcp-internal key、以及普通设备 mcp: 前缀 key 都是 24h。
	env.now = t0
	plainSc := env.scope("plain-key")
	plainSc.DeviceID = "mcp-internal"
	plainFirst, err := env.eng.CreateTransaction(env.ctx, plainSc, payload)
	if err != nil {
		t.Fatal(err)
	}
	webSc := env.scope("mcp:web-key")
	webSc.DeviceID = "d-web"
	webFirst, err := env.eng.CreateTransaction(env.ctx, webSc, payload)
	if err != nil {
		t.Fatal(err)
	}
	env.now = t0.Add(25 * time.Hour)
	plainSecond, err := env.eng.CreateTransaction(env.ctx, plainSc, payload)
	if err != nil {
		t.Fatal(err)
	}
	if plainSecond.IdempotencyReplayed || plainSecond.NewChangeID <= plainFirst.NewChangeID {
		t.Fatalf("mcp-internal without mcp: prefix must expire in 24h: %+v", plainSecond)
	}
	webSecond, err := env.eng.CreateTransaction(env.ctx, webSc, payload)
	if err != nil {
		t.Fatal(err)
	}
	if webSecond.IdempotencyReplayed || webSecond.NewChangeID <= webFirst.NewChangeID {
		t.Fatalf("normal device with mcp: prefix must expire in 24h: %+v", webSecond)
	}
}

func TestReplayAfterRaceSharesExpiryRules(t *testing.T) {
	env := newTestEnv(t)
	t0 := env.now
	sc := env.scope("mcp:race-key")
	sc.DeviceID = "mcp-internal"
	payload := txCreatePayload()
	first, err := env.eng.CreateTransaction(env.ctx, sc, payload)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := Fingerprint(sc.Method, sc.Path, payload)
	if err != nil {
		t.Fatal(err)
	}
	env.now = t0.Add(25 * time.Hour)
	req := execRequest{
		scope:     sc,
		newResult: func() replayable { return &CommitMeta{} },
	}
	replayed, err := env.eng.replayAfterRace(env.ctx, req, hash)
	if err != nil {
		t.Fatalf("mcp replayAfterRace at 25h: %v", err)
	}
	meta := replayed.(*CommitMeta)
	if !meta.IdempotencyReplayed || meta.NewChangeID != first.NewChangeID {
		t.Fatalf("mcp replayAfterRace = %+v", meta)
	}
	// 普通 24h 回执在 25h 后 replayAfterRace 不再可用。
	plainSc := env.scope("plain-race-key")
	plainSc.DeviceID = "mcp-internal"
	// 用公开 API 创建普通记录（当前 now = t0+25h）。
	if _, err := env.eng.CreateTransaction(env.ctx, plainSc, payload); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	plainHash, err := Fingerprint(plainSc.Method, plainSc.Path, payload)
	if err != nil {
		t.Fatal(err)
	}
	env.now = t0.Add(50 * time.Hour)
	_, err = env.eng.replayAfterRace(env.ctx, execRequest{
		scope:     plainSc,
		newResult: func() replayable { return &CommitMeta{} },
	}, plainHash)
	if err == nil {
		t.Fatal("ordinary 24h record should be expired for replayAfterRace at +25h")
	}
}

func TestBatchFingerprintCompleteDTOAndIdempotency(t *testing.T) {
	// 下面三个 DTO 与 canonical_test 里的 Python 完整 DTO 向量同形。
	createDTO := batchCreateDTO(0,
		[]map[string]any{batchItem(map[string]any{"note": "a", "tags": []any{"Food"}})},
		false, nil, nil, "zh")
	createHash, err := Fingerprint("POST", "/api/v1/write/ledgers/L1/transactions/batch", createDTO)
	if err != nil {
		t.Fatal(err)
	}
	if createHash != "70ee52cc188c2b660823c37acf7fb1ee6f611488bcbe72bbbe6b514920118a92" {
		t.Fatalf("create DTO hash = %s", createHash)
	}
	deleteDTO := batchDeleteDTO(0, []string{"tx1", "tx2"})
	deleteHash, err := Fingerprint("POST", "/api/v1/write/ledgers/L1/transactions/batch/delete", deleteDTO)
	if err != nil {
		t.Fatal(err)
	}
	if deleteHash != "8c10658f812f038bde558659660b69ff8aade63a6674c6a153e56b1a04efff9c" {
		t.Fatalf("delete DTO hash = %s", deleteHash)
	}
	updateDTO := map[string]any{"base_change_id": 0, "expected_revision": 5, "note": nil, "tags": []any{"x"}}
	updateHash, err := Fingerprint("PATCH", "/api/v1/write/ledgers/L1/transactions/tx1", updateDTO)
	if err != nil {
		t.Fatal(err)
	}
	if updateHash != "9b4da7ae55271d64b9c0fd010c9b612e656dc5f546b45091b39adcb28f95cf6c" {
		t.Fatalf("update DTO hash = %s", updateHash)
	}

	env := newTestEnv(t)
	sc := env.scope("batch-fp-key")
	sc.Method = "POST"
	sc.Path = "/api/v1/write/ledgers/L1/transactions/batch"
	first, err := env.eng.BatchCreateTransactions(env.ctx, sc, createDTO)
	if err != nil {
		t.Fatalf("batch create: %v", err)
	}
	changesAfterFirst := env.count(`SELECT COUNT(*) FROM change_log`)
	replay, err := env.eng.BatchCreateTransactions(env.ctx, sc, createDTO)
	if err != nil || !replay.IdempotencyReplayed || replay.NewChangeID != first.NewChangeID ||
		len(replay.CreatedSyncIDs) != 1 || replay.CreatedSyncIDs[0] != first.CreatedSyncIDs[0] {
		t.Fatalf("batch replay = %+v err=%v first=%+v", replay, err, first)
	}
	if env.count(`SELECT COUNT(*) FROM change_log`) != changesAfterFirst {
		t.Fatalf("batch replay wrote another change: before=%d after=%d", changesAfterFirst, env.count(`SELECT COUNT(*) FROM change_log`))
	}
	var storedHash string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT request_hash FROM sync_push_idempotency
			WHERE idempotency_key='batch-fp-key'`).Scan(&storedHash)
	}); err != nil {
		t.Fatal(err)
	}
	if storedHash != createHash {
		t.Fatalf("stored batch create hash = %s want %s", storedHash, createHash)
	}
	mutate := func(fn func(map[string]any)) map[string]any {
		bad := batchCreateDTO(0,
			[]map[string]any{batchItem(map[string]any{"note": "a", "tags": []any{"Food"}})},
			false, nil, nil, "zh")
		fn(bad)
		return bad
	}
	for name, bad := range map[string]map[string]any{
		"auto_ai_tag":     mutate(func(m map[string]any) { m["auto_ai_tag"] = true }),
		"extra_tag_name":  mutate(func(m map[string]any) { m["extra_tag_name"] = "图片记账" }),
		"attach_image_id": mutate(func(m map[string]any) { m["attach_image_id"] = "img-1" }),
		"locale":          mutate(func(m map[string]any) { m["locale"] = "en" }),
		"base_change_id":  mutate(func(m map[string]any) { m["base_change_id"] = 1 }),
		"transactions": mutate(func(m map[string]any) {
			item := batchItem(map[string]any{"note": "a", "amount": 11.0, "tags": []any{"Food"}})
			m["transactions"] = []any{item}
		}),
	} {
		if _, err := env.eng.BatchCreateTransactions(env.ctx, sc, bad); !errors.Is(err, ErrIdempotencyReused) {
			t.Fatalf("batch create changed %s err = %v", name, err)
		}
	}

	// 批量删除完整 DTO（tx_ids + base_change_id）。
	delSc := env.scope("batch-del-fp-key")
	delSc.Method = "POST"
	delSc.Path = "/api/v1/write/ledgers/L1/transactions/batch/delete"
	delFirst, err := env.eng.BatchDeleteTransactions(env.ctx, delSc, deleteDTO)
	if err != nil {
		t.Fatalf("batch delete: %v", err)
	}
	delReplay, err := env.eng.BatchDeleteTransactions(env.ctx, delSc, deleteDTO)
	if err != nil || !delReplay.IdempotencyReplayed || delReplay.NewChangeID != delFirst.NewChangeID ||
		len(delReplay.Failed) != 2 {
		t.Fatalf("batch delete replay = %+v err=%v", delReplay, err)
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT request_hash FROM sync_push_idempotency
			WHERE idempotency_key='batch-del-fp-key'`).Scan(&storedHash)
	}); err != nil {
		t.Fatal(err)
	}
	if storedHash != deleteHash {
		t.Fatalf("stored batch delete hash = %s want %s", storedHash, deleteHash)
	}
	badDel := map[string]any{"tx_ids": []any{"tx1", "tx2"}, "base_change_id": 1}
	if _, err := env.eng.BatchDeleteTransactions(env.ctx, delSc, badDel); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("batch delete base change err = %v", err)
	}
	badDel = map[string]any{"tx_ids": []any{"tx1"}, "base_change_id": 0}
	if _, err := env.eng.BatchDeleteTransactions(env.ctx, delSc, badDel); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("batch delete tx_ids change err = %v", err)
	}

	// 单笔 PATCH：model_dump(exclude_unset=True) 完整 payload 指纹与回放。
	txMeta := env.createTx("", txCreatePayload())
	txID := *txMeta.EntityID
	updSc := env.scope("upd-fp-key")
	updSc.Method = "PATCH"
	updSc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID
	updPayload := map[string]any{
		"base_change_id":    0,
		"expected_revision": txMeta.NewChangeID,
		"note":              nil,
		"tags":              []any{"x"},
	}
	updFirst, err := env.eng.UpdateTransaction(env.ctx, updSc, txID, updPayload)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	updReplay, err := env.eng.UpdateTransaction(env.ctx, updSc, txID, updPayload)
	if err != nil || !updReplay.IdempotencyReplayed || updReplay.NewChangeID != updFirst.NewChangeID {
		t.Fatalf("update replay = %+v err=%v", updReplay, err)
	}
	wantUpdHash, err := Fingerprint(updSc.Method, updSc.Path, updPayload)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT request_hash FROM sync_push_idempotency
			WHERE idempotency_key='upd-fp-key'`).Scan(&storedHash)
	}); err != nil {
		t.Fatal(err)
	}
	if storedHash != wantUpdHash {
		t.Fatalf("stored single update hash = %s want %s", storedHash, wantUpdHash)
	}
	changed := map[string]any{
		"base_change_id":    0,
		"expected_revision": txMeta.NewChangeID,
		"note":              "changed",
		"tags":              []any{"x"},
	}
	if _, err := env.eng.UpdateTransaction(env.ctx, updSc, txID, changed); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("update payload change err = %v", err)
	}
}

func TestCrossEngineConcurrentIdempotency(t *testing.T) {
	env := newTestEnv(t)
	other, err := New(env.st, WithClock(func() time.Time { return env.now }))
	if err != nil {
		t.Fatal(err)
	}
	// 两个 Engine 共享同一 Store（同库不同实例的写锁），同 key 并发。
	for round := range 4 {
		key := fmt.Sprintf("two-engine-%d", round)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var m1, m2 *CommitMeta
		var e1, e2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			m1, e1 = env.eng.CreateTransaction(env.ctx, env.scope(key), txCreatePayload())
		}()
		go func() {
			defer wg.Done()
			<-start
			m2, e2 = other.CreateTransaction(env.ctx, env.scope(key), txCreatePayload())
		}()
		close(start)
		wg.Wait()
		if e1 != nil || e2 != nil {
			t.Fatalf("round %d errors: %v / %v", round, e1, e2)
		}
		if m1.NewChangeID != m2.NewChangeID || *m1.EntityID != *m2.EntityID {
			t.Fatalf("round %d diverged: %+v / %+v", round, m1, m2)
		}
		if m1.IdempotencyReplayed == m2.IdempotencyReplayed {
			t.Fatalf("round %d expected exactly one replay: %+v / %+v", round, m1, m2)
		}
	}
	if got := env.count(`SELECT COUNT(*) FROM change_log`); got != 4 {
		t.Fatalf("expected 4 changes, got %d", got)
	}

	// 两个独立 Store 句柄（同库文件）并发同 key：验证唯一键冲突后回放路径。
	st2, err := store.Open(env.ctx, env.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	eng2, err := New(st2, WithClock(func() time.Time { return env.now }))
	if err != nil {
		t.Fatal(err)
	}
	key := "two-store-race"
	start := make(chan struct{})
	var wg sync.WaitGroup
	var a, b *CommitMeta
	var ea, eb error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		a, ea = env.eng.CreateTransaction(env.ctx, env.scope(key), txCreatePayload())
	}()
	go func() {
		defer wg.Done()
		<-start
		b, eb = eng2.CreateTransaction(env.ctx, env.scope(key), txCreatePayload())
	}()
	close(start)
	wg.Wait()
	if ea != nil || eb != nil {
		t.Fatalf("two-store race errors: %v / %v", ea, eb)
	}
	if a.NewChangeID != b.NewChangeID || *a.EntityID != *b.EntityID {
		t.Fatalf("two-store race diverged: %+v / %+v", a, b)
	}
	fresh, replayed := 0, 0
	for _, m := range []*CommitMeta{a, b} {
		if m.IdempotencyReplayed {
			replayed++
		} else {
			fresh++
		}
	}
	if fresh != 1 || replayed != 1 {
		t.Fatalf("two-store race fresh=%d replayed=%d", fresh, replayed)
	}
	if got := env.count(`SELECT COUNT(*) FROM change_log WHERE scope='ledger'`); got != 5 {
		t.Fatalf("expected 5 changes after two-store race, got %d", got)
	}
}

func TestAttachmentsTriState(t *testing.T) {
	env := newTestEnv(t)
	txID := *env.createTx("", txCreatePayload()).EntityID
	rowRAW := func() (sql.NullString, string) {
		t.Helper()
		var raw sql.NullString
		if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(env.ctx, `SELECT attachments_json FROM read_tx_projection
				WHERE ledger_id=? AND sync_id=?`, testLedgerI, txID).Scan(&raw)
		}); err != nil {
			t.Fatal(err)
		}
		last := env.changes()[len(env.changes())-1]
		wireRaw, _ := json.Marshal(last.Payload)
		return raw, string(wireRaw)
	}
	// create 未带 attachments：投影 NULL，事件不含该键。
	raw, wire := rowRAW()
	if raw.Valid || strings.Contains(wire, `"attachments"`) {
		t.Fatalf("create absent attachments: raw=%v wire=%s", raw, wire)
	}
	patch := func(payload map[string]any, p string) {
		t.Helper()
		sc := env.scope("")
		sc.Method = "PATCH"
		sc.Path = "/api/v1/write/ledgers/L1/transactions/" + txID + p
		if _, err := env.eng.UpdateTransaction(env.ctx, sc, txID, payload); err != nil {
			t.Fatalf("patch %s: %v", p, err)
		}
	}
	// attachments: [] → 投影保留 "[]"，事件为 []。
	patch(map[string]any{"attachments": []any{}}, "/att-empty")
	raw, wire = rowRAW()
	if !raw.Valid || raw.String != "[]" {
		t.Fatalf("attachments [] must store [] not NULL: %v", raw)
	}
	if !strings.Contains(wire, `"attachments":[]`) {
		t.Fatalf("wire attachments [] missing: %s", wire)
	}
	// 缺键保留 "[]"，事件仍带 []（客户端保留本地）。
	patch(map[string]any{"amount": 99.0}, "/att-preserve")
	raw, wire = rowRAW()
	if !raw.Valid || raw.String != "[]" || !strings.Contains(wire, `"attachments":[]`) {
		t.Fatalf("attachments absent must preserve []: raw=%v wire=%s", raw, wire)
	}
	// 有值 → JSON。
	patch(map[string]any{"attachments": []any{map[string]any{"cloudFileId": "f1"}}}, "/att-value")
	raw, wire = rowRAW()
	// 上游 projection.py:196 用 json.dumps(attachments) 默认分隔符（", " / ": "）。
	if !raw.Valid || !strings.Contains(raw.String, `"cloudFileId": "f1"`) || !strings.Contains(wire, `"attachments":[`) {
		t.Fatalf("attachments value: raw=%v wire=%s", raw, wire)
	}
	// null → 投影 NULL，事件必须显式 [] 让客户端清空本地附件。
	patch(map[string]any{"attachments": nil}, "/att-clear")
	raw, wire = rowRAW()
	if raw.Valid {
		t.Fatalf("attachments null must clear projection to NULL: %v", raw)
	}
	if !strings.Contains(wire, `"attachments":[]`) {
		t.Fatalf("attachments null wire must carry [] clear signal: %s", wire)
	}
}
