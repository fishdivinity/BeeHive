package store

// actorColumnsETLStateMigration 是 schema v10：让设备/操作者列可空，并建移动/通知状态表与 ETL 断点表。
//
// change_log/entity 的 updated_by_device_id 从 NOT NULL 收紧为可空：上游
// SyncChange 两列均可空（models.py:392-393），服务端 restore 无设备来源时写
// NULL（admin.py:1009-1011）。旧 Go 版本把无设备写成了空串，升级时把空串折回
// NULL，语义从“未知设备标识”回到“没有设备”。
//
// updated_by_user_id 是 v10 新增列：上游 push/write/restore 都写真实操作者。
// 旧 Go 行无法完整还原共享账本里 editor 的身份，只能回填能确定的来源：
// user-scope 与 ledger_snapshot 行的 user_id 就是操作者；交易 payload 里带
// updatedByUserId 的直接取用；其余留 NULL（未知，而不是错填账本 owner）。
//
// SQLite 不能把 NOT NULL 列改成可空，只能重建表并搬运数据；索引与 CHECK 随之重建。
var actorColumnsETLStateMigration = migration{
	Version: 10,
	Name:    "actor_columns_etl_state",
	Stmts: []string{
		`CREATE TABLE change_log_v10 (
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
			updated_by_device_id TEXT,
			updated_by_user_id   TEXT,
			created_at           TEXT    NOT NULL,
			CHECK (scope  IN ('ledger', 'user')),
			CHECK (action IN ('upsert', 'delete'))
		)`,
		`INSERT INTO change_log_v10(seq, scope, scope_key, ledger_id, user_id, entity_type,
			entity_sync_id, action, payload, updated_at, updated_by_device_id, updated_by_user_id, created_at)
		SELECT seq, scope, scope_key, ledger_id, user_id, entity_type,
			entity_sync_id, action, payload, updated_at,
			CASE WHEN updated_by_device_id = '' THEN NULL ELSE updated_by_device_id END,
			CASE
				WHEN scope = 'user' OR entity_type = 'ledger_snapshot' THEN user_id
				WHEN json_valid(payload) AND json_type(payload, '$.updatedByUserId') = 'text'
					THEN NULLIF(TRIM(json_extract(payload, '$.updatedByUserId')), '')
				ELSE NULL
			END,
			created_at
		FROM change_log`,
		`DROP TABLE change_log`,
		`ALTER TABLE change_log_v10 RENAME TO change_log`,
		`CREATE INDEX idx_change_log_lww
			ON change_log(scope_key, entity_type, entity_sync_id, seq DESC)`,
		`CREATE INDEX idx_change_log_pull
			ON change_log(scope, scope_key, seq)`,

		`CREATE TABLE entity_v10 (
			scope_key            TEXT    NOT NULL,
			entity_type          TEXT    NOT NULL,
			sync_id              TEXT    NOT NULL,
			payload              TEXT    NOT NULL,
			deleted              INTEGER NOT NULL DEFAULT 0,
			source_seq           INTEGER NOT NULL,
			updated_at           TEXT    NOT NULL,
			updated_by_device_id TEXT,
			PRIMARY KEY (scope_key, entity_type, sync_id)
		)`,
		`INSERT INTO entity_v10(scope_key, entity_type, sync_id, payload, deleted,
			source_seq, updated_at, updated_by_device_id)
		SELECT scope_key, entity_type, sync_id, payload, deleted,
			source_seq, updated_at,
			CASE WHEN updated_by_device_id = '' THEN NULL ELSE updated_by_device_id END
		FROM entity`,
		`DROP TABLE entity`,
		`ALTER TABLE entity_v10 RENAME TO entity`,

		`CREATE TABLE transaction_move_receipts (
			user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			operation_id TEXT NOT NULL,
			request_hash TEXT NOT NULL,
			result_json  TEXT NOT NULL,
			PRIMARY KEY (user_id, operation_id)
		)`,
		`CREATE TABLE transaction_move_retirements (
			ledger_id TEXT NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			sync_id   TEXT NOT NULL,
			PRIMARY KEY (ledger_id, sync_id)
		)`,
		`CREATE TABLE user_notification_reads (
			user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			notification_id TEXT NOT NULL,
			PRIMARY KEY (user_id, notification_id)
		)`,

		`CREATE TABLE etl_run (
			id                 INTEGER PRIMARY KEY CHECK (id = 1),
			source_fingerprint TEXT    NOT NULL,
			source_path        TEXT    NOT NULL,
			source_size        INTEGER NOT NULL,
			tool_version       TEXT    NOT NULL,
			batch_size         INTEGER NOT NULL,
			started_at         TEXT    NOT NULL,
			finished_at        TEXT,
			status             TEXT    NOT NULL DEFAULT 'running'
		)`,
		`CREATE TABLE etl_progress (
			table_name TEXT    PRIMARY KEY,
			last_key   TEXT,
			rows_done  INTEGER NOT NULL DEFAULT 0,
			checksum   TEXT,
			done       INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT    NOT NULL
		)`,
	},
}
