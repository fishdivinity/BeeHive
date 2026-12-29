package read_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
)

func seedLargeReadLedger(t testing.TB, n int) *read.Service {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/read-scale.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		ts := store.FormatTime(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u1','u1@example.com','x',0,1,?)`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_profiles(user_id,display_name,avatar_version,primary_currency,updated_at)
			VALUES ('u1','Alice',0,'CNY',?)`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			VALUES ('l1','u1','LG','Book','CNY',1,?)`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES ('l1','u1','owner',?)`, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_account_projection(user_id,sync_id,name,account_type,currency,initial_balance,source_change_id)
			VALUES ('u1','acc1','Cash','cash','CNY',100,0)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_category_projection(user_id,sync_id,name,kind,level,sort_order,source_change_id)
			VALUES ('u1','cat1','Food','expense',1,0,0)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_tag_projection(user_id,sync_id,name,color,source_change_id)
			VALUES ('u1','tag1','work','#fff',0)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO read_budget_projection(ledger_id,sync_id,user_id,budget_type,category_sync_id,amount,period,start_day,enabled,source_change_id)
			VALUES ('l1','bud1','u1','total',NULL,1000,'monthly',1,1,0)`); err != nil {
			return err
		}
		for i := range n {
			txType := "expense"
			if i%5 == 0 {
				txType = "income"
			}
			excluded := 0
			if i%11 == 0 {
				excluded = 1
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO read_tx_projection(
					ledger_id,sync_id,user_id,tx_type,amount,happened_at,note,
					category_sync_id,category_name,category_kind,
					account_sync_id,account_name,tags_csv,tag_sync_ids_json,
					tx_index,created_by_user_id,exclude_from_stats,exclude_from_budget,
					currency_code,native_amount,source_change_id)
				VALUES ('l1',?,'u1',?,?,?,'n','cat1','Food','expense','acc1','Cash','work','["tag1"]',?,'u1',?,0,'CNY',?,0)`,
				fmt.Sprintf("tx-%06d", i), txType, float64(i%100)+0.25,
				store.FormatTime(now.Add(-time.Duration(i)*time.Hour)), i, excluded, float64(i%100)+0.25); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return read.New(st, read.WithClock(func() time.Time { return now }))
}

func TestLargeLedgerReadAggregations(t *testing.T) {
	const n = 350
	svc := seedLargeReadLedger(t, n)
	ctx := context.Background()
	ledgers, err := svc.ListLedgers(ctx, "u1")
	if err != nil || len(ledgers) != 1 || ledgers[0].TransactionCount != n {
		t.Fatalf("ListLedgers = %+v err=%v", ledgers, err)
	}
	analytics, err := svc.WorkspaceAnalytics(ctx, "u1", read.AnalyticsFilter{Scope: "all", Metric: "expense", TZOffsetMinutes: 0})
	if err != nil {
		t.Fatal(err)
	}
	excluded := 0
	for i := range n {
		if i%11 == 0 {
			excluded++
		}
	}
	if analytics.Summary.TransactionCount != n-excluded {
		t.Fatalf("analytics count = %d want %d", analytics.Summary.TransactionCount, n-excluded)
	}
	accounts, err := svc.WorkspaceAccounts(ctx, "u1", read.WorkspaceListFilter{Limit: new(100)})
	if err != nil || len(accounts) != 1 || accounts[0].TxCount != n {
		t.Fatalf("WorkspaceAccounts = %+v err=%v", accounts, err)
	}
	tags, err := svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{Limit: new(100)})
	if err != nil || len(tags) != 1 || tags[0].TxCount != n-excluded {
		t.Fatalf("WorkspaceTags = %+v err=%v", tags, err)
	}
	netWorth, err := svc.NetWorthHistory(ctx, "u1", read.NetWorthFilter{TZOffsetMinutes: 0})
	if err != nil || len(netWorth.Series) == 0 {
		t.Fatalf("NetWorthHistory = %+v err=%v", netWorth, err)
	}
	usage, err := svc.GetBudgetUsage(ctx, "u1", "LG")
	if err != nil || len(usage.Items) != 1 {
		t.Fatalf("GetBudgetUsage = %+v err=%v", usage, err)
	}
}

func BenchmarkLargeLedgerReads(b *testing.B) {
	const n = 2000
	svc := seedLargeReadLedger(b, n)
	ctx := context.Background()
	b.Run("ListLedgers", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.ListLedgers(ctx, "u1"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("WorkspaceAnalytics", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.WorkspaceAnalytics(ctx, "u1", read.AnalyticsFilter{Scope: "all", Metric: "expense"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("WorkspaceAccounts", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.WorkspaceAccounts(ctx, "u1", read.WorkspaceListFilter{Limit: new(100)}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("WorkspaceTags", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.WorkspaceTags(ctx, "u1", read.WorkspaceListFilter{Limit: new(100)}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("NetWorthHistory", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.NetWorthHistory(ctx, "u1", read.NetWorthFilter{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
