package store

// writeIdempotencyMigration 新增 Web 写入幂等回执表。
//
// 与上游 sync_push_idempotency 和 write.SQLIdempotencyMigration 对齐。
// 保留为迁移 6，使 schema 版本 4 的数据库可以原地升级；测试
// 与生产都只通过 Store.Migrate 获得该表。
var writeIdempotencyMigration = migration{
	Version: 6,
	Name:    "write_idempotency",
	Stmts: []string{
		`CREATE TABLE sync_push_idempotency (
			id              INTEGER PRIMARY KEY,
			user_id         TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			device_id       TEXT    NOT NULL,
			idempotency_key TEXT    NOT NULL,
			request_hash    TEXT    NOT NULL,
			response_json   TEXT    NOT NULL,
			created_at      TEXT    NOT NULL,
			expires_at      TEXT    NOT NULL,
			UNIQUE (user_id, device_id, idempotency_key)
		)`,
		`CREATE INDEX idx_sync_push_idempotency_expires
			ON sync_push_idempotency(expires_at)`,
	},
}
