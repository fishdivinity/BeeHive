package store

// mcpWorkflowsMigration 建 MCP 工作流持久化三表与索引。
//
// 表结构照上游 alembic 0021_mcp_workflows 与 models.py 定，类型按本项目约定统一：
// 时间 TEXT UTC、JSON TEXT、默认值落成 DDL DEFAULT。唯一约束名与上游一致：
// 写入方靠唯一冲突做幂等（operation key）与来源预留竞争（source identity）。
var mcpWorkflowsMigration = migration{
	Version: 9,
	Name:    "mcp_workflows",
	Stmts: []string{
		`CREATE TABLE mcp_write_operations (
			id           TEXT    PRIMARY KEY,
			user_id      TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			ledger_id    TEXT    NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			request_key  TEXT    NOT NULL,
			request_hash TEXT    NOT NULL,
			kind         TEXT    NOT NULL,
			status       TEXT    NOT NULL DEFAULT 'pending',
			plan_json    TEXT    NOT NULL,
			results_json TEXT    NOT NULL,
			error_json   TEXT,
			lease_id     TEXT,
			lease_until  TEXT,
			created_at   TEXT    NOT NULL,
			updated_at   TEXT    NOT NULL,
			UNIQUE (user_id, request_key)
		)`,
		`CREATE INDEX ix_mcp_write_operations_user_id
			ON mcp_write_operations(user_id)`,
		`CREATE INDEX ix_mcp_write_operations_ledger_id
			ON mcp_write_operations(ledger_id)`,

		`CREATE TABLE mcp_state_records (
			id          TEXT    PRIMARY KEY,
			user_id     TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			ledger_id   TEXT    NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			kind        TEXT    NOT NULL,
			revision    INTEGER NOT NULL DEFAULT 1,
			status      TEXT    NOT NULL DEFAULT 'open',
			data_json   TEXT    NOT NULL,
			next_due_at TEXT,
			created_at  TEXT    NOT NULL,
			updated_at  TEXT    NOT NULL
		)`,
		`CREATE INDEX ix_mcp_state_records_user_id
			ON mcp_state_records(user_id)`,
		`CREATE INDEX ix_mcp_state_records_ledger_id
			ON mcp_state_records(ledger_id)`,
		`CREATE INDEX ix_mcp_state_records_kind
			ON mcp_state_records(kind)`,
		`CREATE INDEX ix_mcp_state_records_status
			ON mcp_state_records(status)`,
		`CREATE INDEX ix_mcp_state_records_next_due_at
			ON mcp_state_records(next_due_at)`,

		`CREATE TABLE mcp_source_references (
			id                 TEXT PRIMARY KEY,
			ledger_id          TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			tx_sync_id         TEXT NOT NULL,
			source_system      TEXT NOT NULL,
			source_id          TEXT NOT NULL,
			metadata_json      TEXT NOT NULL,
			created_by_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at         TEXT NOT NULL,
			UNIQUE (ledger_id, source_system, source_id)
		)`,
		`CREATE INDEX ix_mcp_source_references_ledger_id
			ON mcp_source_references(ledger_id)`,
		`CREATE INDEX ix_mcp_source_references_tx_sync_id
			ON mcp_source_references(tx_sync_id)`,
	},
}
