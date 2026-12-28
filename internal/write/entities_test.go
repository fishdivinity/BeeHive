package write

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func (e *testEnv) userScope(ledgerExt, path, method, key string, roles ...string) Scope {
	return Scope{
		UserID:           testUser1,
		DeviceID:         "d-web",
		LedgerExternalID: ledgerExt,
		IdempotencyKey:   key,
		Method:           method,
		Path:             path,
		RequiredRoles:    roles,
	}
}

func (e *testEnv) projectionRow(table, scopeCol, scopeKey, syncID string) (map[string]any, bool) {
	e.t.Helper()
	var (
		row   map[string]any
		found bool
	)
	if err := e.st.WithTx(e.ctx, func(tx *sql.Tx) error {
		switch table {
		case "user_account_projection":
			row, _, found, _ = readProjectionPayload(e.ctx, tx, accountProjectionSpec(), scopeKey, syncID)
		case "user_category_projection":
			row, _, found, _ = readProjectionPayload(e.ctx, tx, categoryProjectionSpec(), scopeKey, syncID)
		case "read_budget_projection":
			row, _, found, _ = readProjectionPayload(e.ctx, tx, budgetProjectionSpec(), scopeKey, syncID)
		default:
			return errors.New("unknown table")
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return row, found
}

func TestAccountCreateRenameCascadeGuardAndDelete(t *testing.T) {
	env := newTestEnv(t)
	createSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", "acc-create")
	meta, err := env.eng.CreateAccount(env.ctx, createSc, map[string]any{
		"name": "Cash", "account_type": "cash", "currency": "CNY",
		"initial_balance": 10.0, "note": "main", "hidden": true,
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	accID := *meta.EntityID
	if !strings.HasPrefix(accID, "acc_") {
		t.Fatalf("account id = %s", accID)
	}
	row, ok := env.projectionRow("user_account_projection", "user_id", testUser1, accID)
	if !ok || row["name"] != "Cash" || row["type"] != "cash" || row["hidden"] != true || row["note"] != "main" {
		t.Fatalf("account row = %+v ok=%v", row, ok)
	}
	// 不区分大小写重名拒绝。
	if _, err := env.eng.CreateAccount(env.ctx, createSc, map[string]any{"name": " cash "}); err == nil {
		t.Fatal("duplicated account name must be rejected")
	}
	// 第二个账本用于验证跨账本 rename cascade。
	ledgerSc := env.userScope("", "/api/v1/write/ledgers", "POST", "")
	ledgerSc.Method = "POST"
	ledgerSc.LedgerExternalID = ""
	l2Meta, err := env.eng.CreateLedger(env.ctx, ledgerSc, map[string]any{"ledger_id": "L2", "ledger_name": "Second"})
	if err != nil {
		t.Fatalf("create L2: %v", err)
	}
	_ = l2Meta
	l2InternalID := "L2"
	_ = env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT id FROM ledgers WHERE external_id='L2'`).Scan(&l2InternalID)
	})
	// 两个账本里各有引用该账户的交易。
	txPayload := func(name string) map[string]any {
		return map[string]any{
			"tx_type": "expense", "amount": 5.0, "happened_at": "2026-05-01T00:00:00+00:00",
			"account_name": "Cash", "account_id": accID,
		}
	}
	tx1Sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", "")
	tx1, err := env.eng.CreateTransaction(env.ctx, tx1Sc, txPayload("Cash"))
	if err != nil {
		t.Fatalf("create tx1: %v", err)
	}
	tx2Sc := env.userScope("L2", "/api/v1/write/ledgers/L2/transactions", "POST", "")
	tx2, err := env.eng.CreateTransaction(env.ctx, tx2Sc, map[string]any{
		"tx_type": "transfer", "amount": 5.0, "happened_at": "2026-05-01T00:00:00+00:00",
		"from_account_name": "Cash", "from_account_id": accID,
		"to_account_name": "Cash", "to_account_id": accID,
	})
	if err != nil {
		t.Fatalf("create tx2: %v", err)
	}
	// 改名级联（跨两个账本，按名字或 id 刷新）。
	updSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+accID, "PATCH", "")
	updMeta, err := env.eng.UpdateAccount(env.ctx, updSc, accID, map[string]any{"name": "Wallet"})
	if err != nil {
		t.Fatalf("update account: %v", err)
	}
	row, _ = env.projectionRow("user_account_projection", "user_id", testUser1, accID)
	if row["name"] != "Wallet" {
		t.Fatalf("account rename row = %+v", row)
	}
	for _, pair := range []struct{ ledgerID, txID string }{{testLedgerI, *tx1.EntityID}, {l2InternalID, *tx2.EntityID}} {
		tr, _, found := env.txRow(pair.ledgerID, pair.txID)
		if !found {
			t.Fatalf("cascade %s tx missing", pair.txID)
		}
		if pair.ledgerID == testLedgerI {
			if tr["accountName"] != "Wallet" {
				t.Fatalf("cascade expense tx = %+v", tr)
			}
		} else if tr["fromAccountName"] != "Wallet" || tr["toAccountName"] != "Wallet" {
			t.Fatalf("cascade %s tx = %+v found=%v", pair.txID, tr, found)
		}
	}
	all := env.changes()
	if all[len(all)-1].Seq != updMeta.NewChangeID {
		t.Fatalf("rename meta cursor %d must equal last emitted %d", updMeta.NewChangeID, all[len(all)-1].Seq)
	}
	if all[len(all)-1].EntityType != "transaction" || all[len(all)-1].Action != "upsert" {
		t.Fatalf("last rename event must be transaction re-emit: %+v", all[len(all)-1])
	}
	// 有引用交易时禁止删除。
	delSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts/"+accID, "DELETE", "")
	_, err = env.eng.DeleteAccount(env.ctx, delSc, accID)
	requireValidation(t, err)
	if !strings.Contains(err.Error(), "account has linked transactions") {
		t.Fatalf("delete guard message = %v", err)
	}
	// 删除两笔交易后可删账户。
	delTxSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/"+*tx1.EntityID, "DELETE", "")
	if _, err := env.eng.DeleteTransaction(env.ctx, delTxSc, *tx1.EntityID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	delTx2Sc := env.userScope("L2", "/api/v1/write/ledgers/L2/transactions/"+*tx2.EntityID, "DELETE", "")
	if _, err := env.eng.DeleteTransaction(env.ctx, delTx2Sc, *tx2.EntityID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	delMeta, err := env.eng.DeleteAccount(env.ctx, delSc, accID)
	if err != nil {
		t.Fatalf("delete account: %v", err)
	}
	if _, ok := env.projectionRow("user_account_projection", "user_id", testUser1, accID); ok {
		t.Fatal("account projection still present")
	}
	last := env.changes()[len(env.changes())-1]
	if last.Action != "delete" || last.Seq != delMeta.NewChangeID || len(last.Payload) != 0 {
		t.Fatalf("account delete change = %+v", last)
	}
	if env.count(`SELECT COUNT(*) FROM entity WHERE scope_key=? AND entity_type='account' AND sync_id=? AND deleted=1`, testUser1, accID) != 1 {
		t.Fatal("account entity not marked deleted")
	}
}

func TestCategoryHierarchyParentLegacyRenameAndGuards(t *testing.T) {
	env := newTestEnv(t)
	createCat := func(payload map[string]any) *CommitMeta {
		sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", "")
		meta, err := env.eng.CreateCategory(env.ctx, sc, payload)
		if err != nil {
			t.Fatalf("create category %v: %v", payload, err)
		}
		return meta
	}
	root := createCat(map[string]any{"name": "Food", "kind": "expense", "level": 1})
	rootID := *root.EntityID
	child := createCat(map[string]any{
		"name": "Lunch", "kind": "expense", "level": 2,
		"parent_sync_id": rootID, "parent_name": "Food",
	})
	childID := *child.EntityID
	legacyChild := createCat(map[string]any{
		"name": "Dinner", "kind": "expense", "level": 2,
		"parent_name": "Food",
	})
	legacyID := *legacyChild.EntityID
	row, _ := env.projectionRow("user_category_projection", "user_id", testUser1, childID)
	if row["parentSyncId"] != rootID || row["parentName"] != "Food" || row["level"] != int64(2) {
		t.Fatalf("child row = %+v", row)
	}
	legacyRow, _ := env.projectionRow("user_category_projection", "user_id", testUser1, legacyID)
	if legacyRow["parentSyncId"] != rootID || legacyRow["parentName"] != "Food" {
		t.Fatalf("legacy parentName resolution row = %+v", legacyRow)
	}
	// 未知父分类拒绝；有子分类时不能改 kind/父级。
	if _, err := env.eng.CreateCategory(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", ""),
		map[string]any{"name": "Bad", "kind": "expense", "level": 2, "parent_name": "NoSuch"}); err == nil {
		t.Fatal("invalid parent must be rejected")
	} else {
		requireValidation(t, err)
	}
	updRootSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+rootID, "PATCH", "")
	if _, err := env.eng.UpdateCategory(env.ctx, updRootSc, rootID, map[string]any{"kind": "income"}); err == nil {
		t.Fatal("changing kind with children must be rejected")
	} else {
		requireValidation(t, err)
	}
	// 两个账本里的交易引用分类。
	txPayload := map[string]any{
		"tx_type": "expense", "amount": 8.0, "happened_at": "2026-05-01T00:00:00+00:00",
		"category_id": rootID, "category_name": "Food", "category_kind": "expense",
	}
	tx1, err := env.eng.CreateTransaction(env.ctx, env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions", "POST", ""), txPayload)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.eng.CreateLedger(env.ctx, env.userScope("", "/api/v1/write/ledgers", "POST", ""), map[string]any{"ledger_id": "L2", "ledger_name": "Second"})
	if err != nil {
		t.Fatal(err)
	}
	l2InternalID := "L2"
	_ = env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT id FROM ledgers WHERE external_id='L2'`).Scan(&l2InternalID)
	})
	tx2, err := env.eng.CreateTransaction(env.ctx, env.userScope("L2", "/api/v1/write/ledgers/L2/transactions", "POST", ""), txPayload)
	if err != nil {
		t.Fatal(err)
	}
	// 父分类改名：子分类 parentName 更新、交易投影跨账本更新、事件顺序先分类后交易。
	updMeta, err := env.eng.UpdateCategory(env.ctx, updRootSc, rootID, map[string]any{"name": "Meals"})
	if err != nil {
		t.Fatalf("rename category: %v", err)
	}
	row, _ = env.projectionRow("user_category_projection", "user_id", testUser1, rootID)
	if row["name"] != "Meals" || row["kind"] != "expense" {
		t.Fatalf("root after update = %+v", row)
	}
	for _, cid := range []string{childID, legacyID} {
		cr, _ := env.projectionRow("user_category_projection", "user_id", testUser1, cid)
		if cr["parentName"] != "Meals" || cr["parentSyncId"] != rootID {
			t.Fatalf("child %s cascade = %+v", cid, cr)
		}
	}
	for _, pair := range []struct{ ledgerID, txID string }{{testLedgerI, *tx1.EntityID}, {l2InternalID, *tx2.EntityID}} {
		tr, _, found := env.txRow(pair.ledgerID, pair.txID)
		if !found || tr["categoryName"] != "Meals" || tr["categoryKind"] != "expense" {
			t.Fatalf("tx cascade %s = %+v", pair.txID, tr)
		}
	}
	all := env.changes()
	if all[len(all)-1].Seq != updMeta.NewChangeID {
		t.Fatalf("category update cursor = %d last = %d", updMeta.NewChangeID, all[len(all)-1].Seq)
	}
	if all[len(all)-1].EntityType != "transaction" {
		t.Fatalf("expected trailing tx re-emit: %+v", all[len(all)-1])
	}
	// 子分类存在时拒绝删除父分类。
	delRootSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+rootID, "DELETE", "")
	if _, err := env.eng.DeleteCategory(env.ctx, delRootSc, rootID); err == nil {
		t.Fatal("parent with children must not delete")
	} else {
		requireValidation(t, err)
	}
	// 删除一个子分类（无引用交易）。
	delChildSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+childID, "DELETE", "")
	if _, err := env.eng.DeleteCategory(env.ctx, delChildSc, childID); err != nil {
		t.Fatalf("delete child: %v", err)
	}
	if _, ok := env.projectionRow("user_category_projection", "user_id", testUser1, childID); ok {
		t.Fatal("child category still present")
	}
	// 有交易引用时拒绝删除。
	delLegacySc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+legacyID, "DELETE", "")
	if _, err := env.eng.DeleteCategory(env.ctx, delLegacySc, legacyID); err != nil {
		t.Fatalf("delete unreferenced legacy child: %v", err)
	}
	delTx1 := env.userScope(testLedger, "/api/v1/write/ledgers/L1/transactions/"+*tx1.EntityID, "DELETE", "")
	if _, err := env.eng.DeleteTransaction(env.ctx, delTx1, *tx1.EntityID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	delTx2 := env.userScope("L2", "/api/v1/write/ledgers/L2/transactions/"+*tx2.EntityID, "DELETE", "")
	if _, err := env.eng.DeleteTransaction(env.ctx, delTx2, *tx2.EntityID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	// childID 删除后所有子分类都没了，可删除父分类。
	if _, err := env.eng.DeleteCategory(env.ctx, delRootSc, rootID); err != nil {
		t.Fatalf("delete root: %v", err)
	}
}

func TestBudgetRulesAndLedgerMetaAndDelete(t *testing.T) {
	env := newTestEnv(t)
	createBgt := func(payload map[string]any) (*CommitMeta, error) {
		sc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/budgets", "POST", "")
		return env.eng.CreateBudget(env.ctx, sc, payload)
	}
	meta, err := createBgt(map[string]any{"type": "total", "amount": 500.0, "period": "weird", "start_day": 5, "enabled": false})
	if err != nil {
		t.Fatalf("create total budget: %v", err)
	}
	bgtID := *meta.EntityID
	row, ok := env.projectionRow("read_budget_projection", "ledger_id", testLedgerI, bgtID)
	if !ok || row["type"] != "total" || row["period"] != "monthly" || row["startDay"] != int64(5) || row["enabled"] != false {
		t.Fatalf("budget row = %+v ok=%v", row, ok)
	}
	last := env.changes()[len(env.changes())-1]
	if last.Payload["ledgerSyncId"] != testLedger {
		t.Fatalf("budget wire missing ledgerSyncId: %+v", last.Payload)
	}
	if _, err := createBgt(map[string]any{"type": "total", "amount": 10.0}); err == nil {
		t.Fatal("second total budget must be rejected")
	} else {
		requireValidation(t, err)
	}
	if _, err := createBgt(map[string]any{"type": "category", "amount": 10.0}); err == nil {
		t.Fatal("category budget without category_id must be rejected")
	} else {
		requireValidation(t, err)
	}
	catBudget, err := createBgt(map[string]any{"type": "category", "category_id": "cat1", "amount": 100.0, "period": "weekly"})
	if err != nil {
		t.Fatalf("create category budget: %v", err)
	}
	if _, err := createBgt(map[string]any{"type": "category", "category_id": "cat1", "amount": 20.0}); err == nil {
		t.Fatal("duplicate category budget must be rejected")
	} else {
		requireValidation(t, err)
	}
	if _, err := createBgt(map[string]any{"type": "category", "category_id": "cat2", "amount": 0}); err == nil {
		t.Fatal("amount <= 0 must be rejected")
	} else {
		requireValidation(t, err)
	}
	if _, err := createBgt(map[string]any{"type": "category", "category_id": "cat3", "amount": 10.0, "start_day": 29}); err == nil {
		t.Fatal("start_day out of range must be rejected")
	} else {
		requireValidation(t, err)
	}
	updBgt := env.userScope(testLedger, "/api/v1/write/ledgers/L1/budgets/"+bgtID, "PATCH", "")
	if _, err := env.eng.UpdateBudget(env.ctx, updBgt, bgtID, map[string]any{"amount": 800.0, "period": "yearly", "start_day": 3, "enabled": true}); err != nil {
		t.Fatalf("update budget: %v", err)
	}
	row, _ = env.projectionRow("read_budget_projection", "ledger_id", testLedgerI, bgtID)
	if row["amount"].(float64) != 800 || row["period"] != "yearly" || row["startDay"] != int64(3) || row["enabled"] != true {
		t.Fatalf("updated budget row = %+v", row)
	}
	updLast := env.changes()[len(env.changes())-1]
	if updLast.Payload["ledgerSyncId"] != testLedger {
		t.Fatalf("budget update must backfill ledgerSyncId: %+v", updLast.Payload)
	}
	if _, err := env.eng.UpdateBudget(env.ctx, updBgt, bgtID, map[string]any{"amount": -1.0}); err == nil {
		t.Fatal("negative update amount must fail")
	} else {
		requireValidation(t, err)
	}
	delBgt := env.userScope(testLedger, "/api/v1/write/ledgers/L1/budgets/"+*catBudget.EntityID, "DELETE", "")
	if _, err := env.eng.DeleteBudget(env.ctx, delBgt, *catBudget.EntityID); err != nil {
		t.Fatalf("delete budget: %v", err)
	}
	if _, ok := env.projectionRow("read_budget_projection", "ledger_id", testLedgerI, *catBudget.EntityID); ok {
		t.Fatal("budget still present after delete")
	}

	// 账本元信息 + 币种重算。
	ledgerSc := env.userScope("", "/api/v1/write/ledgers", "POST", "")
	createMeta, err := env.eng.CreateLedger(env.ctx, ledgerSc, map[string]any{"ledger_id": "META", "ledger_name": "MetaLedger", "currency": "USD", "month_start_day": 2})
	if err != nil {
		t.Fatalf("create ledger META: %v", err)
	}
	if createMeta.LedgerID != "META" || *createMeta.EntityID != "META" || createMeta.BaseChangeID != 0 {
		t.Fatalf("create ledger meta = %+v", createMeta)
	}
	if _, err := env.eng.CreateLedger(env.ctx, ledgerSc, map[string]any{"ledger_id": "META", "ledger_name": "Dup"}); err == nil {
		t.Fatal("duplicate ledger id must conflict")
	} else {
		if _, ok := errors.AsType[*ConflictError](err); !ok {
			t.Fatalf("expected ConflictError, got %v", err)
		}
	}
	// 在 META 下创建两笔交易：一笔显式 USD，一笔缺 currencyCode（沿用旧本位 USD）。
	txSc := env.userScope("META", "/api/v1/write/ledgers/META/transactions", "POST", "")
	txExplicit, err := env.eng.CreateTransaction(env.ctx, txSc, map[string]any{
		"tx_type": "expense", "amount": 100.0, "happened_at": "2026-05-01T00:00:00+00:00",
		"currency_code": "USD", "native_amount": 100.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	txImplicit, err := env.eng.CreateTransaction(env.ctx, txSc, map[string]any{
		"tx_type": "expense", "amount": 50.0, "happened_at": "2026-05-02T00:00:00+00:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 写入汇率缓存：1 CNY = 0.5 USD（测试只读缓存，不走网络）。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO exchange_rate_cache(base_currency, rate_date, source, payload_json, fetched_at)
			VALUES ('CNY', '2026-05-01', 'stub', '{"USD":"0.5"}', ?)`, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	metaSc := env.userScope("META", "/api/v1/write/ledgers/META/meta", "PATCH", "")
	metaUpd, err := env.eng.UpdateLedgerMeta(env.ctx, metaSc, map[string]any{
		"ledger_name": "Renamed", "currency": "CNY", "month_start_day": 4,
	})
	if err != nil {
		t.Fatalf("update ledger meta: %v", err)
	}
	var name, currency string
	var month int
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		var lid string
		if err := tx.QueryRowContext(env.ctx, `SELECT id FROM ledgers WHERE external_id='META'`).Scan(&lid); err != nil {
			return err
		}
		return tx.QueryRowContext(env.ctx, `SELECT name, currency, month_start_day FROM ledgers WHERE id=?`, lid).Scan(&name, &currency, &month)
	}); err != nil {
		t.Fatal(err)
	}
	if name != "Renamed" || currency != "CNY" || month != 4 {
		t.Fatalf("ledger row after meta update = %s %s %d", name, currency, month)
	}
	// 找到 META 内部 id 读交易投影。
	var metaLedgerID string
	_ = env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT id FROM ledgers WHERE external_id='META'`).Scan(&metaLedgerID)
	})
	rowExp, _, found := env.txRow(metaLedgerID, *txExplicit.EntityID)
	if !found || rowExp["currencyCode"] != "USD" || rowExp["nativeAmount"].(float64) != 200 {
		t.Fatalf("explicit tx recalc = %+v", rowExp)
	}
	rowImp, _, found := env.txRow(metaLedgerID, *txImplicit.EntityID)
	if !found || rowImp["currencyCode"] != "USD" || rowImp["nativeAmount"].(float64) != 100 {
		t.Fatalf("implicit tx recalc = %+v", rowImp)
	}
	last = env.changes()[len(env.changes())-1]
	if last.Seq != metaUpd.NewChangeID || last.EntityType != "transaction" {
		t.Fatalf("ledger meta update cursor/event = meta=%+v last=%+v", metaUpd, last)
	}
	// absent 键不产生变更；ledger_name:null 拒绝。
	noop, err := env.eng.UpdateLedgerMeta(env.ctx, metaSc, map[string]any{"month_start_day": nil})
	if err != nil {
		t.Fatalf("meta null month_start_day: %v", err)
	}
	if noop.NewChangeID != metaUpd.NewChangeID {
		t.Fatalf("no-op meta update must keep latest cursor: %+v", noop)
	}
	if _, err := env.eng.UpdateLedgerMeta(env.ctx, metaSc, map[string]any{"ledger_name": nil}); err == nil {
		t.Fatal("null ledger_name must fail")
	} else {
		requireValidation(t, err)
	}
	// 幂等键回放。
	keySc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/accounts", "POST", "ledger-replay-key")
	first, err := env.eng.CreateAccount(env.ctx, keySc, map[string]any{"name": "IdemAcc"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := env.eng.CreateAccount(env.ctx, keySc, map[string]any{"name": "IdemAcc"})
	if err != nil || !second.IdempotencyReplayed || second.NewChangeID != first.NewChangeID {
		t.Fatalf("account idempotency replay = %+v err=%v", second, err)
	}
	if _, err := env.eng.CreateAccount(env.ctx, keySc, map[string]any{"name": "Other"}); !errors.Is(err, ErrIdempotencyReused) {
		t.Fatalf("account idempotency changed payload err = %v", err)
	}

	// 删除账本 META：墓碑 + 投影清理 + 成员清理 + 历史清理（保留墓碑）+ 附件行删除。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `INSERT INTO attachment_files(id, ledger_id, user_id, sha256, size_bytes, storage_path, attachment_kind, created_at)
			VALUES ('af1', ?, ?, 'sha', 1, 'nonexistent-test-file', 'transaction', ?)`, metaLedgerID, testUser1, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	delSc := env.userScope("META", "/api/v1/write/ledgers/META", "DELETE", "")
	delMeta, err := env.eng.DeleteLedger(env.ctx, delSc)
	if err != nil {
		t.Fatalf("delete ledger: %v", err)
	}
	if delMeta.LedgerID != "META" || delMeta.BaseChangeID != 0 || delMeta.NewChangeID == 0 {
		t.Fatalf("delete ledger meta = %+v", delMeta)
	}
	if env.count(`SELECT COUNT(*) FROM ledgers WHERE id=?`, metaLedgerID) != 1 {
		t.Fatal("ledger row must be retained (soft delete)")
	}
	if env.count(`SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id=?`, metaLedgerID) != 0 ||
		env.count(`SELECT COUNT(*) FROM read_budget_projection WHERE ledger_id=?`, metaLedgerID) != 0 {
		t.Fatal("ledger projections must be truncated")
	}
	if env.count(`SELECT COUNT(*) FROM attachment_files WHERE ledger_id=?`, metaLedgerID) != 0 {
		t.Fatal("ledger attachment rows must be deleted")
	}
	var tombSeq int64
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(env.ctx, `SELECT COUNT(*), MAX(seq) FROM change_log WHERE ledger_id=?`, metaLedgerID).Scan(&n, &tombSeq); err != nil {
			return err
		}
		if n != 1 {
			return errors.New("expected only tombstone change")
		}
		return nil
	}); err != nil {
		t.Fatalf("ledger change_log prune: %v", err)
	}
	if env.count(`SELECT COUNT(*) FROM change_log WHERE seq=? AND entity_type='ledger_snapshot' AND action='delete'`, tombSeq) != 1 {
		t.Fatal("tombstone change missing")
	}
	if env.count(`SELECT COUNT(*) FROM ledger_members WHERE ledger_id=? AND user_id<>?`, metaLedgerID, testUser1) != 0 {
		t.Fatal("non-owner members must be removed")
	}
	if env.count(`SELECT COUNT(*) FROM entity WHERE scope_key=? AND entity_type='ledger_snapshot' AND sync_id='META' AND deleted=1`, metaLedgerID) != 1 {
		t.Fatal("tombstone entity missing")
	}
	if _, err := env.eng.CreateTransaction(env.ctx, txSc, map[string]any{"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-03T00:00:00+00:00"}); !errors.Is(err, ErrLedgerNotFound) {
		t.Fatalf("write to deleted ledger err = %v", err)
	}
}

func TestExchangeRateOverridePutDelete(t *testing.T) {
	env := newTestEnv(t)
	sc := env.userScope("", "/api/v1/write/exchange-rate-overrides", "PUT", "")
	first, err := env.eng.PutExchangeRateOverride(env.ctx, sc, "usd", "cny", "7.2")
	if err != nil {
		t.Fatalf("put override: %v", err)
	}
	if first.BaseCurrency != "USD" || first.QuoteCurrency != "CNY" || first.Rate == nil || *first.Rate != "7.2" || !strings.HasPrefix(first.SyncID, "rate-") {
		t.Fatalf("override out = %+v", first)
	}
	var rate string
	var base, quote string
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(env.ctx, `SELECT base_currency, quote_currency, rate FROM user_exchange_rate_projection
			WHERE user_id=? AND sync_id=?`, testUser1, first.SyncID).Scan(&base, &quote, &rate)
	}); err != nil {
		t.Fatal(err)
	}
	if base != "USD" || quote != "CNY" || rate != "7.2" {
		t.Fatalf("override row = %s %s %s", base, quote, rate)
	}
	last := env.changes()[len(env.changes())-1]
	if last.Scope != "user" || last.EntityType != "exchange_rate_override" || last.SyncID != first.SyncID || last.Action != "upsert" {
		t.Fatalf("override change = %+v", last)
	}
	// 上游 sync_changes.payload_json 是 JSON 列（SQLAlchemy json.dumps 默认：", " / ": "）。
	if env.count(`SELECT COUNT(*) FROM change_log WHERE scope='user' AND ledger_id IS NULL AND entity_type='exchange_rate_override' AND payload LIKE '%"baseCurrency": "USD"%'`) != 1 {
		t.Fatal("override user-scope change missing or not ledger NULL")
	}
	// 同币对 PUT 复用 sync_id 并更新 rate。
	second, err := env.eng.PutExchangeRateOverride(env.ctx, sc, "USD", "CNY", "7.3")
	if err != nil {
		t.Fatal(err)
	}
	if second.SyncID != first.SyncID {
		t.Fatalf("same pair must reuse sync_id: %s vs %s", second.SyncID, first.SyncID)
	}
	if env.count(`SELECT COUNT(*) FROM user_exchange_rate_projection WHERE user_id=?`, testUser1) != 1 {
		t.Fatal("same pair must not create second projection row")
	}
	if _, err := env.eng.PutExchangeRateOverride(env.ctx, sc, "USD", "USD", "1"); err == nil {
		t.Fatal("same currency pair must fail")
	} else {
		requireValidation(t, err)
	}
	for _, bad := range []string{"abc", "0", "0.000001", "1e9", "1e10"} {
		if _, err := env.eng.PutExchangeRateOverride(env.ctx, sc, "EUR", "USD", bad); err == nil {
			t.Fatalf("bad rate %q must fail", bad)
		} else {
			requireValidation(t, err)
		}
	}
	delSc := env.userScope("", "/api/v1/write/exchange-rate-overrides", "DELETE", "")
	out, err := env.eng.DeleteExchangeRateOverride(env.ctx, delSc, "usd", "cny")
	if err != nil {
		t.Fatalf("delete override: %v", err)
	}
	if out.SyncID != first.SyncID || out.Rate != nil {
		t.Fatalf("delete override out = %+v", out)
	}
	if env.count(`SELECT COUNT(*) FROM user_exchange_rate_projection WHERE user_id=?`, testUser1) != 0 {
		t.Fatal("override projection not deleted")
	}
	last = env.changes()[len(env.changes())-1]
	if last.Action != "delete" || last.SyncID != first.SyncID || last.Scope != "user" {
		t.Fatalf("override delete change = %+v", last)
	}
	if _, err := env.eng.DeleteExchangeRateOverride(env.ctx, delSc, "USD", "CNY"); err == nil {
		t.Fatal("delete missing override must fail")
	}
}

var _ = context.Background
