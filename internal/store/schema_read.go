package store

// readSupportMigration 补齐读路径依赖的两张外围表：汇率代理缓存与附件元数据。
//
// 列与上游 models.ExchangeRateCache / models.AttachmentFile 对齐：
//   - exchange_rate_cache 每个 base_currency 一行，payload_json 是 "1 base = x quote"；
//   - attachment_files 区分 transaction（归属账本）与 category_icon（user-global，ledger_id 为空）。
//
// 时间沿用 TEXT UTC、JSON 沿用 TEXT，与 schema_identity / schema_projection 的规则一致。
var readSupportMigration = migration{
	Version: 5,
	Name:    "read_support",
	Stmts: []string{
		`CREATE TABLE exchange_rate_cache (
			base_currency TEXT PRIMARY KEY,
			rate_date     TEXT NOT NULL,
			source        TEXT NOT NULL,
			payload_json  TEXT NOT NULL,
			fetched_at    TEXT NOT NULL
		)`,
		`CREATE TABLE attachment_files (
			id              TEXT PRIMARY KEY,
			ledger_id       TEXT REFERENCES ledgers(id) ON DELETE CASCADE,
			user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			sha256          TEXT NOT NULL,
			size_bytes      INTEGER NOT NULL DEFAULT 0,
			mime_type       TEXT,
			file_name       TEXT,
			storage_path    TEXT NOT NULL,
			attachment_kind TEXT NOT NULL DEFAULT 'transaction',
			created_at      TEXT NOT NULL
		)`,
		`CREATE INDEX idx_attachment_files_sha256 ON attachment_files(sha256)`,
		`CREATE INDEX idx_attachment_files_ledger_created
			ON attachment_files(ledger_id, created_at)`,
		`CREATE INDEX idx_attachment_files_user ON attachment_files(user_id)`,
	},
}
