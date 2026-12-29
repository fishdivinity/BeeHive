package write

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/store"
)

// WriteConflictError 是 strict_base_change_id 开启时 base_change_id 不匹配的 409。
type WriteConflictError struct {
	LatestChangeID int64
}

func (e *WriteConflictError) Error() string { return "Write conflict" }
func (e *WriteConflictError) Unwrap() error { return ErrWriteConflict }

// idempotencyRaceError 标记"插入回执撞唯一约束"：事务已回滚，外层按同 key/hash 重查。
type idempotencyRaceError struct{}

func (*idempotencyRaceError) Error() string { return "idempotency key duplicate" }

// engine 全局唯一的写锁；与 sync.Engine 一样，单进程内把写请求串行化，
// 让"查幂等回执 → 执行业务写入 → 写回执"不可交错。跨进程由唯一约束保证。
type Engine struct {
	store                 *store.Store
	ids                   IdempotencyStore
	clock                 func() time.Time
	strictBase            bool
	writeMu               sync.Mutex
	rateLookup            RateLookup
	rateLoader            *rates.Loader
	rateProvider          rates.Provider
	rateTTL               time.Duration
	attachmentDir         string
	attachmentStorageRoot string
	logger                *slog.Logger
	imageCache            ImageCache
	attachmentResolver    AttachmentResolver
	observer              *payload.Observer
}

// RateLookup 是写路径的汇率查询消费方接口；Proxy.Rates 提供共享缓存结果。
type RateLookup interface {
	Rates(ctx context.Context, base string) (map[string]float64, error)
}

// Option 配置 Engine。
type Option func(*Engine)

// WithClock 注入时钟（测试与重放 expiry 用）。
func WithClock(clock func() time.Time) Option {
	return func(e *Engine) {
		if clock != nil {
			e.clock = clock
		}
	}
}

// WithIdempotencyStore 替换幂等回执存储；默认 SQLIdempotencyStore。
func WithIdempotencyStore(s IdempotencyStore) Option {
	return func(e *Engine) {
		if s != nil {
			e.ids = s
		}
	}
}

// WithStrictBaseChangeID 开启 base_change_id 严格校验（默认关）。
func WithStrictBaseChangeID(on bool) Option {
	return func(e *Engine) { e.strictBase = on }
}

// WithRateLoader 注入共享汇率加载器；否则按 provider/TTL 自建。
func WithRateLoader(l *rates.Loader) Option {
	return func(e *Engine) {
		if l != nil {
			e.rateLoader = l
		}
	}
}

// WithRateProvider 注入汇率刷新 provider。
func WithRateProvider(p rates.Provider) Option {
	return func(e *Engine) { e.rateProvider = p }
}

// WithRateLookup 注入共享汇率代理；优先于 WithRateLoader 的旧适配器。
func WithRateLookup(lookup RateLookup) Option {
	return func(e *Engine) {
		if lookup != nil {
			e.rateLookup = lookup
		}
	}
}

// WithRateTTL 设置汇率缓存 TTL（默认 12h）。
func WithRateTTL(d time.Duration) Option {
	return func(e *Engine) { e.rateTTL = d }
}

// WithAttachmentStorageDir 注入附件根目录，供账本删除后清理空父目录。
func WithAttachmentStorageDir(dir string) Option {
	return func(e *Engine) { e.attachmentDir = dir }
}

// WithAttachmentStorageRoot 注入事务级附件 GC 的存储根；GC 物理删除只允许落在根内。
func WithAttachmentStorageRoot(root string) Option {
	return func(e *Engine) { e.attachmentStorageRoot = root }
}

// WithLogger 注入日志（删除账本附件失败等 warning）。
func WithLogger(logger *slog.Logger) Option {
	return func(e *Engine) {
		if logger != nil {
			e.logger = logger
		}
	}
}

// WithPayloadObserver 注入写路径载荷边界观测器；nil 表示不记录。
func WithPayloadObserver(observer *payload.Observer) Option {
	return func(e *Engine) {
		if observer != nil {
			e.observer = observer
		}
	}
}

// WithImageCache 注入图片缓存接缝；未注入时按未命中处理。
func WithImageCache(cache ImageCache) Option {
	return func(e *Engine) { e.imageCache = cache }
}

// WithAttachmentResolver 注入图片落盘接缝。
func WithAttachmentResolver(resolver AttachmentResolver) Option {
	return func(e *Engine) { e.attachmentResolver = resolver }
}

// New 构造写引擎。ValidateDispatch 复用 sync 的启动自检，确保合并规格与分派表一致。
func New(st *store.Store, opts ...Option) (*Engine, error) {
	if st == nil {
		return nil, fmt.Errorf("write: nil store")
	}
	e := &Engine{
		store:   st,
		ids:     SQLIdempotencyStore{},
		clock:   time.Now,
		rateTTL: rates.DefaultTTL,
		logger:  loggingring.Named(slog.Default(), loggingring.NameWrite),
	}
	for _, opt := range opts {
		opt(e)
	}
	if strings.TrimSpace(e.attachmentStorageRoot) == "" {
		// 空附件目录按附件存储的默认根解析；GC 不再退回无根直接 unlink。
		e.attachmentStorageRoot = attach.ResolveStorageRoot(e.attachmentDir)
	}
	if strings.TrimSpace(e.attachmentDir) == "" {
		e.attachmentDir = e.attachmentStorageRoot
	}
	if e.rateLoader == nil {
		e.rateLoader = rates.New(st,
			rates.WithClock(e.clock),
			rates.WithTTL(e.rateTTL),
			rates.WithProvider(e.rateProvider))
	}
	return e, nil
}

func (e *Engine) now() time.Time { return e.clock().UTC() }

// ledgerRef 是写路径需要的账本最小视图。
type ledgerRef struct {
	ID         string
	UserID     string
	ExternalID string
	Role       string
	Currency   string
}

// loadLedgerTx 按外部 ID 解析调用方可访问的账本；共享账本按 ledger_members 判定。
// 角色校验（scope 在 handler）由 Scope.RequiredRoles 驱动；未传时不限制。
func loadLedgerTx(ctx context.Context, tx *sql.Tx, userID, externalID string, requiredRoles []string) (*ledgerRef, error) {
	var (
		ref ledgerRef
	)
	err := tx.QueryRowContext(ctx, `
		SELECT l.id, l.user_id, l.external_id, COALESCE(lm.role, 'owner'), COALESCE(l.currency, '')
		FROM ledgers l
		LEFT JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE l.external_id = ? AND (lm.user_id IS NOT NULL OR l.user_id = ?)
		ORDER BY CASE WHEN l.user_id = ? THEN 0 ELSE 1 END, l.created_at ASC, l.id ASC
		LIMIT 1`, userID, externalID, userID, userID).Scan(&ref.ID, &ref.UserID, &ref.ExternalID, &ref.Role, &ref.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLedgerNotFound
	}
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("读账本 %q：%w", externalID, err)}
	}
	if ref.Role == "" {
		ref.Role = "owner"
	}
	if len(requiredRoles) > 0 {
		allowed := slices.Contains(requiredRoles, ref.Role)
		if !allowed {
			// 角色不足与不存在/非成员返回同样的 404，避免泄露账本存在性。
			return nil, ErrLedgerNotFound
		}
	}
	var tombstone sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT action FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
		ORDER BY seq DESC LIMIT 1`, ref.ID).Scan(&tombstone); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, &UnexpectedError{Err: fmt.Errorf("读账本墓碑：%w", err)}
	}
	if tombstone.Valid && tombstone.String == store.ActionDelete {
		return nil, ErrLedgerNotFound
	}
	return &ref, nil
}

func latestLedgerChangeID(ctx context.Context, tx *sql.Tx, ledgerID string) (int64, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(seq), 0) FROM change_log
		WHERE scope = 'ledger' AND ledger_id = ?`, ledgerID).Scan(&seq); err != nil {
		return 0, &UnexpectedError{Err: fmt.Errorf("读账本最新变更号：%w", err)}
	}
	return seq, nil
}

// newSyncID 生成与上游 _new_sync_id 同形的 ID：prefix_ + uuid4 hex 前 12 位。
func newSyncID(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见；回退到纳秒时间片保证仍是 12 位十六进制。
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (8 * i))
		}
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

type execRequest struct {
	scope            Scope
	ledgerExternalID string
	payload          any
	strictBase       bool
	skipLedger       bool
	run              func(ctx context.Context, tx *sql.Tx, ledger *ledgerRef, now time.Time) (replayable, error)
	newResult        func() replayable
}

// execute 是 Web 写的唯一事务入口：
// 锁 → 事务内解析账本/角色 → 清理过期回执 → 查幂等回执/比对指纹 →
// strict base 校验 → 业务写入（事件+投影+实体+回执同事务）→ 提交。
func (e *Engine) execute(ctx context.Context, req execRequest) (result replayable, err error) {
	started := time.Now()
	defer func() {
		e.observer.Observe(payload.OpWrite, payload.CurrentInfo(), payload.Classify(err), time.Since(started))
	}()
	sc := req.scope
	if strings.TrimSpace(sc.UserID) == "" {
		return nil, &ValidationError{Message: "user id is required"}
	}
	if strings.TrimSpace(sc.DeviceID) == "" {
		return nil, &ValidationError{Message: "device id is required"}
	}
	fpPayload := req.payload
	if sc.FingerprintPayload != nil {
		fpPayload = sc.FingerprintPayload
	}
	requestHash := ""
	if sc.IdempotencyKey != "" {
		h, err := Fingerprint(sc.Method, sc.Path, fpPayload)
		if err != nil {
			return nil, &ValidationError{Message: "cannot fingerprint request: " + err.Error()}
		}
		requestHash = h
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	var committedCollector *attach.GCCollector
	for attempt := range 10 {
		now := e.now()
		result = nil
		gcCtx, collector := attach.WithGCCollector(ctx, e.attachmentStorageRoot)
		err = e.store.WithTx(ctx, func(tx *sql.Tx) error {
			var ledger *ledgerRef
			if req.skipLedger {
				ledger = &ledgerRef{UserID: sc.UserID, ExternalID: sc.LedgerExternalID}
			} else {
				var err error
				ledger, err = loadLedgerTx(ctx, tx, sc.UserID, req.ledgerExternalID, sc.RequiredRoles)
				if err != nil {
					return err
				}
			}
			if sc.IdempotencyKey != "" {
				if _, err := e.ids.PurgeExpired(ctx, tx, now, IdempotencyPurgeLimit); err != nil {
					return &UnexpectedError{Err: err}
				}
				rec, err := e.ids.Get(ctx, tx, sc.UserID, sc.DeviceID, sc.IdempotencyKey)
				if err != nil {
					return &UnexpectedError{Err: err}
				}
				if rec != nil {
					if rec.ExpiresAt.After(now) {
						if rec.RequestHash != requestHash {
							return ErrIdempotencyReused
						}
						res := req.newResult()
						if err := json.Unmarshal([]byte(rec.ResponseJSON), res); err != nil {
							return &UnexpectedError{Err: fmt.Errorf("解析幂等回执响应：%w", err)}
						}
						res.setReplayed(true)
						result = res
						return nil
					}
					if err := e.ids.Delete(ctx, tx, sc.UserID, sc.DeviceID, sc.IdempotencyKey); err != nil {
						return &UnexpectedError{Err: err}
					}
				}
			}
			if req.strictBase && e.strictBase {
				latest, err := latestLedgerChangeID(ctx, tx, ledger.ID)
				if err != nil {
					return err
				}
				if latest != sc.BaseChangeID {
					return &WriteConflictError{LatestChangeID: latest}
				}
			}
			res, err := req.run(gcCtx, tx, ledger, now)
			if err != nil {
				return err
			}
			result = res
			if sc.IdempotencyKey != "" {
				raw, err := pyjson.Dumps(res)
				if err != nil {
					return &UnexpectedError{Err: fmt.Errorf("序列化幂等回执响应：%w", err)}
				}
				rec := &IdempotencyRecord{
					UserID:       sc.UserID,
					DeviceID:     sc.DeviceID,
					Key:          sc.IdempotencyKey,
					RequestHash:  requestHash,
					ResponseJSON: string(raw),
					CreatedAt:    now,
					ExpiresAt:    idempotencyExpiry(sc.DeviceID, sc.IdempotencyKey, now),
				}
				if err := e.ids.Put(ctx, tx, rec); err != nil {
					if errors.Is(err, errIdempotencyDuplicate) {
						return &idempotencyRaceError{}
					}
					return &UnexpectedError{Err: err}
				}
			}
			if err := collector.Flush(gcCtx, tx); err != nil {
				return err
			}
			return nil
		})
		if err == nil {
			committedCollector = collector
			break
		}
		collector.Rollback(e.logger)
		if _, ok := errors.AsType[*idempotencyRaceError](err); ok {
			return e.replayAfterRace(ctx, req, requestHash)
		}
		// SQLite 多连接并发写会在读后升级写锁时返回 BUSY/LOCKED：事务已回滚，
		// 重试整段 execute；若另一个写者已提交同幂等键，下一轮会走回放/409。
		if !isRetryableWriteConflict(err) || attempt == 9 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 5 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, err
	}
	if committedCollector != nil {
		committedCollector.Unlink(e.logger)
	}
	return result, nil
}

// isRetryableWriteConflict 识别 SQLite 并发写冲突（同进程多 Store 句柄或跨实例）。
func isRetryableWriteConflict(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "database is locked") ||
		strings.Contains(s, "database table is locked") ||
		strings.Contains(s, "sqlite_busy") ||
		strings.Contains(s, "sqlite_locked")
}

// replayAfterRace 处理并发同 key 撞唯一约束：事务已回滚，按同 key/hash 重查。
func (e *Engine) replayAfterRace(ctx context.Context, req execRequest, requestHash string) (replayable, error) {
	sc := req.scope
	var result replayable
	err := e.store.WithTx(ctx, func(tx *sql.Tx) error {
		rec, err := e.ids.Get(ctx, tx, sc.UserID, sc.DeviceID, sc.IdempotencyKey)
		if err != nil {
			return &UnexpectedError{Err: err}
		}
		if rec == nil || !rec.ExpiresAt.After(e.now()) {
			return &UnexpectedError{Err: fmt.Errorf("写幂等回执后未找到可见回执")}
		}
		if rec.RequestHash != requestHash {
			return ErrIdempotencyReused
		}
		res := req.newResult()
		if err := json.Unmarshal([]byte(rec.ResponseJSON), res); err != nil {
			return &UnexpectedError{Err: fmt.Errorf("解析幂等回执响应：%w", err)}
		}
		res.setReplayed(true)
		result = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// appendChange 追加一条 change_log。返回取到的序号（strict monotonic）。
func appendChange(ctx context.Context, tx *sql.Tx, ch *store.Change) (int64, error) {
	if err := store.Append(ctx, tx, ch); err != nil {
		return 0, &UnexpectedError{Err: err}
	}
	return ch.Seq, nil
}

// putEntity 同事务更新实体当前状态（wire payload 与事件一致，软删保留行）。
func putEntity(ctx context.Context, tx *sql.Tx, scopeKey, entityType, syncID string, payload map[string]any, deleted bool, seq int64, now time.Time, deviceID string) error {
	raw, err := encodeWirePayload(payload)
	if err != nil {
		return &UnexpectedError{Err: fmt.Errorf("编码实体 payload：%w", err)}
	}
	if err := store.UpsertEntity(ctx, tx, &store.Entity{
		ScopeKey:          scopeKey,
		EntityType:        entityType,
		SyncID:            syncID,
		Payload:           raw,
		Deleted:           deleted,
		SourceSeq:         seq,
		UpdatedAt:         now,
		UpdatedByDeviceID: deviceID,
	}); err != nil {
		return &UnexpectedError{Err: err}
	}
	return nil
}

func ledgerIDPtr(id string) *string {
	v := id
	return &v
}

//go:fix inline
func strPtr(v string) *string { return new(v) }
