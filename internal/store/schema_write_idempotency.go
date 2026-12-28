package store

// writeIdempotencyMigration adds the Web write idempotency receipt table.
//
// Mirrors upstream sync_push_idempotency and write.SQLIdempotencyMigration.
// Kept as migration 6 so databases at schema version 4 upgrade in place; tests
// and production both get the table exclusively through Store.Migrate.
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
