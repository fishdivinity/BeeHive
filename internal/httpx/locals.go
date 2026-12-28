package httpx

import (
	"github.com/gofiber/fiber/v3"
)

// localsKey 是请求级临时存储的键类型。
//
// 用未导出的自定义类型而不是字符串：两个包各自写 c.Locals("user", …) 时
// 会互相覆盖，而类型化的键让这种错误无法通过编译期以外的路径发生。
type localsKey string

const (
	keyRequestID localsKey = "request_id"
	keyUser      localsKey = "user"
)

// RequestID 返回本次请求的 ID。
//
// 中间件没跑到时返回 "unknown"：错误信封要求 request_id 恒定存在，
// 缺字段会让客户端的取字段逻辑抛异常。
func RequestID(c fiber.Ctx) string {
	if id, ok := c.Locals(keyRequestID).(string); ok && id != "" {
		return id
	}
	return "unknown"
}

// SetRequestID 由 request-id 中间件写入。
func SetRequestID(c fiber.Ctx, id string) {
	c.Locals(keyRequestID, id)
}
