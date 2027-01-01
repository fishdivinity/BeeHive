package sync

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
)

// 同步通道与哨兵值，与 store 的 scope 取值一致。
const (
	ScopeLedger = "ledger"
	ScopeUser   = "user"

	ActionUpsert = "upsert"
	ActionDelete = "delete"

	UserGlobalSentinel = "__user_global__"

	DefaultPullLimit   = 1000
	MaxPullLimit       = 5000
	MaxConflictSamples = 20
)

// 拒绝 reason 的稳定字符串。它们会出现在 conflict_samples 与逐项回执中。
const (
	ReasonMissingLedger       = "missing_ledger"
	ReasonLedgerUnavailable   = "ledger_unavailable"
	ReasonLedgerOwnerRequired = "ledger_owner_required"
	// ReasonViewerWriteForbidden 表示 viewer 或未知角色写入共享账本的账本域实体；
	// 逐项拒绝，不落事件、投影或回执，也不触发广播。
	ReasonViewerWriteForbidden      = "viewer_write_forbidden"
	ReasonOperationIdentityMismatch = "operation_identity_mismatch"
	ReasonTransactionMoved          = "transaction_moved"
	ReasonRestoreVersionMismatch    = "restore_version_mismatch"
	ReasonEntityDeleted             = "entity_deleted"
	ReasonRestoreDeletedTransaction = "restore_deleted_transaction"
	ReasonLWWRejectedOlderChange    = "lww_rejected_older_change"
	ReasonInvalidCategoryName       = "invalid_category_name"
	ReasonInvalidCategoryKind       = "invalid_category_kind"
	ReasonInvalidCategoryLevel      = "invalid_category_level"
	ReasonInvalidCategoryParent     = "invalid_category_parent"
)

var (
	// ErrInvalidDevice 表示设备标识缺失、未知或与已有记录不匹配。
	ErrInvalidDevice = errors.New("Invalid device") //nolint:staticcheck // 错误文案与上游/契约保持一致
	// ErrInvalidRequest 表示同步请求体缺少必填字段或结构非法。
	ErrInvalidRequest = errors.New("invalid sync request")
	// ErrUnknownEntity 表示同步变更携带了未注册的实体类型。
	ErrUnknownEntity = errors.New("unknown entity type")
	// ErrMalformedPayload 表示实体载荷无法解码或缺少必要字段。
	ErrMalformedPayload = payload.ErrMalformed
	// ErrInvalidLimit 表示 pull 的 limit 超出允许范围。
	ErrInvalidLimit = errors.New("invalid pull limit")
	// ErrDeviceConflict 表示 pull 同时提供了互斥的设备标识。
	ErrDeviceConflict = errors.New("Supply only one device identifier") //nolint:staticcheck // 错误文案与上游/契约保持一致
)

// PushRequest 对应 POST /sync/push 的请求体。scope 字段故意不接收：分流只看 entity_type。
type PushRequest struct {
	DeviceID      string       `json:"device_id"`
	Changes       []PushChange `json:"changes"`
	ReturnResults bool         `json:"return_results"`

	// PreTx 由路由层注入（设备版本门禁/刷新），与业务写入同事务；返回错误即整批回滚。
	PreTx func(ctx context.Context, tx *sql.Tx) error `json:"-"`
}

// PushChange 是单条待应用变更。JSON 形状与上游 SyncChangeIn 对齐。
type PushChange struct {
	OperationID          *string        `json:"operation_id,omitempty"`
	RestoreAfterChangeID *int64         `json:"restore_after_change_id,omitempty"`
	ChangedFields        []string       `json:"changed_fields,omitempty"`
	LedgerID             *string        `json:"ledger_id"`
	EntityType           string         `json:"entity_type"`
	EntitySyncID         string         `json:"entity_sync_id"`
	Action               string         `json:"action"`
	Payload              map[string]any `json:"payload"`
	UpdatedAt            time.Time      `json:"updated_at"`
	Scope                *string        `json:"scope,omitempty"`
}

// ItemResult 是 results[] 的单条回执。
type ItemResult struct {
	Status   string     `json:"status"`
	ChangeID *int64     `json:"change_id"`
	Reason   string     `json:"reason"`
	Winner   *ChangeDTO `json:"winner"`
}

// ConflictSample 最多保留 MaxConflictSamples 条；字段名是上游 camelCase。
type ConflictSample struct {
	Reason           string  `json:"reason"`
	LedgerID         *string `json:"ledgerId"`
	EntityType       string  `json:"entityType"`
	EntitySyncID     string  `json:"entitySyncId"`
	ExistingChangeID *int64  `json:"existingChangeId,omitempty"`
}

// PushResponse 对应 POST /sync/push 的响应体。
type PushResponse struct {
	Results         []ItemResult     `json:"results"`
	Accepted        int              `json:"accepted"`
	Rejected        int              `json:"rejected"`
	ConflictCount   int              `json:"conflict_count"`
	ConflictSamples []ConflictSample `json:"conflict_samples"`
	ServerCursor    int64            `json:"server_cursor"`
	ServerTimestamp time.Time        `json:"server_timestamp"`

	// 以下字段不进入 HTTP 响应，留给路由层做广播与指标。
	TouchedLedgers      []TouchedLedger       `json:"-"`
	TouchedUserGlobal   bool                  `json:"-"`
	SharedResourceTypes []string              `json:"-"`
	SharedEvents        []SharedResourceEvent `json:"-"`
}

// SharedResourceEvent 是本批接受的 user-global 资源变更，用于提交后的 WS 扇出。
type SharedResourceEvent struct {
	ResourceType string
	Action       string
	SyncID       string
	Payload      map[string]any
}

// TouchedLedger 标识本批触碰的账本：InternalID 用于广播成员查询，ExternalID 给客户端。
type TouchedLedger struct {
	InternalID string
	ExternalID string
}

// ChangeDTO 是 pull/full 与 push winner 共用的变更线格式。
type ChangeDTO struct {
	ChangeID          int64          `json:"change_id"`
	LedgerID          string         `json:"ledger_id"`
	EntityType        string         `json:"entity_type"`
	EntitySyncID      string         `json:"entity_sync_id"`
	Action            string         `json:"action"`
	Payload           map[string]any `json:"payload"`
	UpdatedAt         string         `json:"updated_at"`
	UpdatedByDeviceID *string        `json:"updated_by_device_id"`
	Scope             string         `json:"scope"`
}

// PullRequest 对应 GET /sync/pull 的查询参数。
type PullRequest struct {
	UserID          string
	Since           int64
	DeviceID        *string
	Limit           int
	RestoreDeviceID *string

	// PreTx 在设备校验后、读取变更前执行，与 refresh cursor 写入同事务。
	PreTx func(ctx context.Context, tx *sql.Tx) error
}

// PullResponse 对应 GET /sync/pull 的响应体。
type PullResponse struct {
	Changes      []ChangeDTO `json:"changes"`
	ServerCursor int64       `json:"server_cursor"`
	HasMore      bool        `json:"has_more"`
}

// FullResponse 对应 GET /sync/full 的响应体。
type FullResponse struct {
	LedgerID     string        `json:"ledger_id"`
	Snapshot     *FullSnapshot `json:"snapshot"`
	LatestCursor int64         `json:"latest_cursor"`
}

// FullSnapshot 与 ChangeDTO 的字段一致，但 updated_by_device_id 可为 null（上游快照约定）。
type FullSnapshot struct {
	ChangeID          int64          `json:"change_id"`
	LedgerID          string         `json:"ledger_id"`
	EntityType        string         `json:"entity_type"`
	EntitySyncID      string         `json:"entity_sync_id"`
	Action            string         `json:"action"`
	Payload           map[string]any `json:"payload"`
	UpdatedAt         string         `json:"updated_at"`
	UpdatedByDeviceID *string        `json:"updated_by_device_id"`
	Scope             string         `json:"scope,omitempty"`
}

// LedgerOut 是 GET /sync/ledgers 的单条元信息。
type LedgerOut struct {
	LedgerID      string         `json:"ledger_id"`
	Path          string         `json:"path"`
	UpdatedAt     string         `json:"updated_at"`
	Size          int64          `json:"size"`
	Metadata      map[string]any `json:"metadata"`
	Role          string         `json:"role"`
	MonthStartDay int            `json:"month_start_day"`
}
