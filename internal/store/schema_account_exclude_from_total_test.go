package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestAccountExcludeFromTotalUpgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "v11.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applyMigrationsUpTo(t, s, 11)

	now := FormatTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash, created_at) VALUES ('u1', 'v12@example.com', 'hash', ?)`, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO user_account_projection(user_id, sync_id, name) VALUES ('u1', 'acc-old', '旧账户')`); err != nil {
		t.Fatalf("insert v11 account: %v", err)
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v11 -> v13: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 || SchemaVersion() != 13 {
		t.Fatalf("schema version = %d (want 13), SchemaVersion = %d", version, SchemaVersion())
	}

	var excluded int
	if err := s.db.QueryRowContext(ctx, `SELECT exclude_from_total FROM user_account_projection WHERE user_id='u1' AND sync_id='acc-old'`).Scan(&excluded); err != nil {
		t.Fatalf("read upgraded account: %v", err)
	}
	if excluded != 0 {
		t.Fatalf("existing account exclude_from_total = %d, want 0", excluded)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE user_account_projection SET exclude_from_total=1 WHERE user_id='u1' AND sync_id='acc-old'`); err != nil {
		t.Fatalf("write exclude_from_total: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT exclude_from_total FROM user_account_projection WHERE user_id='u1' AND sync_id='acc-old'`).Scan(&excluded); err != nil || excluded != 1 {
		t.Fatalf("exclude_from_total = %d (err=%v), want 1", excluded, err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO user_account_projection(user_id, sync_id, name) VALUES ('u1', 'acc-new', '新账户')`); err != nil {
		t.Fatalf("insert v12 account: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT exclude_from_total FROM user_account_projection WHERE user_id='u1' AND sync_id='acc-new'`).Scan(&excluded); err != nil || excluded != 0 {
		t.Fatalf("new account exclude_from_total = %d (err=%v), want default 0", excluded, err)
	}

	var notNull int
	var dflt sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT "notnull", dflt_value FROM pragma_table_info('user_account_projection') WHERE name='exclude_from_total'`).Scan(&notNull, &dflt); err != nil {
		t.Fatal(err)
	}
	if notNull != 1 || !dflt.Valid || dflt.String != "0" {
		t.Fatalf("exclude_from_total notnull=%d default=%v, want NOT NULL DEFAULT 0", notNull, dflt)
	}
}
