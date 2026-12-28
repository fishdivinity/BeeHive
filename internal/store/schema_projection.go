package store

// projectionMigration 建去范式的投影表：增量 push 合并后的落列目标是它们。
//
// 列名不是手抄的：每一列都来自 contractgen 生成的 contract.MergeSpecs，
// 列集合与映射表逐列一致由 projection_consistent_test.go 保证；
// 改这里却不改 spec（或反过来）会让测试失败。
//
// 三类系统列不由映射表决定：作用域键（ledger_id / user_id）、source_change_id
// （哪次 materialize 写的，纯诊断），以及主键的第二列 sync_id——后者由映射表的
// `syncId` 行决定，不在这里补。
//
// 时间列一律 TEXT，JSON 一律 TEXT：SQLite 没有原生时间与 JSON 类型，
// 混用会让 ORDER BY 与范围查询给出错误结果。
var projectionMigration = migration{
	Version: 3,
	Name:    "projection",
	Stmts: []string{
		`CREATE TABLE user_account_projection (
			user_id           TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			sync_id           TEXT    NOT NULL,
			name              TEXT,
			account_type      TEXT,
			currency          TEXT,
			initial_balance   REAL,
			note              TEXT,
			credit_limit      REAL,
			billing_day       INTEGER,
			payment_due_day   INTEGER,
			bank_name         TEXT,
			card_last_four    TEXT,
			hidden            INTEGER NOT NULL DEFAULT 0,
			source_change_id  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, sync_id)
		)`,

		`CREATE TABLE user_category_projection (
			user_id            TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			sync_id            TEXT    NOT NULL,
			name               TEXT,
			kind               TEXT,
			level              INTEGER,
			sort_order         INTEGER,
			icon               TEXT,
			icon_type          TEXT,
			custom_icon_path   TEXT,
			icon_cloud_file_id TEXT,
			icon_cloud_sha256  TEXT,
			parent_name        TEXT,
			parent_sync_id     TEXT,
			source_change_id   INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, sync_id)
		)`,
		`CREATE INDEX ix_user_cat_kind ON user_category_projection(user_id, kind)`,

		`CREATE TABLE user_tag_projection (
			user_id          TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			sync_id          TEXT    NOT NULL,
			name             TEXT,
			color            TEXT,
			source_change_id INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, sync_id)
		)`,

		// rate 沿用上游 String(32) 存十进制字符串：金额折算要可逆的十进制表示，
		// 浮点会有尾差。其余金额列与上游一致走 REAL。
		// 同一对币种允许两行（双端离线各建一个 sync_id），App 侧按币对合并，
		// 所以这里不加唯一约束。
		`CREATE TABLE user_exchange_rate_projection (
			user_id          TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			sync_id          TEXT    NOT NULL,
			base_currency    TEXT    NOT NULL,
			quote_currency   TEXT    NOT NULL,
			rate             TEXT    NOT NULL,
			updated_at       TEXT    NOT NULL,
			source_change_id INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, sync_id)
		)`,
		`CREATE INDEX ix_user_rate_pair
			ON user_exchange_rate_projection(user_id, base_currency, quote_currency)`,

		`CREATE TABLE read_tx_projection (
			ledger_id              TEXT    NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			sync_id                TEXT    NOT NULL,
			user_id                TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			tx_type                TEXT    NOT NULL,
			amount                 REAL    NOT NULL DEFAULT 0,
			happened_at            TEXT    NOT NULL,
			note                   TEXT,
			category_sync_id       TEXT,
			category_name          TEXT,
			category_kind          TEXT,
			account_sync_id        TEXT,
			account_name           TEXT,
			from_account_sync_id   TEXT,
			from_account_name      TEXT,
			to_account_sync_id     TEXT,
			to_account_name        TEXT,
			tags_csv               TEXT,
			tag_sync_ids_json      TEXT,
			attachments_json       TEXT,
			tx_index               INTEGER NOT NULL DEFAULT 0,
			created_by_user_id     TEXT,
			last_edited_by_user_id TEXT,
			exclude_from_stats     INTEGER NOT NULL DEFAULT 0,
			exclude_from_budget    INTEGER NOT NULL DEFAULT 0,
			currency_code          TEXT,
			native_amount          REAL,
			source_change_id       INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (ledger_id, sync_id)
		)`,
		// 读路径的主查询：账本内按时间倒序、按分类、按账户，以及跨账本按用户 + 时间。
		`CREATE INDEX ix_read_tx_ledger_time
			ON read_tx_projection(ledger_id, happened_at DESC, tx_index DESC)`,
		`CREATE INDEX ix_read_tx_ledger_category
			ON read_tx_projection(ledger_id, category_sync_id)`,
		`CREATE INDEX ix_read_tx_ledger_account
			ON read_tx_projection(ledger_id, account_sync_id)`,
		`CREATE INDEX ix_read_tx_user_time
			ON read_tx_projection(user_id, happened_at DESC)`,

		`CREATE TABLE read_budget_projection (
			ledger_id        TEXT    NOT NULL REFERENCES ledgers(id) ON DELETE CASCADE,
			sync_id          TEXT    NOT NULL,
			user_id          TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			budget_type      TEXT,
			category_sync_id TEXT,
			amount           REAL,
			period           TEXT,
			start_day        INTEGER,
			enabled          INTEGER NOT NULL DEFAULT 1,
			source_change_id INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (ledger_id, sync_id)
		)`,
		`CREATE INDEX ix_read_budget_ledger_cat
			ON read_budget_projection(ledger_id, category_sync_id)`,
	},
}
