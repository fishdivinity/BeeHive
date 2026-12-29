package httpx

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
)

const (
	// DefaultLargeRequestConcurrency 是大请求在飞并发上限，默认对齐 App 的 4 路附件上传。
	DefaultLargeRequestConcurrency = 4
	// DefaultLargeRequestBudgetBytes 是大请求在飞字节预算。默认 96MiB 足以放行
	// 单路合法 64MiB 附件（multipart 含包装）/MCP base64 请求或 64MiB 快照，
	// 同时阻止两路 64MiB MCP 或两路 60MiB 快照叠加到 1GiB 内存上限。
	DefaultLargeRequestBudgetBytes int64 = 96 << 20
	// DefaultLargeRequestPerSubject 是同一主体（用户/PAT）在单个路由类别上的
	// 默认在飞上限：对齐 App 4 路并发附件上传与多设备并发 push，避免误杀；
	// 非 App 路由可通过 SubjectLimitsByPath 单独收紧（例如 MCP=1）。
	DefaultLargeRequestPerSubject = 4

	preReadAdmissionHeader = "X-BeeHive-Pre-Read-Admission"
	preReadDenyHeader      = "X-BeeHive-Pre-Read-Deny"
	preReadAuthTimeout     = 5 * time.Second
)

// LargeRequestAdmission 跟踪进程内大请求的在飞数量与声明/预留字节数。
// 并发、字节与主体三个维度都受上限约束；path 维度仍保留可选的更严格限制。
type LargeRequestAdmission struct {
	mu            sync.Mutex
	maxInFlight   int
	maxBytes      int64
	maxPerSubject int
	perPath       map[string]int
	subjectLimits map[string]int

	inFlight      int
	bytes         int64
	pathActive    map[string]int
	subjectActive map[string]int
	nextID        uint64
	active        map[uint64]largeRequestLease
}

type largeRequestLease struct {
	bytes      int64
	path       string
	subjectKey string
}

// LargeRequestAdmissionOptions 配置准入器的并发、字节与主体配额。
type LargeRequestAdmissionOptions struct {
	MaxInFlight         int
	MaxBytes            int64
	MaxPerPath          map[string]int
	DefaultSubjectLimit int
	SubjectLimitsByPath map[string]int
}

// NewLargeRequestAdmission 构造准入器；非正上限回落到默认值。
func NewLargeRequestAdmission(maxInFlight int, maxBytes int64, maxPerPath map[string]int) *LargeRequestAdmission {
	return NewLargeRequestAdmissionWithOptions(LargeRequestAdmissionOptions{
		MaxInFlight: maxInFlight,
		MaxBytes:    maxBytes,
		MaxPerPath:  maxPerPath,
	})
}

// NewLargeRequestAdmissionWithOptions 构造准入器；可选按规范化路径收紧主体配额。
func NewLargeRequestAdmissionWithOptions(opts LargeRequestAdmissionOptions) *LargeRequestAdmission {
	maxInFlight := opts.MaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = DefaultLargeRequestConcurrency
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultLargeRequestBudgetBytes
	}
	defaultSubjectLimit := opts.DefaultSubjectLimit
	if defaultSubjectLimit <= 0 {
		defaultSubjectLimit = DefaultLargeRequestPerSubject
	}
	perPath := make(map[string]int, len(opts.MaxPerPath))
	for path, limit := range opts.MaxPerPath {
		if path != "" && limit > 0 {
			perPath[normalizeLimitPath(path, true)] = limit
		}
	}
	subjectLimits := make(map[string]int, len(opts.SubjectLimitsByPath))
	for path, limit := range opts.SubjectLimitsByPath {
		if path != "" && limit > 0 {
			subjectLimits[normalizeLimitPath(path, true)] = limit
		}
	}
	return &LargeRequestAdmission{
		maxInFlight:   maxInFlight,
		maxBytes:      maxBytes,
		maxPerSubject: defaultSubjectLimit,
		perPath:       perPath,
		subjectLimits: subjectLimits,
		pathActive:    map[string]int{},
		subjectActive: map[string]int{},
		active:        map[uint64]largeRequestLease{},
	}
}

// TryAcquire 以 path（规范化路由路径）、主体与预留字节数申请一个在飞名额。
// 失败时不改变任何计数；调用方必须把返回的 id 配对 Release。
func (a *LargeRequestAdmission) TryAcquire(path, subject string, bytes int64) (uint64, bool) {
	if a == nil {
		return 0, true
	}
	if bytes < 0 {
		bytes = 0
	}
	path = normalizeLimitPath(path, true)
	subject = strings.TrimSpace(subject)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight >= a.maxInFlight || bytes > a.maxBytes-a.bytes {
		return 0, false
	}
	if limit := a.perPath[path]; limit > 0 && a.pathActive[path] >= limit {
		return 0, false
	}
	subjectKey := ""
	if subject != "" {
		subjectKey = subjectPathKey(subject, path)
		limit := a.maxPerSubject
		if override, ok := a.subjectLimits[path]; ok {
			limit = override
		}
		if limit > 0 && a.subjectActive[subjectKey] >= limit {
			return 0, false
		}
	}
	a.nextID++
	if a.nextID == 0 {
		a.nextID++
	}
	id := a.nextID
	a.active[id] = largeRequestLease{bytes: bytes, path: path, subjectKey: subjectKey}
	a.inFlight++
	a.bytes += bytes
	a.pathActive[path]++
	if subjectKey != "" {
		a.subjectActive[subjectKey]++
	}
	return id, true
}

// Release 释放一个名额；重复释放与未知 id 都是安全的空操作。
func (a *LargeRequestAdmission) Release(id uint64) {
	if a == nil || id == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	lease, ok := a.active[id]
	if !ok {
		return
	}
	delete(a.active, id)
	a.inFlight--
	a.bytes -= lease.bytes
	if lease.path != "" {
		if a.pathActive[lease.path] <= 1 {
			delete(a.pathActive, lease.path)
		} else {
			a.pathActive[lease.path]--
		}
	}
	if lease.subjectKey != "" {
		if a.subjectActive[lease.subjectKey] <= 1 {
			delete(a.subjectActive, lease.subjectKey)
		} else {
			a.subjectActive[lease.subjectKey]--
		}
	}
}

func subjectPathKey(subject, path string) string {
	return subject + "\x00" + path
}

// PreReadErrorStyle 决定预读拒绝使用的错误信封；MCP 路由沿用其 {error:{code,message}} 格式。
type PreReadErrorStyle uint8

// 预读拒绝信封样式：API 路由沿用统一 API 信封，MCP 路由沿用 MCP 的 error.code/message。
const (
	PreReadErrorAPI PreReadErrorStyle = iota
	PreReadErrorMCP
)

// PreReadRejection 是读取 body 前鉴权/准入拒绝的结果；只携带既有鉴权会产出的状态与文案。
type PreReadRejection struct {
	Status  int
	Message string
	Style   PreReadErrorStyle
}

// PreReadAuthorizer 在请求体读取前校验凭据与权限，返回主体标识（用于公平性配额）
// 或非空拒绝。拒绝时主体为空。
type PreReadAuthorizer func(ctx context.Context, method, path, authorization string) (subject string, rejection *PreReadRejection)

// InstallPreReadGuard 包装既有 HeaderReceived：对声明超过 1MiB 或长度未知（chunked）
// 的大请求，在读取 body 前完成鉴权与准入预约。未开启全局 StreamRequestBody，普通
// 路由与既有限额语义保持不变；拒绝时通过不可伪造的内部标记 + 极小 body 上限让
// fasthttp 立即失败，再由统一 ErrorHandler 还原 401/403/429 信封。
//
// chunked/未知长度的已鉴权请求不再按路由上限预约（fasthttp 在 body 读取阶段遇到
// io.EOF 会静默结束，无法可靠回收 lease），而是限制在默认 1MiB 内；未认证请求仍
// 在读 body 前直接拒绝。大上传需使用 Content-Length；已鉴权 chunked 超过 1MiB
// 由传输层按 1MiB 上限拒绝（413 或连接关闭）。
//
// 剩余风险：fasthttp 的 HeaderReceived 只暴露路由级 ReadTimeout，无法实现 body
// 首字节/进度短超时；已认证的单主体或多主体客户端仍可用声明大长度头部长时间
// 占住准入预算直到上传读超时。按主体配额仅缓解同一主体占用多份许可；运营侧需
// 调整上传读超时，或后续做连接级/首字节超时改造。
func InstallPreReadGuard(app *fiber.App, policy *RouteLimitPolicy, admission *LargeRequestAdmission, authorize PreReadAuthorizer, styleForPath func(method, path string) PreReadErrorStyle) {
	if app == nil || app.Server() == nil || policy == nil {
		return
	}
	baseErrHandler := app.Server().ErrorHandler
	app.Server().ErrorHandler = func(ctx *fasthttp.RequestCtx, err error) {
		// 读取 body 失败/超时/断开时可能尚未进入 Use 中间件；在 server 错误入口先
		// 回收预约。Use 链释放与这里重复调用都是幂等的。
		if admission != nil && ctx != nil {
			if raw := ctx.Request.Header.Peek(preReadAdmissionHeader); len(raw) > 0 {
				if payload, ok := preReadUnmark(string(raw)); ok {
					if id, parseErr := strconv.ParseUint(payload, 10, 64); parseErr == nil {
						admission.Release(id)
					}
				}
			}
		}
		if baseErrHandler != nil {
			baseErrHandler(ctx, err)
		}
	}
	base := app.Server().HeaderReceived
	app.Server().HeaderReceived = func(h *fasthttp.RequestHeader) fasthttp.RequestConfig {
		if h == nil {
			if base != nil {
				return base(h)
			}
			return fasthttp.RequestConfig{}
		}
		// 客户端伪造的内部标记一律先丢弃；只有本函数能重新写入。
		h.Del(preReadDenyHeader)
		h.Del(preReadAdmissionHeader)

		var cfg fasthttp.RequestConfig
		if base != nil {
			cfg = base(h)
		}
		path := requestPath(h.RequestURI())
		method := string(h.Method())
		resolved := policy.Resolve(method, path)
		if resolved.BodyBytes <= DefaultBodyLimit {
			return cfg
		}
		if cfg.MaxRequestBodySize <= 0 {
			cfg.MaxRequestBodySize = resolved.BodyBytes
		}
		contentLength := int64(h.ContentLength())
		// -2/no body 与不超过默认 1MiB 的已声明长度不进入大请求预算。
		if contentLength == -2 || contentLength == 0 ||
			(contentLength > 0 && contentLength <= int64(DefaultBodyLimit)) {
			return cfg
		}
		// 声明长度已超过路由上限时由 fasthttp 在读取前返回 413，不占预算。
		if contentLength > 0 && contentLength > int64(resolved.BodyBytes) {
			return cfg
		}

		ctx, cancel := context.WithTimeout(context.Background(), preReadAuthTimeout)
		defer cancel()
		subject := ""
		if authorize != nil {
			var rejection *PreReadRejection
			subject, rejection = authorize(ctx, method, path, string(h.Peek(fiber.HeaderAuthorization)))
			if rejection != nil {
				rejectPreRead(h, &cfg, rejection)
				return cfg
			}
		}
		if contentLength < 0 {
			// 未知长度已通过鉴权：限制在默认 1MiB，避免 chunked 绕过路由预算或占用
			// 无法在 EOF 断连路径回收的大请求 lease。大上传需使用 Content-Length；
			// chunked 超过 1MiB 时由传输层按 1MiB 上限拒绝（413 或连接关闭）。
			cfg.MaxRequestBodySize = DefaultBodyLimit
			return cfg
		}
		if admission != nil {
			reserve := contentLength
			if reserve > 0 {
				id, ok := admission.TryAcquire(path, subject, reserve)
				if !ok {
					style := PreReadErrorAPI
					if styleForPath != nil {
						style = styleForPath(method, path)
					}
					rejectPreRead(h, &cfg, &PreReadRejection{
						Status:  http.StatusTooManyRequests,
						Message: "Too many large requests in progress",
						Style:   style,
					})
					return cfg
				}
				h.Set(preReadAdmissionHeader, preReadMark(strconv.FormatUint(id, 10)))
			}
		}
		return cfg
	}
}

func rejectPreRead(h *fasthttp.RequestHeader, cfg *fasthttp.RequestConfig, rejection *PreReadRejection) {
	if rejection == nil {
		rejection = &PreReadRejection{Status: http.StatusInternalServerError, Message: "Internal server error"}
	}
	status := rejection.Status
	if status < 400 {
		status = http.StatusInternalServerError
	}
	message := rejection.Message
	if message == "" {
		message = http.StatusText(status)
	}
	style := "api"
	if rejection.Style == PreReadErrorMCP {
		style = "mcp"
	}
	h.Set(preReadDenyHeader, preReadMark(style+"|"+strconv.Itoa(status)+"|"+message))
	if h.ContentLength() < 0 {
		// chunked/未知长度的头部无法仅凭声明长度触发 ErrBodyTooLarge；将本次
		// 注定拒绝的连接改写成声明 2 字节，配合下面的 1 字节上限让 fasthttp
		// 立即拒绝而不读取 body。错误响应后连接会关闭，不会复用被改写的请求。
		h.SetContentLength(2)
	}
	// 强制 fasthttp 在读取 body 前返回 ErrBodyTooLarge；ErrorHandler 按内部标记还原真实状态。
	cfg.MaxRequestBodySize = 1
}

// WritePreReadDenied 解析 HeaderReceived 留下的内部拒绝标记并写出与正常鉴权一致的
// 错误信封（MCP 用其 {error:{code,message}}，其余用统一 API 信封）；客户端伪造的
// 值因随机 nonce 不匹配而不会被接受。返回 handled=false 表示没有有效标记。
func WritePreReadDenied(c fiber.Ctx) (bool, error) {
	if c == nil {
		return false, nil
	}
	raw := c.Get(preReadDenyHeader)
	if raw == "" {
		return false, nil
	}
	payload, ok := preReadUnmark(raw)
	if !ok {
		return false, nil
	}
	parts := strings.SplitN(payload, "|", 3)
	if len(parts) != 3 {
		return false, nil
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil || status < 400 {
		return false, nil
	}
	message := parts[2]
	if message == "" {
		message = http.StatusText(status)
	}
	if parts[0] == "mcp" {
		return true, c.Status(status).JSON(map[string]any{
			"error": map[string]any{"code": status, "message": message},
		})
	}
	apiErr := NewError(status, message)
	if status == http.StatusTooManyRequests {
		apiErr = apiErr.WithHeader("Retry-After", "1")
	}
	return true, WriteError(c, apiErr)
}

func releaseLargeRequest(admission *LargeRequestAdmission) fiber.Handler {
	return func(c fiber.Ctx) error {
		if admission == nil {
			return c.Next()
		}
		if raw := c.Get(preReadAdmissionHeader); raw != "" {
			if payload, ok := preReadUnmark(raw); ok {
				if id, err := strconv.ParseUint(payload, 10, 64); err == nil {
					defer admission.Release(id)
				}
			}
		}
		return c.Next()
	}
}

// preReadMark 以进程随机 nonce 封装内部标记，避免客户端伪造 401/429 或释放他人名额。
func preReadMark(payload string) string {
	return preReadNonce() + "|" + payload
}

func preReadUnmark(raw string) (string, bool) {
	nonce := preReadNonce()
	if !strings.HasPrefix(raw, nonce+"|") {
		return "", false
	}
	return strings.TrimPrefix(raw, nonce+"|"), true
}

var preReadNonce = sync.OnceValue(func() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")
})
