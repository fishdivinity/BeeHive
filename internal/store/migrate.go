package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migration 是一次 schema 变更。版本号只增，已发布的迁移不再编辑。
type migration struct {
	Version int
	Name    string
	Stmts   []string
}

// migrations 是全部迁移，按版本升序。
//
// change_log 只追加：序号是客户端的 cursor，任何 UPDATE 都可能让它回退。
// 时间列一律 TEXT（UTC、无时区后缀）——SQLite 没有原生时间类型，
// 混用字符串与时间戳会让 ORDER BY 与范围查询给出错误结果。
// 每个版本的语句在各自的 schema_*.go 里定义，这里只排顺序。
var migrations = []migration{
	{
		Version: 1,
		Name:    "sync_channel",
		Stmts: []string{
			`CREATE TABLE seq_counter (
				name  TEXT    PRIMARY KEY,
				value INTEGER NOT NULL
			)`,

			`CREATE TABLE change_log (
				seq                  INTEGER PRIMARY KEY,
				scope                TEXT    NOT NULL,
				scope_key            TEXT    NOT NULL,
				ledger_id            TEXT,
				user_id              TEXT    NOT NULL,
				entity_type          TEXT    NOT NULL,
				entity_sync_id       TEXT    NOT NULL,
				action               TEXT    NOT NULL,
				payload              TEXT    NOT NULL,
				updated_at           TEXT    NOT NULL,
				updated_by_device_id TEXT    NOT NULL,
				created_at           TEXT    NOT NULL,
				CHECK (scope  IN ('ledger', 'user')),
				CHECK (action IN ('upsert', 'delete'))
			)`,
			`CREATE INDEX idx_change_log_lww
				ON change_log(scope_key, entity_type, entity_sync_id, seq DESC)`,
			`CREATE INDEX idx_change_log_pull
				ON change_log(scope, scope_key, seq)`,

			`CREATE TABLE entity (
				scope_key            TEXT    NOT NULL,
				entity_type          TEXT    NOT NULL,
				sync_id              TEXT    NOT NULL,
				payload              TEXT    NOT NULL,
				deleted              INTEGER NOT NULL DEFAULT 0,
				source_seq           INTEGER NOT NULL,
				updated_at           TEXT    NOT NULL,
				updated_by_device_id TEXT    NOT NULL,
				PRIMARY KEY (scope_key, entity_type, sync_id)
			)`,

			`CREATE TABLE sync_cursors (
				user_id            TEXT    NOT NULL,
				device_id          TEXT    NOT NULL,
				ledger_external_id TEXT    NOT NULL,
				last_cursor        INTEGER NOT NULL,
				updated_at         TEXT    NOT NULL,
				PRIMARY KEY (user_id, device_id, ledger_external_id)
			)`,
		},
	},
	identityMigration,
	projectionMigration,
	syncIntegrationMigration,
	readSupportMigration,
	writeIdempotencyMigration,
	foundationMigration,
	backupRunTargetsRemoteFKMigration,
	mcpWorkflowsMigration,
	actorColumnsETLStateMigration,
	accountBillingDayRuleMigration,
	accountExcludeFromTotalMigration,
	annualRemindersMigration,
	githubCommunityMigration,
}

// Migrate 幂等地应用未执行过的迁移。
//
// 每一步单独成事务：半途失败时容器带着旧结构退出，而不是留下一个结构不完整的库。
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT    NOT NULL,
		applied_at TEXT    NOT NULL
	)`); err != nil {
		return fmt.Errorf("建迁移表：%w", err)
	}

	// 先把已应用版本读干净再开事务：连接池上限是 1，
	// 持有 rows 的同时再开事务会等同一根连接直到超时。
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("读迁移记录：%w", err)
	}
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读迁移记录：%w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("读迁移记录：%w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("读迁移记录：%w", err)
	}

	// 降级闸：库里的 schema 比本二进制新时拒绝启动。
	// 旧二进制不认识新列，继续跑会在不知情的情况下写坏结构；宁可不提供服务。
	if newest := maxApplied(applied); newest > SchemaVersion() {
		return fmt.Errorf(
			"库的 schema 版本是 %d，本二进制最高支持 %d：拒绝启动。"+
				"请用新版本程序启动，或从升级前的备份恢复",
			newest, SchemaVersion())
	}

	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		stmts := m.Stmts
		version, name := m.Version, m.Name
		if err := s.WithTx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range stmts {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("迁移 %d（%s）执行失败：%w", version, name, err)
				}
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
				version, name, FormatTime(time.Now()))
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion 返回当前代码期望的 schema 版本。
func SchemaVersion() int {
	if len(migrations) == 0 {
		return 0
	}
	return migrations[len(migrations)-1].Version
}

// maxApplied 返回已应用迁移里的最大版本；空库返回 0。
func maxApplied(applied map[int]bool) int {
	newest := 0
	for version := range applied {
		if version > newest {
			newest = version
		}
	}
	return newest
}
