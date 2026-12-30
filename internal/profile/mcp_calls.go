package profile

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

// MCPCallFilter 是 GET /profile/mcp-calls 的查询参数。
type MCPCallFilter struct {
	Limit    int
	Offset   int
	ToolName string
	Status   string
	PatID    string
}

// MCPCallItem 对应上游 MCPCallItem。
type MCPCallItem struct {
	ID           int64   `json:"id"`
	ToolName     string  `json:"tool_name"`
	Status       string  `json:"status"`
	ErrorMessage *string `json:"error_message"`
	ArgsSummary  *string `json:"args_summary"`
	DurationMS   int64   `json:"duration_ms"`
	PatID        *string `json:"pat_id"`
	PatPrefix    *string `json:"pat_prefix"`
	ClientLabel  *string `json:"client_label"`
	ClientActive bool    `json:"client_active"`
	ClientIP     *string `json:"client_ip"`
	CalledAt     string  `json:"called_at"`
}

// MCPCallList 是分页响应。
type MCPCallList struct {
	Total int64         `json:"total"`
	Items []MCPCallItem `json:"items"`
}

func nullableString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func parseCalledAt(raw string) string {
	raw = strings.TrimSpace(raw)
	if t, err := store.ParseTime(raw); err == nil {
		return httpx.FormatTime(t)
	}
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05", "2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999",
	} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return httpx.FormatTime(t)
		}
	}
	return raw
}

// ListMCPCalls 分页列出当前用户的 MCP 调用历史（called_at 倒序），
// 支持 tool_name / status / pat_id 过滤；total 为过滤后的总数。
func (s *Service) ListMCPCalls(ctx context.Context, userID string, f MCPCallFilter) (*MCPCallList, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	out := &MCPCallList{Items: make([]MCPCallItem, 0)}
	err := s.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		where := []string{"l.user_id = ?"}
		args := []any{userID}
		if f.ToolName != "" {
			where = append(where, "l.tool_name = ?")
			args = append(args, f.ToolName)
		}
		if f.Status != "" {
			where = append(where, "l.status = ?")
			args = append(args, f.Status)
		}
		if f.PatID != "" {
			where = append(where, "l.pat_id = ?")
			args = append(args, f.PatID)
		}
		whereSQL := strings.Join(where, " AND ")
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM mcp_call_logs l WHERE `+whereSQL, args...).Scan(&out.Total); err != nil {
			return fmt.Errorf("统计 MCP 调用历史：%w", err)
		}
		queryArgs := append(append([]any{}, args...), f.Limit, f.Offset)
		rows, err := tx.QueryContext(ctx, `
			SELECT l.id, l.tool_name, l.status, l.error_message, l.args_summary,
			       l.duration_ms, l.pat_id, l.pat_prefix, p.name, l.pat_name,
			       l.pat_prefix, l.client_ip, l.called_at
			FROM mcp_call_logs l
			LEFT JOIN personal_access_tokens p ON l.pat_id = p.id
			WHERE `+whereSQL+`
			ORDER BY l.called_at DESC, l.id DESC
			LIMIT ? OFFSET ?`, queryArgs...)
		if err != nil {
			return fmt.Errorf("查 MCP 调用历史：%w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				item                           MCPCallItem
				errMsg, argsSummary            sql.NullString
				patID, patPrefix, currentName  sql.NullString
				patName, clientIP, calledAtRaw sql.NullString
				durationMS                     sql.NullInt64
			)
			if err := rows.Scan(&item.ID, &item.ToolName, &item.Status, &errMsg, &argsSummary,
				&durationMS, &patID, &patPrefix, &currentName, &patName,
				&patPrefix, &clientIP, &calledAtRaw); err != nil {
				return fmt.Errorf("扫描 MCP 调用历史：%w", err)
			}
			item.ErrorMessage = nullableString(errMsg)
			item.ArgsSummary = nullableString(argsSummary)
			item.DurationMS = durationMS.Int64
			item.PatID = nullableString(patID)
			item.PatPrefix = nullableString(patPrefix)
			item.ClientIP = nullableString(clientIP)
			item.ClientActive = currentName.Valid
			switch {
			case currentName.Valid && currentName.String != "":
				label := currentName.String
				item.ClientLabel = &label
			case patName.Valid && patName.String != "":
				label := patName.String
				item.ClientLabel = &label
			case patPrefix.Valid && patPrefix.String != "":
				label := patPrefix.String
				item.ClientLabel = &label
			default:
				item.ClientLabel = nil
			}
			item.CalledAt = parseCalledAt(calledAtRaw.String)
			out.Items = append(out.Items, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
