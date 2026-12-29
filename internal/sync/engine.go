package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/google/uuid"
)

// LedgerRef 是账本访问层交给同步引擎的最小视图。
// Role 为空时按 owner 处理；共享账本的成员角色由路由层注入的 Access 提供。
type LedgerRef struct {
	ID            string
	UserID        string
	ExternalID    string
	Name          string
	Currency      string
	MonthStartDay int
	Role          string
}

type ledgerRef = LedgerRef

// Access 抽象账本可见性：默认实现只认 ledgers.user_id 的 owner，
// 共享账本集成时注入成员查询即可，不需要改同步核心。
type Access interface {
	LedgerByExternalIDTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (*LedgerRef, error)
	LedgersForUserTx(ctx context.Context, tx *sql.Tx, userID string) ([]LedgerRef, error)
}

type ownerAccess struct{}

func (ownerAccess) LedgerByExternalIDTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (*LedgerRef, error) {
	var (
		ref      LedgerRef
		name     sql.NullString
		currency sql.NullString
		month    sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, user_id, external_id, name, currency, month_start_day
		FROM ledgers WHERE user_id = ? AND external_id = ?`, userID, externalID).Scan(
		&ref.ID, &ref.UserID, &ref.ExternalID, &name, &currency, &month)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("按 external_id 读账本：%w", err)
	}
	ref.Name = name.String
	if currency.Valid && currency.String != "" {
		ref.Currency = currency.String
	} else {
		ref.Currency = "CNY"
	}
	if month.Valid && month.Int64 > 0 {
		ref.MonthStartDay = int(month.Int64)
	} else {
		ref.MonthStartDay = 1
	}
	ref.Role = "owner"
	return &ref, nil
}

func (ownerAccess) LedgersForUserTx(ctx context.Context, tx *sql.Tx, userID string) ([]LedgerRef, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, user_id, external_id, name, currency, month_start_day
		FROM ledgers WHERE user_id = ? ORDER BY external_id ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("列举账本：%w", err)
	}
	defer rows.Close()
	var out []LedgerRef
	for rows.Next() {
		var (
			ref      LedgerRef
			name     sql.NullString
			currency sql.NullString
			month    sql.NullInt64
		)
		if err := rows.Scan(&ref.ID, &ref.UserID, &ref.ExternalID, &name, &currency, &month); err != nil {
			return nil, err
		}
		ref.Name = name.String
		if currency.Valid && currency.String != "" {
			ref.Currency = currency.String
		} else {
			ref.Currency = "CNY"
		}
		if month.Valid && month.Int64 > 0 {
			ref.MonthStartDay = int(month.Int64)
		} else {
			ref.MonthStartDay = 1
		}
		ref.Role = "owner"
		out = append(out, ref)
	}
	return out, rows.Err()
}

// Receipt 是 operation_id 的幂等回执。LedgerID 是内部账本 ID，user-global 为 nil。
type Receipt struct {
	DeviceID     string
	OperationID  string
	ChangeID     int64
	LedgerID     *string
	EntityType   string
	EntitySyncID string
	Action       string
}

// ReceiptStore 预留持久化接入点。真实实现应把回执写进调用方事务，
// 这样整批回滚时回执不会残留；MemoryReceiptStore 只用于测试与本进程单实例。
type ReceiptStore interface {
	GetReceipt(ctx context.Context, tx *sql.Tx, deviceID, operationID string) (*Receipt, error)
	PutReceipt(ctx context.Context, tx *sql.Tx, r *Receipt) error
}

// MemoryReceiptStore 是进程内幂等回执存储。
type MemoryReceiptStore struct {
	mu sync.RWMutex
	m  map[string]Receipt
}

func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{m: map[string]Receipt{}}
}

func receiptKey(deviceID, operationID string) string { return deviceID + "\x00" + operationID }

func (s *MemoryReceiptStore) GetReceipt(_ context.Context, _ *sql.Tx, deviceID, operationID string) (*Receipt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.m[receiptKey(deviceID, operationID)]
	if !ok {
		return nil, nil
	}
	cp := r
	if r.LedgerID != nil {
		v := *r.LedgerID
		cp.LedgerID = &v
	}
	return &cp, nil
}

func (s *MemoryReceiptStore) PutReceipt(_ context.Context, _ *sql.Tx, r *Receipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]Receipt{}
	}
	cp := *r
	if r.LedgerID != nil {
		v := *r.LedgerID
		cp.LedgerID = &v
	}
	s.m[receiptKey(r.DeviceID, r.OperationID)] = cp
	return nil
}

type EngineOption func(*Engine)

func WithClock(clock func() time.Time) EngineOption {
	return func(e *Engine) {
		if clock != nil {
			e.clock = clock
		}
	}
}

func WithReceiptStore(rs ReceiptStore) EngineOption {
	return func(e *Engine) { e.receipts = rs }
}

// WithAttachmentStorageRoot 注入事务级附件 GC 的存储根；GC 物理删除只允许落在根内。
func WithAttachmentStorageRoot(root string) EngineOption {
	return func(e *Engine) { e.attachmentStorageRoot = root }
}

func WithAccess(a Access) EngineOption {
	return func(e *Engine) {
		if a != nil {
			e.access = a
		}
	}
}

// WithPayloadCodec 替换载荷编解码器；默认是明文恒等实现。
func WithPayloadCodec(codec payload.Codec) EngineOption {
	return func(e *Engine) {
		if codec != nil {
			e.codec = codec
		}
	}
}

// WithPayloadObserver 注入编解码边界观测器；nil 表示不记录。
func WithPayloadObserver(observer *payload.Observer) EngineOption {
	return func(e *Engine) {
		if observer != nil {
			e.observer = observer
		}
	}
}

// WithTransactionMovedChecker 接入 TransactionMoveRetirement 表后的判定钩子。
func WithTransactionMovedChecker(fn func(ctx context.Context, tx *sql.Tx, ledgerID, syncID string) (bool, error)) EngineOption {
	return func(e *Engine) { e.movedTransactions = fn }
}

// Engine 持有存储句柄与事务内的应用逻辑；可被多个请求共享。
type Engine struct {
	store                 *store.Store
	clock                 func() time.Time
	receipts              ReceiptStore
	access                Access
	writeMu               sync.Mutex
	movedTransactions     func(ctx context.Context, tx *sql.Tx, ledgerID, syncID string) (bool, error)
	snapshotCache         *snapshotCache
	codec                 payload.Codec
	observer              *payload.Observer
	attachmentStorageRoot string
}

func New(st *store.Store, opts ...EngineOption) (*Engine, error) {
	if st == nil {
		return nil, fmt.Errorf("sync: nil store")
	}
	if err := ValidateDispatch(); err != nil {
		return nil, err
	}
	e := &Engine{
		store:         st,
		clock:         time.Now,
		receipts:      sqlReceiptStore{},
		access:        ledgerMemberAccess{},
		snapshotCache: newSnapshotCache(128),
		codec:         payload.Identity(),
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.attachmentStorageRoot == "" {
		// Empty configured root resolves to the attachment default; only the
		// low-level collector API without a root keeps test-only legacy behavior.
		e.attachmentStorageRoot = attach.ResolveStorageRoot("")
	}
	return e, nil
}

func (e *Engine) now() time.Time { return e.clock().UTC() }

func validateDeviceTx(ctx context.Context, tx *sql.Tx, userID, deviceID string, now time.Time) error {
	if deviceID == "" {
		return ErrInvalidDevice
	}
	var revoked sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT revoked_at FROM devices WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		deviceID, userID).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidDevice
	}
	if err != nil {
		return fmt.Errorf("校验设备：%w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ? AND user_id = ?`,
		store.FormatTime(now), deviceID, userID); err != nil {
		return fmt.Errorf("更新设备活跃时间：%w", err)
	}
	return nil
}

func (e *Engine) createLedgerTx(ctx context.Context, tx *sql.Tx, userID, externalID string, now time.Time) (*LedgerRef, error) {
	id := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES (?, ?, ?, NULL, 'CNY', 1, ?)`,
		id, userID, externalID, store.FormatTime(now)); err != nil {
		return nil, fmt.Errorf("自动创建账本 %q：%w", externalID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
		VALUES (?, ?, 'owner', ?)`, id, userID, store.FormatTime(now)); err != nil {
		return nil, fmt.Errorf("自动创建账本成员 %q：%w", externalID, err)
	}
	return &LedgerRef{
		ID: id, UserID: userID, ExternalID: externalID,
		Currency: "CNY", MonthStartDay: 1, Role: "owner",
	}, nil
}

func sameStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
