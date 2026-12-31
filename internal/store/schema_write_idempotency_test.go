package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

var migrationTestNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// TestLegacyDatabaseMigratesToIdempotencyTable 建一个没有幂等表的旧库，再跑 Migrate，
// 断言 sync_push_idempotency 表、唯一约束、过期索引与 schema 版本都补齐。
func TestLegacyDatabaseMigratesToIdempotencyTable(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	// 清空库并只应用 1..5 迁移，模拟 v5 旧库。
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	var tables []string
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	_ = rows.Close()
	for _, name := range tables {
		if _, err := s.db.ExecContext(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	v5 := &Store{db: s.db}
	if _, err := v5.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > 5 {
			break
		}
		if err := v5.WithTx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range m.Stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES (?,?,?)`,
				m.Version, m.Name, FormatTime(migrationTestNow))
			return err
		}); err != nil {
			t.Fatalf("v%d: %v", m.Version, err)
		}
	}
	var idemTable int
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sync_push_idempotency'`).Scan(&idemTable)
	}); err != nil {
		t.Fatal(err)
	}
	if idemTable != 0 {
		t.Fatal("v5 fixture must not contain sync_push_idempotency")
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v5->v6: %v", err)
	}
	var version int
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version)
	}); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion() || SchemaVersion() != 14 {
		t.Fatalf("version=%d want %d (SchemaVersion=%d)", version, SchemaVersion(), SchemaVersion())
	}
	cols := tableColumns(t, s, "sync_push_idempotency")
	for _, col := range []string{"id", "user_id", "device_id", "idempotency_key", "request_hash", "response_json", "created_at", "expires_at"} {
		if !cols.columns[col] {
			t.Fatalf("sync_push_idempotency missing column %s: %v", col, cols.columns)
		}
	}
	var idx int
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_sync_push_idempotency_expires'`).Scan(&idx)
	}); err != nil {
		t.Fatal(err)
	}
	if idx != 1 {
		t.Fatal("missing expires_at index after v5->v6 migration")
	}
	// 唯一约束生效：同 (user, device, key) 第二次插入失败。
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u1','u1@example.com','x',0,1,?)`, FormatTime(migrationTestNow))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO sync_push_idempotency(user_id,device_id,idempotency_key,request_hash,response_json,created_at,expires_at)
		VALUES ('u1','d','k','h','{}',?,?)`
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insert, FormatTime(migrationTestNow), FormatTime(migrationTestNow))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insert, FormatTime(migrationTestNow), FormatTime(migrationTestNow))
		return err
	}); err == nil {
		t.Fatal("unique(user_id,device_id,idempotency_key) not enforced after migration")
	}
}
