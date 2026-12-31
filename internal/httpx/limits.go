package httpx

import (
	"bytes"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

const (
	// DefaultBodyLimit 是未单独配置路由的请求体上限。
	DefaultBodyLimit = 1 << 20
	// ProfileBodyLimit 是个人资料 PATCH 的请求体上限：单字段 JSON 上限为 1 MiB，
	// 外加整包字段与 JSON 编码余量，仍由进程级大请求准入预算兜底。
	ProfileBodyLimit = 2 << 20
	// DefaultAuthBodyLimit 是公开认证 JSON 端点在解析前的请求体上限。
	DefaultAuthBodyLimit = 64 << 10
	// DefaultMaxHeaderBytes 是单个请求头（含请求行）的总字节上限。
	DefaultMaxHeaderBytes = 16 << 10
	// DefaultMaxHeaderCount 是单个请求的头部条数上限。
	DefaultMaxHeaderCount = 100

	// DefaultReadTimeout 是普通请求的默认读超时。
	DefaultReadTimeout = 60 * time.Second
	// DefaultWriteTimeout 是普通响应的默认写超时。
	DefaultWriteTimeout = 120 * time.Second
	// DefaultIdleTimeout 是空闲连接的默认超时。
	DefaultIdleTimeout = 60 * time.Second
	// DefaultUploadReadTimeout 是上传请求的默认读超时。
	DefaultUploadReadTimeout = 10 * time.Minute
	// DefaultStreamWriteTimeout 是流式响应的默认写超时。
	DefaultStreamWriteTimeout = 30 * time.Minute
	// DefaultAttachmentUploadMax 是附件上传的默认字节上限。
	DefaultAttachmentUploadMax = 64 << 20
	// DefaultBackupUploadMax 是备份上传的默认字节上限。
	DefaultBackupUploadMax = 64 << 20
	// DefaultImportUploadMax 是导入上传的默认字节上限。
	DefaultImportUploadMax = 10 << 20
	// DefaultAvatarUploadMax 是头像上传的默认字节上限。
	DefaultAvatarUploadMax = 1 << 20
	// DefaultAIImageUploadMax 是 AI 图片上传的默认字节上限。
	DefaultAIImageUploadMax = 5 << 20
	// DefaultMCPServiceMax 是 MCP 服务请求体的默认字节上限。
	DefaultMCPServiceMax = 96 << 20
	// SyncPushBodyLimit 是 legacy 兼容窗口结束后 POST /sync/push 的目标请求体
	// 预算基线：4.1.0+ App 按 500 条分批，含 note、tags、附件元数据的富载荷
	// 批次会超过默认 1MiB；8MiB 约为每条变更 16KiB。
	SyncPushBodyLimit = 8 << 20
	// LegacyApp40PushBodyLimit 是 POST /sync/push 在 legacy 兼容窗口期内对**所有
	// 客户端**生效的临时路由上限：为兼容 BeeCount 4.0.x 未分片增量 push（离线
	// 积压批次可能远超 8MiB），窗口内统一用 64MiB，不做客户端版本分流。这是
	// legacy compatibility shim；待上游 BeeCount-Cloud 提高 MIN_APP_VERSION ≥ 4.1.0
	// 并同步到 BeeHive 后移除本常量与路由放宽，把 POST /sync/push 收紧回
	// SyncPushBodyLimit。该上限与进程级大请求准入预算共同约束并发内存。
	LegacyApp40PushBodyLimit = 64 << 20
)

// TransportConfig 是连接级与默认路由级超时/头限制，可由环境变量覆盖。
type TransportConfig struct {
	ReadTimeout        time.Duration
	WriteTimeout       time.Duration
	IdleTimeout        time.Duration
	UploadReadTimeout  time.Duration
	StreamWriteTimeout time.Duration
	MaxHeaderBytes     int
	MaxHeaderCount     int
	DefaultBodyLimit   int
	AuthBodyLimit      int
}

// DefaultTransportConfig 返回默认传输限制。
func DefaultTransportConfig() TransportConfig {
	return TransportConfig{
		ReadTimeout:        DefaultReadTimeout,
		WriteTimeout:       DefaultWriteTimeout,
		IdleTimeout:        DefaultIdleTimeout,
		UploadReadTimeout:  DefaultUploadReadTimeout,
		StreamWriteTimeout: DefaultStreamWriteTimeout,
		MaxHeaderBytes:     DefaultMaxHeaderBytes,
		MaxHeaderCount:     DefaultMaxHeaderCount,
		DefaultBodyLimit:   DefaultBodyLimit,
		AuthBodyLimit:      DefaultAuthBodyLimit,
	}
}

// TransportConfigFromEnv 读取 HTTP_* 环境变量覆盖默认值；非法或非正值回落到默认值。
func TransportConfigFromEnv() TransportConfig {
	cfg := DefaultTransportConfig()
	cfg.ReadTimeout = durationEnv("HTTP_READ_TIMEOUT", cfg.ReadTimeout)
	cfg.WriteTimeout = durationEnv("HTTP_WRITE_TIMEOUT", cfg.WriteTimeout)
	cfg.IdleTimeout = durationEnv("HTTP_IDLE_TIMEOUT", cfg.IdleTimeout)
	cfg.UploadReadTimeout = durationEnv("HTTP_UPLOAD_READ_TIMEOUT", cfg.UploadReadTimeout)
	cfg.StreamWriteTimeout = durationEnv("HTTP_STREAM_WRITE_TIMEOUT", cfg.StreamWriteTimeout)
	cfg.MaxHeaderBytes = intEnv("HTTP_MAX_HEADER_BYTES", cfg.MaxHeaderBytes)
	cfg.MaxHeaderCount = intEnv("HTTP_MAX_HEADER_COUNT", cfg.MaxHeaderCount)
	cfg.DefaultBodyLimit = intEnv("HTTP_DEFAULT_BODY_LIMIT_BYTES", cfg.DefaultBodyLimit)
	cfg.AuthBodyLimit = intEnv("HTTP_AUTH_BODY_LIMIT_BYTES", cfg.AuthBodyLimit)
	return cfg
}

// durationEnv 接受 time.ParseDuration 形式，也接受纯数字秒数。
func durationEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func intEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// UploadLimits 是各上传端点业务上限，路由层在其上留出 multipart/base64 余量。
type UploadLimits struct {
	AttachmentBytes int64
	BackupBytes     int64
	ImportBytes     int64
	AvatarBytes     int64
	AIImageBytes    int64
	MCPRequestBytes int64
}

// DefaultUploadLimits 返回默认上传上限。
func DefaultUploadLimits() UploadLimits {
	return UploadLimits{
		AttachmentBytes: DefaultAttachmentUploadMax,
		BackupBytes:     DefaultBackupUploadMax,
		ImportBytes:     DefaultImportUploadMax,
		AvatarBytes:     DefaultAvatarUploadMax,
		AIImageBytes:    DefaultAIImageUploadMax,
		MCPRequestBytes: DefaultMCPServiceMax,
	}
}

// ResolvedLimit 是一条路由最终生效的请求体与读写超时。
type ResolvedLimit struct {
	BodyBytes    int
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// LimitRule 描述一条路由或路由前缀的限制；零值字段沿用策略默认值。
type LimitRule struct {
	Method       string
	Path         string
	Prefix       string
	BodyBytes    int
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// RouteLimitPolicy 保存默认限制与按后加优先匹配的规则。
type RouteLimitPolicy struct {
	DefaultBodyBytes    int
	DefaultReadTimeout  time.Duration
	DefaultWriteTimeout time.Duration
	rules               []LimitRule
}

// NewRouteLimitPolicy 构造路由限额策略；非正值回落到默认值。
func NewRouteLimitPolicy(defaultBody int, defaultRead, defaultWrite time.Duration) *RouteLimitPolicy {
	if defaultBody <= 0 {
		defaultBody = DefaultBodyLimit
	}
	if defaultRead <= 0 {
		defaultRead = DefaultReadTimeout
	}
	if defaultWrite <= 0 {
		defaultWrite = DefaultWriteTimeout
	}
	return &RouteLimitPolicy{
		DefaultBodyBytes:    defaultBody,
		DefaultReadTimeout:  defaultRead,
		DefaultWriteTimeout: defaultWrite,
	}
}

// Add 追加规则，后加的规则优先匹配。
func (p *RouteLimitPolicy) Add(rule LimitRule) *RouteLimitPolicy {
	if p == nil {
		return nil
	}
	if rule.Path == "" && rule.Prefix == "" {
		return p
	}
	if rule.Path != "" {
		rule.Path = normalizeLimitPath(rule.Path, true)
	}
	if rule.Prefix != "" {
		rule.Prefix = normalizeLimitPath(rule.Prefix, false)
	}
	p.rules = append(p.rules, rule)
	return p
}

func matchLimitRule(rule LimitRule, method, path string) bool {
	if rule.Method != "" && !strings.EqualFold(rule.Method, method) {
		return false
	}
	if rule.Path != "" {
		return path == rule.Path
	}
	return rule.Prefix != "" && strings.HasPrefix(path, rule.Prefix)
}

// Resolve 返回请求最终生效的限制。
func (p *RouteLimitPolicy) Resolve(method, path string) ResolvedLimit {
	out := ResolvedLimit{
		BodyBytes:    DefaultBodyLimit,
		ReadTimeout:  DefaultReadTimeout,
		WriteTimeout: DefaultWriteTimeout,
	}
	if p == nil {
		return out
	}
	out.BodyBytes = p.DefaultBodyBytes
	out.ReadTimeout = p.DefaultReadTimeout
	out.WriteTimeout = p.DefaultWriteTimeout
	matchPath := normalizeLimitPath(path, true)
	for _, rule := range slices.Backward(p.rules) {
		if !matchLimitRule(rule, method, matchPath) {
			continue
		}
		if rule.BodyBytes > 0 {
			out.BodyBytes = rule.BodyBytes
		}
		if rule.ReadTimeout > 0 {
			out.ReadTimeout = rule.ReadTimeout
		}
		if rule.WriteTimeout > 0 {
			out.WriteTimeout = rule.WriteTimeout
		}
		return out
	}
	return out
}

// MaxBodyBytes 返回策略里所有规则的最大请求体上限，用作 Fiber 的框架上限兜底。
func (p *RouteLimitPolicy) MaxBodyBytes() int {
	if p == nil {
		return DefaultBodyLimit
	}
	maxBody := p.DefaultBodyBytes
	for _, rule := range p.rules {
		if rule.BodyBytes > maxBody {
			maxBody = rule.BodyBytes
		}
	}
	return maxBody
}

// BuildRouteLimitPolicy 按 API 前缀与业务上限构造完整路由限额策略。
func BuildRouteLimitPolicy(prefix string, transport TransportConfig, uploads UploadLimits) *RouteLimitPolicy {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = "/api/v1"
	}
	defaults := DefaultTransportConfig()
	if transport.DefaultBodyLimit <= 0 {
		transport.DefaultBodyLimit = defaults.DefaultBodyLimit
	}
	if transport.AuthBodyLimit <= 0 {
		transport.AuthBodyLimit = defaults.AuthBodyLimit
	}
	if transport.ReadTimeout <= 0 {
		transport.ReadTimeout = defaults.ReadTimeout
	}
	if transport.WriteTimeout <= 0 {
		transport.WriteTimeout = defaults.WriteTimeout
	}
	if transport.UploadReadTimeout <= 0 {
		transport.UploadReadTimeout = defaults.UploadReadTimeout
	}
	if transport.StreamWriteTimeout <= 0 {
		transport.StreamWriteTimeout = defaults.StreamWriteTimeout
	}
	uploadDefaults := DefaultUploadLimits()
	if uploads.AttachmentBytes <= 0 {
		uploads.AttachmentBytes = uploadDefaults.AttachmentBytes
	}
	if uploads.BackupBytes <= 0 {
		uploads.BackupBytes = uploadDefaults.BackupBytes
	}
	if uploads.ImportBytes <= 0 {
		uploads.ImportBytes = uploadDefaults.ImportBytes
	}
	if uploads.AvatarBytes <= 0 {
		uploads.AvatarBytes = uploadDefaults.AvatarBytes
	}
	if uploads.AIImageBytes <= 0 {
		uploads.AIImageBytes = uploadDefaults.AIImageBytes
	}
	if uploads.MCPRequestBytes <= 0 {
		uploads.MCPRequestBytes = uploadDefaults.MCPRequestBytes
	}

	const margin = 1 << 20
	policy := NewRouteLimitPolicy(transport.DefaultBodyLimit, transport.ReadTimeout, transport.WriteTimeout)

	// 长响应/流式导出：只放宽写超时，请求体仍沿用默认小上限。
	policy.Add(LimitRule{Method: http.MethodGet, Prefix: prefix + "/attachments/", WriteTimeout: transport.StreamWriteTimeout})
	policy.Add(LimitRule{Method: http.MethodGet, Path: prefix + "/read/workspace/transactions.csv", WriteTimeout: transport.StreamWriteTimeout})
	policy.Add(LimitRule{Method: http.MethodGet, Prefix: prefix + "/read/", WriteTimeout: transport.StreamWriteTimeout})
	policy.Add(LimitRule{Method: http.MethodGet, Prefix: prefix + "/sync/", WriteTimeout: transport.StreamWriteTimeout})
	// POST /sync/push 在 legacy 兼容窗口期内对所有客户端使用临时 64MiB 路由上限，
	// 兼容 4.0.x 未分片增量 push；移除条件见 LegacyApp40PushBodyLimit 注释，窗口
	// 结束后收紧回 SyncPushBodyLimit。放宽期间使用上传读超时，避免慢网大包被
	// 普通 API 读超时截断。
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        prefix + "/sync/push",
		BodyBytes:   LegacyApp40PushBodyLimit,
		ReadTimeout: transport.UploadReadTimeout,
	})
	policy.Add(LimitRule{Method: http.MethodPost, Prefix: prefix + "/ai/", WriteTimeout: transport.StreamWriteTimeout})
	policy.Add(LimitRule{Method: http.MethodPost, Prefix: prefix + "/import/", WriteTimeout: transport.StreamWriteTimeout})
	policy.Add(LimitRule{Prefix: prefix + "/mcp", WriteTimeout: transport.StreamWriteTimeout})

	// 上传：请求体上限覆盖业务上限加 multipart/JSON 余量，读超时用慢上传预算。
	clampInt := func(value int64) int {
		if value > math.MaxInt {
			return math.MaxInt
		}
		if value < 0 {
			return 0
		}
		return int(value)
	}
	upload := func(path string, body int) {
		policy.Add(LimitRule{
			Method:      http.MethodPost,
			Path:        path,
			BodyBytes:   body,
			ReadTimeout: transport.UploadReadTimeout,
		})
	}
	attachmentRoute := clampInt(uploads.AttachmentBytes + margin)
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        prefix + "/attachments/upload",
		BodyBytes:   attachmentRoute,
		ReadTimeout: transport.UploadReadTimeout,
	})
	policy.Add(LimitRule{
		Method:      http.MethodPost,
		Path:        prefix + "/attachments/category-icons/upload",
		BodyBytes:   attachmentRoute,
		ReadTimeout: transport.UploadReadTimeout,
	})
	upload(prefix+"/profile/avatar", clampInt(uploads.AvatarBytes+margin))
	policy.Add(LimitRule{
		Method:       http.MethodPost,
		Path:         prefix + "/ai/parse-tx-image",
		BodyBytes:    clampInt(uploads.AIImageBytes + margin),
		ReadTimeout:  transport.UploadReadTimeout,
		WriteTimeout: transport.StreamWriteTimeout,
	})
	upload(prefix+"/import/upload", clampInt(uploads.ImportBytes+margin))
	backupRoute := clampInt(uploads.BackupBytes + margin)
	upload(prefix+"/admin/backups/upload-db", backupRoute)
	upload(prefix+"/admin/backups/upload-snapshot", backupRoute)

	// MCP 上传附件按 base64 膨胀留余量，且大结果/资源读取使用长写预算。
	mcpRoute := clampInt(uploads.MCPRequestBytes + margin)
	policy.Add(LimitRule{
		Method:       http.MethodPost,
		Path:         prefix + "/mcp",
		BodyBytes:    mcpRoute,
		ReadTimeout:  transport.UploadReadTimeout,
		WriteTimeout: transport.StreamWriteTimeout,
	})

	// 公开认证 JSON 路由在解析前只接受小体积。
	policy.Add(LimitRule{Method: http.MethodPost, Prefix: prefix + "/auth/", BodyBytes: transport.AuthBodyLimit})
	// 个人资料整包（ai_config/github_community 等）允许到 2 MiB；单字段仍受 profile 层 1 MiB 限制。
	for _, method := range []string{http.MethodPatch, http.MethodPost} {
		policy.Add(LimitRule{Method: method, Path: prefix + "/profile/me", BodyBytes: ProfileBodyLimit})
	}
	return policy
}

// DefaultRouteLimitPolicy 返回默认路由限额，供未注入配置的测试应用使用。
func DefaultRouteLimitPolicy() *RouteLimitPolicy {
	return BuildRouteLimitPolicy("/api/v1", DefaultTransportConfig(), DefaultUploadLimits())
}

// requestPath 从请求行目标中取出路径并转换成 Fiber 路由实际匹配的
// detectionPath：兼容绝对形式与查询串，再做与 Fiber 默认配置一致的路径
// 规范化（unreserved 百分号解码、去 . / .. 段、小写化、去尾斜杠）。
func requestPath(raw []byte) string {
	path := string(raw)
	if i := strings.Index(path, "://"); i > 0 && validURLScheme(path[:i]) {
		after := path[i+3:]
		if slash := strings.IndexByte(after, '/'); slash >= 0 {
			path = after[slash:]
		} else {
			path = "/"
		}
	}
	if cut := strings.IndexAny(path, "?#"); cut >= 0 {
		path = path[:cut]
	}
	if path == "" {
		path = "/"
	}
	return normalizeLimitPath(path, true)
}

// validURLScheme 判断 s 是否形如 RFC 3986 的 scheme（字母开头，后续字母/数字/+/-/.）。
func validURLScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if i == 0 && !letter {
			return false
		}
		if letter || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// NormalizeRoutePath 把请求/配置路径规范化为与 Fiber 默认路由一致的检测路径，
// 供路由限额策略与上层预读鉴权共用同一套大小写、转义、点段与尾斜杠规则。
func NormalizeRoutePath(raw string) string {
	return normalizeLimitPath(raw, true)
}

// normalizeLimitPath 把路径规范化为 Fiber 默认路由配置（UnescapePath=false、
// CaseSensitive=false、StrictRouting=false）下的 detectionPath。逐字节对齐
// Fiber v3 的 normalizeRequestPath：unreserved 转义解码、其余合法转义保留
// 大写、非法孤立的 % 按 Fiber 规则处理；随后去除 . / .. 段、转小写，并在
// trimTrailing 时去掉全部尾斜杠（Fiber 非严格路由行为）。
func normalizeLimitPath(raw string, trimTrailing bool) string {
	if cut := strings.IndexAny(raw, "?#"); cut >= 0 {
		raw = raw[:cut]
	}
	b := []byte(raw)
	if len(b) == 0 || b[0] != '/' {
		rooted := make([]byte, 0, len(b)+1)
		rooted = append(rooted, '/')
		rooted = append(rooted, b...)
		b = rooted
	}
	b = unescapeSafeLimitPath(b)
	b = cleanLimitDotSegments(b)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	if trimTrailing {
		for len(b) > 1 && b[len(b)-1] == '/' {
			b = b[:len(b)-1]
		}
	}
	return string(b)
}

const limitUpperHex = "0123456789ABCDEF"

func limitUnhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}

func limitPathUnreserved(c byte) bool {
	if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
		return true
	}
	return c == '-' || c == '.' || c == '_' || c == '~'
}

// unescapeSafeLimitPath 是 Fiber v3 unescapeSafePath 的等价实现：仅解码
// unreserved 字符的转义，其余合法转义以大写十六进制保留，孤立 % 按 Fiber
// 的防歧义规则处理。
func unescapeSafeLimitPath(b []byte) []byte {
	i := bytes.IndexByte(b, '%')
	if i == -1 {
		return b
	}
	n := len(b)
	dst := i
	for i < n {
		if b[i] != '%' {
			b[dst] = b[i]
			dst++
			i++
			continue
		}
		if i+2 < n {
			if hi, lo := limitUnhex(b[i+1]), limitUnhex(b[i+2]); hi >= 0 && lo >= 0 {
				if v := byte(hi<<4 | lo); limitPathUnreserved(v) {
					b[dst] = v
					dst++
				} else {
					b[dst], b[dst+1], b[dst+2] = '%', limitUpperHex[hi], limitUpperHex[lo]
					dst += 3
				}
				i += 3
				continue
			}
		}
		if limitStrayPercentNeedsEscape(b, i+1) {
			return escapeLimitStrayPercent(b, dst, i)
		}
		b[dst] = '%'
		dst++
		i++
	}
	return b[:dst]
}

func escapeLimitStrayPercent(b []byte, dst, i int) []byte {
	n := len(b)
	out := make([]byte, dst, n)
	copy(out, b[:dst])
	for i < n {
		if b[i] != '%' {
			out = append(out, b[i])
			i++
			continue
		}
		if i+2 < n {
			if hi, lo := limitUnhex(b[i+1]), limitUnhex(b[i+2]); hi >= 0 && lo >= 0 {
				if v := byte(hi<<4 | lo); limitPathUnreserved(v) {
					out = append(out, v)
				} else {
					out = append(out, '%', limitUpperHex[hi], limitUpperHex[lo])
				}
				i += 3
				continue
			}
		}
		if limitStrayPercentNeedsEscape(b, i+1) {
			out = append(out, '%', '2', '5')
		} else {
			out = append(out, '%')
		}
		i++
	}
	return out
}

func limitStrayPercentNeedsEscape(b []byte, j int) bool {
	if first := nextLimitNormalizedByte(b, &j); limitUnhex(first) < 0 {
		return false
	}
	second := nextLimitNormalizedByte(b, &j)
	return limitUnhex(second) >= 0
}

func nextLimitNormalizedByte(b []byte, j *int) byte {
	i := *j
	if i >= len(b) {
		return 0
	}
	if b[i] == '%' && i+2 < len(b) {
		if hi, lo := limitUnhex(b[i+1]), limitUnhex(b[i+2]); hi >= 0 && lo >= 0 {
			if v := byte(hi<<4 | lo); limitPathUnreserved(v) {
				*j = i + 3
				return v
			}
		}
	}
	*j = i + 1
	return b[i]
}

// cleanLimitDotSegments 是 Fiber v3 cleanPathSegments 的等价实现：按
// RFC 3986 §5.2.4 去除 . / .. 段；".." 不越过根，末尾被删段保留尾斜杠，
// 保留空段（"/a//b" 与 "/a/b" 不同）。
func cleanLimitDotSegments(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	rooted := b[0] == '/'
	i := 0
	if rooted {
		i = 1
	}
	w := 0
	trailingSlash := false
	n := len(b)
	for i <= n {
		j := i
		for j < n && b[j] != '/' {
			j++
		}
		seg := b[i:j]
		last := j == n
		switch {
		case len(seg) == 1 && seg[0] == '.':
			trailingSlash = last
		case len(seg) == 2 && seg[0] == '.' && seg[1] == '.':
			if k := bytes.LastIndexByte(b[:w], '/'); k >= 0 {
				w = k
			} else {
				w = 0
			}
			trailingSlash = last
		default:
			if rooted || w > 0 {
				b[w] = '/'
				w++
			}
			w += copy(b[w:], seg)
			trailingSlash = false
		}
		i = j + 1
	}
	if trailingSlash && (w == 0 || b[w-1] != '/') {
		b[w] = '/'
		w++
	}
	return b[:w]
}

// InstallTransportLimits 在传输层按请求路径下发请求体与读写超时预算。
//
// 放在 fasthttp 的 HeaderReceived 阶段，超限请求在读取完整请求体之前就被拒绝，
// 而不是让全局大上限先缓冲；规则之外的路径沿用 1MiB 级默认限制。
func InstallTransportLimits(app *fiber.App, policy *RouteLimitPolicy) {
	if app == nil || app.Server() == nil {
		return
	}
	if policy == nil {
		policy = DefaultRouteLimitPolicy()
	}
	app.Server().HeaderReceived = func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
		resolved := policy.Resolve(string(header.Method()), requestPath(header.RequestURI()))
		return fasthttp.RequestConfig{
			MaxRequestBodySize: resolved.BodyBytes,
			ReadTimeout:        resolved.ReadTimeout,
			WriteTimeout:       resolved.WriteTimeout,
		}
	}
}

// HeaderLimits 限制单个请求的头部条数；超限返回 431 统一错误信封。
func HeaderLimits(maxCount int) fiber.Handler {
	if maxCount <= 0 {
		maxCount = DefaultMaxHeaderCount
	}
	return func(c fiber.Ctx) error {
		if c.Request().Header.Len() > maxCount {
			return NewError(http.StatusRequestHeaderFieldsTooLarge, "Request Header Fields Too Large")
		}
		return c.Next()
	}
}
