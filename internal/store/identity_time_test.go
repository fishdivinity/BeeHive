package store

import (
	"context"
	"database/sql"
	"testing"
)

func TestMalformedOptionalTimeFailsClosed(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at,totp_enabled_at)
			VALUES ('u-bad-time','bad@example.com','x',0,1,'2026-01-01T00:00:00.000000+00:00','not-a-time')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserByID(ctx, "u-bad-time"); err == nil {
		t.Fatal("malformed optional time should return an error, not nil")
	}
}
