package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/contract"
)

// APIError 是一次确定的业务失败。
//
// Message 同时是响应里的 detail 与 error.message，并且是错误码的推导输入：
// 契约按 message 的小写子串决定 error.code，所以改文案等于改错误码。
type APIError struct {
	Status     int
	Message    string
	Code       string
	Extra      map[string]any
	Validation []any
	// Headers 是错误响应也要携带的响应头（例如 429 的 Retry-After）。
	Headers map[string]string
}

// Error 让 APIError 满足 error。
func (e *APIError) Error() string {
	return fmt.Sprintf("%d %s", e.Status, e.Message)
}

// Errorf 构造一次失败；错误码留给信封按 message 推导。
func Errorf(status int, format string, args ...any) *APIError {
	return &APIError{Status: status, Message: fmt.Sprintf(format, args...)}
}

// NewError 构造一次失败。
func NewError(status int, message string) *APIError {
	return &APIError{Status: status, Message: message}
}

// WithExtra 给响应顶层加字段（例如 latest_change_id、failed_index）。
// 这些字段是客户端分流失败的依据，不能放进 error 对象里。
func (e *APIError) WithExtra(key string, value any) *APIError {
	if e.Extra == nil {
		e.Extra = map[string]any{}
	}
	e.Extra[key] = value
	return e
}

// WithValidation 附加 422 的校验明细数组。
func (e *APIError) WithValidation(items []any) *APIError {
	e.Validation = items
	return e
}

// WithHeader 给错误响应附带头；调用方保证值已按线协议格式化。
func (e *APIError) WithHeader(name, value string) *APIError {
	if e.Headers == nil {
		e.Headers = map[string]string{}
	}
	e.Headers[name] = value
	return e
}

// ErrorHandler 是 Fiber 的统一错误出口：任何 handler 返回的错误都走这里。
//
// 非 APIError 一律折叠成 500，且不透传内部错误文本——内部细节只进日志。
func ErrorHandler(c fiber.Ctx, err error) error {
	if handled, writeErr := WritePreReadDenied(c); handled {
		return writeErr
	}
	if api, ok := errors.AsType[*APIError](err); ok && api != nil {
		return WriteError(c, api)
	}
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok && fiberErr != nil {
		return WriteError(c, &APIError{
			Status:  fiberErr.Code,
			Message: fiberErrorMessage(fiberErr),
		})
	}
	return WriteError(c, &APIError{
		Status:  http.StatusInternalServerError,
		Message: "Internal server error",
		Code:    "INTERNAL_ERROR",
	})
}

// ErrorStatus 把 handler 返回的错误映射为最终响应状态。
func ErrorStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if api, ok := errors.AsType[*APIError](err); ok && api != nil {
		if api.Status > 0 {
			return api.Status
		}
		return http.StatusInternalServerError
	}
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok && fiberErr != nil {
		if fiberErr.Code > 0 {
			return fiberErr.Code
		}
		return http.StatusInternalServerError
	}
	return http.StatusInternalServerError
}

// fiberErrorMessage 保留框架错误的可读消息；缺失时回落到标准状态文案。
func fiberErrorMessage(e *fiber.Error) string {
	if e.Message != "" {
		return e.Message
	}
	if text := http.StatusText(e.Code); text != "" {
		return text
	}
	return "Request failed"
}

// WriteError 按契约写出错误信封。
func WriteError(c fiber.Ctx, e *APIError) error {
	message := e.Message
	if message == "" {
		message = "Request failed"
	}
	code := e.Code
	if code == "" {
		code = contract.ResolveErrorCode(e.Status, message)
	}
	body := map[string]any{
		"error": map[string]any{
			"code":       code,
			"message":    message,
			"request_id": RequestID(c),
		},
		"detail": message,
	}
	if e.Validation != nil {
		body["validation"] = e.Validation
	}
	for key, value := range e.Extra {
		if key == "message" {
			continue
		}
		body[key] = value
	}
	for name, value := range e.Headers {
		c.Set(name, value)
	}
	return c.Status(e.Status).JSON(body)
}

// ValidationError 构造 422，message 固定为契约文案。
func ValidationError(items []any) *APIError {
	return &APIError{
		Status:     http.StatusUnprocessableEntity,
		Message:    "Request validation failed",
		Code:       "VALIDATION_ERROR",
		Validation: items,
	}
}

// JSONSafe 把不可直接序列化的值降级，保证序列化永不为一个字段整体失败。
//
// 时间单独处理：契约要求 JSON 里的时间一律 RFC 3339 且带 +00:00，
// 交给 fmt 会得到 Go 的时间字符串而破坏客户端的解析。
func JSONSafe(value any) any {
	switch typed := value.(type) {
	case nil, bool, string, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32, float64:
		return typed
	case time.Time:
		return FormatTime(typed)
	case json.Marshaler:
		return typed
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = JSONSafe(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = JSONSafe(item)
		}
		return out
	default:
		return fmt.Sprintf("%v", value)
	}
}
