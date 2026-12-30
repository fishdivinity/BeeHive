package write

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// 写核心的稳定错误。handler 据此映射 HTTP 状态码与错误码。
var (
	ErrLedgerNotFound    = errors.New("Ledger not found") //nolint:staticcheck // 错误文案与上游/契约保持一致
	ErrEntityNotFound    = errors.New("Entity not found") //nolint:staticcheck // 错误文案与上游/契约保持一致
	ErrForbidden         = errors.New("write role forbidden")
	ErrIdempotencyReused = errors.New("Idempotency key reused with different payload") //nolint:staticcheck // 错误文案与上游/契约保持一致
	ErrWriteConflict     = errors.New("Write conflict")                                //nolint:staticcheck // 错误文案与上游/契约保持一致
)

// NotFoundError 是带实体文案的 404；errors.Is(err, ErrEntityNotFound) 为真。
type NotFoundError struct{ Message string }

func (e *NotFoundError) Error() string { return e.Message }
func (e *NotFoundError) Unwrap() error { return ErrEntityNotFound }

// ValidationError 对应上游 snapshot_mutator 的 ValueError（400）。
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

func validationf(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// RevisionConflictError 对应 expected_revision 不匹配（409）。
type RevisionConflictError struct {
	Expected int64
	Current  int64
}

func (e *RevisionConflictError) Error() string {
	return "REVISION_CONFLICT: transaction changed since it was read"
}

// ConflictError 是通用 409（例如账本 external_id 已存在）。
type ConflictError struct{ Message string }

func (e *ConflictError) Error() string { return e.Message }

// BatchItemError 把批量创建失败定位到对应的条目索引。
type BatchItemError struct {
	Index int
	Err   error
}

func (e *BatchItemError) Error() string { return e.Err.Error() }
func (e *BatchItemError) Unwrap() error { return e.Err }

// UnexpectedError 给事务级失败保留原始错误（对应 500）。
type UnexpectedError struct{ Err error }

func (e *UnexpectedError) Error() string { return e.Err.Error() }
func (e *UnexpectedError) Unwrap() error { return e.Err }

// Scope 是 handler 注入的调用上下文：身份、幂等键与请求指纹输入。
// FingerprintPayload 非 nil 时用它算指纹（例如 DTO model_dump 后的完整对象）；
// 否则用操作本身的 payload map。
type Scope struct {
	UserID           string
	DeviceID         string
	LedgerExternalID string
	IdempotencyKey   string
	Method           string
	Path             string
	BaseChangeID     int64
	// RequiredRoles 为空时不限制角色；否则账本成员角色必须在列表内。
	RequiredRoles []string
	// FingerprintPayload 覆盖指纹里的 payload（nil 表示使用操作 payload）。
	FingerprintPayload any
}

// CommitMeta 对应上游 WriteCommitMeta。
type CommitMeta struct {
	LedgerID            string  `json:"ledger_id"`
	BaseChangeID        int64   `json:"base_change_id"`
	NewChangeID         int64   `json:"new_change_id"`
	ServerTimestamp     string  `json:"server_timestamp"`
	IdempotencyReplayed bool    `json:"idempotency_replayed"`
	EntityID            *string `json:"entity_id"`
}

func (m *CommitMeta) setReplayed(v bool) { m.IdempotencyReplayed = v }

// BatchCreateResult 对应上游 BatchCreateTxResponse。
type BatchCreateResult struct {
	LedgerID            string   `json:"ledger_id"`
	BaseChangeID        int64    `json:"base_change_id"`
	NewChangeID         int64    `json:"new_change_id"`
	ServerTimestamp     string   `json:"server_timestamp"`
	CreatedSyncIDs      []string `json:"created_sync_ids"`
	AttachmentID        *string  `json:"attachment_id"`
	IdempotencyReplayed bool     `json:"-"`
}

func (m *BatchCreateResult) setReplayed(v bool) { m.IdempotencyReplayed = v }

// BatchFailure 是批量删除里单条失败的回执。
type BatchFailure struct {
	TxID    string `json:"tx_id"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// BatchDeleteResult 对应上游 BatchTxDeleteResponse。
type BatchDeleteResult struct {
	LedgerID            string         `json:"ledger_id"`
	BaseChangeID        int64          `json:"base_change_id"`
	NewChangeID         int64          `json:"new_change_id"`
	ServerTimestamp     string         `json:"server_timestamp"`
	DeletedTxIDs        []string       `json:"deleted_tx_ids"`
	Failed              []BatchFailure `json:"failed"`
	IdempotencyReplayed bool           `json:"-"`
}

func (m *BatchDeleteResult) setReplayed(v bool) { m.IdempotencyReplayed = v }

type replayable interface{ setReplayed(bool) }

// 批量上限与契约常量。
const (
	MaxBatchCreateTransactions = 50
	MaxBatchDeleteTransactions = 200
)

// formatISO 输出 UTC ISO 8601，匹配 Python datetime.isoformat()：微秒为 0 时省略小数。
func formatISO(t time.Time) string {
	u := t.UTC()
	micro := u.Nanosecond() / 1000
	if micro == 0 {
		return u.Format("2006-01-02T15:04:05+00:00")
	}
	return u.Format("2006-01-02T15:04:05.000000+00:00")
}

func trimString(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	return strings.TrimSpace(s), true
}

func stringValue(v any) string {
	switch x := v.(type) {
	case json.Number:
		return pyjson.NumberString(x)
	case float64:
		return pyjson.FloatRepr(x)
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
