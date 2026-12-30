package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// AuthError 是 PAT 鉴权失败：状态码 + 上游错误文案（MCP 专属信封 {error:{code,message}}）。
type AuthError struct {
	Status  int
	Message string
}

func (e *AuthError) Error() string { return e.Message }

// ToolError 是 tool 业务失败的带类型错误。Kind 用于审计 error_message 的
// "ValueError: ..." 前缀（对齐上游异常类名），Message 是返回给客户端的文本。
type ToolError struct {
	Kind    string
	Message string
}

func (e *ToolError) Error() string { return e.Message }

// ValueError 对应上游 tool 业务校验/查找失败（FastMCP 返回 isError 结果）。
func ValueError(format string, args ...any) error {
	return &ToolError{Kind: "ValueError", Message: fmt.Sprintf(format, args...)}
}

// PermissionError 对应上游 scope 拒绝。scope 校验在审计前执行，失败不落调用日志。
func PermissionError(format string, args ...any) error {
	return &ToolError{Kind: "PermissionError", Message: fmt.Sprintf(format, args...)}
}

// auditErrorMessage 对齐上游 `f"{type(error).__name__}: {error}"[:500]` 的截断语义。
func auditErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	kind := "Error"
	message := err.Error()
	if typed, ok := errors.AsType[*ToolError](err); ok {
		kind = typed.Kind
		message = typed.Message
	}
	text := []rune(kind + ": " + message)
	if len(text) > 500 {
		text = text[:500]
	}
	return string(text)
}

// toolErrorText 是 tool 结果 content 文本：上游 ToolError 的
// "Error executing tool <name>: <原始异常文本>"。
func toolErrorText(toolName string, err error) string {
	return fmt.Sprintf("Error executing tool %s: %s", toolName, err.Error())
}

// writeErrorEnvelope 写 MCP 专属错误信封（无 detail / request_id）。
func writeErrorEnvelope(w http.ResponseWriter, status int, message string) {
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{"code": status, "message": message},
	})
	if err != nil {
		http.Error(w, message, status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
