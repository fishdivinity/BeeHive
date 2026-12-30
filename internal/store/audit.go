package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// AuditLog 是 audit_logs 的一行。
type AuditLog struct {
	ID           int64
	UserID       *string
	LedgerID     *string
	Action       string
	MetadataJSON string
	CreatedAt    time.Time
}

// InsertAuditLogTx 在调用方事务里写一条审计记录。
// metadata 可以是 map/slice/string 等，nil 记成 {}；字符串原样落库。
func InsertAuditLogTx(ctx context.Context, tx *sql.Tx, userID, ledgerID *string, action string, metadata any, now time.Time) error {
	var metadataText string
	switch value := metadata.(type) {
	case nil:
		metadataText = "{}"
	case string:
		metadataText = value
	case []byte:
		metadataText = string(value)
	default:
		raw, err := pyjson.Dumps(value)
		if err != nil {
			return fmt.Errorf("序列化审计 metadata：%w", err)
		}
		metadataText = string(raw)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(user_id, ledger_id, action, metadata_json, created_at)
		VALUES (?, ?, ?, ?, ?)`, nullableText(userID), nullableText(ledgerID), action, metadataText, textTime(now)); err != nil {
		return fmt.Errorf("写入审计日志：%w", err)
	}
	return nil
}

// ListAuditLogsByUserActions 按 id 倒序读取某用户指定动作的审计记录。
func (s *Store) ListAuditLogsByUserActions(ctx context.Context, userID string, actions []string, limit int) ([]AuditLog, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	var query strings.Builder
	query.WriteString(`SELECT id, user_id, ledger_id, action, metadata_json, created_at FROM audit_logs
		WHERE user_id = ? AND action IN (`)
	args := []any{userID}
	for i, action := range actions {
		if i > 0 {
			query.WriteString(", ")
		}
		query.WriteString("?")
		args = append(args, action)
	}
	query.WriteString(`) ORDER BY id DESC LIMIT ?`)
	args = append(args, limit)
	rows, err := s.ReadDB().QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("读取审计日志：%w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]AuditLog, 0)
	for rows.Next() {
		var (
			row      AuditLog
			uid, lid sql.NullString
			created  string
		)
		if err := rows.Scan(&row.ID, &uid, &lid, &row.Action, &row.MetadataJSON, &created); err != nil {
			return nil, fmt.Errorf("扫描审计日志：%w", err)
		}
		row.UserID = ptrFromNull(uid)
		row.LedgerID = ptrFromNull(lid)
		parsed, err := ParseTime(created)
		if err != nil {
			return nil, fmt.Errorf("解析审计时间：%w", err)
		}
		row.CreatedAt = parsed
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取审计日志：%w", err)
	}
	return out, nil
}
