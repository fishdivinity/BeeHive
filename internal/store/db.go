package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 驱动，无需 cgo 与系统 sqlite 库
)

// DSN 组装 SQLite 连接串。
//
// 三个 PRAGMA 是承重的，不是调优：
//   - journal_mode=WAL：读写并发的前提；
//   - busy_timeout：SQLite 只有一个写者，拿不到锁时要等，而不是立刻报 database is locked；
//   - foreign_keys：SQLite 默认关闭外键，不显式打开就等于没有约束。
func DSN(path string) string {
	query := url.Values{}
	for _, pragma := range []string{
		"journal_mode(WAL)",
		"busy_timeout(5000)",
		"synchronous(NORMAL)",
		"foreign_keys(ON)",
		"cache_size(-64000)",
	} {
		query.Add("_pragma", pragma)
	}
	return "file:" + filepath.ToSlash(path) + "?" + query.Encode()
}

// Store 持有一个数据库句柄。并发安全，可被多个请求共享。
type Store struct {
	db *sql.DB
}

// Open 打开（必要时创建）数据库并验证连接。
//
// 连接池上限设为 1：SQLite 的并发写在第二个写者那里会直接失败，
// 与其让它在业务代码里随机报错，不如在这里把写入串行化。
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			return nil, fmt.Errorf("创建数据目录 %s：%w", dir, err)
		}
	}
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("打开数据库：%w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接数据库 %s：%w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Ping 探活，供就绪探针使用。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// WithTx 在一个写事务里执行 fn。fn 返回错误即回滚。
//
// 连接池上限是 1，所以 fn 内部不能再次调用 WithTx（会等同一根连接直到超时）。
func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务：%w", err)
	}
	if err := fn(tx); err != nil {
		// 回滚失败没有补救手段，但它不能盖住 fn 的错误。
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务：%w", err)
	}
	return nil
}

// queryer 让只读辅助函数既能接 *sql.DB 也能接 *sql.Tx。
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// normalizePragma 把 PRAGMA 返回值统一成小写字符串，便于断言。
func normalizePragma(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }
