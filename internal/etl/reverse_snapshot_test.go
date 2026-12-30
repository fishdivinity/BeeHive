package etl

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

func TestReverseExportUsesSingleSourceSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	goPath := filepath.Join(dir, "go.db")
	st, err := store.Open(ctx, goPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	insertUser := func(id, email string) error {
		return st.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
				VALUES (?, ?, 'x', 0, 1, '2026-01-01T00:00:00.000000+00:00')`, id, email)
			return err
		})
	}
	if err := insertUser("u1", "u1@example.com"); err != nil {
		t.Fatal(err)
	}

	afterFirstTable := make(chan struct{})
	releaseExport := make(chan struct{})
	var once sync.Once
	exportDone := make(chan error, 1)
	pyPath := filepath.Join(dir, "python.db")
	go func() {
		_, err := RunReverse(ctx, ReverseOptions{
			From: goPath, To: pyPath, Verify: true, AllowUncheckedAssets: true,
			Logf: func(format string, args ...any) {
				once.Do(func() {
					close(afterFirstTable)
					<-releaseExport
				})
			},
		})
		exportDone <- err
	}()
	<-afterFirstTable
	// 第一张表已经复制后写入第二个用户。源库必须仍保持开始时的同一快照，
	// 不能出现前一张表是旧状态、后一张表或 verify 看到新状态。
	if err := insertUser("u2", "u2@example.com"); err != nil {
		t.Fatal(err)
	}
	close(releaseExport)
	if err := <-exportDone; err != nil {
		t.Fatalf("reverse export failed after concurrent source write: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	pyDB, err := OpenReadOnly(pyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pyDB.Close() }()
	var exportedUsers int
	if err := pyDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&exportedUsers); err != nil {
		t.Fatal(err)
	}
	if exportedUsers != 1 {
		t.Fatalf("exported users = %d, want snapshot with 1 user", exportedUsers)
	}
	// 再开一个连接确认源库确实已有第二个用户（写入没有被假成功吞掉）。
	check, err := store.Open(ctx, goPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = check.Close() }()
	var sourceUsers int
	if err := check.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&sourceUsers); err != nil {
		t.Fatal(err)
	}
	if sourceUsers != 2 {
		t.Fatalf("source users = %d, want 2", sourceUsers)
	}
}
