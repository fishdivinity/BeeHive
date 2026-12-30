package backup

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestVacuumIntoDoesNotBlockBehindOpenWriter(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	target := filepath.Join(env.root, "snapshot-does-not-block.db")

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- env.st.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(action, metadata_json, created_at)
				VALUES ('hold','{}','t')`); err != nil {
				return err
			}
			close(writeStarted)
			<-releaseWrite
			return context.Canceled
		})
	}()
	select {
	case <-writeStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("writer did not acquire the write connection")
	}

	done := make(chan error, 1)
	go func() { done <- VacuumInto(ctx, env.st, target) }()
	select {
	case err := <-done:
		if err != nil {
			close(releaseWrite)
			t.Fatalf("VacuumInto failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		close(releaseWrite)
		t.Fatal("VacuumInto blocked behind an open write transaction")
	}
	close(releaseWrite)
	if err := <-writeDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("writer returned %v, want context.Canceled", err)
	}
}
