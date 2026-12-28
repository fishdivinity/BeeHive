package store

// foundationMigration 建外围子系统的持久表与投影补列。
//
// 表结构照上游 models.py 定（fbcd7d5），类型按本项目约定统一：
// 时间 TEXT UTC、布尔 INTEGER 0/1、JSON TEXT。备份相关表在备份域接入前
// 先建好，避免各域各自改迁移；MCP 调用审计同样复用这里建的 mcp_call_logs。
var foundationMigration = migration{
	Version: 7,
	Name:    "foundation_tables",
	Stmts: []string{
		`CREATE TABLE ledger_invites (
			code        TEXT PRIMARY KEY,
			ledger_id   TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			invited_by  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			target_role TEXT NOT NULL,
			expires_at  TEXT NOT NULL,
			used_at     TEXT,
			used_by     TEXT REFERENCES users(id) ON DELETE SET NULL,
			created_at  TEXT NOT NULL
		)`,
		`CREATE INDEX idx_ledger_invites_ledger ON ledger_invites(ledger_id)`,
		`CREATE INDEX idx_ledger_invites_expires ON ledger_invites(expires_at)`,

		`CREATE TABLE audit_logs (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id       TEXT REFERENCES users(id) ON DELETE SET NULL,
			ledger_id     TEXT REFERENCES ledgers(id) ON DELETE SET NULL,
			action        TEXT NOT NULL,
			metadata_json TEXT NOT NULL,
			created_at    TEXT NOT NULL
		)`,
		`CREATE INDEX idx_audit_logs_user ON audit_logs(user_id)`,
		`CREATE INDEX idx_audit_logs_ledger ON audit_logs(ledger_id)`,
		`CREATE INDEX idx_audit_logs_action ON audit_logs(action)`,
		`CREATE INDEX idx_audit_logs_created ON audit_logs(created_at)`,

		`CREATE TABLE mcp_call_logs (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			pat_id        TEXT REFERENCES personal_access_tokens(id) ON DELETE SET NULL,
			pat_prefix    TEXT,
			pat_name      TEXT,
			tool_name     TEXT NOT NULL,
			status        TEXT NOT NULL,
			error_message TEXT,
			args_summary  TEXT,
			duration_ms   INTEGER NOT NULL DEFAULT 0,
			client_ip     TEXT,
			called_at     TEXT NOT NULL
		)`,
		`CREATE INDEX idx_mcp_call_logs_user ON mcp_call_logs(user_id)`,
		`CREATE INDEX idx_mcp_call_logs_pat ON mcp_call_logs(pat_id)`,
		`CREATE INDEX idx_mcp_call_logs_tool ON mcp_call_logs(tool_name)`,
		`CREATE INDEX idx_mcp_call_logs_status ON mcp_call_logs(status)`,
		`CREATE INDEX idx_mcp_call_logs_called ON mcp_call_logs(called_at)`,
		`CREATE INDEX ix_mcp_call_user_time ON mcp_call_logs(user_id, called_at DESC)`,

		`CREATE TABLE backup_snapshots (
			id            TEXT PRIMARY KEY,
			user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			ledger_id     TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			snapshot_json TEXT NOT NULL,
			note          TEXT,
			created_at    TEXT NOT NULL
		)`,
		`CREATE INDEX idx_backup_snapshots_user ON backup_snapshots(user_id)`,
		`CREATE INDEX idx_backup_snapshots_ledger ON backup_snapshots(ledger_id)`,

		`CREATE TABLE backup_artifacts (
			id              TEXT PRIMARY KEY,
			user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			ledger_id       TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			kind            TEXT NOT NULL,
			file_name       TEXT NOT NULL,
			storage_path    TEXT NOT NULL,
			content_type    TEXT,
			checksum_sha256 TEXT NOT NULL,
			size_bytes      INTEGER NOT NULL DEFAULT 0,
			metadata_json   TEXT NOT NULL,
			created_at      TEXT NOT NULL
		)`,
		`CREATE INDEX idx_backup_artifacts_user ON backup_artifacts(user_id)`,
		`CREATE INDEX idx_backup_artifacts_ledger ON backup_artifacts(ledger_id)`,
		`CREATE INDEX idx_backup_artifacts_kind ON backup_artifacts(kind)`,
		`CREATE INDEX idx_backup_artifacts_checksum ON backup_artifacts(checksum_sha256)`,
		`CREATE INDEX idx_backup_artifacts_ledger_created
			ON backup_artifacts(ledger_id, created_at)`,

		`CREATE TABLE backup_remotes (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name           TEXT NOT NULL,
			backend_type   TEXT NOT NULL,
			encrypted      INTEGER NOT NULL DEFAULT 0,
			config_summary TEXT,
			last_test_at   TEXT,
			last_test_ok   INTEGER,
			last_test_error TEXT,
			created_at     TEXT NOT NULL,
			updated_at     TEXT NOT NULL,
			UNIQUE (user_id, name)
		)`,
		`CREATE INDEX idx_backup_remotes_user ON backup_remotes(user_id)`,

		`CREATE TABLE backup_schedules (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name               TEXT NOT NULL,
			enabled            INTEGER NOT NULL DEFAULT 1,
			cron_expr          TEXT NOT NULL,
			cron_effective_at  TEXT,
			retention_days     INTEGER NOT NULL DEFAULT 30,
			include_attachments INTEGER NOT NULL DEFAULT 1,
			next_run_at        TEXT,
			last_run_at        TEXT,
			last_run_status    TEXT,
			created_at         TEXT NOT NULL,
			updated_at         TEXT NOT NULL
		)`,
		`CREATE INDEX idx_backup_schedules_user ON backup_schedules(user_id)`,
		`CREATE INDEX idx_backup_schedules_next ON backup_schedules(next_run_at)`,

		`CREATE TABLE backup_schedule_remotes (
			schedule_id INTEGER NOT NULL REFERENCES backup_schedules(id) ON DELETE CASCADE,
			remote_id   INTEGER NOT NULL REFERENCES backup_remotes(id) ON DELETE RESTRICT,
			sort_order  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (schedule_id, remote_id)
		)`,
		`CREATE INDEX idx_backup_schedule_remotes_remote
			ON backup_schedule_remotes(remote_id)`,

		`CREATE TABLE backup_runs (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			schedule_id     INTEGER REFERENCES backup_schedules(id) ON DELETE SET NULL,
			started_at      TEXT NOT NULL,
			finished_at     TEXT,
			status          TEXT NOT NULL DEFAULT 'running',
			backup_filename TEXT,
			bytes_total     INTEGER,
			error_message   TEXT,
			log_text        TEXT
		)`,
		`CREATE INDEX idx_backup_runs_user ON backup_runs(user_id)`,
		`CREATE INDEX idx_backup_runs_schedule ON backup_runs(schedule_id)`,
		`CREATE INDEX idx_backup_runs_status ON backup_runs(status)`,
		`CREATE INDEX idx_backup_runs_started ON backup_runs(started_at)`,

		`CREATE TABLE backup_run_targets (
			id               INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id           INTEGER NOT NULL REFERENCES backup_runs(id) ON DELETE CASCADE,
			remote_id        INTEGER NOT NULL REFERENCES backup_remotes(id),
			status           TEXT NOT NULL DEFAULT 'pending',
			started_at       TEXT,
			finished_at      TEXT,
			bytes_transferred INTEGER,
			error_message    TEXT
		)`,
		`CREATE INDEX idx_backup_run_targets_run ON backup_run_targets(run_id)`,
		`CREATE INDEX idx_backup_run_targets_remote ON backup_run_targets(remote_id)`,

		`ALTER TABLE read_tx_projection ADD COLUMN pending_attachment_gc_json TEXT`,
		`ALTER TABLE read_tx_projection ADD COLUMN attachment_gc_after TEXT`,
		`CREATE INDEX ix_read_tx_attachment_gc_after
			ON read_tx_projection(attachment_gc_after)`,
	},
}
