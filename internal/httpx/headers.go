package httpx

// 请求与响应头。这些名字是线协议的一部分：客户端与反代都按它们取值。
const (
	HeaderRequestID      = "X-Request-ID"
	HeaderResponseTimeMs = "X-Response-Time-Ms"
	HeaderDeviceID       = "X-Device-ID"
	HeaderIdempotencyKey = "Idempotency-Key"

	HeaderOrigin           = "Origin"
	HeaderVary             = "Vary"
	HeaderAllowOrigin      = "Access-Control-Allow-Origin"
	HeaderAllowMethods     = "Access-Control-Allow-Methods"
	HeaderAllowHeaders     = "Access-Control-Allow-Headers"
	HeaderAllowCredentials = "Access-Control-Allow-Credentials"
	HeaderExposeHeaders    = "Access-Control-Expose-Headers"
	HeaderRequestMethod    = "Access-Control-Request-Method"
	HeaderRequestHeaders   = "Access-Control-Request-Headers"
)
