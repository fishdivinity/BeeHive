package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	return buildDSN(path, false)
}

// buildDSN 生成写连接或只读连接的 DSN。
//
// 写连接用 BEGIN IMMEDIATE 先拿写锁，避免“先读后升写”在并发事务下
// 才撞 SQLITE_BUSY 且已持有快照。只读连接关闭 journal_mode 设置（WAL 是
// 数据库文件属性，已由写连接持久化），用 query_only 在连接层拒绝误写，
// 并限制单连接页缓存，防止读池放大内存占用。
func buildDSN(path string, readOnly bool) string {
	query := url.Values{}
	pragmas := []string{
		"busy_timeout(5000)",
		"foreign_keys(ON)",
	}
	if readOnly {
		pragmas = append(pragmas, "cache_size(-8192)")
		query.Set("_query_only", "1")
	} else {
		pragmas = append(pragmas,
			"journal_mode(WAL)",
			"synchronous(NORMAL)",
			"cache_size(-64000)",
		)
		query.Set("_txlock", "immediate")
	}
	for _, pragma := range pragmas {
		query.Add("_pragma", pragma)
	}
	return "file:" + filepath.ToSlash(path) + "?" + query.Encode()
}

// Store 持有写连接池与 WAL 只读连接池。并发安全，可被多个请求共享。
//
// 写池固定为 1 个连接：SQLite 只有一个写者，由连接池排队比业务随机撞
// SQLITE_BUSY 更可预期。读池按 CPU 数开 2–4 个只读连接，让慢导出、聚合
// 与页面查询不再占用唯一写连接。
type Store struct {
	db     *sql.DB
	rdb    *sql.DB
	memory bool
	file   string
}

// Open 打开（必要时创建）数据库并验证连接。
//
// path 为 :memory: 或显式内存库时读写共用一个连接池，因为独立连接会
// 打开另一份空数据库；文件库始终使用独立只读池。
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			return nil, fmt.Errorf("创建数据目录 %s：%w", dir, err)
		}
	}
	memory := isMemoryPath(path)
	db, err := sql.Open("sqlite", buildDSN(path, false))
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
	if memory {
		return &Store{db: db, rdb: db, memory: true, file: path}, nil
	}
	rdb, err := sql.Open("sqlite", buildDSN(path, true))
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("打开只读连接池：%w", err)
	}
	readers := min(max(runtime.GOMAXPROCS(0), 2), 4)
	rdb.SetMaxOpenConns(readers)
	rdb.SetMaxIdleConns(readers)
	rdb.SetConnMaxLifetime(0)
	readPingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.PingContext(readPingCtx); err != nil {
		_ = db.Close()
		_ = rdb.Close()
		return nil, fmt.Errorf("连接数据库只读池 %s：%w", path, err)
	}
	return &Store{db: db, rdb: rdb, file: path}, nil
}

func isMemoryPath(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return lower == ":memory:" || strings.HasPrefix(lower, "file::memory:") ||
		strings.Contains(lower, "mode=memory")
}

// snapshotDSN 用 SQLite 的 mode=ro 打开独立只读连接。
//
// 不能复用 ReadDB：它带 query_only，SQLite 会拒绝 VACUUM INTO；而 mode=ro
// 同样在打开标志层禁止写正式库，又允许只读地把快照写到新文件。
func snapshotDSN(path string) string {
	query := url.Values{}
	for _, pragma := range []string{
		"busy_timeout(5000)",
		"foreign_keys(ON)",
		"cache_size(-8192)",
	} {
		query.Add("_pragma", pragma)
	}
	query.Set("mode", "ro")
	return "file:" + filepath.ToSlash(path) + "?" + query.Encode()
}

// OpenReadOnlySnapshot 为 VACUUM INTO 一类整库只读快照打开独立只读句柄。
//
// 句柄不进入读写连接池，调用方必须在操作结束后 Close。每次操作独立连接，
// 避免长耗时备份占住唯一写连接；内存库无法用独立连接读取，返回错误。
func (s *Store) OpenReadOnlySnapshot(ctx context.Context) (*sql.DB, error) {
	if s.memory {
		return nil, errors.New("内存数据库不支持独立只读快照连接")
	}
	db, err := sql.Open("sqlite", snapshotDSN(s.file))
	if err != nil {
		return nil, fmt.Errorf("打开只读快照连接：%w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接只读快照数据库：%w", err)
	}
	return db, nil
}

// Close 关闭读写连接池。内存库共用句柄，不会重复关闭。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.rdb == nil || s.rdb == s.db {
		return s.db.Close()
	}
	return errors.Join(s.db.Close(), s.rdb.Close())
}

// Ping 探活，供就绪探针使用。
func (s *Store) Ping(ctx context.Context) error {
	if s.rdb == nil || s.rdb == s.db {
		return s.db.PingContext(ctx)
	}
	return errors.Join(s.db.PingContext(ctx), s.rdb.PingContext(ctx))
}

// WithTx 在一个写事务里执行 fn。fn 返回错误即回滚。
//
// 写池上限是 1，所以 fn 内部不能再次调用 WithTx、WithReadTx 或 DB()
// 取连接：会等同一根写连接直到超时。只读工作使用 WithReadTx。
func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return runTx(ctx, s.db, false, fn)
}

// WithReadTx 在只读连接池上开一个只读事务。
//
// 连接带 query_only，任何误写都会失败；事务用于需要多个 SELECT 共享同一
// WAL 快照的场景。单条读查询可直接使用 ReadDB()。
func (s *Store) WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.rdb == nil {
		return s.WithTx(ctx, fn)
	}
	return runTx(ctx, s.rdb, true, fn)
}

func runTx(ctx context.Context, db *sql.DB, readOnly bool, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		if readOnly {
			return fmt.Errorf("开启只读事务：%w", err)
		}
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
