package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	argSummaryMaxTotal = 200
	argValueMaxLen     = 30
)

// argSkipFields 是隐私/大块字段：摘要里整字段跳过（上游 _ARG_SKIP_FIELDS）。
var argSkipFields = map[string]struct{}{
	"note":           {},
	"text":           {},
	"content_base64": {},
	"file_name":      {},
}

// SummarizeArgs 生成落库的脱敏参数摘要；无参数或全是空/敏感字段返回 nil。
// 不对应具体 tool schema 时，对象参数按 {...n} 记。
func SummarizeArgs(args map[string]any) *string {
	return summarizeArgs(nil, args)
}

// summarizeArgs 带 tool schema：Pydantic 子模型参数按上游 BaseModel 记成 {fields:n}。
// 键按字典序输出，保证摘要稳定（上游按 kwargs 参数顺序）。
func summarizeArgs(spec *ToolSpec, args map[string]any) *string {
	if len(args) == 0 {
		return nil
	}
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sortStrings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value := args[key]
		if value == nil {
			continue
		}
		if _, skip := argSkipFields[key]; skip {
			continue
		}
		var shown string
		switch v := value.(type) {
		case string:
			shown = truncateRunes(v, argValueMaxLen)
		case []any:
			shown = fmt.Sprintf("[%d]", len(v))
		case map[string]any:
			if spec != nil && spec.schemaPropertyIsModel(key) {
				shown = fmt.Sprintf("{fields:%d}", len(v))
			} else {
				shown = fmt.Sprintf("{...%d}", len(v))
			}
		case bool:
			if v {
				shown = "True"
			} else {
				shown = "False"
			}
		case float64:
			shown = formatAuditFloat(v)
		case json.Number:
			shown = v.String()
		default:
			shown = fmt.Sprint(v)
		}
		parts = append(parts, key+"="+shown)
	}
	if len(parts) == 0 {
		return nil
	}
	summary := truncateRunes(strings.Join(parts, ", "), argSummaryMaxTotal)
	return &summary
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit-1]) + "…"
}

// formatAuditFloat 让整数值输出成 Python int 形态（38 而非 38.0）；JSON 解码后
// 已无法区分 int 与 38.0，这里按常见调用形态取整。
func formatAuditFloat(v float64) string {
	if v == float64(int64(v)) && v > -1e15 && v < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func sortStrings(values []string) {
	// 小切片插入排序，避免为一次摘要引入额外依赖。
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// writeCallLog 写一条调用审计；写失败只记日志，不影响 tool 响应。
func (s *Service) writeCallLog(ctx context.Context, authCtx *AuthContext, toolName, status string, err error, summary *string, durationMS int64, calledAt time.Time) {
	if s.opts.Store == nil || authCtx == nil || authCtx.UserID == "" {
		return
	}
	row := store.MCPCallLogRecord{
		UserID:      authCtx.UserID,
		ToolName:    toolName,
		Status:      status,
		ArgsSummary: summary,
		DurationMS:  durationMS,
		CalledAt:    calledAt,
	}
	if authCtx.PATID != "" {
		patID := authCtx.PATID
		row.PATID = &patID
	}
	if authCtx.PATPrefix != "" {
		prefix := authCtx.PATPrefix
		row.PATPrefix = &prefix
	}
	if authCtx.PATName != "" {
		name := authCtx.PATName
		row.PATName = &name
	}
	if authCtx.ClientIP != "" {
		ip := authCtx.ClientIP
		row.ClientIP = &ip
	}
	if err != nil {
		message := auditErrorMessage(err)
		row.ErrorMessage = &message
	}
	if err := s.opts.Store.InsertMCPCallLog(ctx, row); err != nil {
		s.logger.Warn("mcp: failed to write call log", "tool", toolName, "error", err)
	}
}
