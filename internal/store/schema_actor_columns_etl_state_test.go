package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func applyMigrationsUpTo(t *testing.T, s *Store, max int) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > max {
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
}

func TestActorColumnsAndWorkflowTablesMigration(t *testing.T) {
	ctx := context.Background()
	if SchemaVersion() != 13 {
		t.Fatalf("SchemaVersion=%d want 13", SchemaVersion())
	}
	s := openTestStore(t)

	readInfo := func(table string) map[string]struct {
		notNull int
		pk      int
	} {
		rows, err := s.db.QueryContext(ctx, `SELECT name, "notnull", pk FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]struct {
			notNull int
			pk      int
		}{}
		for rows.Next() {
			var name string
			var nn, pk int
			if err := rows.Scan(&name, &nn, &pk); err != nil {
				t.Fatal(err)
			}
			out[name] = struct {
				notNull int
				pk      int
			}{nn, pk}
		}
		return out
	}
	cl := readInfo("change_log")
	if _, ok := cl["updated_by_user_id"]; !ok {
		t.Fatalf("change_log missing updated_by_user_id")
	}
	if cl["updated_by_device_id"].notNull != 0 || cl["updated_by_user_id"].notNull != 0 {
		t.Fatalf("change_log actor columns must be nullable: %+v", cl)
	}
	en := readInfo("entity")
	if en["updated_by_device_id"].notNull != 0 {
		t.Fatalf("entity.updated_by_device_id must be nullable: %+v", en)
	}
	for table, wantCols := range map[string][]string{
		"transaction_move_receipts":    {"user_id", "operation_id", "request_hash", "result_json"},
		"transaction_move_retirements": {"ledger_id", "sync_id"},
		"user_notification_reads":      {"user_id", "notification_id"},
		"etl_run":                      {"id", "source_fingerprint", "source_path", "source_size", "tool_version", "batch_size", "started_at", "finished_at", "status"},
		"etl_progress":                 {"table_name", "last_key", "rows_done", "checksum", "done", "updated_at"},
	} {
		info := readInfo(table)
		for _, c := range wantCols {
			if _, ok := info[c]; !ok {
				t.Fatalf("%s missing column %s: %+v", table, c, info)
			}
		}
	}
	// 既有 MCP 与状态表保留。
	for _, table := range []string{"mcp_write_operations", "mcp_state_records", "mcp_source_references", "sync_operation_receipts", "ws_relay_frames"} {
		var n int
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
		want := 1
		if table == "ws_relay_frames" {
			want = 0 // transient，不建
		}
		if n != want {
			t.Fatalf("table %s exists=%d want %d", table, n, want)
		}
	}
	// 索引重建。
	for _, idx := range []string{"idx_change_log_lww", "idx_change_log_pull"} {
		var n int
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&n)
		if n != 1 {
			t.Fatalf("index %s missing", idx)
		}
	}
}

func TestActorColumnsMigrationBackfillsLegacyRows(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir()+"/beehive.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applyMigrationsUpTo(t, s, 9)
	now := "2026-12-21 12:00:00.000000"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at) VALUES ('u1','u1@example.com','x',0,1,?)`, now)
	exec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at) VALUES ('l1','u1','ext-l1','Book','CNY',1,?)`, now)
	insertChange := func(seq int, scope, scopeKey, ledgerID, userID, entityType, payload, device string) {
		var lid any
		if ledgerID != "" {
			lid = ledgerID
		}
		exec(`INSERT INTO change_log(seq,scope,scope_key,ledger_id,user_id,entity_type,entity_sync_id,action,payload,updated_at,updated_by_device_id,created_at)
			VALUES (?,?,?,?,?,?,'s','upsert',?,?,?,?)`, seq, scope, scopeKey, lid, userID, entityType, payload, now, device, now)
	}
	insertChange(1, "ledger", "l1", "l1", "u1", "transaction", `{"syncId":"tx-1","updatedByUserId":"actor-x"}`, "dev-1")
	insertChange(2, "ledger", "l1", "l1", "u1", "ledger_snapshot", `{}`, "")
	insertChange(3, "user", "u1", "", "u1", "category", `{}`, "")
	insertChange(4, "ledger", "l1", "l1", "u1", "transaction", `{}`, "dev-2")
	insertChange(5, "user", "u1", "", "u1", "tag", `{}`, "dev-3")
	// 非 JSON payload 也不能让迁移失败（回填时以 json_valid 回退）。
	insertChange(6, "ledger", "l1", "l1", "u1", "budget", `not-json`, "dev-4")
	insertChange(7, "ledger", "l1", "l1", "u1", "transaction", `{"syncId":"tx-7","updatedByUserId":""}`, "dev-5")
	insertChange(8, "ledger", "l1", "l1", "u1", "transaction", `{"syncId":"tx-8","updatedByUserId":"   "}`, "dev-6")
	insertChange(9, "ledger", "l1", "l1", "u1", "transaction", `{"syncId":"tx-9","updatedByUserId":"  actor-y  "}`, "dev-7")
	insertChange(10, "ledger", "l1", "l1", "u1", "transaction", `{"syncId":"tx-10","updatedByUserId":null}`, "dev-8")
	exec(`INSERT INTO entity(scope_key,entity_type,sync_id,payload,deleted,source_seq,updated_at,updated_by_device_id) VALUES ('l1','transaction','tx-1','{}',0,1,?,'dev-1')`, now)
	exec(`INSERT INTO entity(scope_key,entity_type,sync_id,payload,deleted,source_seq,updated_at,updated_by_device_id) VALUES ('u1','category','cat-1','{}',1,3,?,'')`, now)

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v9->v10: %v", err)
	}
	var version int
	_ = s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version)
	if version != 13 {
		t.Fatalf("version=%d want 13", version)
	}
	type row struct {
		device, actor sql.NullString
	}
	get := func(seq int) row {
		var r row
		if err := s.db.QueryRowContext(ctx, `SELECT updated_by_device_id, updated_by_user_id FROM change_log WHERE seq=?`, seq).Scan(&r.device, &r.actor); err != nil {
			t.Fatalf("read seq %d: %v", seq, err)
		}
		return r
	}
	// 1: device 保留；payload 里的 updatedByUserId 回填为 actor。
	if r := get(1); !r.device.Valid || r.device.String != "dev-1" || !r.actor.Valid || r.actor.String != "actor-x" {
		t.Fatalf("seq1 = %+v", r)
	}
	// 2: 空串设备→NULL；ledger_snapshot 的 user_id 是操作者。
	if r := get(2); r.device.Valid || !r.actor.Valid || r.actor.String != "u1" {
		t.Fatalf("seq2 = %+v", r)
	}
	// 3: user scope：空串→NULL，actor=user_id。
	if r := get(3); r.device.Valid || !r.actor.Valid || r.actor.String != "u1" {
		t.Fatalf("seq3 = %+v", r)
	}
	// 4: 普通 ledger 行 payload 无 actor 信息 → NULL（不误填 owner）。
	if r := get(4); !r.device.Valid || r.device.String != "dev-2" || r.actor.Valid {
		t.Fatalf("seq4 = %+v", r)
	}
	if r := get(5); !r.device.Valid || r.device.String != "dev-3" || !r.actor.Valid || r.actor.String != "u1" {
		t.Fatalf("seq5 = %+v", r)
	}
	if r := get(6); !r.device.Valid || r.actor.Valid {
		t.Fatalf("seq6 = %+v", r)
	}
	// 空串 / 空白 actor 必须折成 NULL，而不是回填 ''；合法值 trim 后保留。
	for _, seq := range []int{7, 8} {
		if r := get(seq); r.actor.Valid {
			t.Fatalf("seq%d empty actor should be NULL: %+v", seq, r)
		}
	}
	if r := get(9); !r.actor.Valid || r.actor.String != "actor-y" {
		t.Fatalf("seq9 actor = %+v want actor-y", r)
	}
	if r := get(10); r.actor.Valid {
		t.Fatalf("seq10 null actor should be NULL: %+v", r)
	}
	var cnt int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_log`).Scan(&cnt)
	if cnt != 10 {
		t.Fatalf("change_log rows=%d want 10", cnt)
	}
	var dev sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT updated_by_device_id FROM entity WHERE sync_id='cat-1'`).Scan(&dev); err != nil || dev.Valid {
		t.Fatalf("entity empty device should become NULL: %v err=%v", dev, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT updated_by_device_id FROM entity WHERE sync_id='tx-1'`).Scan(&dev); err != nil || !dev.Valid || dev.String != "dev-1" {
		t.Fatalf("entity device should be preserved: %v err=%v", dev, err)
	}
	// CHECK 约束仍然生效。
	if _, err := s.db.ExecContext(ctx, `INSERT INTO change_log(seq,scope,scope_key,ledger_id,user_id,entity_type,entity_sync_id,action,payload,updated_at,updated_by_device_id,updated_by_user_id,created_at)
		VALUES (99,'bad','k',NULL,'u1','t','s','upsert','{}',?,NULL,NULL,?)`, now, now); err == nil {
		t.Fatal("CHECK(scope) lost after table rebuild")
	}
	// 新表可写。
	exec(`INSERT INTO transaction_move_receipts(user_id,operation_id,request_hash,result_json) VALUES ('u1','op1','h','{}')`)
	exec(`INSERT INTO transaction_move_retirements(ledger_id,sync_id) VALUES ('l1','tx-old')`)
	exec(`INSERT INTO user_notification_reads(user_id,notification_id) VALUES ('u1','n-1')`)
	// 幂等再迁移。
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_log`).Scan(&cnt)
	if cnt != 10 {
		t.Fatalf("second migrate changed rows: %d", cnt)
	}
}

func TestAppendChangeNullableDeviceAndActor(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	user := "u1"
	ledger := "l1"
	rows := []*Change{
		{
			Scope: ScopeLedger, ScopeKey: ledger, LedgerID: &ledger, UserID: user, EntityType: "ledger_snapshot",
			EntitySyncID: "snap", Action: ActionUpsert, Payload: []byte(`{}`), UpdatedAt: now, UpdatedByUserID: &user,
		},
		{
			Scope: ScopeLedger, ScopeKey: ledger, LedgerID: &ledger, UserID: user, EntityType: "transaction",
			EntitySyncID: "tx-1", Action: ActionUpsert, Payload: []byte(`{"a":1}`), UpdatedAt: now,
			UpdatedByDeviceID: new("d1"), UpdatedByUserID: &user,
		},
	}
	for _, r := range rows {
		if err := s.WithTx(ctx, func(tx *sql.Tx) error { return Append(ctx, tx, r) }); err != nil {
			t.Fatal(err)
		}
	}
	var dev sql.NullString
	var actor sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT updated_by_device_id, updated_by_user_id FROM change_log WHERE seq=?`, rows[0].Seq).Scan(&dev, &actor); err != nil {
		t.Fatal(err)
	}
	if dev.Valid || !actor.Valid || actor.String != user {
		t.Fatalf("first change device=%v actor=%v", dev, actor)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT updated_by_device_id, updated_by_user_id FROM change_log WHERE seq=?`, rows[1].Seq).Scan(&dev, &actor); err != nil {
		t.Fatal(err)
	}
	if !dev.Valid || dev.String != "d1" || !actor.Valid || actor.String != user {
		t.Fatalf("second change device=%v actor=%v", dev, actor)
	}
	var ddl string
	_ = s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='change_log'`).Scan(&ddl)
	if !strings.Contains(ddl, "updated_by_device_id TEXT") || strings.Contains(ddl, "updated_by_device_id TEXT    NOT NULL") {
		t.Fatalf("change_log DDL unexpected: %s", ddl)
	}
}
