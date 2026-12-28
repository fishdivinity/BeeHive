package httpx

import (
	"github.com/gofiber/fiber/v3"
)

// allowMethods 是预检响应的固定方法表，与上游放开 allow_methods=["*"] 时的输出一致。
const allowMethods = "DELETE, GET, HEAD, OPTIONS, PATCH, POST, PUT"

// CORSConfig 是跨域设置。
//
// AllowAll 表示来源列表里有 "*"：带凭证时不能回 "*"，所以仍然回显请求来源。
type CORSConfig struct {
	AllowedOrigins []string
	AllowAll       bool
}

// CORS 输出跨域头，并在预检请求上直接作答。
//
// 必须在鉴权之前：浏览器读不到 401 响应上的跨域头时，前端只能把它显示成网络错误。
func CORS(cfg CORSConfig) fiber.Handler {
	allowed := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, origin := range cfg.AllowedOrigins {
		allowed[origin] = true
	}
	return func(c fiber.Ctx) error {
		origin := c.Get(HeaderOrigin)
		originAllowed := origin != "" && (cfg.AllowAll || allowed[origin])
		if originAllowed {
			c.Set(HeaderAllowOrigin, origin)
			c.Set(HeaderAllowCredentials, "true")
			c.Set(HeaderVary, HeaderOrigin)
			// 429 的 Retry-After 不在 CORS 安全列表内，跨域客户端需要显式暴露才能读取。
			c.Set(HeaderExposeHeaders, "Retry-After")
		}
		if c.Method() != fiber.MethodOptions || c.Get(HeaderRequestMethod) == "" {
			return c.Next()
		}
		if !originAllowed {
			// 来源不在白名单：不给跨域头，让浏览器自己拦下来。
			return c.Status(fiber.StatusOK).SendString("")
		}
		c.Set(HeaderAllowMethods, allowMethods)
		if requested := c.Get(HeaderRequestHeaders); requested != "" {
			c.Set(HeaderAllowHeaders, requested)
		}
		return c.Status(fiber.StatusOK).SendString("")
	}
}
