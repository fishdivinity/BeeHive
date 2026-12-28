package read_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
	syncpkg "github.com/fishdivinity/beehive/internal/sync"
)

type testEnv struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	engine *syncpkg.Engine
	svc    *read.Service
	now    time.Time
}

//go:fix inline
func ptrS(v string) *string { return new(v) }

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/read.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	err = st.WithTx(ctx, func(tx *sql.Tx) error {
		ts := store.FormatTime(now)
		for _, row := range []struct{ id, email string }{
			{"u1", "u1@example.com"}, {"u2", "u2@example.com"},
		} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES (?, ?, 'x', 0, 1, ?)`, row.id, row.email, ts); err != nil {
				return err
			}
		}
		for _, row := range []struct{ device, user string }{{"d1", "u1"}, {"d2", "u2"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id,user_id,name,platform,last_seen_at,created_at)
				VALUES (?, ?, ?, 'app', ?, ?)`, row.device, row.user, row.device, ts, ts); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_profiles(user_id,display_name,avatar_version,primary_currency,updated_at)
			VALUES ('u1','Alice',0,'CNY',?), ('u2','Bob',0,NULL,?)`, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO exchange_rate_cache(
			base_currency,rate_date,source,payload_json,fetched_at)
			VALUES ('CNY','2026-06-20','test',?,?)`, `{"USD":"0.5"}`, ts); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed identity: %v", err)
	}
	engine, err := syncpkg.New(st, syncpkg.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("new sync engine: %v", err)
	}
	svc := read.New(st, read.WithClock(func() time.Time { return now }))
	return &testEnv{t: t, ctx: ctx, st: st, engine: engine, svc: svc, now: now}
}

func (e *testEnv) push(userID, deviceID string, changes ...syncpkg.PushChange) {
	e.t.Helper()
	for i := range changes {
		if changes[i].UpdatedAt.IsZero() {
			changes[i].UpdatedAt = e.now
		}
	}
	resp, err := e.engine.Push(e.ctx, userID, syncpkg.PushRequest{
		DeviceID: deviceID, Changes: changes, ReturnResults: true,
	})
	if err != nil {
		e.t.Fatalf("push failed: %v", err)
	}
	if resp.Rejected != 0 {
		e.t.Fatalf("push rejected=%d samples=%+v", resp.Rejected, resp.ConflictSamples)
	}
}

func pushChange(ledgerID *string, entityType, syncID, action string, payload map[string]any) syncpkg.PushChange {
	return syncpkg.PushChange{
		LedgerID: ledgerID, EntityType: entityType, EntitySyncID: syncID,
		Action: action, Payload: payload,
	}
}

func seedCoreData(e *testEnv) {
	e.t.Helper()
	ledgerID := "lg1"
	userGlobal := (*string)(nil)
	e.push("u1", "d1",
		pushChange(&ledgerID, "ledger", "lg1", "upsert", map[string]any{
			"syncId": "lg1", "ledgerName": "个人账本", "currency": "CNY", "monthStartDay": 10,
		}),
		pushChange(userGlobal, "account", "acc-cash", "upsert", map[string]any{
			"syncId": "acc-cash", "name": "现金", "type": "cash", "currency": "CNY", "initialBalance": 1000.0,
		}),
		pushChange(userGlobal, "account", "acc-credit", "upsert", map[string]any{
			"syncId": "acc-credit", "name": "信用卡", "type": "credit_card", "currency": "CNY", "initialBalance": -300.0,
		}),
		pushChange(userGlobal, "account", "acc-usd", "upsert", map[string]any{
			"syncId": "acc-usd", "name": "美元", "type": "bank_card", "currency": "USD", "initialBalance": 100.0,
		}),
		pushChange(userGlobal, "category", "cat-food", "upsert", map[string]any{
			"syncId": "cat-food", "name": "餐饮", "kind": "expense", "level": 1, "sortOrder": 2,
		}),
		pushChange(userGlobal, "category", "cat-lunch", "upsert", map[string]any{
			"syncId": "cat-lunch", "name": "午餐", "kind": "expense", "level": 2, "sortOrder": 1,
			"parentSyncId": "cat-food", "parentName": "餐饮",
		}),
		pushChange(userGlobal, "category", "cat-salary", "upsert", map[string]any{
			"syncId": "cat-salary", "name": "工资", "kind": "income", "level": 1, "sortOrder": 1,
		}),
		pushChange(userGlobal, "tag", "tag-food", "upsert", map[string]any{
			"syncId": "tag-food", "name": "餐饮标签", "color": "#ff0000",
		}),
		pushChange(&ledgerID, "budget", "b-total", "upsert", map[string]any{
			"syncId": "b-total", "type": "total", "amount": 500.0, "period": "monthly", "enabled": true,
		}),
		pushChange(&ledgerID, "budget", "b-food", "upsert", map[string]any{
			"syncId": "b-food", "type": "category", "categoryId": "cat-food",
			"amount": 200.0, "period": "monthly", "enabled": true,
		}),
		pushChange(&ledgerID, "transaction", "tx1", "upsert", map[string]any{
			"syncId": "tx1", "type": "expense", "amount": 100.0,
			"happenedAt": "2026-06-15T02:30:00Z", "note": "午餐,好吃",
			"categoryId": "cat-lunch", "categoryName": "午餐", "categoryKind": "expense",
			"accountId": "acc-cash", "accountName": "现金",
			"tags": "餐饮标签,外卖", "tagIds": []any{"tag-food"},
			"attachments":  []any{map[string]any{"cloudFileId": "f1", "fileName": "receipt,1.jpg"}},
			"currencyCode": "USD", "nativeAmount": 700.0,
		}),
		pushChange(&ledgerID, "transaction", "tx2", "upsert", map[string]any{
			"syncId": "tx2", "type": "expense", "amount": 50.0,
			"happenedAt": "2026-06-16T00:00:00Z", "note": "coffee",
			"categoryId": "cat-food", "categoryName": "餐饮", "categoryKind": "expense",
			"accountId": "acc-cash", "accountName": "现金",
			"excludeFromStats": true, "excludeFromBudget": true,
		}),
		pushChange(&ledgerID, "transaction", "tx3", "upsert", map[string]any{
			"syncId": "tx3", "type": "income", "amount": 1000.0,
			"happenedAt": "2026-06-10T00:00:00Z", "note": "工资",
			"categoryId": "cat-salary", "categoryName": "工资", "categoryKind": "income",
			"accountId": "acc-cash", "accountName": "现金",
		}),
		pushChange(&ledgerID, "transaction", "tx4", "upsert", map[string]any{
			"syncId": "tx4", "type": "transfer", "amount": 200.0,
			"happenedAt": "2026-06-17T00:00:00Z", "note": "还卡",
			"accountId": "acc-cash", "accountName": "现金",
			"fromAccountId": "acc-cash", "fromAccountName": "现金",
			"toAccountId": "acc-credit", "toAccountName": "信用卡",
		}),
		pushChange(userGlobal, "exchange_rate_override", "rate-usd", "upsert", map[string]any{
			"syncId": "rate-usd", "baseCurrency": "CNY", "quoteCurrency": "USD",
			"rate": "7.5", "updatedAt": "2026-06-01T00:00:00+00:00",
		}),
	)
	// u2 自己的账本，用于隔离与共享可见性测试。
	ledger2 := "lg2"
	userGlobal2 := (*string)(nil)
	e.push("u2", "d2",
		pushChange(&ledger2, "ledger", "lg2", "upsert", map[string]any{
			"syncId": "lg2", "ledgerName": "u2账本", "currency": "CNY",
		}),
		pushChange(userGlobal2, "account", "u2-cash", "upsert", map[string]any{
			"syncId": "u2-cash", "name": "u2现金", "type": "cash", "currency": "CNY", "initialBalance": 50.0,
		}),
		pushChange(userGlobal2, "category", "u2cat", "upsert", map[string]any{
			"syncId": "u2cat", "name": "u2分类", "kind": "expense", "level": 1, "sortOrder": 1,
		}),
		pushChange(userGlobal2, "tag", "u2tag", "upsert", map[string]any{
			"syncId": "u2tag", "name": "u2标签", "color": "#00ff00",
		}),
		pushChange(&ledger2, "transaction", "u2tx", "upsert", map[string]any{
			"syncId": "u2tx", "type": "expense", "amount": 999.0,
			"happenedAt": "2026-06-11T00:00:00Z", "categoryId": "u2cat",
			"categoryName": "u2分类", "categoryKind": "expense",
			"tags": "u2标签", "tagIds": []any{"u2tag"},
			"accountId": "u2-cash", "accountName": "u2现金",
		}),
	)
}

func TestReadCoreEndToEnd(t *testing.T) {
	env := newTestEnv(t)
	seedCoreData(env)
	ctx := env.ctx

	// --- 隔离：u2 还没被邀请进 lg1 时看不到 u1 的账本/交易 ---
	u2Ledgers, err := env.svc.ListLedgers(ctx, "u2")
	if err != nil {
		t.Fatal(err)
	}
	if len(u2Ledgers) != 1 || u2Ledgers[0].LedgerID != "lg2" || u2Ledgers[0].Role != "owner" {
		t.Fatalf("u2 isolated ledgers = %+v", u2Ledgers)
	}
	if _, err := env.svc.GetLedger(ctx, "u2", "lg1"); !errors.Is(err, read.ErrLedgerNotFound) {
		t.Fatalf("u2 before membership err = %v", err)
	}

	// --- 账本列表 / 详情 / summary ---
	ledgers, err := env.svc.ListLedgers(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ledgers) != 1 {
		t.Fatalf("u1 ledgers = %+v", ledgers)
	}
	lg := ledgers[0]
	if lg.LedgerID != "lg1" || lg.LedgerName != "个人账本" || lg.Currency != "CNY" ||
		lg.MonthStartDay != 10 || lg.Role != "owner" || lg.IsShared || lg.MemberCount != 1 {
		t.Fatalf("ledger = %+v", lg)
	}
	if lg.TransactionCount != 4 || lg.IncomeTotal != 1000 || lg.ExpenseTotal != 700 || lg.Balance != 250 {
		t.Fatalf("ledger totals = %+v", lg)
	}
	if !strings.HasSuffix(lg.ExportedAt, "+00:00") || !strings.HasSuffix(lg.UpdatedAt, "+00:00") {
		t.Fatalf("ledger timestamps = %q %q", lg.ExportedAt, lg.UpdatedAt)
	}
	detail, err := env.svc.GetLedger(ctx, "u1", "lg1")
	if err != nil {
		t.Fatal(err)
	}
	if detail.SourceChangeID <= 0 || detail.TransactionCount != 4 {
		t.Fatalf("detail = %+v", detail)
	}
	summary, err := env.svc.GetSummary(ctx, "u1", "lg1")
	if err != nil {
		t.Fatal(err)
	}
	if summary.TransactionCount != 4 || summary.IncomeTotal != 1000 || summary.ExpenseTotal != 700 ||
		summary.Balance != 250 || summary.LatestHappenedAt == nil ||
		*summary.LatestHappenedAt != "2026-06-17T00:00:00+00:00" {
		t.Fatalf("summary = %+v", summary)
	}
	if _, err := env.svc.GetLedger(ctx, "u1", "missing"); !errors.Is(err, read.ErrLedgerNotFound) {
		t.Fatalf("missing ledger err = %v", err)
	}

	// --- 账本内交易分页/过滤/含端点 ---
	txs, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(txs) != 4 || txs[0].ID != "tx4" || txs[1].ID != "tx2" || txs[2].ID != "tx1" || txs[3].ID != "tx3" {
		t.Fatalf("tx order = %+v", txs)
	}
	tx1 := txs[2]
	if tx1.TxType != "expense" || tx1.Amount != 100 || tx1.HappenedAt != "2026-06-15T02:30:00+00:00" ||
		tx1.CategoryID == nil || *tx1.CategoryID != "cat-lunch" || tx1.CategoryName == nil || *tx1.CategoryName != "午餐" ||
		len(tx1.TagsList) != 2 || tx1.TagsList[0] != "餐饮标签" || tx1.TagsList[1] != "外卖" ||
		len(tx1.TagIDs) != 1 || tx1.TagIDs[0] != "tag-food" || len(tx1.Attachments) != 1 ||
		tx1.Attachments[0]["fileName"] != "receipt,1.jpg" || tx1.CurrencyCode == nil || *tx1.CurrencyCode != "USD" ||
		tx1.NativeAmount == nil || *tx1.NativeAmount != 700 || tx1.ExcludeFromStats || tx1.ExcludeFromBudget {
		t.Fatalf("tx1 = %+v", tx1)
	}
	if tx1.CreatedByEmail == nil || *tx1.CreatedByEmail != "u1@example.com" ||
		tx1.CreatedByDisplayName == nil || *tx1.CreatedByDisplayName != "Alice" {
		t.Fatalf("tx1 owner identity = %+v", tx1)
	}
	if txs[1].ExcludeFromStats != true || txs[1].ExcludeFromBudget != true || txs[1].Attachments != nil {
		t.Fatalf("tx2 flags = %+v", txs[1])
	}
	if txs[3].TagsList == nil || txs[3].TagIDs == nil {
		t.Fatalf("empty tags/tag_ids must be [] not nil: %+v", txs[3])
	}
	expenses, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{TxType: "expense"})
	if err != nil || len(expenses) != 2 || expenses[0].ID != "tx2" {
		t.Fatalf("filtered expenses = %+v err=%v", expenses, err)
	}
	search, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Q: "coffee"})
	if err != nil || len(search) != 1 || search[0].ID != "tx2" {
		t.Fatalf("search = %+v err=%v", search, err)
	}
	start := time.Date(2026, 6, 15, 2, 30, 0, 0, time.UTC)
	end := start
	between, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{StartAt: &start, EndAt: &end})
	if err != nil || len(between) != 1 || between[0].ID != "tx1" {
		t.Fatalf("inclusive bounds = %+v err=%v", between, err)
	}
	paged, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Limit: new(1), Offset: 1})
	if err != nil || len(paged) != 1 || paged[0].ID != "tx2" {
		t.Fatalf("paged = %+v err=%v", paged, err)
	}
	if _, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Limit: new(3000)}); !errors.Is(err, read.ErrInvalidLimit) {
		t.Fatalf("invalid limit err = %v", err)
	}
	for _, bad := range []int{0, -1, 2001} {
		if _, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Limit: new(bad)}); !errors.Is(err, read.ErrInvalidLimit) {
			t.Fatalf("ledger limit %d err = %v", bad, err)
		}
	}
	if _, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Offset: -1}); !errors.Is(err, read.ErrInvalidOffset) {
		t.Fatalf("ledger offset err = %v", err)
	}
	for _, ok := range []int{1, 2000} {
		if _, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Limit: new(ok)}); err != nil {
			t.Fatalf("ledger boundary limit %d err = %v", ok, err)
		}
	}
	emptyTx, err := env.svc.ListTransactions(ctx, "u1", "lg1", read.LedgerTransactionFilter{Q: "没有这条"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(emptyTx); string(raw) != "[]" {
		t.Fatalf("empty tx JSON = %s", raw)
	}

	// --- 账本内账户/分类/标签/预算 ---
	accounts, err := env.svc.ListAccounts(ctx, "u1", "lg1")
	if err != nil || len(accounts) != 3 {
		t.Fatalf("accounts = %+v err=%v", accounts, err)
	}
	var cashAccount read.ReadAccountOut
	for _, account := range accounts {
		if account.ID == "acc-cash" {
			cashAccount = account
		}
	}
	if cashAccount.Name != "现金" || cashAccount.InitialBalance == nil || *cashAccount.InitialBalance != 1000 ||
		cashAccount.LedgerID == nil || *cashAccount.LedgerID != "lg1" || *cashAccount.LedgerName != "个人账本" ||
		cashAccount.AccountType == nil || *cashAccount.AccountType != "cash" {
		t.Fatalf("cash account = %+v", cashAccount)
	}
	categories, err := env.svc.ListCategories(ctx, "u1", "lg1")
	if err != nil || len(categories) != 3 {
		t.Fatalf("categories = %+v err=%v", categories, err)
	}
	if categories[0].Kind != "expense" || categories[0].SortOrder != 1 || categories[0].Name != "午餐" ||
		categories[0].ParentSyncID == nil || *categories[0].ParentSyncID != "cat-food" {
		t.Fatalf("category 0 = %+v", categories[0])
	}
	tags, err := env.svc.ListTags(ctx, "u1", "lg1")
	if err != nil || len(tags) != 1 || tags[0].ID != "tag-food" || tags[0].Color == nil || *tags[0].Color != "#ff0000" {
		t.Fatalf("tags = %+v err=%v", tags, err)
	}
	budgets, err := env.svc.ListBudgets(ctx, "u1", "lg1")
	if err != nil || len(budgets) != 2 {
		t.Fatalf("budgets = %+v err=%v", budgets, err)
	}
	byBudget := map[string]read.ReadBudgetOut{}
	for _, b := range budgets {
		byBudget[b.ID] = b
	}
	if byBudget["b-food"].Type != "category" || byBudget["b-food"].CategoryName == nil ||
		*byBudget["b-food"].CategoryName != "餐饮" || byBudget["b-total"].CategoryName != nil {
		t.Fatalf("budgets map = %+v", byBudget)
	}
	usage, err := env.svc.GetBudgetUsage(ctx, "u1", "lg1")
	if err != nil || len(usage.Items) != 2 {
		t.Fatalf("usage = %+v err=%v", usage, err)
	}
	for _, item := range usage.Items {
		if item.Used != 700 {
			t.Fatalf("usage item = %+v", item)
		}
	}
	if _, err := env.svc.ListExchangeRateOverrides(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	overrides, err := env.svc.ListExchangeRateOverrides(ctx, "u1")
	if err != nil || len(overrides) != 1 || overrides[0].Rate != "7.5" ||
		overrides[0].BaseCurrency != "CNY" || overrides[0].QuoteCurrency != "USD" ||
		overrides[0].UpdatedAt != "2026-06-01T00:00:00+00:00" {
		t.Fatalf("overrides = %+v err=%v", overrides, err)
	}

	// --- 13 项 stats：正式迁移后的 attachment_files 直接 COUNT ---
	err = env.st.WithTx(ctx, func(tx *sql.Tx) error {
		var lg1ID, lg2ID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM ledgers WHERE external_id = 'lg1'`).Scan(&lg1ID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT id FROM ledgers WHERE external_id = 'lg2'`).Scan(&lg2ID); err != nil {
			return err
		}
		ts := store.FormatTime(env.now)
		_, err := tx.ExecContext(ctx, `INSERT INTO attachment_files(
			id,ledger_id,user_id,sha256,size_bytes,mime_type,file_name,storage_path,attachment_kind,created_at) VALUES
			('f1', ?, 'u1', 's1', 10, 'image/jpeg', 'a.jpg', '/tmp/a', 'transaction', ?),
			('f2', ?, 'u2', 's2', 10, 'image/jpeg', 'b.jpg', '/tmp/b', 'transaction', ?),
			('f3', ?, 'u2', 's3', 10, 'image/jpeg', 'c.jpg', '/tmp/c', 'transaction', ?),
			('f4', NULL, 'u1', 's4', 1, NULL, NULL, '/tmp/d', 'category_icon', ?),
			('f5', NULL, 'u2', 's5', 1, NULL, NULL, '/tmp/e', 'category_icon', ?)`,
			lg1ID, ts, lg1ID, ts, lg2ID, ts, ts, ts)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := env.svc.GetLedgerStats(ctx, "u1", "lg1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.TransactionCount != 4 || stats.TransactionTotal != 4 || stats.BudgetCount != 2 ||
		stats.BudgetTotal != 2 || stats.AccountCount != 3 || stats.AccountTotal != 3 ||
		stats.CategoryCount != 3 || stats.CategoryTotal != 3 || stats.TagCount != 1 || stats.TagTotal != 1 ||
		stats.AttachmentCount != 2 || stats.AttachmentTotal != 2 || stats.CategoryAttachmentTotal != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	// --- workspace 交易分页/过滤/排除边界 ---
	page, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 4 || len(page.Items) != 4 || page.Limit != 20 || page.Offset != 0 ||
		page.Items[0].ID != "tx4" || page.Items[2].ID != "tx1" {
		t.Fatalf("workspace page = %+v", page)
	}
	if page.Items[2].CreatedByUserID == nil || *page.Items[2].CreatedByUserID != "u1" ||
		page.Items[2].CreatedByDisplayName == nil || *page.Items[2].CreatedByDisplayName != "Alice" {
		t.Fatalf("workspace actor = %+v", page.Items[2])
	}
	workspacePage, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{
		AccountName: "现金", AmountMin: new(float64(100)), DateFrom: new(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)),
		DateTo: new(time.Date(2026, 6, 17, 0, 0, 0, 0, time.UTC)), Limit: new(10),
	})
	if err != nil || workspacePage.Total != 1 || len(workspacePage.Items) != 1 || workspacePage.Items[0].ID != "tx1" {
		t.Fatalf("workspace filter combination = %+v err=%v", workspacePage, err)
	}
	byTag, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{TagSyncID: "tag-food"})
	if err != nil || byTag.Total != 1 || byTag.Items[0].ID != "tx1" {
		t.Fatalf("tag filter = %+v err=%v", byTag, err)
	}
	byCategory, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{CategorySyncID: "cat-food"})
	if err != nil || byCategory.Total != 1 || byCategory.Items[0].ID != "tx2" {
		t.Fatalf("category filter = %+v err=%v", byCategory, err)
	}
	byAccount, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{AccountSyncID: "acc-credit"})
	if err != nil || byAccount.Total != 1 || byAccount.Items[0].ID != "tx4" {
		t.Fatalf("account filter = %+v err=%v", byAccount, err)
	}
	bySync, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{TXSyncID: "tx3"})
	if err != nil || bySync.Total != 1 || bySync.Items[0].ID != "tx3" {
		t.Fatalf("tx sync filter = %+v err=%v", bySync, err)
	}
	emptyPage, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{Q: "不存在"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(emptyPage); !strings.Contains(string(raw), `"items":[]`) ||
		!strings.Contains(string(raw), `"total":0`) {
		t.Fatalf("empty workspace page JSON = %s", raw)
	}
	for _, bad := range []int{0, -1, 2001} {
		if _, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{Limit: new(bad)}); !errors.Is(err, read.ErrInvalidLimit) {
			t.Fatalf("workspace limit %d err = %v", bad, err)
		}
	}
	if _, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{Offset: -1}); !errors.Is(err, read.ErrInvalidOffset) {
		t.Fatalf("workspace offset err = %v", err)
	}
	for _, ok := range []int{1, 2000} {
		if _, err := env.svc.WorkspaceTransactions(ctx, "u1", read.WorkspaceTransactionFilter{Offset: ok - 1, Limit: new(ok)}); err != nil {
			t.Fatalf("workspace boundary limit %d err = %v", ok, err)
		}
	}

	// --- workspace analytics / ledger counts / accounts / categories / tags ---
	analytics, err := env.svc.WorkspaceAnalytics(ctx, "u1", read.AnalyticsFilter{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if analytics.Summary.TransactionCount != 3 || analytics.Summary.ExpenseTotal != 700 ||
		analytics.Summary.IncomeTotal != 1000 || analytics.Summary.Balance != 300 ||
		len(analytics.Series) != 1 || analytics.Series[0].Bucket != "2026-06" ||
		len(analytics.CategoryRanks) != 1 || analytics.CategoryRanks[0].CategoryName != "午餐" ||
		analytics.CategoryRanks[0].Total != 700 {
		t.Fatalf("analytics all = %+v", analytics)
	}
	monthAnalytics, err := env.svc.WorkspaceAnalytics(ctx, "u1", read.AnalyticsFilter{Scope: "month", Period: "2026-06"})
	if err != nil {
		t.Fatal(err)
	}
	if monthAnalytics.Range.StartAt == nil || *monthAnalytics.Range.StartAt != "2026-06-10T00:00:00+00:00" ||
		monthAnalytics.Range.EndAt == nil || *monthAnalytics.Range.EndAt != "2026-07-09T23:59:59+00:00" ||
		len(monthAnalytics.Series) != 3 {
		t.Fatalf("analytics month = %+v", monthAnalytics)
	}
	if _, err := env.svc.WorkspaceAnalytics(ctx, "u1", read.AnalyticsFilter{Scope: "month", Period: "bad"}); !errors.Is(err, read.ErrInvalidAnalyticsPeriod) {
		t.Fatalf("invalid analytics period err = %v", err)
	}
	counts, err := env.svc.WorkspaceLedgerCounts(ctx, "u1", read.LedgerCountsFilter{})
	if err != nil || counts.TxCount != 4 || counts.DistinctDays != 4 || counts.DaysSinceFirstTx != 11 ||
		counts.FirstTxAt == nil || *counts.FirstTxAt != "2026-06-10T00:00:00+00:00" {
		t.Fatalf("ledger counts = %+v err=%v", counts, err)
	}
	workspaceAccounts, err := env.svc.WorkspaceAccounts(ctx, "u1", read.WorkspaceListFilter{})
	if err != nil || len(workspaceAccounts) != 3 {
		t.Fatalf("workspace accounts = %+v err=%v", workspaceAccounts, err)
	}
	accByID := map[string]read.WorkspaceAccountOut{}
	for _, account := range workspaceAccounts {
		accByID[account.ID] = account
	}
	if accByID["acc-cash"].TxCount != 4 || accByID["acc-cash"].IncomeTotal != 1000 ||
		accByID["acc-cash"].ExpenseTotal != 150 || accByID["acc-cash"].Balance != 1650 ||
		accByID["acc-credit"].TxCount != 1 || accByID["acc-credit"].Balance != -100 ||
		accByID["acc-usd"].TxCount != 0 {
		t.Fatalf("workspace account stats = %+v", accByID)
	}
	workspaceCategories, err := env.svc.WorkspaceCategories(ctx, "u1", read.WorkspaceListFilter{})
	if err != nil || len(workspaceCategories) != 3 {
		t.Fatalf("workspace categories = %+v err=%v", workspaceCategories, err)
	}
	catCounts := map[string]int{}
	for _, category := range workspaceCategories {
		catCounts[category.ID] = category.TxCount
	}
	if catCounts["cat-lunch"] != 1 || catCounts["cat-food"] != 1 || catCounts["cat-salary"] != 1 {
		t.Fatalf("workspace category counts = %+v", catCounts)
	}
	for _, bad := range []int{0, -1, 5001} {
		if _, err := env.svc.WorkspaceAccounts(ctx, "u1", read.WorkspaceListFilter{Limit: new(bad)}); !errors.Is(err, read.ErrInvalidLimit) {
			t.Fatalf("workspace accounts limit %d err = %v", bad, err)
		}
		if _, err := env.svc.WorkspaceCategories(ctx, "u1", read.WorkspaceListFilter{Limit: new(bad)}); !errors.Is(err, read.ErrInvalidLimit) {
			t.Fatalf("workspace categories limit %d err = %v", bad, err)
		}
		if _, err := env.svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{Limit: new(bad)}); !errors.Is(err, read.ErrInvalidLimit) {
			t.Fatalf("workspace tags limit %d err = %v", bad, err)
		}
	}
	if _, err := env.svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{Offset: -1}); !errors.Is(err, read.ErrInvalidOffset) {
		t.Fatalf("workspace tags offset err = %v", err)
	}
	for _, ok := range []int{1, 5000} {
		if _, err := env.svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{Limit: new(ok)}); err != nil {
			t.Fatalf("workspace tags boundary limit %d err = %v", ok, err)
		}
	}
	workspaceTags, err := env.svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{})
	if err != nil || len(workspaceTags) != 1 || workspaceTags[0].TxCount != 1 ||
		workspaceTags[0].ExpenseTotal != 700 || workspaceTags[0].IncomeTotal != 0 {
		t.Fatalf("workspace tags = %+v err=%v", workspaceTags, err)
	}
	// 无任何账本的未知用户也必须返回 [] 形状。
	noLedgerAnalytics, err := env.svc.WorkspaceAnalytics(ctx, "missing-user", read.AnalyticsFilter{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(noLedgerAnalytics); !strings.Contains(string(raw), `"series":[]`) ||
		!strings.Contains(string(raw), `"category_ranks":[]`) ||
		!strings.Contains(string(raw), `"anomaly_months":[]`) {
		t.Fatalf("empty analytics JSON = %s", raw)
	}

	// --- 净值历史（缓存倒数 + override 直接覆盖 + 信用溢缴/负债）---
	netWorth, err := env.svc.NetWorthHistory(ctx, "u1", read.NetWorthFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !netWorth.MultiCurrency || len(netWorth.Series) != 1 {
		t.Fatalf("net worth = %+v", netWorth)
	}
	point := netWorth.Series[0]
	if point.Bucket != "2026-06" || point.Assets != 2400 || point.Liabilities != -100 || point.NetWorth != 2300 {
		t.Fatalf("net worth point = %+v", point)
	}
	// 删除 override：真实缓存行 payload {"USD":"0.5"} 按倒数折算为 1 USD=2 CNY。
	if err := env.st.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM user_exchange_rate_projection WHERE user_id = 'u1'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cacheOnly, err := env.svc.NetWorthHistory(ctx, "u1", read.NetWorthFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cacheOnly.Series) != 1 || cacheOnly.Series[0].Assets != 1850 ||
		cacheOnly.Series[0].Liabilities != -100 || cacheOnly.Series[0].NetWorth != 1750 {
		t.Fatalf("cache inverse net worth = %+v", cacheOnly)
	}
	// 无缓存行：USD 账户缺汇率整条剔除，不按 1.0 裸加。
	if err := env.st.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM exchange_rate_cache WHERE base_currency = 'CNY'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	noCacheRow, err := env.svc.NetWorthHistory(ctx, "u1", read.NetWorthFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !noCacheRow.MultiCurrency || len(noCacheRow.Series) != 1 ||
		noCacheRow.Series[0].Assets != 1650 || noCacheRow.Series[0].Liabilities != -100 ||
		noCacheRow.Series[0].NetWorth != 1550 {
		t.Fatalf("missing-rate account not excluded: %+v", noCacheRow)
	}

	// --- CSV 导出：BOM、表头、排序、转义、子分类、转账、时区、tx_ids 覆盖过滤 ---
	var buf bytes.Buffer
	meta, err := env.svc.ExportWorkspaceCSV(ctx, &buf, "u1", read.WorkspaceTransactionFilter{LedgerID: "lg1"},
		read.CSVOptions{Lang: "zh-CN", TZOffsetMinutes: 480})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Filename != "beecount-个人账本-20260620-200000.csv" ||
		!strings.Contains(meta.ContentDisposition, `filename="beecount-????-20260620-200000.csv"`) ||
		!strings.Contains(meta.ContentDisposition, `filename*=UTF-8''`) ||
		!strings.Contains(meta.ContentDisposition, "%E4%B8%AA%E4%BA%BA%E8%B4%A6%E6%9C%AC") ||
		meta.ContentType != "text/csv; charset=utf-8" || meta.CacheControl != "no-store" {
		t.Fatalf("csv meta = %+v", meta)
	}
	body := buf.String()
	if !strings.HasPrefix(body, "\ufeff") {
		t.Fatalf("csv missing BOM: %q", body[:10])
	}
	lines := strings.Split(strings.TrimPrefix(body, "\ufeff"), "\n")
	if lines[0] != "类型,分类,二级分类,金额,币种,账户,转出账户,转入账户,备注,时间,标签,附件" {
		t.Fatalf("csv header = %q", lines[0])
	}
	if len(lines) != 6 { // header + 4 rows + trailing empty
		t.Fatalf("csv lines = %d\n%s", len(lines), body)
	}
	if !strings.HasPrefix(lines[1], "转账,,,200.00,CNY,,现金,信用卡,还卡,  2026-06-17 08:00:00  ,,") {
		t.Fatalf("csv transfer row = %q", lines[1])
	}
	if !strings.Contains(body, `"午餐,好吃"`) || !strings.Contains(body, `支出,餐饮,午餐,100.00,USD,现金,,,"午餐,好吃",  2026-06-15 10:30:00  ,"餐饮标签,外卖","receipt,1.jpg"`) {
		t.Fatalf("csv escaped row missing:\n%s", body)
	}
	// 日期参数决定文件名 period；tx_ids 忽略其它过滤。
	var filtered bytes.Buffer
	filterMeta, err := env.svc.ExportWorkspaceCSV(ctx, &filtered, "u1", read.WorkspaceTransactionFilter{
		LedgerID: "lg1", TxType: "income", TXIDs: []string{" tx1 ", " "},
		DateFrom: new(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)),
		DateTo:   new(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)),
	}, read.CSVOptions{Lang: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if filterMeta.Filename != "beecount-个人账本-2026-06-01_2026-07-01.csv" {
		t.Fatalf("dated filename = %q", filterMeta.Filename)
	}
	filterLines := strings.Split(strings.TrimPrefix(filtered.String(), "\ufeff"), "\n")
	if filterLines[0] != "Type,Category,Subcategory,Amount,Currency,Account,From Account,To Account,Note,Time,Tags,Attachments" ||
		len(filterLines) != 3 || !strings.HasPrefix(filterLines[1], "Expense,餐饮,午餐,100.00,USD,现金,,,") {
		t.Fatalf("filtered csv = %q", filtered.String())
	}

	// --- 共享账本：加成员后角色可见性、成员数、is_shared ---
	err = env.st.WithTx(ctx, func(tx *sql.Tx) error {
		var ledgerID string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM ledgers WHERE external_id = 'lg1'`).Scan(&ledgerID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?, 'u2', 'editor', ?)`, ledgerID, store.FormatTime(env.now))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	u2Shared, err := env.svc.ListLedgers(ctx, "u2")
	if err != nil || len(u2Shared) != 2 {
		t.Fatalf("u2 shared ledgers = %+v err=%v", u2Shared, err)
	}
	var shared read.ReadLedgerOut
	for _, item := range u2Shared {
		if item.LedgerID == "lg1" {
			shared = item
		}
	}
	if shared.Role != "editor" || !shared.IsShared || shared.MemberCount != 2 || shared.TransactionCount != 4 {
		t.Fatalf("u2 shared ledger = %+v", shared)
	}
	u2Tx, err := env.svc.ListTransactions(ctx, "u2", "lg1", read.LedgerTransactionFilter{})
	if err != nil || len(u2Tx) != 4 || u2Tx[2].ID != "tx1" {
		t.Fatalf("editor read shared tx = %+v err=%v", u2Tx, err)
	}
	u1Again, err := env.svc.ListLedgers(ctx, "u1")
	if err != nil || len(u1Again) != 1 || u1Again[0].Role != "owner" || !u1Again[0].IsShared || u1Again[0].MemberCount != 2 {
		t.Fatalf("owner after share = %+v err=%v", u1Again, err)
	}
	if _, err := env.svc.GetLedger(ctx, "u1", "lg2"); !errors.Is(err, read.ErrLedgerNotFound) {
		t.Fatalf("u1 must not read u2 ledger: %v", err)
	}

	// 共享 editor 可访问 lg1 的 workspace / CSV / stats，但用户级资源仍是自己的。
	u2Stats, err := env.svc.GetLedgerStats(ctx, "u2", "lg1")
	if err != nil {
		t.Fatal(err)
	}
	if u2Stats.TransactionCount != 4 || u2Stats.TransactionTotal != 5 ||
		u2Stats.BudgetCount != 2 || u2Stats.BudgetTotal != 2 ||
		u2Stats.AccountCount != 1 || u2Stats.AccountTotal != 1 ||
		u2Stats.CategoryCount != 1 || u2Stats.CategoryTotal != 1 ||
		u2Stats.TagCount != 1 || u2Stats.TagTotal != 1 ||
		u2Stats.AttachmentCount != 2 || u2Stats.AttachmentTotal != 3 ||
		u2Stats.CategoryAttachmentTotal != 1 {
		t.Fatalf("shared editor stats = %+v", u2Stats)
	}
	u2SharedTx, err := env.svc.WorkspaceTransactions(ctx, "u2", read.WorkspaceTransactionFilter{LedgerID: "lg1"})
	if err != nil || u2SharedTx.Total != 4 || len(u2SharedTx.Items) != 4 {
		t.Fatalf("shared editor workspace tx = %+v err=%v", u2SharedTx, err)
	}
	u2WorkspaceAccounts, err := env.svc.WorkspaceAccounts(ctx, "u2", read.WorkspaceListFilter{})
	if err != nil || len(u2WorkspaceAccounts) != 1 || u2WorkspaceAccounts[0].ID != "u2-cash" ||
		u2WorkspaceAccounts[0].TxCount != 1 || u2WorkspaceAccounts[0].ExpenseTotal != 999 ||
		u2WorkspaceAccounts[0].Balance != -949 {
		t.Fatalf("shared editor workspace accounts = %+v err=%v", u2WorkspaceAccounts, err)
	}
	u2WorkspaceCategories, err := env.svc.WorkspaceCategories(ctx, "u2", read.WorkspaceListFilter{})
	if err != nil || len(u2WorkspaceCategories) != 1 || u2WorkspaceCategories[0].ID != "u2cat" ||
		u2WorkspaceCategories[0].TxCount != 1 {
		t.Fatalf("shared editor workspace categories = %+v err=%v", u2WorkspaceCategories, err)
	}
	u2WorkspaceTags, err := env.svc.WorkspaceTags(ctx, "u2", read.WorkspaceListFilter{})
	if err != nil || len(u2WorkspaceTags) != 1 || u2WorkspaceTags[0].ID != "u2tag" ||
		u2WorkspaceTags[0].TxCount != 1 || u2WorkspaceTags[0].ExpenseTotal != 999 {
		t.Fatalf("shared editor workspace tags = %+v err=%v", u2WorkspaceTags, err)
	}
	u2Analytics, err := env.svc.WorkspaceAnalytics(ctx, "u2", read.AnalyticsFilter{Scope: "all"})
	if err != nil || u2Analytics.Summary.TransactionCount != 4 ||
		u2Analytics.Summary.IncomeTotal != 1000 || u2Analytics.Summary.ExpenseTotal != 1699 ||
		len(u2Analytics.Series) != 1 || u2Analytics.Series[0].Bucket != "2026-06" {
		t.Fatalf("shared editor analytics = %+v err=%v", u2Analytics, err)
	}
	u2NetWorth, err := env.svc.NetWorthHistory(ctx, "u2", read.NetWorthFilter{})
	if err != nil || len(u2NetWorth.Series) != 1 || u2NetWorth.Series[0].NetWorth != -949 {
		t.Fatalf("shared editor net worth = %+v err=%v", u2NetWorth, err)
	}
	var u2CSV bytes.Buffer
	if _, err := env.svc.ExportWorkspaceCSV(ctx, &u2CSV, "u2",
		read.WorkspaceTransactionFilter{LedgerID: "lg1"}, read.CSVOptions{Lang: "en"}); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimPrefix(u2CSV.String(), "\ufeff"), "\n"); len(lines) != 6 || !strings.Contains(u2CSV.String(), "午餐") {
		t.Fatalf("shared editor csv = %q", u2CSV.String())
	}
}

//go:fix inline
func ptrFloat(v float64) *float64 { return new(v) }

//go:fix inline
func ptrTime(v time.Time) *time.Time { return new(v) }

//go:fix inline
func ptrLimit(v int) *int { return new(v) }

func TestServiceAnalyticsAnomalyAndBoundary(t *testing.T) {
	env := newTestEnv(t)
	ledgerID := "lgA"
	env.push("u1", "d1",
		pushChange(&ledgerID, "ledger", "lgA", "upsert", map[string]any{
			"syncId": "lgA", "ledgerName": "分析账本", "currency": "CNY", "monthStartDay": 10,
		}),
		pushChange(&ledgerID, "transaction", "a1", "upsert", map[string]any{
			"syncId": "a1", "type": "expense", "amount": 800.0,
			"happenedAt": "2026-01-15T00:00:00Z", "categoryName": "餐饮",
		}),
		pushChange(&ledgerID, "transaction", "a2", "upsert", map[string]any{
			"syncId": "a2", "type": "expense", "amount": 850.0,
			"happenedAt": "2026-02-15T00:00:00Z", "categoryName": "餐饮",
		}),
		pushChange(&ledgerID, "transaction", "a3", "upsert", map[string]any{
			"syncId": "a3", "type": "expense", "amount": 820.0,
			"happenedAt": "2026-03-15T00:00:00Z", "categoryName": "餐饮",
		}),
		pushChange(&ledgerID, "transaction", "a4", "upsert", map[string]any{
			"syncId": "a4", "type": "expense", "amount": 800.0,
			"happenedAt": "2026-04-15T00:00:00Z", "categoryName": "餐饮",
		}),
		pushChange(&ledgerID, "transaction", "a5a", "upsert", map[string]any{
			"syncId": "a5a", "type": "expense", "amount": 700.0,
			"happenedAt": "2026-05-15T00:00:00Z", "categoryName": "餐饮",
		}),
		pushChange(&ledgerID, "transaction", "a5b", "upsert", map[string]any{
			"syncId": "a5b", "type": "expense", "amount": 1000.0,
			"happenedAt": "2026-05-16T00:00:00Z", "categoryName": "购物",
		}),
		pushChange(&ledgerID, "transaction", "a5c", "upsert", map[string]any{
			"syncId": "a5c", "type": "expense", "amount": 300.0,
			"happenedAt": "2026-05-17T00:00:00Z", "categoryName": "教育",
		}),
	)
	year, err := env.svc.WorkspaceAnalytics(env.ctx, "u1", read.AnalyticsFilter{
		Scope: "year", Period: "2026", LedgerID: "lgA", Metric: "expense",
	})
	if err != nil {
		t.Fatal(err)
	}
	if year.Summary.TransactionCount != 7 || year.Summary.ExpenseTotal != 5270 ||
		year.Summary.Balance != -5270 || len(year.Series) != 5 ||
		year.Range.Period == nil || *year.Range.Period != "2026" ||
		len(year.AnomalyMonths) != 1 {
		t.Fatalf("year analytics = %+v", year)
	}
	anomaly := year.AnomalyMonths[0]
	if anomaly.Bucket != "2026-05" || anomaly.Expense != 2000 || anomaly.Baseline != 820 ||
		len(anomaly.TopAttributions) != 2 ||
		anomaly.TopAttributions[0].CategoryName != "购物" ||
		anomaly.TopAttributions[1].CategoryName != "教育" ||
		anomaly.TopAttributions[0].Multiplier != nil {
		t.Fatalf("anomaly = %+v", anomaly)
	}

	env.push("u1", "d1",
		pushChange(&ledgerID, "transaction", "b1", "upsert", map[string]any{
			"syncId": "b1", "type": "expense", "amount": 111.0,
			"happenedAt": "2026-06-09T22:59:59Z", "categoryName": "边界",
		}),
		pushChange(&ledgerID, "transaction", "b2", "upsert", map[string]any{
			"syncId": "b2", "type": "expense", "amount": 222.0,
			"happenedAt": "2026-06-09T23:00:00Z", "categoryName": "边界",
		}),
	)
	bounded, err := env.svc.WorkspaceAnalytics(env.ctx, "u1", read.AnalyticsFilter{
		Scope: "month", Period: "2026-06", LedgerID: "lgA", TZOffsetMinutes: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if bounded.Range.StartAt == nil || *bounded.Range.StartAt != "2026-06-09T23:00:00+00:00" ||
		bounded.Range.EndAt == nil || *bounded.Range.EndAt != "2026-07-09T22:59:59+00:00" ||
		bounded.Summary.TransactionCount != 1 || bounded.Summary.ExpenseTotal != 222 ||
		len(bounded.Series) != 1 || bounded.Series[0].Bucket != "2026-06-10" {
		t.Fatalf("bounded analytics = %+v", bounded)
	}
	natural, err := env.svc.WorkspaceAnalytics(env.ctx, "u1", read.AnalyticsFilter{
		Scope: "month", Period: "2026-06", LedgerID: "lgA", NaturalMonth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if natural.Range.StartAt == nil || *natural.Range.StartAt != "2026-06-01T00:00:00+00:00" ||
		natural.Range.EndAt == nil || *natural.Range.EndAt != "2026-06-30T23:59:59+00:00" ||
		natural.Summary.TransactionCount != 2 || natural.Summary.ExpenseTotal != 333 ||
		len(natural.Series) != 1 || natural.Series[0].Bucket != "2026-06-09" {
		t.Fatalf("natural month analytics = %+v", natural)
	}
}

func TestSoftDeletedLedgerFiltered(t *testing.T) {
	env := newTestEnv(t)
	ledgerID := "lgD"
	env.push("u1", "d1",
		pushChange(&ledgerID, "ledger", "lgD", "upsert", map[string]any{
			"syncId": "lgD", "ledgerName": "待删账本", "currency": "CNY",
		}),
		pushChange(&ledgerID, "transaction", "txD", "upsert", map[string]any{
			"syncId": "txD", "type": "expense", "amount": 10.0,
			"happenedAt": "2026-06-15T00:00:00Z", "categoryName": "其他",
		}),
	)
	env.push("u1", "d1", pushChange(&ledgerID, "ledger_snapshot", "lgD", "delete", map[string]any{
		"syncId": "lgD",
	}))
	ledgers, err := env.svc.ListLedgers(env.ctx, "u1")
	if err != nil || ledgers == nil || len(ledgers) != 0 {
		t.Fatalf("soft-deleted ListLedgers = %#v err=%v", ledgers, err)
	}
	if _, err := env.svc.GetLedger(env.ctx, "u1", "lgD"); !errors.Is(err, read.ErrLedgerNotFound) {
		t.Fatalf("soft-deleted GetLedger err = %v", err)
	}
	page, err := env.svc.WorkspaceTransactions(env.ctx, "u1", read.WorkspaceTransactionFilter{LedgerID: "lgD"})
	if err != nil || page.Total != 0 || page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("soft-deleted workspace page = %+v err=%v", page, err)
	}
}

func TestReadErrorPropagation(t *testing.T) {
	env := newTestEnv(t)
	ledgerID := "lgErr"
	env.push("u1", "d1", pushChange(&ledgerID, "ledger", "lgErr", "upsert", map[string]any{
		"syncId": "lgErr", "ledgerName": "错误账本", "currency": "CNY",
	}))
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `UPDATE exchange_rate_cache SET payload_json = '{bad' WHERE base_currency = 'CNY'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.NetWorthHistory(env.ctx, "u1", read.NetWorthFilter{}); err == nil {
		t.Fatal("malformed exchange_rate_cache payload must return error")
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `DROP TABLE exchange_rate_cache`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.NetWorthHistory(env.ctx, "u1", read.NetWorthFilter{}); err == nil {
		t.Fatal("missing exchange_rate_cache must return error")
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `DROP TABLE attachment_files`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.GetLedgerStats(env.ctx, "u1", "lgErr"); err == nil {
		t.Fatal("missing attachment_files must return error")
	}
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `DROP TABLE user_category_projection`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.ListBudgets(env.ctx, "u1", "lgErr"); err == nil {
		t.Fatal("budget category scan/query error must propagate")
	}
}

func TestCSVPureHelpersAndEmptyLists(t *testing.T) {
	if got := read.NormalizeCSVLang("zh_TW"); got != "zh-TW" {
		t.Fatalf("lang zh_TW = %q", got)
	}
	if got := read.NormalizeCSVLang("zh-Hant"); got != "zh-TW" {
		t.Fatalf("lang zh-Hant = %q", got)
	}
	if got := read.NormalizeCSVLang("fr"); got != "en" {
		t.Fatalf("lang fr = %q", got)
	}
	if got := read.CSVField(`he said "hi", ok`); got != `"he said ""hi"", ok"` {
		t.Fatalf("CSVField = %q", got)
	}
	if got := read.CSVField("line1\nline2"); got != "\"line1\nline2\"" {
		t.Fatalf("CSVField newline = %q", got)
	}
	if got := read.SanitizeFilename(` a/b:c*?"<>|\. `); got != "a_b_c_______" {
		t.Fatalf("SanitizeFilename = %q", got)
	}
	if got := read.SanitizeFilename(" ... "); got != "ledger" {
		t.Fatalf("SanitizeFilename empty = %q", got)
	}
	if got := read.CSVFilename("账本", nil, nil, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), 480); got != "beecount-账本-20260102-110405.csv" {
		t.Fatalf("CSVFilename = %q", got)
	}
	env := newTestEnv(t)
	ledgers, err := env.svc.ListLedgers(env.ctx, "nobody")
	if err != nil {
		t.Fatal(err)
	}
	if ledgers == nil || len(ledgers) != 0 {
		t.Fatalf("empty ledgers = %#v", ledgers)
	}
	if raw, _ := json.Marshal(ledgers); string(raw) != "[]" {
		t.Fatalf("empty ledgers JSON = %s", raw)
	}
	tags, err := env.svc.WorkspaceTags(env.ctx, "u1", read.WorkspaceListFilter{})
	if err != nil || tags == nil || len(tags) != 0 {
		t.Fatalf("empty tags = %#v err=%v", tags, err)
	}
	if raw, _ := json.Marshal(tags); string(raw) != "[]" {
		t.Fatalf("empty tags JSON = %s", raw)
	}
}
