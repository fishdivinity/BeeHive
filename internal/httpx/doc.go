// Package httpx 是与业务无关的 HTTP 设施：错误信封、中间件链、响应序列化、指标。
//
// 本包不依赖任何业务实体，只负责让每个响应符合线协议的格式。
// 上层（routers）通过 Errors 与 Locals 与它交互，不直接拼装错误 JSON。
package httpx
