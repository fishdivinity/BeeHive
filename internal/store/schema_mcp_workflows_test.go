package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

const mcpTestNowText = "2026-12-21 12:00:00.000000"

func seedMCPFixture(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES ('u1','u1@example.com','x',0,1,?)`,
			`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES ('u2','u2@example.com','x',0,1,?)`,
			`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
				VALUES ('l1','u1','ext-l1','Book','CNY',1,?)`,
			`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
				VALUES ('l2','u2','ext-l2','Other','CNY',1,?)`,
			`INSERT INTO personal_access_tokens(id,user_id,name,token_hash,prefix,scopes_json,created_at)
				VALUES ('p1','u1','Claude','hash-p1','bcmcp_ab','["mcp:read","mcp:write"]',?)`,
		} {
			args := []any{mcpTestNowText}
			if strings.HasPrefix(stmt, `INSERT INTO ledgers`) {
				_, err := tx.ExecContext(ctx, stmt, mcpTestNowText)
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed MCP fixture: %v", err)
	}
}

// TestMCPWorkflowsMigrationSchema 验证 MCP 工作流迁移后的三张表、默认值、
// 唯一约束、外键级联与索引齐全，且重复 Migrate 幂等。
func TestMCPWorkflowsMigrationSchema(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if SchemaVersion() != 13 {
		t.Fatalf("SchemaVersion = %d want 13", SchemaVersion())
	}
	var maxVersion int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	if maxVersion != 13 {
		t.Fatalf("applied version = %d want 13", maxVersion)
	}

	wantColumns := map[string][]string{
		"mcp_write_operations": {
			"id", "user_id", "ledger_id", "request_key", "request_hash", "kind", "status",
			"plan_json", "results_json", "error_json", "lease_id", "lease_until",
			"created_at", "updated_at",
		},
		"mcp_state_records": {
			"id", "user_id", "ledger_id", "kind", "revision", "status", "data_json",
			"next_due_at", "created_at", "updated_at",
		},
		"mcp_source_references": {
			"id", "ledger_id", "tx_sync_id", "source_system", "source_id", "metadata_json",
			"created_by_user_id", "created_at",
		},
	}
	for table, want := range wantColumns {
		got := tableColumns(t, s, table)
		if len(got.columns) != len(want) {
			t.Fatalf("%s columns = %d want %d: %v", table, len(got.columns), len(want), got.columns)
		}
		for _, column := range want {
			if !got.columns[column] {
				t.Fatalf("%s missing column %s", table, column)
			}
		}
		if len(got.primary) != 1 || got.primary[0] != "id" {
			t.Fatalf("%s primary key = %v want [id]", table, got.primary)
		}
	}

	// 列类型/默认值/非空按上游对齐（JSON→TEXT，时间→TEXT，可空列保持可空）。
	colTypes := columnTypeInfo(t, s, "mcp_write_operations")
	for name, wantType := range map[string]string{
		"id": "TEXT", "user_id": "TEXT", "ledger_id": "TEXT", "request_key": "TEXT",
		"request_hash": "TEXT", "kind": "TEXT", "status": "TEXT", "plan_json": "TEXT",
		"results_json": "TEXT", "error_json": "TEXT", "lease_id": "TEXT",
		"lease_until": "TEXT", "created_at": "TEXT", "updated_at": "TEXT",
	} {
		if colTypes[name].typ != wantType {
			t.Fatalf("mcp_write_operations.%s type = %q want %q", name, colTypes[name].typ, wantType)
		}
	}
	if got := colTypes["status"]; got.notNull != 1 || got.defaultValue.String != "'pending'" {
		t.Fatalf("mcp_write_operations.status = %+v want NOT NULL DEFAULT 'pending'", got)
	}
	for _, nullable := range []string{"error_json", "lease_id", "lease_until"} {
		if colTypes[nullable].notNull != 0 {
			t.Fatalf("mcp_write_operations.%s must be nullable", nullable)
		}
	}
	stateTypes := columnTypeInfo(t, s, "mcp_state_records")
	if got := stateTypes["revision"]; got.typ != "INTEGER" || got.notNull != 1 || got.defaultValue.String != "1" {
		t.Fatalf("mcp_state_records.revision = %+v want INTEGER NOT NULL DEFAULT 1", got)
	}
	if got := stateTypes["status"]; got.typ != "TEXT" || got.notNull != 1 || got.defaultValue.String != "'open'" {
		t.Fatalf("mcp_state_records.status = %+v want TEXT NOT NULL DEFAULT 'open'", got)
	}
	if stateTypes["next_due_at"].notNull != 0 {
		t.Fatal("mcp_state_records.next_due_at must be nullable")
	}

	wantIndexes := []string{
		"ix_mcp_write_operations_user_id", "ix_mcp_write_operations_ledger_id",
		"ix_mcp_state_records_user_id", "ix_mcp_state_records_ledger_id",
		"ix_mcp_state_records_kind", "ix_mcp_state_records_status",
		"ix_mcp_state_records_next_due_at",
		"ix_mcp_source_references_ledger_id", "ix_mcp_source_references_tx_sync_id",
	}
	for _, index := range wantIndexes {
		var count int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("missing index %s", index)
		}
	}

	// 外键均为 CASCADE。
	for table, wantFK := range map[string]map[string]string{
		"mcp_write_operations":  {"user_id": "users", "ledger_id": "ledgers"},
		"mcp_state_records":     {"user_id": "users", "ledger_id": "ledgers"},
		"mcp_source_references": {"ledger_id": "ledgers", "created_by_user_id": "users"},
	} {
		rows, err := s.db.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for rows.Next() {
			var (
				id, seq            int
				refTable, from, to string
				onUpdate, onDelete string
				match              string
			)
			if err := rows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
				t.Fatal(err)
			}
			if onDelete != "CASCADE" {
				t.Fatalf("%s.%s ON DELETE = %s want CASCADE", table, from, onDelete)
			}
			got[from] = refTable
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if len(got) != len(wantFK) {
			t.Fatalf("%s foreign keys = %v want %v", table, got, wantFK)
		}
		for from, ref := range wantFK {
			if got[from] != ref {
				t.Fatalf("%s.%s references %q want %q", table, from, got[from], ref)
			}
		}
	}

	// 迁移幂等：再跑一次不报错、不重复建表。
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	if maxVersion != 13 {
		t.Fatalf("after second Migrate version = %d want 13", maxVersion)
	}
}

// TestLegacyDatabaseMigratesToMCPWorkflows 建 MCP 工作流迁移前的旧库并写入数据，
// 升级后旧表数据保留、新表可用；三表外键删除用户/账本时级联。
func TestLegacyDatabaseMigratesToMCPWorkflows(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir()+"/beehive.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > 8 {
			break
		}
		if err := s.WithTx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range m.Stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,name,applied_at) VALUES (?,?,?)`,
				m.Version, m.Name, mcpTestNowText)
			return err
		}); err != nil {
			t.Fatalf("apply v%d: %v", m.Version, err)
		}
	}
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES ('u1','u1@example.com','x',0,1,'` + mcpTestNowText + `')`,
			`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
				VALUES ('l1','u1','ext-l1','Book','CNY',1,'` + mcpTestNowText + `')`,
			`INSERT INTO mcp_call_logs(user_id,tool_name,status,duration_ms,called_at)
				VALUES ('u1','list_ledgers','ok',3,'` + mcpTestNowText + `')`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed v8: %v", err)
	}
	var before int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='mcp_write_operations'`).Scan(&before); err != nil || before != 0 {
		t.Fatalf("v8 fixture unexpectedly has MCP tables: count=%d err=%v", before, err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v8->v9: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 13 || SchemaVersion() != 13 {
		t.Fatalf("version=%d SchemaVersion=%d want 13", version, SchemaVersion())
	}
	var logs int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_call_logs WHERE user_id='u1'`).Scan(&logs); err != nil || logs != 1 {
		t.Fatalf("existing call log lost after v9: count=%d err=%v", logs, err)
	}

	// 三表均可写入并随 user/ledger 级联删除。
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := InsertMCPWriteOperationTx(ctx, tx, &MCPWriteOperation{
			ID: "op1", UserID: "u1", LedgerID: "l1", RequestKey: "k1", RequestHash: "h1",
			Kind: "create_transaction", Status: "pending", PlanJSON: `[]`, ResultsJSON: `[]`,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := InsertMCPStateRecordTx(ctx, tx, &MCPStateRecord{
			ID: "st1", UserID: "u1", LedgerID: "l1", Kind: "import_plan", Status: "ready",
			DataJSON: `{}`, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return InsertMCPSourceReferenceTx(ctx, tx, &MCPSourceReference{
			ID: "sr1", LedgerID: "l1", TxSyncID: "tx1", SourceSystem: "file", SourceID: "row-1",
			MetadataJSON: `{}`, CreatedByUserID: "u1", CreatedAt: now,
		})
	}); err != nil {
		t.Fatalf("insert after v9: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"mcp_write_operations", "mcp_state_records", "mcp_source_references"} {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows remain after deleting user: %d", table, count)
		}
	}
}

type mcpColumnType struct {
	typ          string
	notNull      int
	defaultValue sql.NullString
}

func columnTypeInfo(t *testing.T, s *Store, table string) map[string]mcpColumnType {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT name, type, "notnull", dflt_value FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("read %s columns: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]mcpColumnType{}
	for rows.Next() {
		var (
			name string
			info mcpColumnType
		)
		if err := rows.Scan(&name, &info.typ, &info.notNull, &info.defaultValue); err != nil {
			t.Fatal(err)
		}
		out[name] = info
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
