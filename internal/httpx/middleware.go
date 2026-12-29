package httpx

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// Deps 是中间件链需要的设施。
type Deps struct {
	Logger       *slog.Logger
	AccessLogger *slog.Logger
	ErrorLogger  *slog.Logger
	Metrics      *Metrics
	CORS         CORSConfig
	// RouteLimits 为空时使用默认路由限额（1MiB 默认 + 已知上传/流式路由）。
	RouteLimits *RouteLimitPolicy
	// MaxHeaderCount 为空/非正时使用 DefaultMaxHeaderCount。
	MaxHeaderCount int
	// Admission 是进程级大请求在飞并发/字节准入；为空时不启用准入计数。
	Admission *LargeRequestAdmission
}

// Middleware 是链上的一环。名字只用于断言顺序：中间件错序不会报错，只会静默失效。
type Middleware struct {
	Name    string
	Handler fiber.Handler
}

// Chain 按契约顺序返回中间件链。
//
// recover 最先：panic 也必须走统一错误信封，否则客户端拿到的是连接被断开。
// request-id 早于 access-log：两者都要写响应头，晚写会被覆盖。
// CORS 在鉴权之前：见 CORS 的说明。
func Chain(deps Deps) []Middleware {
	errorLogger := deps.ErrorLogger
	if errorLogger == nil {
		errorLogger = deps.Logger
	}
	chain := make([]Middleware, 0, 6)
	if deps.Admission != nil {
		// 预约由 HeaderReceived 在读取 body 前建立；访问日志等外层完成后统一释放。
		chain = append(chain, Middleware{Name: "large-request-release", Handler: releaseLargeRequest(deps.Admission)})
	}
	return append(chain,
		Middleware{Name: "recover", Handler: Recover(errorLogger)},
		Middleware{Name: "request-id", Handler: RequestIDMiddleware()},
		Middleware{Name: "access-log", Handler: AccessLog(deps)},
		Middleware{Name: "header-limits", Handler: HeaderLimits(deps.MaxHeaderCount)},
		Middleware{Name: "cors", Handler: CORS(deps.CORS)},
	)
}

// Install 按 Chain 的顺序把中间件挂到应用上。
func Install(app *fiber.App, deps Deps) {
	for _, mw := range Chain(deps) {
		app.Use(mw.Handler)
	}
	InstallTransportLimits(app, deps.RouteLimits)
}

// RequestIDMiddleware 复用调用方传来的请求 ID，没有就生成一个 uuid4 十六进制串。
//
// 生成值不带连字符：客户端只把它当不透明字符串，但保持一致便于与日志比对。
func RequestIDMiddleware() fiber.Handler {
	return func(c fiber.Ctx) error {
		id := c.Get(HeaderRequestID)
		if id == "" {
			id = hexRequestID()
		}
		SetRequestID(c, id)
		c.Set(HeaderRequestID, id)
		return c.Next()
	}
}

// hexRequestID 生成 uuid4 的十六进制形式（去掉连字符），与上游的 uuid4().hex 对齐。
func hexRequestID() string {
	raw := uuid.NewString()
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '-' {
			continue
		}
		out = append(out, raw[i])
	}
	return string(out)
}

// Recover 把 panic 折叠成统一信封。
//
// 用命名返回值把错误交回 Fiber 的错误出口，而不是在 recover 里直接写响应：
// 响应可能已经写了一半，交给统一出口才能保证信封形状。
func Recover(logger *slog.Logger) fiber.Handler {
	return func(c fiber.Ctx) (err error) {
		defer func() {
			if rec := recover(); rec != nil {
				if logger != nil {
					logger.Error("handler panic",
						"request_id", RequestID(c),
						"method", c.Method(),
						"path", c.Path(),
						"panic", fmt.Sprint(rec),
						"stack", string(debug.Stack()))
				}
				err = &APIError{
					Status:  http.StatusInternalServerError,
					Message: "Internal server error",
					Code:    "INTERNAL_ERROR",
				}
			}
		}()
		return c.Next()
	}
}

// AccessLog 记录访问日志与请求指标，并回写响应耗时头。
//
// 耗时头在这一层写：handler 返回后、响应真正发出前，headers 仍可追加。
func AccessLog(deps Deps) fiber.Handler {
	return func(c fiber.Ctx) (handlerErr error) {
		start := time.Now()
		completed := false
		defer func() {
			elapsed := time.Since(start)
			status := finalResponseStatus(c, handlerErr, completed)
			if deps.Metrics != nil {
				deps.Metrics.Inc("beecount_http_requests_total", 1)
				if handlerErr != nil || !completed {
					deps.Metrics.Inc("beecount_http_errors_total", 1)
				}
			}
			c.Set(HeaderResponseTimeMs, fmt.Sprintf("%d", elapsed.Milliseconds()))
			accessLogger := deps.AccessLogger
			if accessLogger == nil {
				accessLogger = deps.Logger
			}
			if accessLogger != nil {
				accessLogger.Info("http",
					"request_id", RequestID(c),
					"method", c.Method(),
					"path", c.Path(),
					"status", status,
					"duration_ms", elapsed.Milliseconds())
			}
		}()
		handlerErr = c.Next()
		completed = true
		return handlerErr
	}
}

// finalResponseStatus 记录最终写出的状态：错误在链返回后才由 ErrorHandler 写入响应，
// 所以从错误本身取状态，而不是读此时仍是默认值的响应状态。
func finalResponseStatus(c fiber.Ctx, handlerErr error, completed bool) int {
	if !completed {
		return http.StatusInternalServerError
	}
	if handlerErr != nil {
		return ErrorStatus(handlerErr)
	}
	return c.Response().StatusCode()
}
