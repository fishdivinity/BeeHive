package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestReadPoolRejectsWritesAndDoesNotShareWriterTransaction(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, err := s.ReadDB().ExecContext(ctx, `CREATE TABLE read_pool_write_probe (id INTEGER)`); err == nil {
		t.Fatal("read pool must reject DDL")
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,created_at)
			VALUES ('read-pool','read-pool@example.com','x','2026-01-01T00:00:00.000000+00:00')`)
		return err
	})
	if err == nil {
		t.Fatal("read transaction must reject writes")
	}
}

func TestSlowReadTransactionDoesNotBlockWriter(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE pool_probe (id INTEGER PRIMARY KEY, note TEXT)`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO pool_probe(id, note) VALUES (1, 'before')`)
		return err
	}); err != nil {
		t.Fatalf("seed pool_probe: %v", err)
	}

	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		readDone <- s.WithReadTx(ctx, func(tx *sql.Tx) error {
			var note string
			if err := tx.QueryRowContext(ctx, `SELECT note FROM pool_probe WHERE id=1`).Scan(&note); err != nil {
				return err
			}
			close(readStarted)
			<-releaseRead
			return nil
		})
	}()
	select {
	case <-readStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("read transaction did not start")
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- s.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE pool_probe SET note='after' WHERE id=1`)
			return err
		})
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write failed while read tx held: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releaseRead)
		t.Fatal("writer blocked behind an open read transaction")
	}
	close(releaseRead)
	if err := <-readDone; err != nil {
		t.Fatalf("read tx: %v", err)
	}
}

func TestSlowWriteTransactionDoesNotBlockRead(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE pool_probe (id INTEGER PRIMARY KEY, note TEXT)`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO pool_probe(id, note) VALUES (1, 'visible')`)
		return err
	}); err != nil {
		t.Fatalf("seed pool_probe: %v", err)
	}

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- s.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE pool_probe SET note='uncommitted' WHERE id=1`); err != nil {
				return err
			}
			close(writeStarted)
			<-releaseWrite
			return errors.New("rollback probe")
		})
	}()
	select {
	case <-writeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not start")
	}

	readDone := make(chan string, 1)
	readErr := make(chan error, 1)
	go func() {
		var note string
		err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT note FROM pool_probe WHERE id=1`).Scan(&note)
		})
		readErr <- err
		readDone <- note
	}()
	select {
	case err := <-readErr:
		if err != nil {
			t.Fatalf("read failed while writer held: %v", err)
		}
		if note := <-readDone; note != "visible" {
			t.Fatalf("read saw uncommitted value %q", note)
		}
	case <-time.After(3 * time.Second):
		close(releaseWrite)
		t.Fatal("reader blocked behind an open write transaction")
	}
	close(releaseWrite)
	if err := <-writeDone; err == nil || err.Error() != "rollback probe" {
		t.Fatalf("write tx error = %v, want rollback probe", err)
	}
}
