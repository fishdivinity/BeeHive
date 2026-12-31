package etl

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/security"
)

func fixtureAssets(t *testing.T) (string, string) {
	t.Helper()
	td := testdataDir(t)
	return filepath.Join(td, "assets"), filepath.Join(td, "backups")
}

// migrateBase 用夹具执行正向迁移（带 verify 与源资产目录）得到可篡改的基线库。
func migrateBase(t *testing.T) (srcPath, goPath, assetsDir, backupsDir string) {
	t.Helper()
	ctx := context.Background()
	srcPath = copyFixture(t)
	goPath = filepath.Join(t.TempDir(), "go.db")
	assetsDir, backupsDir = fixtureAssets(t)
	res, err := Run(ctx, Options{
		From: srcPath, To: goPath, Verify: true,
		AttachmentDir: assetsDir, BackupDir: backupsDir,
	})
	if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("migrate base failed: err=%v res=%+v", err, res)
	}
	return srcPath, goPath, assetsDir, backupsDir
}

func execDBStmts(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	for _, stmt := range stmts {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
}

func tamperedCopy(t *testing.T, base string, stmts ...string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "tampered.db")
	copyFile(t, base, dst)
	if len(stmts) > 0 {
		execDBStmts(t, dst, stmts...)
	}
	return dst
}

func repHasError(rep *VerifyReport, prefix string) (string, bool) {
	if rep == nil {
		return "", false
	}
	for _, e := range rep.Errors {
		if strings.HasPrefix(e, prefix) {
			return e, true
		}
	}
	return "", false
}

func requireRepError(t *testing.T, rep *VerifyReport, prefix string) string {
	t.Helper()
	e, ok := repHasError(rep, prefix)
	if !ok {
		if rep == nil {
			t.Fatalf("nil verify report; want error prefix %q", prefix)
		}
		t.Fatalf("want error prefix %q, got %v", prefix, rep.Errors)
	}
	return e
}

func requireRepOKCheck(rep *VerifyReport, name string) CheckResult {
	for _, c := range rep.Checks {
		if c.Name == name {
			return c
		}
	}
	return CheckResult{}
}

func verifyFixture(t *testing.T, src, dst, assetsDir, backupsDir string, opts VerifyOptions) (*VerifyReport, error) {
	t.Helper()
	opts.AttachmentDir = assetsDir
	opts.BackupDir = backupsDir
	return Verify(context.Background(), src, dst, opts)
}

// ---- 反向 schema 全量索引与唯一约束 ----

func TestReverseSchemaIndexesMatchFixtureAndEnforceUnique(t *testing.T) {
	ctx := context.Background()
	fix, err := OpenReadOnly(fixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	fixSnap, err := loadSchemaSnapshot(ctx, fix)
	if err != nil {
		t.Fatal(err)
	}
	revSnap, err := reverseSchemaBaseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if issues := compareSchemas(revSnap, fixSnap); len(issues) != 0 {
		t.Fatalf("reverse_schema.sql 与夹具结构不一致: %+v", issues)
	}
	idxCount, uniqueCount := 0, 0
	var uniques []string
	for _, tbl := range revSnap.Tables {
		for name, ix := range tbl.Indexes {
			idxCount++
			if ix.Unique {
				uniqueCount++
				uniques = append(uniques, name)
			}
		}
	}
	if idxCount != 93 || uniqueCount != 4 {
		t.Fatalf("reverse schema indexes=%d unique=%d want 93/4 (%v)", idxCount, uniqueCount, uniques)
	}
	for _, name := range []string{"ix_users_email", "ix_user_profiles_user_id", "ix_refresh_tokens_token_hash", "ix_personal_access_tokens_token_hash"} {
		found := false
		for _, u := range uniques {
			if u == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing unique index %s (have %v)", name, uniques)
		}
	}
	// DESC 列序保留。
	ix := revSnap.Tables["read_tx_projection"].Indexes["ix_read_tx_ledger_time"]
	var ixCols []indexColumnSchema
	if ix != nil {
		for _, c := range ix.Columns {
			if c.Key == 1 {
				ixCols = append(ixCols, c)
			}
		}
	}
	if ix == nil || len(ixCols) != 3 {
		t.Fatalf("ix_read_tx_ledger_time missing/changed: %+v", ix)
	}
	if ixCols[1].Name != "happened_at" || ixCols[1].Desc != 1 || ixCols[2].Name != "tx_index" || ixCols[2].Desc != 1 {
		t.Fatalf("ix_read_tx_ledger_time DESC/列序丢失: %+v", ixCols)
	}
	if revSnap.Tables["ws_relay_frames"].Indexes["ix_ws_relay_frames_created_at"] == nil {
		t.Fatalf("ws_relay_frames index missing")
	}
	if !strings.Contains(reverseSchemaSQL, "CREATE UNIQUE INDEX ix_users_email ON users (email)") {
		t.Fatalf("reverse_schema.sql 未内嵌 ix_users_email")
	}

	// 正向迁移 + 反向导出后索引/唯一约束生效。
	srcPath, goPath, assetsDir, backupsDir := migrateBase(t)
	_ = srcPath
	revPath := filepath.Join(t.TempDir(), "reverse.db")
	res, err := RunReverse(ctx, ReverseOptions{From: goPath, To: revPath, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
	if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("reverse export failed: err=%v res=%+v", err, res)
	}
	requireRepOKCheck(res.Verify, "schema.reverse")
	pyDB, err := OpenReadOnly(revPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pyDB.Close() }()
	actualSnap, err := loadSchemaSnapshot(ctx, pyDB)
	if err != nil {
		t.Fatal(err)
	}
	if issues := compareSchemas(revSnap, actualSnap); len(issues) != 0 {
		t.Fatalf("反向导出目标结构 %+v", issues)
	}
	// 可写副本上重复唯一键必须被拒绝。
	writable := tamperedCopy(t, revPath)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(writable))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	dups := []struct {
		name string
		stmt string
	}{
		{"users.email", `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at,totp_secret_encrypted,totp_enabled,totp_enabled_at)
			SELECT 'u-dup',email,password_hash,is_admin,is_enabled,created_at,totp_secret_encrypted,totp_enabled,totp_enabled_at FROM users WHERE id='u1'`},
		{"refresh_tokens.token_hash", `INSERT INTO refresh_tokens(id,user_id,device_id,token_hash,expires_at,revoked_at,created_at)
			SELECT 'rt-dup',user_id,device_id,token_hash,expires_at,revoked_at,created_at FROM refresh_tokens WHERE id='rt1'`},
		{"personal_access_tokens.token_hash", `INSERT INTO personal_access_tokens(id,user_id,name,token_hash,prefix,scopes_json,expires_at,last_used_at,last_used_ip,revoked_at,created_at)
			SELECT 'pat-dup',user_id,name,token_hash,prefix,scopes_json,expires_at,last_used_at,last_used_ip,revoked_at,created_at FROM personal_access_tokens WHERE id='pat1'`},
		{"user_profiles.user_id", `INSERT INTO user_profiles(id,user_id,display_name,avatar_file_id,avatar_version,income_is_red,theme_primary_color,appearance_json,ai_config_json,primary_currency,github_community_json,updated_at)
			SELECT 99,user_id,display_name,avatar_file_id,avatar_version,income_is_red,theme_primary_color,appearance_json,ai_config_json,primary_currency,github_community_json,updated_at FROM user_profiles WHERE user_id='u1'`},
	}
	for _, tc := range dups {
		if _, err := db.ExecContext(context.Background(), tc.stmt); err == nil {
			t.Fatalf("duplicate %s insert unexpectedly succeeded", tc.name)
		} else if !strings.Contains(strings.ToLower(err.Error()), "unique") {
			t.Fatalf("duplicate %s failed without UNIQUE error: %v", tc.name, err)
		}
	}

	// 负例：删唯一索引 / 改索引列序 → 反向 verify 失败并定位索引名。
	for _, tc := range []struct {
		name  string
		stmts []string
	}{
		{"missing_unique_index", []string{`DROP INDEX ix_users_email`}},
		{"reordered_unique_index", []string{`DROP INDEX ix_users_email`, `CREATE UNIQUE INDEX ix_users_email ON users(email, id)`}},
		{"missing_design_index", []string{`DROP INDEX idx_sync_changes_ledger_cursor`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := tamperedCopy(t, revPath, tc.stmts...)
			r, err := RunReverse(ctx, ReverseOptions{From: goPath, To: bad, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
			if err == nil || r == nil || r.OK {
				t.Fatalf("tampered reverse db should fail verify: err=%v res=%+v", err, r)
			}
			idxName := "ix_users_email"
			if tc.name == "missing_design_index" {
				idxName = "idx_sync_changes_ledger_cursor"
			}
			requireRepError(t, r.Verify, "schema.index."+idxName)
		})
	}
}

func TestReverseVerifySchemaNegatives(t *testing.T) {
	ctx := context.Background()
	_, goPath, assetsDir, backupsDir := migrateBase(t)
	revPath := filepath.Join(t.TempDir(), "rev.db")
	if res, err := RunReverse(ctx, ReverseOptions{From: goPath, To: revPath, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir}); err != nil || !res.OK {
		t.Fatalf("reverse base: %v %+v", err, res)
	}
	cases := []struct {
		name      string
		stmts     []string
		wantCheck string
	}{
		{
			"column_type",
			[]string{
				`CREATE TABLE er_new (base_currency VARCHAR(16) NOT NULL, rate_date VARCHAR(10) NOT NULL, source VARCHAR(32) NOT NULL, payload_json JSON NOT NULL, fetched_at INTEGER NOT NULL, PRIMARY KEY (base_currency))`,
				`INSERT INTO er_new SELECT base_currency, rate_date, source, payload_json, fetched_at FROM exchange_rate_cache`,
				`DROP TABLE exchange_rate_cache`, `ALTER TABLE er_new RENAME TO exchange_rate_cache`,
			},
			"schema.columns.exchange_rate_cache",
		},
		{
			"drop_fk",
			[]string{
				`CREATE TABLE tmr_new (user_id VARCHAR(36) NOT NULL, operation_id VARCHAR(36) NOT NULL, request_hash VARCHAR(64) NOT NULL, result_json JSON NOT NULL, PRIMARY KEY (user_id, operation_id))`,
				`INSERT INTO tmr_new SELECT user_id, operation_id, request_hash, result_json FROM transaction_move_receipts`,
				`DROP TABLE transaction_move_receipts`, `ALTER TABLE tmr_new RENAME TO transaction_move_receipts`,
			},
			"schema.foreign_keys.transaction_move_receipts",
		},
		{
			"drop_table_unique_constraint",
			[]string{
				`CREATE TABLE ledgers_new (id VARCHAR(36) NOT NULL, user_id VARCHAR(36) NOT NULL, external_id VARCHAR(128) NOT NULL, name VARCHAR(255), currency VARCHAR(16) DEFAULT 'CNY' NOT NULL, month_start_day INTEGER DEFAULT '1' NOT NULL, created_at DATETIME NOT NULL, PRIMARY KEY (id), FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE)`,
				`INSERT INTO ledgers_new SELECT id, user_id, external_id, name, currency, month_start_day, created_at FROM ledgers`,
				`DROP TABLE ledgers`, `ALTER TABLE ledgers_new RENAME TO ledgers`,
			},
			"schema.sql.ledgers",
		},
		{
			"missing_table",
			[]string{`DROP TABLE user_notification_reads`},
			"schema.table.user_notification_reads",
		},
		{
			"column_notnull_default",
			[]string{
				`CREATE TABLE users_new (id VARCHAR(36) NOT NULL, email VARCHAR(255) NOT NULL, password_hash VARCHAR(255), is_admin BOOLEAN NOT NULL DEFAULT 0, is_enabled BOOLEAN NOT NULL, created_at DATETIME NOT NULL, totp_secret_encrypted TEXT, totp_enabled BOOLEAN NOT NULL, totp_enabled_at DATETIME, PRIMARY KEY (id))`,
				`INSERT INTO users_new SELECT id, email, password_hash, is_admin, is_enabled, created_at, totp_secret_encrypted, totp_enabled, totp_enabled_at FROM users`,
				`DROP TABLE users`, `ALTER TABLE users_new RENAME TO users`,
			},
			"schema.columns.users",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := tamperedCopy(t, revPath, tc.stmts...)
			r, err := RunReverse(ctx, ReverseOptions{From: goPath, To: bad, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
			if err == nil || r == nil || r.OK {
				t.Fatalf("reverse tamper %s should fail: err=%v res=%+v", tc.name, err, r)
			}
			requireRepError(t, r.Verify, tc.wantCheck)
		})
	}
}

// ---- JSON 严格校验 ----

func TestVerifyRejectsTrailingJSONGarbage(t *testing.T) {
	ctx := context.Background()
	srcPath, goPath, assetsDir, backupsDir := migrateBase(t)
	cases := []struct {
		table, column, where string
	}{
		{"audit_logs", "metadata_json", "id=1"},
		{"exchange_rate_cache", "payload_json", "base_currency='USD'"},
		{"mcp_state_records", "data_json", "id='st-1'"},
		{"mcp_write_operations", "plan_json", "id='op-1'"},
		{"mcp_write_operations", "results_json", "id='op-1'"},
		{"mcp_write_operations", "error_json", "id='op-1'"},
		{"mcp_source_references", "metadata_json", "id='sr-1'"},
		{"backup_artifacts", "metadata_json", "id='art-1'"},
		{"backup_remotes", "config_summary", "id=1"},
		{"sync_push_idempotency", "response_json", "id=1"},
		{"transaction_move_receipts", "result_json", "user_id='u1' AND operation_id='move-op-1'"},
		{"change_log", "payload", "seq=2"},
		{"backup_snapshots", "snapshot_json", "id='snap-1'"},
		{"read_tx_projection", "tag_sync_ids_json", "ledger_id='l1' AND sync_id='tx-1'"},
		{"read_tx_projection", "attachments_json", "ledger_id='l1' AND sync_id='tx-1'"},
		{"read_tx_projection", "pending_attachment_gc_json", "ledger_id='l2' AND sync_id='tx-3'"},
		{"user_profiles", "appearance_json", "user_id='u1'"},
		{"user_profiles", "ai_config_json", "user_id='u1'"},
		{"user_profiles", "github_community_json", "user_id='u1'"},
		{"personal_access_tokens", "scopes_json", "id='pat1'"},
	}
	for _, tc := range cases {
		t.Run(tc.table+"."+tc.column, func(t *testing.T) {
			sqlStmt := `UPDATE ` + tc.table + ` SET ` + tc.column + ` = COALESCE(` + tc.column + `, '{}') || 'trailing' WHERE ` + tc.where
			bad := tamperedCopy(t, goPath, sqlStmt)
			rep, err := verifyFixture(t, srcPath, bad, assetsDir, backupsDir, VerifyOptions{})
			if err != nil {
				// Verify 可能在逐表比较阶段返回错误，但结构/JSON 检查应已写入 rep。
				if rep == nil {
					t.Fatalf("verify err without rep: %v", err)
				}
			}
			if rep == nil || rep.OK {
				t.Fatalf("tampered %s.%s passed verify: rep=%+v err=%v", tc.table, tc.column, rep, err)
			}
			requireRepError(t, rep, "json.valid."+tc.table+"."+tc.column)
			if tc.table == "backup_snapshots" {
				requireRepError(t, rep, "assets.backup_snapshots_json_valid")
			}
		})
	}
	// 合法空白尾部不误报。
	for _, stmt := range []string{
		`UPDATE audit_logs SET metadata_json = metadata_json || '   ' WHERE id=1`,
		`UPDATE read_tx_projection SET attachments_json = attachments_json || '   ' WHERE ledger_id='l1' AND sync_id='tx-1'`,
	} {
		okDB := tamperedCopy(t, goPath, stmt)
		rep, err := verifyFixture(t, srcPath, okDB, assetsDir, backupsDir, VerifyOptions{})
		if err != nil || rep == nil || !rep.OK {
			t.Fatalf("valid trailing whitespace should pass (%s): err=%v errors=%v", stmt, err, rep.Errors)
		}
	}

	// 复制侧 fail-closed：源库非法 JSON 时正向迁移拒绝。
	for _, tc := range []struct {
		name, stmt string
	}{
		{"kjson", `UPDATE audit_logs SET metadata_json = metadata_json || 'trailing' WHERE id=1`},
		{"json_semantic_text", `UPDATE read_tx_projection SET attachments_json = attachments_json || 'trailing' WHERE sync_id='tx-1'`},
		{"snapshot_json", `UPDATE backup_snapshots SET snapshot_json = snapshot_json || 'trailing' WHERE id='snap-1'`},
	} {
		t.Run("copy_fail_closed_"+tc.name, func(t *testing.T) {
			badSrc := tamperedCopy(t, fixturePath(t), tc.stmt)
			to := filepath.Join(t.TempDir(), "go.db")
			res, err := Run(ctx, Options{
				From: badSrc, To: to, Verify: true,
				AttachmentDir: assetsDir, BackupDir: backupsDir, BackupOut: filepath.Join(t.TempDir(), "bak.db"),
			})
			if err == nil || res == nil || res.OK {
				t.Fatalf("invalid source JSON should fail copy: err=%v res=%+v", err, res)
			}
			if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
				t.Fatalf("target must not be published on invalid JSON")
			}
		})
	}
	// 反向导出侧 fail-closed：Go 源库非法 JSON 时拒绝导出。
	for _, tc := range []struct {
		name, stmt string
	}{
		{"kjson", `UPDATE audit_logs SET metadata_json = metadata_json || 'trailing' WHERE id=1`},
		{"json_semantic_text", `UPDATE read_tx_projection SET attachments_json = attachments_json || 'trailing' WHERE sync_id='tx-1'`},
	} {
		t.Run("reverse_fail_closed_"+tc.name, func(t *testing.T) {
			badGo := tamperedCopy(t, goPath, tc.stmt)
			rev := filepath.Join(t.TempDir(), "rev.db")
			res, err := RunReverse(ctx, ReverseOptions{From: badGo, To: rev, Verify: true, AttachmentDir: assetsDir, BackupDir: backupsDir})
			if err == nil || res == nil || res.OK {
				t.Fatalf("invalid Go JSON should fail reverse export: err=%v res=%+v", err, res)
			}
			if _, statErr := os.Stat(rev); !os.IsNotExist(statErr) {
				t.Fatalf("reverse target must not be published on invalid JSON")
			}
		})
	}
}

func TestCanonicalJSONStrict(t *testing.T) {
	valid := []string{`{"a":1}`, `{"b":[1,2.0,true,null],"a":"x"}`, `  {"a": 1}  ` + "\n"}
	for _, s := range valid {
		if _, err := canonicalJSON(s); err != nil {
			t.Fatalf("canonicalJSON(%q) unexpected err: %v", s, err)
		}
	}
	invalid := []string{
		`{"a":1}garbage`,
		`{"a":1}{"b":2}`,
		`{"a":1} 2`,
		`1 2`,
		`not-json`,
		``,
		`{"a":1`,
		`{"a":1},`,
	}
	for _, s := range invalid {
		if got, err := canonicalJSON(s); err == nil {
			t.Fatalf("canonicalJSON(%q) = %q, want error", s, got)
		}
	}
	// int/float 区分与对象键排序保持。
	a, err := canonicalJSON(`{"b":1.0,"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := canonicalJSON(`{"a":1,"b":1.0}`)
	if err != nil {
		t.Fatal(err)
	}
	if a != b || !strings.Contains(a, "f:1") || !strings.Contains(a, "i:1") {
		t.Fatalf("canonical JSON normalization changed: %q vs %q", a, b)
	}
}

// ---- 正向结构校验负例 ----

func TestVerifySchemaStructureNegativesForward(t *testing.T) {
	srcPath, goPath, assetsDir, backupsDir := migrateBase(t)
	// 正例带 schema.forward 摘要检查。
	rep, err := verifyFixture(t, srcPath, goPath, assetsDir, backupsDir, VerifyOptions{})
	if err != nil || !rep.OK {
		t.Fatalf("baseline verify: %v %+v", err, rep)
	}
	base := requireRepOKCheck(rep, "schema.forward")
	if !base.OK || !strings.Contains(base.Detail, "indexes=") {
		t.Fatalf("schema.forward check missing/bad: %+v", base)
	}
	cases := []struct {
		name      string
		stmts     []string
		wantCheck string
	}{
		{"drop_lww_index", []string{`DROP INDEX idx_change_log_lww`}, "schema.index.idx_change_log_lww"},
		{"drop_pull_index", []string{`DROP INDEX idx_change_log_pull`}, "schema.index.idx_change_log_pull"},
		{
			"column_type",
			[]string{
				`CREATE TABLE er_new (base_currency TEXT PRIMARY KEY, rate_date TEXT NOT NULL, source TEXT NOT NULL, payload_json TEXT NOT NULL, fetched_at INTEGER NOT NULL)`,
				`INSERT INTO er_new SELECT base_currency, rate_date, source, payload_json, fetched_at FROM exchange_rate_cache`,
				`DROP TABLE exchange_rate_cache`, `ALTER TABLE er_new RENAME TO exchange_rate_cache`,
			},
			"schema.columns.exchange_rate_cache",
		},
		{
			"drop_fk",
			[]string{
				`CREATE TABLE tmr_new (user_id TEXT NOT NULL, operation_id TEXT NOT NULL, request_hash TEXT NOT NULL, result_json TEXT NOT NULL, PRIMARY KEY (user_id, operation_id))`,
				`INSERT INTO tmr_new SELECT user_id, operation_id, request_hash, result_json FROM transaction_move_receipts`,
				`DROP TABLE transaction_move_receipts`, `ALTER TABLE tmr_new RENAME TO transaction_move_receipts`,
			},
			"schema.foreign_keys.transaction_move_receipts",
		},
		{
			"drop_check",
			[]string{
				`CREATE TABLE etl_run_new (id INTEGER PRIMARY KEY, source_fingerprint TEXT NOT NULL, source_path TEXT NOT NULL, source_size INTEGER NOT NULL, tool_version TEXT NOT NULL, batch_size INTEGER NOT NULL, started_at TEXT NOT NULL, finished_at TEXT, status TEXT NOT NULL DEFAULT 'running')`,
				`INSERT INTO etl_run_new SELECT id, source_fingerprint, source_path, source_size, tool_version, batch_size, started_at, finished_at, status FROM etl_run`,
				`DROP TABLE etl_run`, `ALTER TABLE etl_run_new RENAME TO etl_run`,
			},
			"schema.checks.etl_run",
		},
		{
			"column_notnull_default",
			[]string{
				`CREATE TABLE ep_new (table_name TEXT PRIMARY KEY, last_key TEXT, rows_done INTEGER DEFAULT 0, checksum TEXT, done INTEGER DEFAULT 0, updated_at TEXT NOT NULL)`,
				`INSERT INTO ep_new SELECT table_name, last_key, rows_done, checksum, done, updated_at FROM etl_progress`,
				`DROP TABLE etl_progress`, `ALTER TABLE ep_new RENAME TO etl_progress`,
			},
			"schema.columns.etl_progress",
		},
		{"drop_column", []string{`ALTER TABLE recovery_codes DROP COLUMN used_at`}, "schema.columns.recovery_codes"},
		{"drop_table", []string{`DROP TABLE user_notification_reads`}, "schema.table.user_notification_reads"},
		{"extra_table", []string{`CREATE TABLE rogue_extra (id INTEGER PRIMARY KEY)`}, "schema.table.rogue_extra"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := tamperedCopy(t, goPath, tc.stmts...)
			rep, err := verifyFixture(t, srcPath, bad, assetsDir, backupsDir, VerifyOptions{})
			if rep == nil {
				t.Fatalf("nil rep (err=%v)", err)
			}
			if rep.OK {
				t.Fatalf("tamper %s passed verify", tc.name)
			}
			requireRepError(t, rep, tc.wantCheck)
		})
	}
}

// ---- 资产 fail-closed、头像/图标、孤儿排除 ----

func TestVerifyAssetsFailClosedAndAllowUnchecked(t *testing.T) {
	ctx := context.Background()
	srcPath, goPath, assetsDir, backupsDir := migrateBase(t)
	// 默认不传目录：相对资产/头像/自定义图标 unchecked → 失败。
	rep, err := Verify(ctx, srcPath, goPath, VerifyOptions{})
	if err != nil {
		t.Fatalf("verify err: %v", err)
	}
	if rep.OK {
		t.Fatalf("verify without asset dirs should fail closed")
	}
	for _, prefix := range []string{"assets.attachments", "assets.backup_artifacts", "assets.profile_avatars", "assets.category_custom_icons"} {
		e := requireRepError(t, rep, prefix)
		if !strings.Contains(e, "unchecked=") {
			t.Fatalf("%s error should report unchecked: %s", prefix, e)
		}
	}
	// 显式 opt-in 允许 unchecked：成功且 notes 记录风险。
	rep2, err := Verify(ctx, srcPath, goPath, VerifyOptions{AllowUncheckedAssets: true})
	if err != nil || rep2 == nil || !rep2.OK {
		t.Fatalf("allow-unchecked verify: err=%v errors=%v", err, rep2.Errors)
	}
	foundNote := false
	for _, n := range rep2.Notes {
		if strings.Contains(n, "--allow-unchecked-assets") || strings.Contains(n, "allow-unchecked-assets") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("allow-unchecked notes missing: %v", rep2.Notes)
	}
	att := requireRepOKCheck(rep2, "assets.attachments")
	if !att.OK || !strings.Contains(att.Detail, "unchecked=") {
		t.Fatalf("assets.attachments should keep unchecked count in detail: %+v", att)
	}
	// 传目录正例通过。
	rep3, err := verifyFixture(t, srcPath, goPath, assetsDir, backupsDir, VerifyOptions{})
	if err != nil || rep3 == nil || !rep3.OK {
		t.Fatalf("verify with dirs should pass: err=%v errors=%v", err, rep3.Errors)
	}
}

func TestVerifyAvatarAndIconChecks(t *testing.T) {
	srcPath, goPath, fixtureAD, fixtureBD := migrateBase(t)
	// 复制夹具资产供各子用例修改。
	prepAssets := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		ad, bd := filepath.Join(dir, "assets"), filepath.Join(dir, "backups")
		copyDir(t, fixtureAD, ad)
		copyDir(t, fixtureBD, bd)
		return ad, bd
	}
	t.Run("missing_avatar", func(t *testing.T) {
		ad, bd := prepAssets(t)
		if err := os.Remove(filepath.Join(ad, "profile-avatars", "u1", "avatar-u1.png")); err != nil {
			t.Fatal(err)
		}
		rep, err := verifyFixture(t, srcPath, goPath, ad, bd, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("missing avatar should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.profile_avatars")
		if !strings.Contains(e, "missing=1") {
			t.Fatalf("avatar error detail: %s", e)
		}
	})
	t.Run("avatar_traversal", func(t *testing.T) {
		bad := tamperedCopy(t, goPath, `UPDATE user_profiles SET avatar_file_id='../escape.png' WHERE user_id='u1'`)
		rep, err := verifyFixture(t, srcPath, bad, fixtureAD, fixtureBD, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("avatar traversal should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.profile_avatars")
		if !strings.Contains(e, "bad_path=1") {
			t.Fatalf("avatar traversal detail: %s", e)
		}
	})
	t.Run("avatar_symlink", func(t *testing.T) {
		ad, bd := prepAssets(t)
		avatar := filepath.Join(ad, "profile-avatars", "u1", "avatar-u1.png")
		if err := os.Remove(avatar); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ad, "icons", "cat-1.png"), avatar); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := verifyFixture(t, srcPath, goPath, ad, bd, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("avatar symlink should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.profile_avatars")
		if !strings.Contains(e, "symlink=1") {
			t.Fatalf("avatar symlink detail: %s", e)
		}
	})
	t.Run("missing_custom_icon", func(t *testing.T) {
		ad, bd := prepAssets(t)
		if err := os.Remove(filepath.Join(ad, "icons", "cat-custom.png")); err != nil {
			t.Fatal(err)
		}
		rep, err := verifyFixture(t, srcPath, goPath, ad, bd, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("missing custom icon should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.category_custom_icons")
		if !strings.Contains(e, "missing=1") {
			t.Fatalf("custom icon detail: %s", e)
		}
	})
	t.Run("custom_icon_traversal", func(t *testing.T) {
		bad := tamperedCopy(t, goPath, `UPDATE user_category_projection SET custom_icon_path='../../etc/passwd' WHERE sync_id='cat-custom'`)
		rep, err := verifyFixture(t, srcPath, bad, fixtureAD, fixtureBD, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("custom icon traversal should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.category_custom_icons")
		if !strings.Contains(e, "bad_path=1") {
			t.Fatalf("custom icon traversal detail: %s", e)
		}
	})
	t.Run("missing_icon_cloud_ref", func(t *testing.T) {
		bad := tamperedCopy(t, goPath, `UPDATE user_category_projection SET icon_cloud_file_id='no-such-att' WHERE sync_id='cat-cloud'`)
		rep, err := verifyFixture(t, srcPath, bad, fixtureAD, fixtureBD, VerifyOptions{})
		if err != nil || rep.OK {
			t.Fatalf("missing cloud icon ref should fail: err=%v ok=%v", err, rep.OK)
		}
		e := requireRepError(t, rep, "assets.category_icon_cloud_refs")
		if !strings.Contains(e, "missing_refs=1") {
			t.Fatalf("cloud icon ref detail: %s", e)
		}
	})
	t.Run("orphan_scan_excludes_profile_avatars", func(t *testing.T) {
		ad, bd := prepAssets(t)
		// profile-avatars 下额外文件不算孤儿。
		extraAvatar := filepath.Join(ad, "profile-avatars", "u1", "orphan-avatar.png")
		if err := os.WriteFile(extraAvatar, []byte("orphan-avatar"), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := verifyFixture(t, srcPath, goPath, ad, bd, VerifyOptions{})
		if err != nil || !rep.OK {
			t.Fatalf("unreferenced avatar file should not fail orphan scan: err=%v errors=%v", err, rep.Errors)
		}
		c := requireRepOKCheck(rep, "assets.attachments.orphans")
		if !c.OK || !strings.Contains(c.Detail, "orphans=0") {
			t.Fatalf("profile-avatars should be excluded from orphan scan: %+v", c)
		}
		// 附件根其它位置孤儿仍报告（不失败）。
		extraIcon := filepath.Join(ad, "icons", "orphan-icon.png")
		if err := os.WriteFile(extraIcon, []byte("orphan-icon"), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err = verifyFixture(t, srcPath, goPath, ad, bd, VerifyOptions{})
		if err != nil || !rep.OK {
			t.Fatalf("orphan should only be reported: err=%v errors=%v", err, rep.Errors)
		}
		c = requireRepOKCheck(rep, "assets.attachments.orphans")
		if !strings.Contains(c.Detail, "orphans=1") || !strings.Contains(c.Detail, "orphan-icon.png") {
			t.Fatalf("orphan icon not reported: %+v", c)
		}
	})
}

func TestSampleAndUncheckedConsistencyForwardReverse(t *testing.T) {
	ctx := context.Background()
	srcPath := copyFixture(t)
	assetsDir, backupsDir := fixtureAssets(t)
	// 正向：--sample 不会绕过资产 fail-closed。
	toFail := filepath.Join(t.TempDir(), "go-fail.db")
	res, err := Run(ctx, Options{From: srcPath, To: toFail, Verify: true, Sample: 2})
	if err == nil || res == nil || res.OK {
		t.Fatalf("sample verify without dirs should still fail closed: err=%v res=%+v", err, res)
	}
	// 正向：显式 allow-unchecked + sample 成功且表被抽样标记。
	to := filepath.Join(t.TempDir(), "go.db")
	res, err = Run(ctx, Options{
		From: srcPath, To: to, Verify: true, Sample: 2, AllowUncheckedAssets: true,
		AttachmentDir: assetsDir, BackupDir: backupsDir,
	})
	if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("forward sample+allow: err=%v res=%+v", err, res)
	}
	if len(res.Verify.Tables) == 0 {
		t.Fatalf("no tables verified")
	}
	for _, tv := range res.Verify.Tables {
		if !tv.Sampled {
			t.Fatalf("table %s not marked sampled", tv.Source)
		}
	}
	// 反向：未传目录 fail-closed；显式 allow-unchecked + sample 成功且抽样标记一致。
	revFail := filepath.Join(t.TempDir(), "rev-fail.db")
	if r, err := RunReverse(ctx, ReverseOptions{From: to, To: revFail, Verify: true, Sample: 2}); err == nil || r == nil || r.OK {
		t.Fatalf("reverse sample verify without dirs should fail closed: err=%v res=%+v", err, r)
	}
	revOK := filepath.Join(t.TempDir(), "rev-ok.db")
	r, err := RunReverse(ctx, ReverseOptions{
		From: to, To: revOK, Verify: true, Sample: 2, AllowUncheckedAssets: true,
		AttachmentDir: assetsDir, BackupDir: backupsDir,
	})
	if err != nil || r == nil || !r.OK || r.Verify == nil || !r.Verify.OK {
		t.Fatalf("reverse sample+allow: err=%v res=%+v", err, r)
	}
	for _, tv := range r.Verify.Tables {
		if !tv.Sampled {
			t.Fatalf("reverse table %s not marked sampled", tv.Source)
		}
	}
}

func TestFixtureAuthVectorAndAssetSamples(t *testing.T) {
	// 夹具 PBKDF2 哈希对应已知明文 "p@ssw0rd"（passlib 向量），Go 验证 true/错密码 false。
	var hash string
	if err := func() error {
		db, err := OpenReadOnly(fixturePath(t))
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		return db.QueryRowContext(context.Background(), `SELECT password_hash FROM users WHERE id='u1'`).Scan(&hash)
	}(); err != nil {
		t.Fatal(err)
	}
	if ok, err := security.VerifyPassword("p@ssw0rd", hash); err != nil || !ok {
		t.Fatalf("fixture password vector: ok=%v err=%v hash=%s", ok, err, hash)
	}
	if ok, err := security.VerifyPassword("wrong-password", hash); err != nil || ok {
		t.Fatalf("wrong password: ok=%v err=%v", ok, err)
	}
	// 夹具包含真实头像与自定义/云端图标样本。
	ad, bd := fixtureAssets(t)
	for _, rel := range []string{
		"profile-avatars/u1/avatar-u1.png",
		"icons/cat-1.png",
		"icons/cat-custom.png",
		"ledger-a/att-1.png",
	} {
		st, err := os.Stat(filepath.Join(ad, filepath.FromSlash(rel)))
		if err != nil || st.Size() == 0 {
			t.Fatalf("fixture asset %s missing/empty: %v", rel, err)
		}
	}
	if st, err := os.Stat(filepath.Join(bd, "backup-assets", "b.zip")); err != nil || st.Size() == 0 {
		t.Fatalf("fixture backup asset missing: %v", err)
	}
}
