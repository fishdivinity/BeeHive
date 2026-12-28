package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestAccountBillingDayRuleUpgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "v10.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applyMigrationsUpTo(t, s, 10)

	now := FormatTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash, created_at) VALUES ('u1', 'v11@example.com', 'hash', ?)`, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO user_account_projection(user_id, sync_id, name) VALUES ('u1', 'acc-old', '旧账户')`); err != nil {
		t.Fatalf("insert v10 account: %v", err)
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v10 -> current: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 {
		t.Fatalf("schema version = %d want 13", version)
	}
	var old sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT billing_day_rule FROM user_account_projection WHERE user_id='u1' AND sync_id='acc-old'`).Scan(&old); err != nil {
		t.Fatalf("read upgraded account: %v", err)
	}
	if old.Valid {
		t.Fatalf("existing account billing_day_rule = %q, want NULL", old.String)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE user_account_projection SET billing_day_rule='current_cycle' WHERE user_id='u1' AND sync_id='acc-old'`); err != nil {
		t.Fatalf("write billing_day_rule: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT billing_day_rule FROM user_account_projection WHERE user_id='u1' AND sync_id='acc-old'`).Scan(&old); err != nil || !old.Valid || old.String != "current_cycle" {
		t.Fatalf("billing_day_rule = %v (err=%v)", old, err)
	}

	var notNull int
	if err := s.db.QueryRowContext(ctx, `SELECT "notnull" FROM pragma_table_info('user_account_projection') WHERE name='billing_day_rule'`).Scan(&notNull); err != nil {
		t.Fatal(err)
	}
	if notNull != 0 {
		t.Fatalf("billing_day_rule must be nullable")
	}
}
