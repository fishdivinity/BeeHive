package mcp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

// ledgerInfo 是 MCP 视角的账本视图（已排除软删，含调用方角色）。
type ledgerInfo struct {
	ID             string
	UserID         string
	ExternalID     string
	Name           string
	Currency       string
	MonthStartDay  int
	CreatedAt      time.Time
	Role           string
	SourceChangeID int64
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Service) db() *sql.DB {
	if s.opts.Store == nil {
		return nil
	}
	return s.opts.Store.ReadDB()
}

func (s *Service) nowUTC() time.Time { return s.now().UTC() }

// isLedgerDeleted 与 read 服务一致：最新 ledger_snapshot 变更为 delete 即软删。
func isLedgerDeleted(ctx context.Context, q queryer, ledgerID string) (bool, error) {
	var action sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT action FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
		ORDER BY seq DESC LIMIT 1`, ledgerID).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读账本 tombstone：%w", err)
	}
	return action.Valid && action.String == "delete", nil
}

func resolveLedgerName(ctx context.Context, q queryer, id, externalID, name string) (string, error) {
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name), nil
	}
	var payloadText string
	err := q.QueryRowContext(ctx, `
		SELECT payload FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger' AND action = 'upsert'
		ORDER BY seq DESC LIMIT 1`, id).Scan(&payloadText)
	if err == nil {
		if view, decodeErr := payload.DecodeStrictObject(payload.Identity(), []byte(payloadText)); decodeErr == nil {
			if n, ok := view.Fields()["ledgerName"].(string); ok && strings.TrimSpace(n) != "" {
				return strings.TrimSpace(n), nil
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("读账本名称变更：%w", err)
	}
	return externalID, nil
}

// visibleLedgers 返回调用方可访问的未软删账本（自有 + 成员共享），按 (created_at, id) 升序。
func (s *Service) visibleLedgers(ctx context.Context, q queryer, userID string) ([]ledgerInfo, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT l.id, l.user_id, l.external_id, COALESCE(l.name, ''), l.currency,
			l.month_start_day, l.created_at, lm.role
		FROM ledgers l
		JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		ORDER BY l.created_at ASC, l.id ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("列可见账本：%w", err)
	}
	type raw struct {
		id, userID, externalID, name, currency, role, created string
		month                                                 int
	}
	var list []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.id, &r.userID, &r.externalID, &r.name, &r.currency, &r.month, &r.created, &r.role); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描账本：%w", err)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("读账本列表：%w", err)
	}
	_ = rows.Close()
	out := make([]ledgerInfo, 0, len(list))
	for _, r := range list {
		deleted, err := isLedgerDeleted(ctx, q, r.id)
		if err != nil {
			return nil, err
		}
		if deleted {
			continue
		}
		currency := "CNY"
		if strings.TrimSpace(r.currency) != "" {
			currency = r.currency
		}
		month := r.month
		if month <= 0 {
			month = 1
		}
		role := r.role
		if role == "" {
			role = "owner"
		}
		name, err := resolveLedgerName(ctx, q, r.id, r.externalID, r.name)
		if err != nil {
			return nil, err
		}
		created, _ := parseStoredTime(r.created)
		var latest int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM change_log WHERE ledger_id = ?`, r.id).Scan(&latest); err != nil {
			return nil, fmt.Errorf("读账本最新变更号：%w", err)
		}
		out = append(out, ledgerInfo{
			ID: r.id, UserID: r.userID, ExternalID: r.externalID, Name: name, Currency: currency,
			MonthStartDay: month, CreatedAt: created, Role: role, SourceChangeID: latest,
		})
	}
	return out, nil
}

// resolveLedger 对齐上游 _resolve_ledger：显式 external_id 必须唯一命中；空取最早 live。
func (s *Service) resolveLedger(ctx context.Context, q queryer, userID, ledgerID string) (*ledgerInfo, error) {
	ledgers, err := s.visibleLedgers(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	if ledgerID != "" {
		var matches []ledgerInfo
		for _, led := range ledgers {
			if led.ExternalID == ledgerID {
				matches = append(matches, led)
			}
		}
		if len(matches) > 1 {
			return nil, ValueError("Ambiguous ledger identifier")
		}
		if len(matches) == 0 {
			return nil, nil
		}
		return &matches[0], nil
	}
	if len(ledgers) == 0 {
		return nil, nil
	}
	return &ledgers[0], nil
}

// requireLedger 对齐上游 capability_tools.require_ledger：找不到/无权限统一 Ledger not found。
func (s *Service) requireLedger(ctx context.Context, q queryer, userID, ledgerID string, write, owner bool) (*ledgerInfo, error) {
	led, err := s.resolveLedger(ctx, q, userID, ledgerID)
	if err != nil {
		return nil, err
	}
	if led == nil {
		return nil, ValueError("Ledger not found")
	}
	if owner && led.Role != "owner" {
		return nil, ValueError("Insufficient ledger role")
	}
	if write && led.Role != "owner" && led.Role != "editor" {
		return nil, ValueError("Insufficient ledger role")
	}
	return led, nil
}

// resolveWriteLedger 对齐上游 _resolve_write_ledger：多账本不猜，返回结构化状态。
func (s *Service) resolveWriteLedger(ctx context.Context, q queryer, userID, ledgerID string) (*ledgerInfo, map[string]any, error) {
	if ledgerID != "" {
		led, err := s.resolveLedger(ctx, q, userID, ledgerID)
		if err != nil {
			return nil, nil, err
		}
		if led == nil {
			return nil, map[string]any{
				"status":    "ledger_not_found",
				"message":   "Ledger not found or has been deleted: " + ledgerID,
				"ledger_id": ledgerID,
			}, nil
		}
		return led, nil, nil
	}
	ledgers, err := s.visibleLedgers(ctx, q, userID)
	if err != nil {
		return nil, nil, err
	}
	if len(ledgers) == 0 {
		return nil, map[string]any{
			"status":  "no_ledger",
			"message": "You have no ledger yet. Create one in BeeCount first.",
		}, nil
	}
	if len(ledgers) == 1 {
		return &ledgers[0], nil, nil
	}
	candidates := make([]any, 0, len(ledgers))
	for _, led := range ledgers {
		candidates = append(candidates, map[string]any{"id": led.ExternalID, "name": led.Name})
	}
	return nil, map[string]any{
		"status": "ledger_required",
		"message": "You have multiple ledgers — refusing to guess which one to write to. " +
			"Re-call this tool with an explicit `ledger_id` (the `id` field of one " +
			"of the candidates below).",
		"candidates": candidates,
	}, nil
}

// revision 对齐上游 query_context.revision：账本最新变更与 owner 用户域变更的最大值。
func (s *Service) revision(ctx context.Context, q queryer, ledgerIDs []string, ownerUserID string) (int64, error) {
	query := `SELECT COALESCE(MAX(seq), 0) FROM change_log WHERE `
	args := []any{}
	if len(ledgerIDs) > 0 {
		query += `ledger_id IN (` + placeholders(len(ledgerIDs)) + `)`
		for _, id := range ledgerIDs {
			args = append(args, id)
		}
		query += ` OR `
	}
	query += `(user_id = ? AND scope = 'user')`
	args = append(args, ownerUserID)
	var rev int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&rev); err != nil {
		return 0, fmt.Errorf("读 revision：%w", err)
	}
	return rev, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// canonicalJSON 对齐上游 query_context.fingerprint：
// json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, default=str)。
func canonicalJSON(value any) ([]byte, error) {
	opts := pyjson.DefaultOptions()
	opts.SortKeys = true
	opts.EnsureASCII = false
	opts.Separators = [2]string{",", ":"}
	return pyjson.Marshal(value, opts)
}

// cursorJSON 对齐上游 query_context.encode_cursor：
// json.dumps(payload, sort_keys=True, separators=(",", ":"))（默认 ensure_ascii=True）。
func cursorJSON(value any) ([]byte, error) {
	opts := pyjson.DefaultOptions()
	opts.SortKeys = true
	opts.Separators = [2]string{",", ":"}
	return pyjson.Marshal(value, opts)
}

// fingerprint 对齐上游 query_context.fingerprint。
func fingerprint(value any) string {
	data, err := canonicalJSON(value)
	if err != nil {
		data = []byte(fmt.Sprint(value))
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Service) cursorSecret() []byte {
	if s.opts.Config != nil && s.opts.Config.JWTSecret != "" {
		return []byte(s.opts.Config.JWTSecret)
	}
	return []byte("beehive-mcp-cursor-secret")
}

// encodeCursor 对齐上游 encode_cursor：base64url(HMAC-SHA256 || canonical json)。
func (s *Service) encodeCursor(payload map[string]any) (string, error) {
	data, err := cursorJSON(payload)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, s.cursorSecret())
	mac.Write(data)
	raw := append(mac.Sum(nil), data...)
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeCursor 对齐上游 decode_cursor：任何失败统一 Invalid continuation cursor。
func (s *Service) decodeCursor(value string) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(value, "="))
	if err != nil {
		return nil, ValueError("Invalid continuation cursor")
	}
	if len(raw) < sha256.Size {
		return nil, ValueError("Invalid continuation cursor")
	}
	signature, data := raw[:sha256.Size], raw[sha256.Size:]
	mac := hmac.New(sha256.New, s.cursorSecret())
	mac.Write(data)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, ValueError("Invalid continuation cursor")
	}
	var out map[string]any
	if err := pyjson.DecodeUseNumber(data, &out); err != nil {
		return nil, ValueError("Invalid continuation cursor")
	}
	return out, nil
}

// cursorNumber 把 JSON 解码后的数字转为 float64（游标里 after/revision 用）。
func jsonInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), n == float64(int64(n))
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
