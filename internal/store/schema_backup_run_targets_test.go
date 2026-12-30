package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// TestBackupRunTargetsRemoteFKMigrationPreservesRunTargets 建 v7 旧库（含已被 remote 引用的历史 target），
// 升级到 v8 后历史行完整、AUTOINCREMENT 延续、remote_id 外键去掉而 run_id 级联仍在。
func TestBackupRunTargetsRemoteFKMigrationPreservesRunTargets(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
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
	v7 := &Store{db: s.db}
	if _, err := v7.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > 7 {
			break
		}
		if err := v7.WithTx(ctx, func(tx *sql.Tx) error {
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
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		now := FormatTime(migrationTestNow)
		stmts := []string{
			`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES ('u1','u1@example.com','x',0,1,'` + now + `')`,
			`INSERT INTO backup_remotes(id,user_id,name,backend_type,encrypted,config_summary,created_at,updated_at)
				VALUES (1,'u1','r','local',0,'{}','` + now + `','` + now + `')`,
			`INSERT INTO backup_runs(id,user_id,schedule_id,started_at,status,backup_filename)
				VALUES (7,'u1',NULL,'` + now + `','succeeded','x.tar.gz')`,
			`INSERT INTO backup_run_targets(id,run_id,remote_id,status,started_at,finished_at,bytes_transferred,error_message)
				VALUES (5,7,1,'succeeded','` + now + `','` + now + `',123,NULL)`,
		}
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed v7: %v", err)
	}

	// 只应用到 v8，验证 v7→v8 迁移本身；末尾再升级到当前版本。
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, m := range migrations {
			if m.Version != 8 {
				continue
			}
			for _, stmt := range m.Stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES (?,?,?)`,
				m.Version, m.Name, FormatTime(migrationTestNow))
			return err
		}
		return sql.ErrNoRows
	}); err != nil {
		t.Fatalf("migrate v7->v8: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 8 || SchemaVersion() != 13 {
		t.Fatalf("version=%d SchemaVersion=%d want 8/13", version, SchemaVersion())
	}
	var (
		id, runID, remoteID   int64
		status                string
		startedAt, finishedAt sql.NullString
		bytesTransferred      sql.NullInt64
		errMsg                sql.NullString
	)
	if err := s.db.QueryRowContext(ctx, `SELECT id, run_id, remote_id, status, started_at, finished_at, bytes_transferred, error_message
		FROM backup_run_targets WHERE id = 5`).Scan(&id, &runID, &remoteID, &status, &startedAt, &finishedAt, &bytesTransferred, &errMsg); err != nil {
		t.Fatalf("historical target lost: %v", err)
	}
	if id != 5 || runID != 7 || remoteID != 1 || status != "succeeded" || !startedAt.Valid || !finishedAt.Valid ||
		!bytesTransferred.Valid || bytesTransferred.Int64 != 123 || errMsg.Valid {
		t.Fatalf("historical target = id=%d run=%d remote=%d status=%q started=%v finished=%v bytes=%v err=%v",
			id, runID, remoteID, status, startedAt, finishedAt, bytesTransferred, errMsg)
	}
	// 自增延续：新行 id 为 6。
	res, err := s.db.ExecContext(ctx, `INSERT INTO backup_run_targets(run_id, remote_id, status) VALUES (7, 1, 'pending')`)
	if err != nil {
		t.Fatal(err)
	}
	newID, err := res.LastInsertId()
	if err != nil || newID != 6 {
		t.Fatalf("new target id=%d err=%v, want 6", newID, err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM backup_run_targets WHERE id = 6`); err != nil {
		t.Fatal(err)
	}
	// 外键清单：remote_id 无外键，run_id 仍有 ON DELETE CASCADE。
	fkRows, err := s.db.QueryContext(ctx, `PRAGMA foreign_key_list(backup_run_targets)`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fkRows.Close() }()
	runCascade := false
	for fkRows.Next() {
		var (
			fkID, seq                 int
			table, from, to           string
			onUpdate, onDelete, match string
		)
		if err := fkRows.Scan(&fkID, &seq, &table, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			t.Fatal(err)
		}
		if from == "remote_id" {
			t.Fatalf("remote_id still has foreign key: table=%s on_delete=%s", table, onDelete)
		}
		if from == "run_id" && table == "backup_runs" && onDelete == "CASCADE" {
			runCascade = true
		}
	}
	if err := fkRows.Err(); err != nil {
		t.Fatal(err)
	}
	if !runCascade {
		t.Fatal("run_id foreign key with ON DELETE CASCADE missing")
	}
	// 删除被历史 target 引用的 remote 成功，历史 target 保留旧 remote_id。
	if _, err := s.db.ExecContext(ctx, `DELETE FROM backup_remotes WHERE id = 1`); err != nil {
		t.Fatalf("delete remote referenced by historical target: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT remote_id FROM backup_run_targets WHERE id = 5`).Scan(&remoteID); err != nil || remoteID != 1 {
		t.Fatalf("historical target after remote delete remote_id=%d err=%v", remoteID, err)
	}
	// 删除 run 仍级联删除 target。
	if _, err := s.db.ExecContext(ctx, `DELETE FROM backup_runs WHERE id = 7`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_run_targets WHERE id = 5`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade delete targets count=%d err=%v", count, err)
	}
	_ = time.Now
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v8->v%d: %v", SchemaVersion(), err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion() || SchemaVersion() != 13 {
		t.Fatalf("version=%d SchemaVersion=%d want 13", version, SchemaVersion())
	}
}
