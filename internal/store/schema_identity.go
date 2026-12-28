package store

// identityMigration 建身份侧的基表：账号、凭据、设备、账本归属。
//
// 列与默认值照上游 SQLAlchemy 模型定（models.py），类型按本项目约定统一：
// 时间一律 TEXT（UTC、无时区后缀），布尔一律 INTEGER 的 0/1，JSON 一律 TEXT。
// 布尔与固定文本的默认值落成 DDL DEFAULT；时间列不设默认——utcnow 由写入方给，
// DDL 表达不了这套时区与精度规则。
//
// refresh_tokens.device_id 不设外键：上游就没有，解绑设备不等于吊销 token。
var identityMigration = migration{
	Version: 2,
	Name:    "identity",
	Stmts: []string{
		`CREATE TABLE users (
			id                    TEXT    PRIMARY KEY,
			email                 TEXT    NOT NULL UNIQUE,
			password_hash         TEXT    NOT NULL,
			is_admin              INTEGER NOT NULL DEFAULT 0,
			is_enabled            INTEGER NOT NULL DEFAULT 1,
			created_at            TEXT    NOT NULL,
			totp_secret_encrypted TEXT,
			totp_enabled          INTEGER NOT NULL DEFAULT 0,
			totp_enabled_at       TEXT
		)`,
		`CREATE INDEX idx_users_is_admin ON users(is_admin)`,
		`CREATE INDEX idx_users_is_enabled ON users(is_enabled)`,

		`CREATE TABLE user_profiles (
			id                  INTEGER PRIMARY KEY,
			user_id             TEXT    NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
			display_name        TEXT,
			avatar_file_id      TEXT,
			avatar_version      INTEGER NOT NULL DEFAULT 0,
			income_is_red       INTEGER,
			theme_primary_color TEXT,
			appearance_json     TEXT,
			ai_config_json      TEXT,
			primary_currency    TEXT,
			updated_at          TEXT    NOT NULL
		)`,

		`CREATE TABLE refresh_tokens (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			device_id  TEXT,
			token_hash TEXT NOT NULL UNIQUE,
			expires_at TEXT NOT NULL,
			revoked_at TEXT,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX idx_refresh_tokens_user ON refresh_tokens(user_id)`,
		`CREATE INDEX idx_refresh_tokens_device ON refresh_tokens(device_id)`,

		`CREATE TABLE personal_access_tokens (
			id           TEXT    PRIMARY KEY,
			user_id      TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name         TEXT    NOT NULL,
			token_hash   TEXT    NOT NULL UNIQUE,
			prefix       TEXT    NOT NULL,
			scopes_json  TEXT    NOT NULL DEFAULT '[]',
			expires_at   TEXT,
			last_used_at TEXT,
			last_used_ip TEXT,
			revoked_at   TEXT,
			created_at   TEXT    NOT NULL
		)`,
		`CREATE INDEX idx_pat_user_active ON personal_access_tokens(user_id, revoked_at)`,
		`CREATE INDEX idx_pat_prefix ON personal_access_tokens(prefix)`,

		`CREATE TABLE recovery_codes (
			id         INTEGER PRIMARY KEY,
			user_id    TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			code_hash  TEXT    NOT NULL,
			used_at    TEXT,
			created_at TEXT    NOT NULL
		)`,
		`CREATE INDEX idx_recovery_codes_user ON recovery_codes(user_id)`,

		`CREATE TABLE devices (
			id           TEXT PRIMARY KEY,
			user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name         TEXT NOT NULL DEFAULT 'Unknown Device',
			platform     TEXT NOT NULL DEFAULT 'unknown',
			app_version  TEXT,
			os_version   TEXT,
			device_model TEXT,
			last_ip      TEXT,
			last_seen_at TEXT NOT NULL,
			revoked_at   TEXT,
			created_at   TEXT NOT NULL
		)`,
		`CREATE INDEX idx_devices_user ON devices(user_id)`,

		`CREATE TABLE device_sync_failures (
			device_id       TEXT    NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
			direction       TEXT    NOT NULL,
			incident_id     TEXT    NOT NULL,
			failure_count   INTEGER NOT NULL,
			reason          TEXT    NOT NULL,
			first_failed_at TEXT    NOT NULL,
			last_failed_at  TEXT    NOT NULL,
			PRIMARY KEY (device_id, direction)
		)`,

		// external_id 是客户端账本的 sync_id；user_id + external_id 唯一，
		// 因为同一个账本在每台设备上都用同一个 external_id 建过一次。
		`CREATE TABLE ledgers (
			id              TEXT    PRIMARY KEY,
			user_id         TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			external_id     TEXT    NOT NULL,
			name            TEXT,
			currency        TEXT    NOT NULL DEFAULT 'CNY',
			month_start_day INTEGER NOT NULL DEFAULT 1,
			created_at      TEXT    NOT NULL,
			UNIQUE (user_id, external_id)
		)`,
	},
}
