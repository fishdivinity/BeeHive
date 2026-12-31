-- 上游 SQLite schema（由 third_party/BeeCount-Cloud/src/models.py @ 390e2b91（1.13.1）的 SQLAlchemy metadata 生成）。
-- 反向导出用：alembic_version=0031_github_community 时上游 `alembic upgrade head` 不再执行迁移。
-- 本文件由 scripts/qa/gen_etl_fixture.py 从 fixture 的 sqlite_master 导出，勿手改。
CREATE TABLE alembic_version (version_num VARCHAR(32) NOT NULL, CONSTRAINT alembic_version_pkc PRIMARY KEY (version_num));
CREATE TABLE annual_reminders (
	user_id VARCHAR(36) NOT NULL, 
	muted BOOLEAN DEFAULT 0 NOT NULL, 
	shown_year INTEGER DEFAULT '0' NOT NULL, 
	shown_at BIGINT DEFAULT '0' NOT NULL, 
	viewed_year INTEGER DEFAULT '0' NOT NULL, 
	hidden_year INTEGER DEFAULT '0' NOT NULL, 
	PRIMARY KEY (user_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE attachment_files (
	id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36), 
	user_id VARCHAR(36) NOT NULL, 
	sha256 VARCHAR(64) NOT NULL, 
	size_bytes BIGINT NOT NULL, 
	mime_type VARCHAR(128), 
	file_name VARCHAR(255), 
	storage_path VARCHAR(1024) NOT NULL, 
	attachment_kind VARCHAR(32) DEFAULT 'transaction' NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE audit_logs (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36), 
	ledger_id VARCHAR(36), 
	action VARCHAR(128) NOT NULL, 
	metadata_json JSON NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE SET NULL, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE SET NULL
);
CREATE TABLE backup_artifacts (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	kind VARCHAR(16) NOT NULL, 
	file_name VARCHAR(255) NOT NULL, 
	storage_path VARCHAR(1024) NOT NULL, 
	content_type VARCHAR(128), 
	checksum_sha256 VARCHAR(64) NOT NULL, 
	size_bytes BIGINT NOT NULL, 
	metadata_json JSON NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE backup_remotes (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	name VARCHAR(64) NOT NULL, 
	backend_type VARCHAR(32) NOT NULL, 
	encrypted BOOLEAN NOT NULL, 
	config_summary JSON, 
	last_test_at DATETIME, 
	last_test_ok BOOLEAN, 
	last_test_error TEXT, 
	created_at DATETIME NOT NULL, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_backup_remote_user_name UNIQUE (user_id, name), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE backup_run_targets (
	id INTEGER NOT NULL, 
	run_id INTEGER NOT NULL, 
	remote_id INTEGER NOT NULL, 
	status VARCHAR(16) NOT NULL, 
	started_at DATETIME, 
	finished_at DATETIME, 
	bytes_transferred BIGINT, 
	error_message TEXT, 
	PRIMARY KEY (id), 
	FOREIGN KEY(run_id) REFERENCES backup_runs (id) ON DELETE CASCADE, 
	FOREIGN KEY(remote_id) REFERENCES backup_remotes (id)
);
CREATE TABLE backup_runs (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	schedule_id INTEGER, 
	started_at DATETIME NOT NULL, 
	finished_at DATETIME, 
	status VARCHAR(16) NOT NULL, 
	backup_filename VARCHAR(128), 
	bytes_total BIGINT, 
	error_message TEXT, 
	log_text TEXT, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(schedule_id) REFERENCES backup_schedules (id) ON DELETE SET NULL
);
CREATE TABLE backup_schedule_remotes (
	schedule_id INTEGER NOT NULL, 
	remote_id INTEGER NOT NULL, 
	sort_order INTEGER NOT NULL, 
	PRIMARY KEY (schedule_id, remote_id), 
	FOREIGN KEY(schedule_id) REFERENCES backup_schedules (id) ON DELETE CASCADE, 
	FOREIGN KEY(remote_id) REFERENCES backup_remotes (id) ON DELETE RESTRICT
);
CREATE TABLE backup_schedules (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	name VARCHAR(128) NOT NULL, 
	enabled BOOLEAN NOT NULL, 
	cron_expr VARCHAR(64) NOT NULL, 
	cron_effective_at DATETIME, 
	retention_days INTEGER NOT NULL, 
	include_attachments BOOLEAN NOT NULL, 
	next_run_at DATETIME, 
	last_run_at DATETIME, 
	last_run_status VARCHAR(16), 
	created_at DATETIME NOT NULL, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE backup_snapshots (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	snapshot_json TEXT NOT NULL, 
	note VARCHAR(255), 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE device_sync_failures (
	device_id VARCHAR(36) NOT NULL, 
	direction VARCHAR(4) NOT NULL, 
	incident_id VARCHAR(36) NOT NULL, 
	failure_count INTEGER NOT NULL, 
	reason VARCHAR(32) NOT NULL, 
	first_failed_at DATETIME NOT NULL, 
	last_failed_at DATETIME NOT NULL, 
	PRIMARY KEY (device_id, direction), 
	FOREIGN KEY(device_id) REFERENCES devices (id) ON DELETE CASCADE
);
CREATE TABLE devices (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	name VARCHAR(128) NOT NULL, 
	platform VARCHAR(32) NOT NULL, 
	app_version VARCHAR(64), 
	os_version VARCHAR(64), 
	device_model VARCHAR(128), 
	last_ip VARCHAR(64), 
	last_seen_at DATETIME NOT NULL, 
	revoked_at DATETIME, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE exchange_rate_cache (
	base_currency VARCHAR(16) NOT NULL, 
	rate_date VARCHAR(10) NOT NULL, 
	source VARCHAR(32) NOT NULL, 
	payload_json JSON NOT NULL, 
	fetched_at DATETIME NOT NULL, 
	PRIMARY KEY (base_currency)
);
CREATE TABLE ledger_invites (
	code VARCHAR(8) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	invited_by VARCHAR(36) NOT NULL, 
	target_role VARCHAR(16) NOT NULL, 
	expires_at DATETIME NOT NULL, 
	used_at DATETIME, 
	used_by VARCHAR(36), 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (code), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(invited_by) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(used_by) REFERENCES users (id) ON DELETE SET NULL
);
CREATE TABLE ledger_members (
	ledger_id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	role VARCHAR(16) NOT NULL, 
	invited_by VARCHAR(36), 
	joined_at DATETIME NOT NULL, 
	PRIMARY KEY (ledger_id, user_id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(invited_by) REFERENCES users (id) ON DELETE SET NULL
);
CREATE TABLE ledgers (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	external_id VARCHAR(128) NOT NULL, 
	name VARCHAR(255), 
	currency VARCHAR(16) DEFAULT 'CNY' NOT NULL, 
	month_start_day INTEGER DEFAULT '1' NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_ledgers_user_external UNIQUE (user_id, external_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE mcp_call_logs (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	pat_id VARCHAR(36), 
	pat_prefix VARCHAR(32), 
	pat_name VARCHAR(128), 
	tool_name VARCHAR(64) NOT NULL, 
	status VARCHAR(16) NOT NULL, 
	error_message TEXT, 
	args_summary TEXT, 
	duration_ms INTEGER NOT NULL, 
	client_ip VARCHAR(64), 
	called_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(pat_id) REFERENCES personal_access_tokens (id) ON DELETE SET NULL
);
CREATE TABLE mcp_source_references (
	id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	tx_sync_id VARCHAR(255) NOT NULL, 
	source_system VARCHAR(128) NOT NULL, 
	source_id VARCHAR(255) NOT NULL, 
	metadata_json JSON NOT NULL, 
	created_by_user_id VARCHAR(36) NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_mcp_source_identity UNIQUE (ledger_id, source_system, source_id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(created_by_user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE mcp_state_records (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	kind VARCHAR(32) NOT NULL, 
	revision INTEGER NOT NULL, 
	status VARCHAR(32) NOT NULL, 
	data_json JSON NOT NULL, 
	next_due_at DATETIME, 
	created_at DATETIME NOT NULL, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE mcp_write_operations (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36) NOT NULL, 
	request_key VARCHAR(128) NOT NULL, 
	request_hash VARCHAR(64) NOT NULL, 
	kind VARCHAR(64) NOT NULL, 
	status VARCHAR(32) NOT NULL, 
	plan_json JSON NOT NULL, 
	results_json JSON NOT NULL, 
	error_json JSON, 
	lease_id VARCHAR(36), 
	lease_until DATETIME, 
	created_at DATETIME NOT NULL, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_mcp_operation_key UNIQUE (user_id, request_key), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE personal_access_tokens (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	name VARCHAR(128) NOT NULL, 
	token_hash VARCHAR(128) NOT NULL, 
	prefix VARCHAR(32) NOT NULL, 
	scopes_json TEXT NOT NULL, 
	expires_at DATETIME, 
	last_used_at DATETIME, 
	last_used_ip VARCHAR(64), 
	revoked_at DATETIME, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE read_budget_projection (
	ledger_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	budget_type VARCHAR(32), 
	category_sync_id VARCHAR(255), 
	amount FLOAT, 
	period VARCHAR(32), 
	start_day INTEGER, 
	enabled BOOLEAN NOT NULL, 
	source_change_id BIGINT NOT NULL, 
	PRIMARY KEY (ledger_id, sync_id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE read_tx_projection (
	ledger_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	tx_type VARCHAR(32) NOT NULL, 
	amount FLOAT NOT NULL, 
	happened_at DATETIME NOT NULL, 
	note TEXT, 
	category_sync_id VARCHAR(255), 
	category_name TEXT, 
	category_kind VARCHAR(32), 
	account_sync_id VARCHAR(255), 
	account_name TEXT, 
	from_account_sync_id VARCHAR(255), 
	from_account_name TEXT, 
	to_account_sync_id VARCHAR(255), 
	to_account_name TEXT, 
	tags_csv TEXT, 
	tag_sync_ids_json TEXT, 
	attachments_json TEXT, 
	pending_attachment_gc_json TEXT, 
	attachment_gc_after DATETIME, 
	tx_index INTEGER NOT NULL, 
	created_by_user_id VARCHAR(36), 
	last_edited_by_user_id VARCHAR(36), 
	source_change_id BIGINT NOT NULL, 
	exclude_from_stats BOOLEAN DEFAULT 0 NOT NULL, 
	exclude_from_budget BOOLEAN DEFAULT 0 NOT NULL, 
	currency_code VARCHAR(16), 
	native_amount FLOAT, 
	PRIMARY KEY (ledger_id, sync_id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE, 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE recovery_codes (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	code_hash VARCHAR(64) NOT NULL, 
	used_at DATETIME, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE refresh_tokens (
	id VARCHAR(36) NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	device_id VARCHAR(36), 
	token_hash VARCHAR(128) NOT NULL, 
	expires_at DATETIME NOT NULL, 
	revoked_at DATETIME, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE sync_changes (
	change_id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	ledger_id VARCHAR(36), 
	scope VARCHAR(8) DEFAULT 'ledger' NOT NULL, 
	entity_type VARCHAR(64) NOT NULL, 
	entity_sync_id VARCHAR(255) NOT NULL, 
	action VARCHAR(16) NOT NULL, 
	payload_json JSON NOT NULL, 
	updated_at DATETIME NOT NULL, 
	updated_by_device_id VARCHAR(36), 
	updated_by_user_id VARCHAR(36), 
	PRIMARY KEY (change_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE sync_cursors (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	device_id VARCHAR(36) NOT NULL, 
	ledger_external_id VARCHAR(128) NOT NULL, 
	last_cursor BIGINT NOT NULL, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_sync_cursor UNIQUE (user_id, device_id, ledger_external_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE sync_operation_receipts (
	device_id VARCHAR(36) NOT NULL, 
	operation_id VARCHAR(64) NOT NULL, 
	change_id BIGINT NOT NULL, 
	ledger_id VARCHAR(36), 
	entity_type VARCHAR(64) NOT NULL, 
	entity_sync_id VARCHAR(255) NOT NULL, 
	action VARCHAR(16) NOT NULL, 
	PRIMARY KEY (device_id, operation_id), 
	FOREIGN KEY(device_id) REFERENCES devices (id) ON DELETE CASCADE
);
CREATE TABLE sync_push_idempotency (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	device_id VARCHAR(64) NOT NULL, 
	idempotency_key VARCHAR(128) NOT NULL, 
	request_hash VARCHAR(128) NOT NULL, 
	response_json JSON NOT NULL, 
	created_at DATETIME NOT NULL, 
	expires_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_sync_push_idempotency UNIQUE (user_id, device_id, idempotency_key), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE transaction_move_receipts (
	user_id VARCHAR(36) NOT NULL, 
	operation_id VARCHAR(36) NOT NULL, 
	request_hash VARCHAR(64) NOT NULL, 
	result_json JSON NOT NULL, 
	PRIMARY KEY (user_id, operation_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE transaction_move_retirements (
	ledger_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	PRIMARY KEY (ledger_id, sync_id), 
	FOREIGN KEY(ledger_id) REFERENCES ledgers (id) ON DELETE CASCADE
);
CREATE TABLE user_account_projection (
	user_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	name TEXT, 
	account_type VARCHAR(64), 
	currency VARCHAR(16), 
	initial_balance FLOAT, 
	note TEXT, 
	credit_limit FLOAT, 
	billing_day INTEGER, 
	payment_due_day INTEGER, 
	billing_day_rule VARCHAR(32), 
	bank_name TEXT, 
	card_last_four VARCHAR(8), 
	source_change_id BIGINT NOT NULL, 
	hidden BOOLEAN DEFAULT 0 NOT NULL, 
	exclude_from_total BOOLEAN DEFAULT 0 NOT NULL, 
	PRIMARY KEY (user_id, sync_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE user_category_projection (
	user_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	name TEXT, 
	kind VARCHAR(32), 
	level INTEGER, 
	sort_order INTEGER, 
	icon VARCHAR(255), 
	icon_type VARCHAR(32), 
	custom_icon_path VARCHAR(1024), 
	icon_cloud_file_id VARCHAR(36), 
	icon_cloud_sha256 VARCHAR(64), 
	parent_name TEXT, 
	parent_sync_id VARCHAR(255), 
	source_change_id BIGINT NOT NULL, 
	PRIMARY KEY (user_id, sync_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE user_exchange_rate_projection (
	user_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	base_currency VARCHAR(16) NOT NULL, 
	quote_currency VARCHAR(16) NOT NULL, 
	rate VARCHAR(32) NOT NULL, 
	updated_at DATETIME NOT NULL, 
	source_change_id BIGINT NOT NULL, 
	PRIMARY KEY (user_id, sync_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE user_notification_reads (
	user_id VARCHAR(36) NOT NULL, 
	notification_id VARCHAR(128) NOT NULL, 
	PRIMARY KEY (user_id, notification_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE user_profiles (
	id INTEGER NOT NULL, 
	user_id VARCHAR(36) NOT NULL, 
	display_name VARCHAR(64), 
	avatar_file_id VARCHAR(128), 
	avatar_version INTEGER NOT NULL, 
	income_is_red BOOLEAN, 
	theme_primary_color VARCHAR(7), 
	appearance_json TEXT, 
	ai_config_json TEXT, 
	primary_currency VARCHAR(16), 
	github_community_json TEXT, 
	updated_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE user_tag_projection (
	user_id VARCHAR(36) NOT NULL, 
	sync_id VARCHAR(255) NOT NULL, 
	name TEXT, 
	color VARCHAR(32), 
	source_change_id BIGINT NOT NULL, 
	PRIMARY KEY (user_id, sync_id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE TABLE users (
	id VARCHAR(36) NOT NULL, 
	email VARCHAR(255) NOT NULL, 
	password_hash VARCHAR(255) NOT NULL, 
	is_admin BOOLEAN NOT NULL, 
	is_enabled BOOLEAN NOT NULL, 
	created_at DATETIME NOT NULL, 
	totp_secret_encrypted TEXT, 
	totp_enabled BOOLEAN NOT NULL, 
	totp_enabled_at DATETIME, 
	PRIMARY KEY (id)
);
CREATE TABLE ws_relay_frames (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT, 
	user_id VARCHAR(36) NOT NULL, 
	payload TEXT NOT NULL, 
	created_at DATETIME NOT NULL
);
CREATE INDEX idx_attachment_files_ledger_created ON attachment_files (ledger_id, created_at);
CREATE INDEX idx_attachment_files_sha256 ON attachment_files (sha256);
CREATE INDEX idx_backup_artifacts_ledger_created ON backup_artifacts (ledger_id, created_at);
CREATE INDEX idx_sync_changes_entity_latest ON sync_changes (ledger_id, entity_type, entity_sync_id, change_id);
CREATE INDEX idx_sync_changes_ledger_cursor ON sync_changes (ledger_id, change_id);
CREATE INDEX idx_sync_changes_user_cursor ON sync_changes (user_id, change_id);
CREATE INDEX idx_sync_changes_user_scope_cursor ON sync_changes (user_id, scope, change_id);
CREATE INDEX ix_attachment_files_created_at ON attachment_files (created_at);
CREATE INDEX ix_attachment_files_ledger_id ON attachment_files (ledger_id);
CREATE INDEX ix_attachment_files_sha256 ON attachment_files (sha256);
CREATE INDEX ix_attachment_files_user_id ON attachment_files (user_id);
CREATE INDEX ix_audit_logs_action ON audit_logs (action);
CREATE INDEX ix_audit_logs_created_at ON audit_logs (created_at);
CREATE INDEX ix_audit_logs_ledger_id ON audit_logs (ledger_id);
CREATE INDEX ix_audit_logs_user_id ON audit_logs (user_id);
CREATE INDEX ix_backup_artifacts_checksum_sha256 ON backup_artifacts (checksum_sha256);
CREATE INDEX ix_backup_artifacts_created_at ON backup_artifacts (created_at);
CREATE INDEX ix_backup_artifacts_kind ON backup_artifacts (kind);
CREATE INDEX ix_backup_artifacts_ledger_id ON backup_artifacts (ledger_id);
CREATE INDEX ix_backup_artifacts_user_id ON backup_artifacts (user_id);
CREATE INDEX ix_backup_remotes_user_id ON backup_remotes (user_id);
CREATE INDEX ix_backup_run_targets_remote_id ON backup_run_targets (remote_id);
CREATE INDEX ix_backup_run_targets_run_id ON backup_run_targets (run_id);
CREATE INDEX ix_backup_runs_schedule_id ON backup_runs (schedule_id);
CREATE INDEX ix_backup_runs_status ON backup_runs (status);
CREATE INDEX ix_backup_runs_user_id ON backup_runs (user_id);
CREATE INDEX ix_backup_schedules_user_id ON backup_schedules (user_id);
CREATE INDEX ix_backup_snapshots_ledger_id ON backup_snapshots (ledger_id);
CREATE INDEX ix_backup_snapshots_user_id ON backup_snapshots (user_id);
CREATE INDEX ix_devices_last_seen_at ON devices (last_seen_at);
CREATE INDEX ix_devices_revoked_at ON devices (revoked_at);
CREATE INDEX ix_devices_user_id ON devices (user_id);
CREATE INDEX ix_ledger_invites_expires_at ON ledger_invites (expires_at);
CREATE INDEX ix_ledger_invites_ledger_id ON ledger_invites (ledger_id);
CREATE INDEX ix_ledger_members_ledger_id ON ledger_members (ledger_id);
CREATE INDEX ix_ledger_members_user_id ON ledger_members (user_id);
CREATE INDEX ix_ledgers_external_id ON ledgers (external_id);
CREATE INDEX ix_ledgers_user_id ON ledgers (user_id);
CREATE INDEX ix_mcp_call_logs_called_at ON mcp_call_logs (called_at);
CREATE INDEX ix_mcp_call_logs_pat_id ON mcp_call_logs (pat_id);
CREATE INDEX ix_mcp_call_logs_status ON mcp_call_logs (status);
CREATE INDEX ix_mcp_call_logs_tool_name ON mcp_call_logs (tool_name);
CREATE INDEX ix_mcp_call_logs_user_id ON mcp_call_logs (user_id);
CREATE INDEX ix_mcp_call_user_time ON mcp_call_logs (user_id, called_at DESC);
CREATE INDEX ix_mcp_source_references_ledger_id ON mcp_source_references (ledger_id);
CREATE INDEX ix_mcp_source_references_tx_sync_id ON mcp_source_references (tx_sync_id);
CREATE INDEX ix_mcp_state_records_kind ON mcp_state_records (kind);
CREATE INDEX ix_mcp_state_records_ledger_id ON mcp_state_records (ledger_id);
CREATE INDEX ix_mcp_state_records_next_due_at ON mcp_state_records (next_due_at);
CREATE INDEX ix_mcp_state_records_status ON mcp_state_records (status);
CREATE INDEX ix_mcp_state_records_user_id ON mcp_state_records (user_id);
CREATE INDEX ix_mcp_write_operations_ledger_id ON mcp_write_operations (ledger_id);
CREATE INDEX ix_mcp_write_operations_user_id ON mcp_write_operations (user_id);
CREATE INDEX ix_pat_user_active ON personal_access_tokens (user_id, revoked_at);
CREATE INDEX ix_personal_access_tokens_prefix ON personal_access_tokens (prefix);
CREATE INDEX ix_personal_access_tokens_revoked_at ON personal_access_tokens (revoked_at);
CREATE UNIQUE INDEX ix_personal_access_tokens_token_hash ON personal_access_tokens (token_hash);
CREATE INDEX ix_personal_access_tokens_user_id ON personal_access_tokens (user_id);
CREATE INDEX ix_read_budget_ledger_cat ON read_budget_projection (ledger_id, category_sync_id);
CREATE INDEX ix_read_budget_projection_user_id ON read_budget_projection (user_id);
CREATE INDEX ix_read_tx_ledger_account ON read_tx_projection (ledger_id, account_sync_id);
CREATE INDEX ix_read_tx_ledger_category ON read_tx_projection (ledger_id, category_sync_id);
CREATE INDEX ix_read_tx_ledger_time ON read_tx_projection (ledger_id, happened_at DESC, tx_index DESC);
CREATE INDEX ix_read_tx_projection_attachment_gc_after ON read_tx_projection (attachment_gc_after);
CREATE INDEX ix_read_tx_projection_user_id ON read_tx_projection (user_id);
CREATE INDEX ix_read_tx_user_time ON read_tx_projection (user_id, happened_at DESC);
CREATE INDEX ix_recovery_codes_user_id ON recovery_codes (user_id);
CREATE INDEX ix_refresh_tokens_device_id ON refresh_tokens (device_id);
CREATE UNIQUE INDEX ix_refresh_tokens_token_hash ON refresh_tokens (token_hash);
CREATE INDEX ix_refresh_tokens_user_id ON refresh_tokens (user_id);
CREATE INDEX ix_sync_changes_action ON sync_changes (action);
CREATE INDEX ix_sync_changes_entity_sync_id ON sync_changes (entity_sync_id);
CREATE INDEX ix_sync_changes_entity_type ON sync_changes (entity_type);
CREATE INDEX ix_sync_changes_ledger_id ON sync_changes (ledger_id);
CREATE INDEX ix_sync_changes_scope ON sync_changes (scope);
CREATE INDEX ix_sync_changes_updated_at ON sync_changes (updated_at);
CREATE INDEX ix_sync_changes_updated_by_device_id ON sync_changes (updated_by_device_id);
CREATE INDEX ix_sync_changes_updated_by_user_id ON sync_changes (updated_by_user_id);
CREATE INDEX ix_sync_changes_user_id ON sync_changes (user_id);
CREATE INDEX ix_sync_cursors_device_id ON sync_cursors (device_id);
CREATE INDEX ix_sync_cursors_ledger_external_id ON sync_cursors (ledger_external_id);
CREATE INDEX ix_sync_cursors_user_id ON sync_cursors (user_id);
CREATE INDEX ix_sync_push_idempotency_device_id ON sync_push_idempotency (device_id);
CREATE INDEX ix_sync_push_idempotency_expires_at ON sync_push_idempotency (expires_at);
CREATE INDEX ix_sync_push_idempotency_idempotency_key ON sync_push_idempotency (idempotency_key);
CREATE INDEX ix_sync_push_idempotency_user_id ON sync_push_idempotency (user_id);
CREATE INDEX ix_user_cat_kind ON user_category_projection (user_id, kind);
CREATE UNIQUE INDEX ix_user_profiles_user_id ON user_profiles (user_id);
CREATE INDEX ix_user_rate_pair ON user_exchange_rate_projection (user_id, base_currency, quote_currency);
CREATE UNIQUE INDEX ix_users_email ON users (email);
CREATE INDEX ix_users_is_admin ON users (is_admin);
CREATE INDEX ix_users_is_enabled ON users (is_enabled);
CREATE INDEX ix_ws_relay_frames_created_at ON ws_relay_frames (created_at);
