package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/store"
)

func (e *testEnv) lastChange() changeRow {
	e.t.Helper()
	all := e.changes()
	if len(all) == 0 {
		e.t.Fatal("no changes")
	}
	return all[len(all)-1]
}

func (e *testEnv) seedTxMeta(t *testing.T, ledgerInternalID, txID, currency string, native float64) {
	t.Helper()
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(e.ctx, `UPDATE read_tx_projection SET currency_code=?, native_amount=?
			WHERE ledger_id=? AND sync_id=?`, currency, native, ledgerInternalID, txID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReemitPreservesLastEditedAndWireOmitsUpdatedBy(t *testing.T) {
	env := newTestEnv(t)
	// u2 作为 editor 加入 L1，制造“最后编辑人不是当前操作者”的场景。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?, ?, 'editor', ?)`, testLedgerI, testUser2, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	accSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", "")
	acc, err := env.eng.CreateAccount(env.ctx, accSc, map[string]any{"name": "Cash"})
	if err != nil {
		t.Fatal(err)
	}
	catSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", "")
	cat, err := env.eng.CreateCategory(env.ctx, catSc, map[string]any{"name": "Food", "kind": "expense", "level": 1})
	if err != nil {
		t.Fatal(err)
	}
	tagSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags", "POST", "")
	tag, err := env.eng.CreateTag(env.ctx, tagSc, map[string]any{"name": "T"})
	if err != nil {
		t.Fatal(err)
	}
	txCreate, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 720.0, "happened_at": "2026-05-01T00:00:00+00:00",
		"account_name": "Cash", "category_name": "Food", "category_kind": "expense",
		"tags": []string{"T"}, "currency_code": "USD", "native_amount": 100.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	txID := *txCreate.EntityID
	u2 := Scope{
		UserID: testUser2, DeviceID: "d-u2", LedgerExternalID: testLedger,
		Method: "PATCH", Path: "/api/v1/write/ledgers/L1/transactions/" + txID,
		RequiredRoles: []string{"owner", "editor"},
	}
	if _, err := env.eng.UpdateTransaction(env.ctx, u2, txID, map[string]any{"note": "edited by u2"}); err != nil {
		t.Fatal(err)
	}
	assertEdited := func(label string) {
		t.Helper()
		row, _, ok := env.txRow(testLedgerI, txID)
		if !ok || row["updatedByUserId"] != testUser2 {
			t.Fatalf("%s: last_edited must stay u2, row=%+v", label, row)
		}
	}
	assertReemitWire := func(label string) {
		t.Helper()
		last := env.lastChange()
		if last.EntityType != "transaction" || last.Action != "upsert" {
			t.Fatalf("%s: expected trailing tx reemit, got %+v", label, last)
		}
		if _, has := last.Payload["updatedByUserId"]; has {
			t.Fatalf("%s: reemit wire must not carry updatedByUserId: %+v", label, last.Payload)
		}
	}
	assertEdited("after u2 patch")

	// 账户改名、分类改名、标签改名、标签摘除、账本改币种重算都不得覆盖最后编辑人。
	if _, err := env.eng.UpdateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+*acc.EntityID, "PATCH", ""), *acc.EntityID, map[string]any{"name": "Wallet"}); err != nil {
		t.Fatal(err)
	}
	row, _, _ := env.txRow(testLedgerI, txID)
	if row["accountName"] != "Wallet" {
		t.Fatalf("account rename cascade failed: %+v", row)
	}
	assertEdited("account rename")
	assertReemitWire("account rename")

	if _, err := env.eng.UpdateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+*cat.EntityID, "PATCH", ""), *cat.EntityID, map[string]any{"name": "Meals"}); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["categoryName"] != "Meals" {
		t.Fatalf("category rename cascade failed: %+v", row)
	}
	assertEdited("category rename")
	assertReemitWire("category rename")

	if _, err := env.eng.UpdateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags/"+*tag.EntityID, "PATCH", ""), *tag.EntityID, map[string]any{"name": "T2"}); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["tags"] != "T2" {
		t.Fatalf("tag rename cascade failed: %+v", row)
	}
	assertEdited("tag rename")
	assertReemitWire("tag rename")

	if _, err := env.eng.DeleteTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags/"+*tag.EntityID, "DELETE", ""), *tag.EntityID); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["tags"] != nil {
		t.Fatalf("tag detach failed: %+v", row)
	}
	assertEdited("tag delete detach")
	assertReemitWire("tag delete detach")

	env.seedTxMeta(t, testLedgerI, txID, "USD", 100.0)
	if _, err := env.eng.UpdateLedgerMeta(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/meta", "PATCH", ""), map[string]any{"currency": "EUR"}); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["updatedByUserId"] != testUser2 || row["currencyCode"] != "USD" {
		t.Fatalf("ledger recalc row = %+v", row)
	}
	last := env.lastChange()
	if last.EntityType != "transaction" || last.Action != "upsert" {
		t.Fatalf("ledger recalc must reemit tx: %+v", last)
	}
	if _, has := last.Payload["updatedByUserId"]; has {
		t.Fatalf("ledger recalc wire must not carry updatedByUserId: %+v", last.Payload)
	}

	// PATCH 交易仍更新 last_edited_by_user_id 为当前 actor。
	if _, err := env.eng.UpdateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/"+txID, "PATCH", ""), txID, map[string]any{"amount": 721.0}); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(testLedgerI, txID)
	if row["updatedByUserId"] != testUser1 {
		t.Fatalf("explicit patch must update last_edited_by: %+v", row)
	}
}

func newRecalcEnv(t *testing.T, provider func(context.Context, string) (rates.Rates, error)) (*testEnv, *int32, *[]string) {
	t.Helper()
	var calls int32
	var events []string
	var env *testEnv
	wrapped := rates.ProviderFunc(func(ctx context.Context, base string) (rates.Rates, error) {
		atomic.AddInt32(&calls, 1)
		events = append(events, "fetch:"+base)
		// provider 必须在写锁/写事务之外调用：能拿到写锁且能开独立事务。
		if env == nil || env.eng == nil {
			return rates.Rates{}, errors.New("engine not ready")
		}
		if !env.eng.writeMu.TryLock() {
			return rates.Rates{}, errors.New("provider called while write lock held")
		}
		env.eng.writeMu.Unlock()
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		if err := env.st.WithTx(probeCtx, func(tx *sql.Tx) error {
			var one int
			return tx.QueryRowContext(probeCtx, `SELECT 1`).Scan(&one)
		}); err != nil {
			return rates.Rates{}, fmt.Errorf("provider called inside write tx: %w", err)
		}
		if provider != nil {
			return provider(ctx, base)
		}
		return rates.Rates{}, errors.New("no provider")
	})
	env = newTestEnv(t, WithRateProvider(wrapped), WithRateTTL(time.Hour))
	if _, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 720.0, "happened_at": "2026-05-01T00:00:00+00:00",
	}); err != nil {
		t.Fatal(err)
	}
	return env, &calls, &events
}

func (e *testEnv) recalcUSD() map[string]any {
	e.t.Helper()
	if _, err := e.eng.UpdateLedgerMeta(e.ctx, e.userScope(testLedger, "/api/v1/write/ledgers/L1/meta", "PATCH", ""), map[string]any{"currency": "USD"}); err != nil {
		e.t.Fatalf("update ledger meta: %v", err)
	}
	var txID string
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(e.ctx, `SELECT sync_id FROM read_tx_projection WHERE ledger_id=?`, testLedgerI).Scan(&txID)
	}); err != nil {
		e.t.Fatal(err)
	}
	row, _, ok := e.txRow(testLedgerI, txID)
	if !ok {
		e.t.Fatal("recalc tx row missing")
	}
	return row
}

func (e *testEnv) putRateCache(base, payload string, fetchedAt time.Time) {
	e.t.Helper()
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(e.ctx, `INSERT INTO exchange_rate_cache(base_currency,rate_date,source,payload_json,fetched_at)
			VALUES (?, '2026-01-01', 'test', ?, ?)`, base, payload, store.FormatTime(fetchedAt))
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

func TestLedgerRecalcRateLoaderTTLRefreshFallback(t *testing.T) {
	// 新鲜缓存：直接用，不调 provider。
	env, calls, _ := newRecalcEnv(t, func(ctx context.Context, base string) (rates.Rates, error) {
		return rates.Rates{Values: map[string]float64{"CNY": 8.0}}, nil
	})
	env.putRateCache("USD", `{"CNY":"7.2"}`, env.now)
	row := env.recalcUSD()
	if atomic.LoadInt32(calls) != 0 || row["nativeAmount"].(float64) != 100 || row["currencyCode"] != "CNY" {
		t.Fatalf("fresh cache: calls=%d row=%+v", *calls, row)
	}

	// 过期缓存 + provider 成功：采用新值并回写缓存。
	env, calls, _ = newRecalcEnv(t, func(ctx context.Context, base string) (rates.Rates, error) {
		return rates.Rates{RateDate: "2026-05-02", Source: "stub", Values: map[string]float64{"CNY": 8.0}}, nil
	})
	env.putRateCache("USD", `{"CNY":"7.2"}`, env.now.Add(-13*time.Hour))
	row = env.recalcUSD()
	if atomic.LoadInt32(calls) != 1 || row["nativeAmount"].(float64) != 90 {
		t.Fatalf("stale refresh: calls=%d row=%+v", *calls, row)
	}
	var payload, fetched string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT payload_json, fetched_at FROM exchange_rate_cache WHERE base_currency='USD'`).Scan(&payload, &fetched)
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"CNY": 8`) && !strings.Contains(payload, `"CNY": "8"`) {
		t.Fatalf("refreshed cache payload = %s", payload)
	}
	if fetched != store.FormatTime(env.now) {
		t.Fatalf("cache fetched_at = %s want %s", fetched, store.FormatTime(env.now))
	}

	// 过期缓存 + provider 失败：用旧值。
	env, calls, _ = newRecalcEnv(t, func(ctx context.Context, base string) (rates.Rates, error) {
		return rates.Rates{}, errors.New("upstream down")
	})
	env.putRateCache("USD", `{"CNY":"7.2"}`, env.now.Add(-13*time.Hour))
	row = env.recalcUSD()
	if atomic.LoadInt32(calls) != 1 || row["nativeAmount"].(float64) != 100 {
		t.Fatalf("stale fallback: calls=%d row=%+v", *calls, row)
	}

	// 缺失 + provider 失败：1:1 退化。
	env, calls, _ = newRecalcEnv(t, func(ctx context.Context, base string) (rates.Rates, error) {
		return rates.Rates{}, errors.New("upstream down")
	})
	row = env.recalcUSD()
	if atomic.LoadInt32(calls) != 1 || row["nativeAmount"].(float64) != 720 {
		t.Fatalf("missing fallback: calls=%d row=%+v", *calls, row)
	}

	// 缺失 + provider 成功：写缓存并重算。
	env, calls, _ = newRecalcEnv(t, func(ctx context.Context, base string) (rates.Rates, error) {
		return rates.Rates{RateDate: "2026-05-02", Source: "stub", Values: map[string]float64{"CNY": 4.0}}, nil
	})
	row = env.recalcUSD()
	if atomic.LoadInt32(calls) != 1 || row["nativeAmount"].(float64) != 180 {
		t.Fatalf("missing success: calls=%d row=%+v", *calls, row)
	}
	var n int
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM exchange_rate_cache WHERE base_currency='USD'`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("cache row not written: %d", n)
	}
}

func TestEntityDeleteGuardsAndRenameScopeCurrentLedger(t *testing.T) {
	env := newTestEnv(t)
	// L2 账本。
	if _, err := env.eng.CreateLedger(env.ctx, env.userScope("", "/api/v1/write/ledgers", "POST", ""), map[string]any{"ledger_id": "L02", "ledger_name": "L02"}); err != nil {
		t.Fatal(err)
	}
	var l2ID string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT id FROM ledgers WHERE external_id='L02'`).Scan(&l2ID)
	}); err != nil {
		t.Fatal(err)
	}
	acc, err := env.eng.CreateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", ""), map[string]any{"name": "Cash"})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := env.eng.CreateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", ""), map[string]any{"name": "Food", "kind": "expense", "level": 1})
	if err != nil {
		t.Fatal(err)
	}
	tag, err := env.eng.CreateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags", "POST", ""), map[string]any{"name": "T"})
	if err != nil {
		t.Fatal(err)
	}
	// L2 里放引用 account/category/tag 的交易；L1 也放一笔用于观察本账本补发。
	mkTx := func(ledgerExt string) *CommitMeta {
		meta, err := env.eng.CreateTransaction(env.ctx, env.userScope(ledgerExt, "/api/v1/write/ledgers/"+ledgerExt+"/transactions", "POST", ""), map[string]any{
			"tx_type": "expense", "amount": 5.0, "happened_at": "2026-05-01T00:00:00+00:00",
			"account_id": *acc.EntityID, "account_name": "Cash",
			"category_id": *cat.EntityID, "category_name": "Food", "category_kind": "expense",
			"tags": []string{"T"}, "tag_ids": []string{*tag.EntityID},
		})
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}
	l1Tx := mkTx(testLedger)
	l2Tx := mkTx("L02")

	l2Changes := func() int {
		return env.count(`SELECT COUNT(*) FROM change_log WHERE ledger_id=?`, l2ID)
	}
	l2Before := l2Changes()

	// 账户/分类仅被 L2 引用时，在 L1 删除成功（当前账本守卫）。
	// 先改名以测试“L1 rename 不写 L2 change_log”。
	updSc := func(kind, id string) Scope {
		return env.userScope(testLedger, "/api/v1/write/ledgers/L1/"+kind+"/"+id, "PATCH", "")
	}
	if _, err := env.eng.UpdateAccount(env.ctx, updSc("accounts", *acc.EntityID), *acc.EntityID, map[string]any{"name": "Wallet"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateCategory(env.ctx, updSc("categories", *cat.EntityID), *cat.EntityID, map[string]any{"name": "Meals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateTag(env.ctx, updSc("tags", *tag.EntityID), *tag.EntityID, map[string]any{"name": "T2"}); err != nil {
		t.Fatal(err)
	}
	if got := l2Changes(); got != l2Before {
		t.Fatalf("L1 rename must not write L2 change_log: before=%d after=%d", l2Before, got)
	}
	for _, pair := range []struct{ id, field, want string }{
		{*l2Tx.EntityID, "accountName", "Wallet"},
		{*l2Tx.EntityID, "categoryName", "Meals"},
		{*l2Tx.EntityID, "tags", "T2"},
	} {
		row, _, _ := env.txRow(l2ID, pair.id)
		if row[pair.field] != pair.want {
			t.Fatalf("L2 projection %s = %v want %s (row=%+v)", pair.field, row[pair.field], pair.want, row)
		}
	}
	// L1 自己的交易有补发事件。
	row, _, _ := env.txRow(testLedgerI, *l1Tx.EntityID)
	if row["accountName"] != "Wallet" || row["categoryName"] != "Meals" {
		t.Fatalf("L1 tx cascade = %+v", row)
	}

	// 标签删除保留跨账本摘除+补发。
	l2Before = l2Changes()
	if _, err := env.eng.DeleteTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags/"+*tag.EntityID, "DELETE", ""), *tag.EntityID); err != nil {
		t.Fatal(err)
	}
	row, _, _ = env.txRow(l2ID, *l2Tx.EntityID)
	if row["tags"] != nil || row["tagIds"] != nil {
		t.Fatalf("tag delete must detach L2 tx: %+v", row)
	}
	if l2Changes() <= l2Before {
		t.Fatal("tag delete must reemit L2 change")
	}

	// 先删掉 L1 自己的交易；账户/分类此时仅被 L2 引用，在 L1 删除仍成功。
	if _, err := env.eng.DeleteTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/"+*l1Tx.EntityID, "DELETE", ""), *l1Tx.EntityID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.DeleteAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+*acc.EntityID, "DELETE", ""), *acc.EntityID); err != nil {
		t.Fatalf("delete account referenced only by L2: %v", err)
	}
	if _, err := env.eng.DeleteCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+*cat.EntityID, "DELETE", ""), *cat.EntityID); err != nil {
		t.Fatalf("delete category referenced only by L2: %v", err)
	}
	_ = l1Tx
}

func TestLegacySyncIDFallbackForEntitiesAndBatchDelete(t *testing.T) {
	env := newTestEnv(t)
	createAcc := func(name string) string {
		meta, err := env.eng.CreateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", ""), map[string]any{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		return *meta.EntityID
	}
	createAcc("A1")
	createAcc("A2")
	// 投影查询顺序（无 ORDER BY，实际走 PK 索引按 sync_id 排序）决定 legacy 下标。
	var ordered []string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		rows, err := loadSpecRows(env.ctx, tx, accountProjectionSpec(), testUser1)
		if err != nil {
			return err
		}
		for _, row := range rows {
			ordered = append(ordered, stringValue(row["syncId"]))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 2 {
		t.Fatalf("ordered accounts = %v", ordered)
	}
	a2 := ordered[1]
	// acc_1_legacy 命中第二个账户并就地改写投影 syncId。
	updSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/acc_1_legacy", "PATCH", "")
	meta, err := env.eng.UpdateAccount(env.ctx, updSc, "acc_1_legacy", map[string]any{"name": "A2x"})
	if err != nil {
		t.Fatalf("legacy update account: %v", err)
	}
	if meta.EntityID == nil || *meta.EntityID != "acc_1_legacy" {
		t.Fatalf("legacy meta entity = %+v", meta)
	}
	if _, ok := env.projectionRow("user_account_projection", "user_id", testUser1, a2); ok {
		t.Fatal("old account syncId still present after legacy rewrite")
	}
	if row, ok := env.projectionRow("user_account_projection", "user_id", testUser1, "acc_1_legacy"); !ok || row["name"] != "A2x" {
		t.Fatalf("legacy account row = %+v ok=%v", row, ok)
	}
	last := env.lastChange()
	if last.EntityType != "account" || last.SyncID != "acc_1_legacy" {
		t.Fatalf("legacy change = %+v", last)
	}
	// 越界 / 前缀不符 / 后缀非法 → 404。
	for _, bad := range []string{"acc_9_abc", "tag_0_abc", "acc_0_bad-suffix", "acc_x_abc"} {
		_, err := env.eng.UpdateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+bad, "PATCH", ""), bad, map[string]any{"name": "Nope"})
		if _, ok := errors.AsType[*NotFoundError](err); !ok {
			t.Fatalf("legacy %q err = %v", bad, err)
		}
	}
	// acc_0_del 删除第一个账户并改写投影。
	var ordered2 []string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		rows, err := loadSpecRows(env.ctx, tx, accountProjectionSpec(), testUser1)
		if err != nil {
			return err
		}
		for _, row := range rows {
			ordered2 = append(ordered2, stringValue(row["syncId"]))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	firstAccount := ordered2[0]
	if _, err := env.eng.DeleteAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/acc_0_del", "DELETE", ""), "acc_0_del"); err != nil {
		t.Fatalf("legacy delete account: %v", err)
	}
	if _, ok := env.projectionRow("user_account_projection", "user_id", testUser1, firstAccount); ok {
		t.Fatal("deleted legacy account row still present")
	}

	// 分类与标签 legacy 更新/删除同样可用。
	catMeta, err := env.eng.CreateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", ""), map[string]any{"name": "Food", "kind": "expense", "level": 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/cat_0_leg", "PATCH", ""), "cat_0_leg", map[string]any{"name": "Meals"}); err != nil {
		t.Fatalf("legacy category: %v", err)
	}
	if _, ok := env.projectionRow("user_category_projection", "user_id", testUser1, "cat_0_leg"); !ok {
		t.Fatal("legacy category rewrite missing")
	}
	if _, ok := env.projectionRow("user_category_projection", "user_id", testUser1, *catMeta.EntityID); ok {
		t.Fatal("old category syncId still present")
	}
	if _, err := env.eng.DeleteCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/cat_0_leg", "DELETE", ""), "cat_0_leg"); err != nil {
		t.Fatalf("legacy category delete: %v", err)
	}
	tagMeta, err := env.eng.CreateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags", "POST", ""), map[string]any{"name": "T"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags/tag_0_leg", "PATCH", ""), "tag_0_leg", map[string]any{"name": "T2"}); err != nil {
		t.Fatalf("legacy tag: %v", err)
	}
	if row, ok := env.tagRow(testUser1, "tag_0_leg"); !ok || row["name"] != "T2" {
		t.Fatalf("legacy tag row = %+v ok=%v", row, ok)
	}
	if _, ok := env.tagRow(testUser1, *tagMeta.EntityID); ok {
		t.Fatal("old tag syncId still present")
	}

	// 单笔交易 legacy 仍 404。
	txMeta, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), txCreatePayload())
	if err != nil {
		t.Fatal(err)
	}
	var nf *NotFoundError
	if _, err := env.eng.UpdateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/tx_0_x", "PATCH", ""), "tx_0_x", map[string]any{"note": "x"}); !errors.As(err, &nf) {
		t.Fatalf("single tx legacy PATCH must 404, got %v", err)
	}
	if _, err := env.eng.DeleteTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/tx_0_x", "DELETE", ""), "tx_0_x", map[string]any{}); !errors.As(err, &nf) {
		t.Fatalf("single tx legacy DELETE must 404, got %v", err)
	}
	_ = txMeta

	// 批量删除 legacy：按 snapshot 顺序（happened_at DESC）定位下标 1。
	t1, _ := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-01T00:00:00+00:00",
	})
	t2, _ := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 2.0, "happened_at": "2026-05-02T00:00:00+00:00",
	})
	t3, _ := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), map[string]any{
		"tx_type": "expense", "amount": 3.0, "happened_at": "2026-05-03T00:00:00+00:00",
	})
	res, err := env.eng.BatchDeleteTransactions(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/batch/delete", "POST", ""),
		batchDeleteDTO(0, []string{"tx_1_legacy"}))
	if err != nil {
		t.Fatalf("batch delete legacy: %v", err)
	}
	if len(res.DeletedTxIDs) != 1 || res.DeletedTxIDs[0] != "tx_1_legacy" {
		t.Fatalf("legacy batch delete result = %+v", res)
	}
	if _, _, ok := env.txRow(testLedgerI, *t2.EntityID); ok {
		t.Fatal("index 1 tx was not deleted")
	}
	if _, _, ok := env.txRow(testLedgerI, *t1.EntityID); !ok {
		t.Fatal("index 2 tx unexpectedly deleted")
	}
	if _, _, ok := env.txRow(testLedgerI, *t3.EntityID); !ok {
		t.Fatal("index 0 tx unexpectedly deleted")
	}
	last = env.lastChange()
	if last.Action != "delete" || last.SyncID != *t2.EntityID {
		t.Fatalf("legacy batch delete change = %+v", last)
	}
}

func TestUpdateEntityWireExactKeysAndFingerprintVector(t *testing.T) {
	env := newTestEnv(t)
	acc, err := env.eng.CreateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", ""), map[string]any{
		"name": "Cash", "account_type": nil, "currency": nil, "initial_balance": 0.0,
		"note": nil, "credit_limit": nil, "billing_day": nil, "payment_due_day": nil,
		"bank_name": nil, "card_last_four": nil, "hidden": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateAccount(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+*acc.EntityID, "PATCH", ""), *acc.EntityID, map[string]any{"name": "Wallet"}); err != nil {
		t.Fatal(err)
	}
	last := env.lastChange()
	wantAcc := map[string]bool{
		"syncId": true, "name": true, "initialBalance": true, "hidden": true, "excludeFromTotal": true,
		"createdByUserId": true, "updatedByUserId": true,
	}
	if len(last.Payload) != len(wantAcc) {
		t.Fatalf("account update wire keys = %v want %v", last.Payload, wantAcc)
	}
	for k := range wantAcc {
		if _, ok := last.Payload[k]; !ok {
			t.Fatalf("account update wire missing %q: %v", k, last.Payload)
		}
	}
	// category update wire 剔除 nil 可选键。
	cat, err := env.eng.CreateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", ""), map[string]any{"name": "Food", "kind": "expense", "level": 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+*cat.EntityID, "PATCH", ""), *cat.EntityID, map[string]any{"name": "Meals"}); err != nil {
		t.Fatal(err)
	}
	last = env.lastChange()
	// Material 分类默认 icon 已补齐，wire 中的 icon 是合法非 null 值；
	// 其余可选键仍为 nil → 必须从更新事件里剔除。
	if icon, ok := last.Payload["icon"].(string); !ok || icon != "circle" {
		t.Fatalf("category update wire icon = %v want material default circle", last.Payload["icon"])
	}
	for _, k := range []string{"iconType", "customIconPath", "iconCloudFileId", "iconCloudSha256", "parentSyncId", "parentName", "sortOrder"} {
		if _, has := last.Payload[k]; has {
			t.Fatalf("category update wire leaked nil key %q: %v", k, last.Payload)
		}
	}
	for _, k := range []string{"syncId", "name", "kind", "level", "createdByUserId", "updatedByUserId"} {
		if _, ok := last.Payload[k]; !ok {
			t.Fatalf("category update wire missing %q: %v", k, last.Payload)
		}
	}
	// tag update wire 剔除 nil color。
	tag, err := env.eng.CreateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags", "POST", ""), map[string]any{"name": "T"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateTag(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/tags/"+*tag.EntityID, "PATCH", ""), *tag.EntityID, map[string]any{"name": "T2"}); err != nil {
		t.Fatal(err)
	}
	last = env.lastChange()
	if len(last.Payload) != 2 {
		t.Fatalf("tag update wire keys = %v", last.Payload)
	}
	if _, ok := last.Payload["syncId"]; !ok {
		t.Fatal("tag update missing syncId")
	}
	if _, ok := last.Payload["color"]; ok {
		t.Fatal("tag update leaked nil color")
	}
	// budget update wire 剔除 nil categoryId。
	bgt, err := env.eng.CreateBudget(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/budgets", "POST", ""), map[string]any{"type": "total", "amount": 100.0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.eng.UpdateBudget(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/budgets/"+*bgt.EntityID, "PATCH", ""), *bgt.EntityID, map[string]any{"amount": 200.0}); err != nil {
		t.Fatal(err)
	}
	last = env.lastChange()
	if _, ok := last.Payload["categoryId"]; ok {
		t.Fatalf("budget update leaked nil categoryId: %v", last.Payload)
	}
	if last.Payload["enabled"] != true || last.Payload["amount"].(float64) != 200 {
		t.Fatalf("budget update wire values = %v", last.Payload)
	}

	// 指纹向量与 Python _hash_request 的结果比对（归一化后的 DTO）。
	hash, err := Fingerprint("PATCH", "/api/v1/write/ledgers/L01/meta", map[string]any{
		"base_change_id": 0, "currency": "USD", "ledger_name": "wallet",
	})
	if err != nil {
		t.Fatal(err)
	}
	if hash != "97402fba05aa5779df94be91d99444d8f1498868122998ad3af5583218893367" {
		t.Fatalf("normalized meta fingerprint = %s", hash)
	}
	if got := NormalizeLedgerCurrency(" usd "); got != "USD" {
		t.Fatalf("NormalizeLedgerCurrency = %q", got)
	}
	if got := NormalizeLedgerCurrency(nil); got != "CNY" {
		t.Fatalf("NormalizeLedgerCurrency(nil) = %q", got)
	}
	if name, err := NormalizeLedgerName("  wallet  "); err != nil || name != "wallet" {
		t.Fatalf("NormalizeLedgerName = %q err=%v", name, err)
	}
	if _, err := NormalizeLedgerName("   "); err == nil {
		t.Fatal("blank ledger name must fail")
	}
}
