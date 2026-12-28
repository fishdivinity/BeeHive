package store

// syncIntegrationMigration 建同步接入需要的持久表：设备级幂等回执与共享账本成员。
//
// 回执按 (device_id, operation_id) 落库并在 push 的同一事务里写入，
// 整批回滚时回执一并消失；进程重启后重放仍能命中。
// ledger_members 是共享访问的唯一权限来源，owner 行由账本自动创建或迁移回填。
var syncIntegrationMigration = migration{
	Version: 4,
	Name:    "sync_integration",
	Stmts: []string{
		`CREATE TABLE sync_operation_receipts (
			device_id     TEXT    NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
			operation_id  TEXT    NOT NULL,
			change_id     INTEGER NOT NULL,
			ledger_id     TEXT,
			entity_type   TEXT    NOT NULL,
			entity_sync_id TEXT   NOT NULL,
			action        TEXT    NOT NULL,
			PRIMARY KEY (device_id, operation_id)
		)`,

		`CREATE TABLE ledger_members (
			ledger_id  TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role       TEXT NOT NULL,
			invited_by TEXT REFERENCES users(id) ON DELETE SET NULL,
			joined_at  TEXT NOT NULL,
			PRIMARY KEY (ledger_id, user_id)
		)`,
		`CREATE INDEX idx_ledger_members_user ON ledger_members(user_id)`,

		`INSERT OR IGNORE INTO ledger_members(ledger_id, user_id, role, joined_at)
			SELECT id, user_id, 'owner', created_at FROM ledgers`,
	},
}
