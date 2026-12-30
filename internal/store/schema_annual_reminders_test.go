package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestAnnualRemindersUpgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "v12.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applyMigrationsUpTo(t, s, 12)

	now := FormatTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	for _, id := range []string{"u1", "u2"} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash, created_at) VALUES (?, ?, 'hash', ?)`, id, id+"@example.com", now); err != nil {
			t.Fatalf("insert user %s: %v", id, err)
		}
	}
	var before int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='annual_reminders'`).Scan(&before); err != nil || before != 0 {
		t.Fatalf("v12 database unexpectedly has annual_reminders: count=%d err=%v", before, err)
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v12 -> v13: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 {
		t.Fatalf("schema version = %d want 13", version)
	}

	if _, err := s.db.ExecContext(ctx, `INSERT INTO annual_reminders(user_id) VALUES ('u1')`); err != nil {
		t.Fatalf("insert annual_reminders: %v", err)
	}
	var muted, shownYear, shownAt, viewedYear, hiddenYear int64
	if err := s.db.QueryRowContext(ctx, `SELECT muted, shown_year, shown_at, viewed_year, hidden_year FROM annual_reminders WHERE user_id='u1'`).Scan(&muted, &shownYear, &shownAt, &viewedYear, &hiddenYear); err != nil {
		t.Fatal(err)
	}
	if muted != 0 || shownYear != 0 || shownAt != 0 || viewedYear != 0 || hiddenYear != 0 {
		t.Fatalf("annual_reminders defaults = %d,%d,%d,%d,%d want all 0", muted, shownYear, shownAt, viewedYear, hiddenYear)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE annual_reminders SET muted=1, shown_year=2026, shown_at=1767323045, viewed_year=2025, hidden_year=2024 WHERE user_id='u1'`); err != nil {
		t.Fatalf("update annual_reminders: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT muted, shown_year, shown_at, viewed_year, hidden_year FROM annual_reminders WHERE user_id='u1'`).Scan(&muted, &shownYear, &shownAt, &viewedYear, &hiddenYear); err != nil {
		t.Fatal(err)
	}
	if muted != 1 || shownYear != 2026 || shownAt != 1767323045 || viewedYear != 2025 || hiddenYear != 2024 {
		t.Fatalf("annual_reminders values = %d,%d,%d,%d,%d", muted, shownYear, shownAt, viewedYear, hiddenYear)
	}

	wantColumns := map[string]struct {
		notNull int
		pk      int
		dflt    string
	}{
		"user_id":     {1, 1, ""},
		"muted":       {1, 0, "0"},
		"shown_year":  {1, 0, "0"},
		"shown_at":    {1, 0, "0"},
		"viewed_year": {1, 0, "0"},
		"hidden_year": {1, 0, "0"},
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, "notnull", pk, dflt_value FROM pragma_table_info('annual_reminders')`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var name string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&name, &notNull, &pk, &dflt); err != nil {
			t.Fatal(err)
		}
		want, ok := wantColumns[name]
		if !ok {
			t.Fatalf("unexpected annual_reminders column %s", name)
		}
		if notNull != want.notNull || pk != want.pk || dflt.String != want.dflt {
			t.Fatalf("annual_reminders.%s notnull=%d pk=%d default=%q, want %d/%d/%q",
				name, notNull, pk, dflt.String, want.notNull, want.pk, want.dflt)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(wantColumns) {
		t.Fatalf("annual_reminders columns = %d want %d", seen, len(wantColumns))
	}

	var fkTable, fkFrom, onDelete string
	if err := s.db.QueryRowContext(ctx, `SELECT "table", "from", on_delete FROM pragma_foreign_key_list('annual_reminders')`).Scan(&fkTable, &fkFrom, &onDelete); err != nil {
		t.Fatalf("read annual_reminders foreign key: %v", err)
	}
	if fkTable != "users" || fkFrom != "user_id" || onDelete != "CASCADE" {
		t.Fatalf("annual_reminders foreign key = %s(%s) on_delete=%s, want users(user_id) CASCADE", fkTable, fkFrom, onDelete)
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id='u1'`); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	var remaining int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM annual_reminders WHERE user_id='u1'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("annual_reminders rows after user delete = %d, want cascade 0", remaining)
	}
}
