package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// errIdempotencyDuplicate 标记插入回执撞唯一键，Engine 据此走并发回放/409 重查。
var errIdempotencyDuplicate = errors.New("idempotency key duplicate")

// IdempotencyTTL 是 Web 幂等回执的有效期（24 小时）。
const IdempotencyTTL = 24 * time.Hour

// MCPIdempotencyTTL 是内部 MCP 写工具回执的有效期（上游 timedelta(days=36500)）。
const MCPIdempotencyTTL = 36500 * 24 * time.Hour

// IdempotencyPurgeLimit 是每次带幂等键的写入顺手清理的过期行上限。
const IdempotencyPurgeLimit = 200

// idempotencyExpiry 是普通回执与 mcp-internal 回执共用的过期计算。
// 普通 Web 写 24h；device_id=="mcp-internal" 且 key 以 "mcp:" 开头时 36500 天。
func idempotencyExpiry(deviceID, key string, now time.Time) time.Time {
	if deviceID == "mcp-internal" && strings.HasPrefix(key, "mcp:") {
		return now.Add(MCPIdempotencyTTL)
	}
	return now.Add(IdempotencyTTL)
}

// IdempotencyRecord 是一次 Web 写请求的持久回执。作用域是
// (user_id, device_id, idempotency_key)，与上游 sync_push_idempotency 一致。
type IdempotencyRecord struct {
	UserID       string
	DeviceID     string
	Key          string
	RequestHash  string
	ResponseJSON string
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// IdempotencyStore 是幂等回执的窄接口。所有方法都接收调用方的 *sql.Tx，
// 让回执与业务写入同事务提交/回滚。SQLIdempotencyStore 是生产实现；
// MemoryIdempotencyStore 只用于不经过真实事务的单元测试（无法感知回滚，
// 需要验证回滚语义时请用 SQL 实现）。
type IdempotencyStore interface {
	Get(ctx context.Context, tx *sql.Tx, userID, deviceID, key string) (*IdempotencyRecord, error)
	Put(ctx context.Context, tx *sql.Tx, rec *IdempotencyRecord) error
	Delete(ctx context.Context, tx *sql.Tx, userID, deviceID, key string) error
	PurgeExpired(ctx context.Context, tx *sql.Tx, now time.Time, limit int) (int, error)
}

// SQLIdempotencyMigration 是 internal/store 仍需新增的迁移语句（本包不改 store）。
// 表名与列语义沿用上游 sync_push_idempotency；response_json 按本项目约定存 TEXT。
const SQLIdempotencyMigration = `CREATE TABLE sync_push_idempotency (
		id              INTEGER PRIMARY KEY,
		user_id         TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		device_id       TEXT    NOT NULL,
		idempotency_key TEXT    NOT NULL,
		request_hash    TEXT    NOT NULL,
		response_json   TEXT    NOT NULL,
		created_at      TEXT    NOT NULL,
		expires_at      TEXT    NOT NULL,
		UNIQUE (user_id, device_id, idempotency_key)
	)`

// SQLIdempotencyIndexMigration 是 expires_at 索引，供每次写入的有限批清理使用。
const SQLIdempotencyIndexMigration = `CREATE INDEX idx_sync_push_idempotency_expires
		ON sync_push_idempotency(expires_at)`

// SQLIdempotencyStore 用数据库表实现幂等回执。表结构由 SQLIdempotencyMigration 定义。
type SQLIdempotencyStore struct{}

// Get 读取数据库中的幂等回执；不存在时返回 nil。
func (SQLIdempotencyStore) Get(ctx context.Context, tx *sql.Tx, userID, deviceID, key string) (*IdempotencyRecord, error) {
	var hash, resp, createdRaw, expiresRaw string
	err := tx.QueryRowContext(ctx, `
		SELECT request_hash, response_json, created_at, expires_at
		FROM sync_push_idempotency
		WHERE user_id = ? AND device_id = ? AND idempotency_key = ?`,
		userID, deviceID, key).Scan(&hash, &resp, &createdRaw, &expiresRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读幂等回执：%w", err)
	}
	created, err := store.ParseTime(createdRaw)
	if err != nil {
		return nil, fmt.Errorf("解析幂等回执创建时间：%w", err)
	}
	expires, err := store.ParseTime(expiresRaw)
	if err != nil {
		return nil, fmt.Errorf("解析幂等回执过期时间：%w", err)
	}
	return &IdempotencyRecord{
		UserID: userID, DeviceID: deviceID, Key: key,
		RequestHash: hash, ResponseJSON: resp,
		CreatedAt: created, ExpiresAt: expires,
	}, nil
}

// Put 写入幂等回执；重复键返回唯一冲突错误。
func (SQLIdempotencyStore) Put(ctx context.Context, tx *sql.Tx, rec *IdempotencyRecord) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO sync_push_idempotency(user_id, device_id, idempotency_key,
			request_hash, response_json, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.UserID, rec.DeviceID, rec.Key, rec.RequestHash, rec.ResponseJSON,
		store.FormatTime(rec.CreatedAt), store.FormatTime(rec.ExpiresAt))
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %w", errIdempotencyDuplicate, err)
		}
		return fmt.Errorf("写幂等回执：%w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "unique constraint") ||
		strings.Contains(s, "duplicate key") ||
		strings.Contains(s, "duplicate entry") ||
		strings.Contains(s, "constraint failed: unique")
}

// Delete 删除数据库中的幂等回执。
func (SQLIdempotencyStore) Delete(ctx context.Context, tx *sql.Tx, userID, deviceID, key string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM sync_push_idempotency
		WHERE user_id = ? AND device_id = ? AND idempotency_key = ?`,
		userID, deviceID, key); err != nil {
		return fmt.Errorf("删幂等回执：%w", err)
	}
	return nil
}

// PurgeExpired 只删一批（最多 limit 条），避免大表清理拖慢单次写入。
func (SQLIdempotencyStore) PurgeExpired(ctx context.Context, tx *sql.Tx, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM sync_push_idempotency WHERE expires_at < ? LIMIT ?`,
		store.FormatTime(now), limit)
	if err != nil {
		return 0, fmt.Errorf("查过期幂等回执：%w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	deleted := 0
	for _, id := range ids {
		res, err := tx.ExecContext(ctx, `DELETE FROM sync_push_idempotency WHERE id = ?`, id)
		if err != nil {
			return deleted, fmt.Errorf("清理过期幂等回执：%w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			deleted += int(n)
		}
	}
	return deleted, nil
}

// MemoryIdempotencyStore 是进程内实现，仅供单元测试与单进程试验使用。
// 它不参与调用方事务：业务回滚不会撤销已写入的内存回执。
type MemoryIdempotencyStore struct {
	mu sync.RWMutex
	m  map[string]IdempotencyRecord
}

// NewMemoryIdempotencyStore 创建进程内幂等回执存储。
func NewMemoryIdempotencyStore() *MemoryIdempotencyStore {
	return &MemoryIdempotencyStore{m: map[string]IdempotencyRecord{}}
}

func memKey(userID, deviceID, key string) string {
	return userID + "\x00" + deviceID + "\x00" + key
}

// Get 读取内存中的幂等回执；不存在时返回 nil。
func (s *MemoryIdempotencyStore) Get(_ context.Context, _ *sql.Tx, userID, deviceID, key string) (*IdempotencyRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.m[memKey(userID, deviceID, key)]
	if !ok {
		return nil, nil
	}
	return &rec, nil
}

// Put 写入内存幂等回执；重复键返回冲突错误。
func (s *MemoryIdempotencyStore) Put(_ context.Context, _ *sql.Tx, rec *IdempotencyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := memKey(rec.UserID, rec.DeviceID, rec.Key)
	if _, exists := s.m[k]; exists {
		return fmt.Errorf("%w: UNIQUE constraint failed", errIdempotencyDuplicate)
	}
	s.m[k] = *rec
	return nil
}

// Delete 删除内存中的幂等回执。
func (s *MemoryIdempotencyStore) Delete(_ context.Context, _ *sql.Tx, userID, deviceID, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, memKey(userID, deviceID, key))
	return nil
}

// PurgeExpired 删除至多 limit 条已过期回执并返回删除数量。
func (s *MemoryIdempotencyStore) PurgeExpired(_ context.Context, _ *sql.Tx, now time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		return 0, nil
	}
	n := 0
	for k, rec := range s.m {
		if n >= limit {
			break
		}
		if rec.ExpiresAt.Before(now) {
			delete(s.m, k)
			n++
		}
	}
	return n, nil
}
