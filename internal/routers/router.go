package routers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/ledger"
	"github.com/fishdivinity/beehive/internal/loggingring"
	mcp "github.com/fishdivinity/beehive/internal/mcp"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
)

// Options 是组装应用需要的输入。
type Options struct {
	Config        *config.Config
	Store         *store.Store
	Deps          httpx.Deps
	Probes        Probes
	Auth          *Auth
	Sync          *Sync
	Read          *read.Service
	Write         *Write
	WSHub         *WSHub
	ExchangeRates ExchangeRatesProvider
	Attachments   *Attachments
	Profile       *Profile
	Admin         *Admin
	RAG           *ragdocs.Service
	AI            *ai.Service
	ImageCache    *attach.ImageCache
	Import        *Import
	ImportCache   *importdata.TokenCache
	MCP           *MCP
	OnMCP         func(*MCP)
	OnRuntime     func(Runtime)
}

// Runtime 是 Build 组装出的可运行部件集合。调用方通过 OnRuntime 取得它们，
// 以便在 Build 成功后启动或停止后台任务；测试可继续按需注入单个部件。
type Runtime struct {
	Auth       *Auth
	Hub        *WSHub
	Read       *read.Service
	Write      *Write
	RAG        *ragdocs.Service
	Admin      *Admin
	MCP        *MCP
	ImageCache *attach.ImageCache
	GCLoop     *attach.GCLoop
}

// Build 是唯一的应用装配入口：未注入的依赖从 cfg 与存储按生产实现构造。
// Options 中已注入的 Auth/Read/Write/Admin/RAG 等服务仍优先使用，便于测试只替
// 换单个部件；main 只需提供 Config/Store/Probes/Deps 并消费 OnRuntime 回调。
//
// 返回的 Registrar 保留给调用方查未实现清单，用于启动横幅与诊断。
func Build(opts Options) (*fiber.App, *Registrar, error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, nil, fmt.Errorf("配置未注入")
	}
	staticDir := cfg.WebStaticDir
	if staticDir != "" {
		if _, err := os.Stat(staticDir); err != nil {
			staticDir = ""
		}
	}
	transport := transportConfigFor(cfg)
	policy := routeLimitPolicy(cfg, transport)
	deps := opts.Deps
	prefix := normalizedGuardPrefix(cfg.APIPrefixOrDefault())
	// 全局字节预算已阻止两路 64MiB MCP/60MiB 快照叠加；不再固定 per-path=1，
	// 避免单个头部连接独占同一路由的全部许可。App 上传路由与 /sync/push 默认
	// 允许同一主体最多 4 路（对齐 App 4 路并发附件上传），MCP 与备份上传收紧为 1。
	admission := httpx.NewLargeRequestAdmissionWithOptions(httpx.LargeRequestAdmissionOptions{
		MaxInFlight:         httpx.DefaultLargeRequestConcurrency,
		MaxBytes:            max(httpx.DefaultLargeRequestBudgetBytes, int64(policy.MaxBodyBytes())),
		DefaultSubjectLimit: httpx.DefaultLargeRequestPerSubject,
		SubjectLimitsByPath: map[string]int{
			prefix + "/mcp":                           1,
			prefix + "/admin/backups/upload-db":       1,
			prefix + "/admin/backups/upload-snapshot": 1,
		},
	})
	deps.Admission = admission
	if deps.RouteLimits == nil {
		deps.RouteLimits = policy
	}
	if deps.MaxHeaderCount <= 0 {
		deps.MaxHeaderCount = transport.MaxHeaderCount
	}
	app := fiber.New(fiberConfig(cfg, policy, transport))
	httpx.Install(app, deps)

	authSvc := opts.Auth
	if authSvc == nil {
		if opts.Store == nil {
			return nil, nil, fmt.Errorf("认证服务未注入且缺少存储：Options.Auth 或 Options.Store 至少提供一个")
		}
		var authErr error
		authSvc, authErr = NewAuth(cfg, opts.Store, AuthOptions{
			Logger:        loggingring.Named(deps.Logger, loggingring.NameAuth),
			VersionPolicy: opts.Probes.VersionPolicy,
		})
		if authErr != nil {
			return nil, nil, fmt.Errorf("构造认证服务：%w", authErr)
		}
	}
	st := opts.Store
	if st == nil {
		st = authSvc.st
	}
	probes := opts.Probes
	if probes.Config == nil {
		probes.Config = cfg
	}
	if probes.Metrics == nil {
		probes.Metrics = deps.Metrics
	}
	if probes.Logger == nil {
		probes.Logger = deps.Logger
	}
	if probes.Ready == nil && st != nil {
		probes.Ready = st.Ping
	}
	if probes.VersionPolicy == (VersionPolicy{}) {
		probes.VersionPolicy = LoadVersionPolicy()
	}
	app.Use(authPreParseRateLimit(authSvc, cfg.APIPrefixOrDefault()))

	registrar, err := NewRegistrar(app, cfg.APIPrefixOrDefault(), staticDir != "")
	if err != nil {
		return nil, nil, err
	}
	registrar.MustHandle("GET /healthz", probes.Healthz)
	registrar.MustHandle("GET /ready", probes.ReadyHandler)
	registrar.MustHandle("GET /metrics", probes.MetricsText)
	registrar.MustHandle("GET /api/v1/version", probes.VersionHandler)
	registrar.MustHandle("GET /api/v1/web-config", probes.WebConfig)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource", probes.OAuthProtectedResource)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource/{path:path}", probes.OAuthProtectedResource)

	if err := authSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	hub := opts.WSHub
	if hub == nil {
		hub = NewWSHubForConfig(deps.Metrics, cfg)
	}
	rateProxy := rates.NewProxy(st,
		rates.WithProxyTTL(time.Duration(cfg.ExchangeRateCacheTTLHours)*time.Hour),
		rates.WithProxyUpstream(cfg.ExchangeRateUpstream))
	exchangeRates := opts.ExchangeRates
	if exchangeRates == nil {
		exchangeRates = func(ctx context.Context, base string) (any, error) {
			return rateProxy.GetExchangeRates(ctx, base)
		}
	}
	gcLoop := attach.NewGCLoop(st,
		attach.WithGCLoopLogger(loggingring.Named(deps.Logger, loggingring.NameAttachments)),
		attach.WithGCLoopStorageRoot(attach.ResolveStorageRoot(cfg.AttachmentStorageDir)))

	ragSvc := opts.RAG
	if ragSvc == nil {
		ragLogger := loggingring.Named(deps.Logger, loggingring.NameDocsRefresh)
		ragSvc, err = ragdocs.FromConfig(cfg, authSvc.now, ragLogger)
		if err != nil {
			return nil, nil, err
		}
	}
	imageCache := opts.ImageCache
	if imageCache == nil && opts.Write != nil {
		imageCache = opts.Write.ImageCache()
	}
	if imageCache == nil {
		imageCache = attach.NewImageCache(st, cfg.AttachmentStorageDir, authSvc.now, attach.DefaultImageCacheTTL)
	}
	syncSvc := opts.Sync
	if syncSvc == nil {
		syncSvc, err = NewSync(authSvc, hub, WithSyncMetrics(deps.Metrics))
		if err != nil {
			return nil, nil, err
		}
	}
	if err := syncSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	readSvc := opts.Read
	if readSvc == nil {
		readSvc = read.New(st, read.WithAPIPrefix(cfg.APIPrefixOrDefault()))
	}
	var readOpts []func(*ReadOptions)
	if cfg.ExchangeRateProxyEnabled {
		readOpts = append(readOpts, WithExchangeRatesProvider(exchangeRates))
	}
	readRouter, err := NewRead(authSvc, readSvc, readOpts...)
	if err != nil {
		return nil, nil, err
	}
	if err := readRouter.Register(registrar); err != nil {
		return nil, nil, err
	}
	writeSvc := opts.Write
	if writeSvc == nil {
		writeSvc, err = NewWrite(authSvc, hub,
			WithWriteImageCache(imageCache),
			WithWriteMetrics(deps.Metrics),
			WithWriteRateLookup(rateProxy))
		if err != nil {
			return nil, nil, err
		}
	}
	if err := writeSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	sharedSvc, err := newSharedWith(authSvc, hub, ledger.Options{Metrics: deps.Metrics})
	if err != nil {
		return nil, nil, err
	}
	if syncSvc != nil && syncSvc.engine != nil {
		sharedSvc.AddLedgerOwnershipTransferredHook(func(ledgerID string) {
			syncSvc.engine.InvalidateLedgerSnapshot(ledgerID)
		})
	}
	if err := sharedSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	attachmentsSvc := opts.Attachments
	if attachmentsSvc == nil {
		attachmentsSvc, err = NewAttachments(authSvc, hub, cfg)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := attachmentsSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	profileSvc := opts.Profile
	if profileSvc == nil {
		profileSvc, err = NewProfile(authSvc, hub, cfg)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := profileSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	notificationsRouter, err := NewNotifications(authSvc, deps.Logger)
	if err != nil {
		return nil, nil, err
	}
	if err := notificationsRouter.Register(registrar); err != nil {
		return nil, nil, err
	}
	aiSvc := opts.AI
	aiLogger := loggingring.Named(deps.Logger, "src.routers.ai")
	if aiSvc == nil {
		aiSvc = NewAIService(authSvc, cfg, ragSvc, imageCache, aiLogger)
	}
	aiRouter, err := NewAI(authSvc, hub, aiSvc, WithAILogger(aiLogger))
	if err != nil {
		return nil, nil, err
	}
	if err := aiRouter.Register(registrar); err != nil {
		return nil, nil, err
	}
	importSvc := opts.Import
	if importSvc == nil {
		importOpts := []ImportOption{}
		if opts.ImportCache != nil {
			importOpts = append(importOpts, WithImportTokenCache(opts.ImportCache))
		}
		importSvc, err = NewImport(authSvc, hub, writeSvc.engine, importOpts...)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := importSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	adminSvc := opts.Admin
	if adminSvc == nil {
		adminSvc, err = NewAdmin(authSvc, hub, WithAdminRAG(ragSvc))
		if err != nil {
			return nil, nil, err
		}
	}
	// 无论 Admin 是 Build 新建还是调用方注入，都接上缓存失效回调。
	if syncSvc != nil && syncSvc.engine != nil {
		adminSvc.AddLedgerRestoredHook(func(ledgerID string) {
			syncSvc.engine.InvalidateLedgerSnapshots(ledgerID)
		})
	}
	if err := adminSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	mcpSvc := opts.MCP
	if mcpSvc == nil {
		mcpSvc, err = NewMCP(MCPDeps{
			Auth:        authSvc,
			Config:      cfg,
			WriteEngine: writeSvc.engine,
			Read:        readSvc,
			Attachments: attachmentsSvc.svc,
			AI:          aiSvc,
			Hub:         hub,
			Clock:       authSvc.now,
			Logger:      loggingring.Named(deps.Logger, "mcp"),
		})
		if err != nil {
			return nil, nil, err
		}
	}
	if err := mcpSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	if opts.OnMCP != nil {
		opts.OnMCP(mcpSvc)
	}
	httpx.InstallPreReadGuard(app, policy, admission, newPreReadAuthorizer(authSvc, mcpSvc, prefix),
		func(_, path string) httpx.PreReadErrorStyle {
			if path == prefix+"/mcp" {
				return httpx.PreReadErrorMCP
			}
			return httpx.PreReadErrorAPI
		})

	if staticDir != "" {
		handler, err := newSPAHandler(staticDir)
		if err != nil {
			return nil, nil, err
		}
		if err := registrar.RegisterSPA(handler); err != nil {
			return nil, nil, err
		}
	}
	if err := registrar.Finish(); err != nil {
		return nil, nil, err
	}
	// 默认 404 放在最后：未匹配的请求也要拿到与其它响应一致的信封。
	if err := registrar.RegisterNotFound(func(c fiber.Ctx) error {
		return httpx.NewError(http.StatusNotFound, "Not Found")
	}); err != nil {
		return nil, nil, err
	}
	if opts.OnRuntime != nil {
		opts.OnRuntime(Runtime{
			Auth:       authSvc,
			Hub:        hub,
			Read:       readSvc,
			Write:      writeSvc,
			RAG:        ragSvc,
			Admin:      adminSvc,
			MCP:        mcpSvc,
			ImageCache: imageCache,
			GCLoop:     gcLoop,
		})
	}
	return app, registrar, nil
}

// fiberConfig 组装 Fiber 应用配置。只信任本机回环代理的 X-Forwarded-For：
// 同机反向代理的 TCP 对端是回环地址，私网直连或其它对端不能伪造客户端来源。
// 必须开启 IP 校验，否则 Fiber 即使确认代理可信也会把整条 XFF 原样当作客户端 IP。
func fiberConfig(cfg *config.Config, policy *httpx.RouteLimitPolicy, transport httpx.TransportConfig) fiber.Config {
	return fiber.Config{
		AppName:        cfg.AppName,
		ErrorHandler:   backupUploadErrorHandler(cfg.APIPrefixOrDefault()),
		BodyLimit:      policy.MaxBodyBytes(),
		ReadTimeout:    transport.ReadTimeout,
		WriteTimeout:   transport.WriteTimeout,
		IdleTimeout:    transport.IdleTimeout,
		ReadBufferSize: transport.MaxHeaderBytes,
		TrustProxy:     true,
		ProxyHeader:    fiber.HeaderXForwardedFor,
		TrustProxyConfig: fiber.TrustProxyConfig{
			Loopback: true,
		},
		EnableIPValidation: true,
	}
}

// transportConfigFor 把 Config 中非空的传输限额覆盖到 httpx 的环境/默认值上。
// 空字段继续回退到 HTTP_* 环境变量或内置默认值。
func transportConfigFor(cfg *config.Config) httpx.TransportConfig {
	transport := httpx.TransportConfigFromEnv()
	if cfg == nil {
		return transport
	}
	overrides := cfg.TransportOverrides()
	if overrides.ReadTimeout > 0 {
		transport.ReadTimeout = overrides.ReadTimeout
	}
	if overrides.WriteTimeout > 0 {
		transport.WriteTimeout = overrides.WriteTimeout
	}
	if overrides.IdleTimeout > 0 {
		transport.IdleTimeout = overrides.IdleTimeout
	}
	if overrides.UploadReadTimeout > 0 {
		transport.UploadReadTimeout = overrides.UploadReadTimeout
	}
	if overrides.StreamWriteTimeout > 0 {
		transport.StreamWriteTimeout = overrides.StreamWriteTimeout
	}
	if overrides.MaxHeaderBytes > 0 {
		transport.MaxHeaderBytes = intLimitFromConfig(overrides.MaxHeaderBytes)
	}
	if overrides.MaxHeaderCount > 0 {
		transport.MaxHeaderCount = intLimitFromConfig(overrides.MaxHeaderCount)
	}
	if overrides.DefaultBodyLimit > 0 {
		transport.DefaultBodyLimit = intLimitFromConfig(overrides.DefaultBodyLimit)
	}
	if overrides.AuthBodyLimit > 0 {
		transport.AuthBodyLimit = intLimitFromConfig(overrides.AuthBodyLimit)
	}
	return transport
}

// intLimitFromConfig 把已校验为非负的 int64 限额收窄为 int；超出平台范围时饱和。
func intLimitFromConfig(value int64) int {
	if value <= 0 {
		return 0
	}
	if value > int64(math.MaxInt) {
		return math.MaxInt
	}
	return int(value)
}

// routeLimitPolicy 按配置构造默认 1MiB、上传/流式路由单独放宽的限额策略。
func routeLimitPolicy(cfg *config.Config, transport httpx.TransportConfig) *httpx.RouteLimitPolicy {
	uploads := httpx.DefaultUploadLimits()
	prefix := "/api/v1"
	if cfg != nil {
		prefix = cfg.APIPrefixOrDefault()
		if cfg.AttachmentMaxUploadBytes > 0 {
			uploads.AttachmentBytes = cfg.AttachmentMaxUploadBytes
		}
		if cfg.BackupMaxUploadBytes > 0 {
			uploads.BackupBytes = cfg.BackupMaxUploadBytes
		}
		uploads.MCPRequestBytes = mcp.MaxRequestBytesForUploadLimit(cfg.AttachmentMaxUploadBytes)
	}
	policy := httpx.BuildRouteLimitPolicy(prefix, transport, uploads)
	// 备份上传按 BackupMaxUploadBytes + 固定包装余量独立计算，不继承附件/MCP 限额。
	backupMax := int64(0)
	if cfg != nil {
		backupMax = cfg.BackupMaxUploadBytes
	}
	backupBodyBytes := intLimitFromConfig(admin.BackupUploadBodyBudget(backupMax))
	policy.Add(httpx.LimitRule{
		Method: http.MethodPost, Path: prefix + "/admin/backups/upload-db",
		BodyBytes: backupBodyBytes, ReadTimeout: transport.UploadReadTimeout,
	})
	policy.Add(httpx.LimitRule{
		Method: http.MethodPost, Path: prefix + "/admin/backups/upload-snapshot",
		BodyBytes: backupBodyBytes, ReadTimeout: transport.UploadReadTimeout,
	})
	return policy
}

// bodyLimit 返回框架层的最大兜底上限；逐请求限制由路由策略在读取前下发。
func bodyLimit(cfg *config.Config) int {
	return routeLimitPolicy(cfg, transportConfigFor(cfg)).MaxBodyBytes()
}

// backupUploadErrorHandler 让备份上传路由在框架层提前拒绝超大 body 时，
// 仍返回与业务层一致的 413 文案，而不是通用框架错误文本。
func backupUploadErrorHandler(prefix string) func(fiber.Ctx, error) error {
	uploadDB := prefix + "/admin/backups/upload-db"
	uploadSnapshot := prefix + "/admin/backups/upload-snapshot"
	return func(c fiber.Ctx, err error) error {
		if handled, writeErr := httpx.WritePreReadDenied(c); handled {
			return writeErr
		}
		if _, isAPI := errors.AsType[*httpx.APIError](err); !isAPI && c != nil &&
			httpx.ErrorStatus(err) == http.StatusRequestEntityTooLarge {
			path := strings.TrimSuffix(c.Path(), "/")
			if path == uploadDB || path == uploadSnapshot {
				return httpx.WriteError(c, httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large"))
			}
		}
		return httpx.ErrorHandler(c, err)
	}
}

// authPreParseRateLimit 在 JSON 解析前限制公开认证端点：refresh 与 2FA 校验。
// login/register 在各自 handler 进入解析前限流，共用同一限流器语义。
func authPreParseRateLimit(a *Auth, prefix string) fiber.Handler {
	refreshPath := prefix + "/auth/refresh"
	verifyPath := prefix + "/auth/2fa/verify"
	return func(c fiber.Ctx) error {
		if a == nil || c.Method() != http.MethodPost {
			return c.Next()
		}
		switch strings.TrimSuffix(c.Path(), "/") {
		case refreshPath:
			if !a.skipAuthRateLimit() && !a.authLimiter.Allow("refresh:"+clientIP(c), a.rateMax(), a.rateWindow()) {
				return httpx.NewError(http.StatusTooManyRequests, "Too many requests")
			}
		case verifyPath:
			ip := clientIP(c)
			key := "2fa_verify_pre:" + ip
			if !a.verifyLimiter.AllowScoped(key, key+":", 1, a.rateMax(), verifyRateWindow) {
				return httpx.NewError(http.StatusTooManyRequests, "Too many 2FA verification attempts, please re-login.")
			}
		}
		return c.Next()
	}
}

// newPreReadAuthorizer 复用正式鉴权规则做传输层读体前的保守校验：JWT 校验路由
// 契约 scope，MCP 走 PAT 校验；版本门禁/设备活跃等次要语义仍由路由处理器执行，
// 避免在读 body 前产生额外的设备写入副作用。
func newPreReadAuthorizer(authSvc *Auth, mcpSvc *MCP, prefix string) httpx.PreReadAuthorizer {
	prefix = normalizedGuardPrefix(prefix)
	mcpPath := httpx.NormalizeRoutePath(prefix + "/mcp")
	rules := map[string]contract.ScopeExpr{}
	for _, ep := range contract.Endpoints {
		if ep.Method == "" || ep.Path == "" || ep.Scope == "" || ep.Scope == "public" || ep.Scope == "pat" {
			continue
		}
		path := ep.Path
		if strings.HasPrefix(path, "/api/v1") {
			path = prefix + strings.TrimPrefix(path, "/api/v1")
		}
		path = httpx.NormalizeRoutePath(path)
		if strings.ContainsAny(path, "{}") {
			continue
		}
		expr, err := contract.ParseScope(ep.Scope)
		if err != nil {
			continue
		}
		rules[strings.ToUpper(ep.Method)+" "+path] = expr
	}
	rejectAPI := func(apiErr *httpx.APIError) *httpx.PreReadRejection {
		if apiErr == nil {
			return nil
		}
		return &httpx.PreReadRejection{
			Status:  apiErr.Status,
			Message: apiErr.Message,
			Style:   httpx.PreReadErrorAPI,
		}
	}
	return func(ctx context.Context, method, path, authorization string) (string, *httpx.PreReadRejection) {
		method = strings.ToUpper(method)
		if path == mcpPath {
			if mcpSvc == nil || mcpSvc.svc == nil {
				return "", &httpx.PreReadRejection{
					Status: http.StatusInternalServerError, Message: "Internal server error", Style: httpx.PreReadErrorMCP,
				}
			}
			subject, ok, status, message := mcpSvc.svc.PreReadAuthorize(ctx, authorization)
			if ok {
				return subject, nil
			}
			if status < 400 {
				status = http.StatusUnauthorized
			}
			if message == "" {
				message = http.StatusText(status)
			}
			return "", &httpx.PreReadRejection{Status: status, Message: message, Style: httpx.PreReadErrorMCP}
		}
		if authSvc == nil {
			return "", nil
		}
		authCtx, apiErr := authSvc.preReadJWT(ctx, authorization)
		if apiErr != nil {
			return "", rejectAPI(apiErr)
		}
		if expr, ok := rules[method+" "+path]; ok {
			if apiErr := preReadScopeError(expr, authCtx); apiErr != nil {
				return "", rejectAPI(apiErr)
			}
		}
		if authCtx.User == nil {
			return "", &httpx.PreReadRejection{
				Status: http.StatusUnauthorized, Message: "Not authenticated", Style: httpx.PreReadErrorAPI,
			}
		}
		return "user:" + authCtx.User.ID, nil
	}
}

func normalizedGuardPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		trimmed = "/api/v1"
	} else if trimmed != "/" {
		trimmed = strings.TrimSuffix(trimmed, "/")
	}
	return httpx.NormalizeRoutePath(trimmed)
}

// preReadJWT 校验 Bearer access token 与用户状态；与 Auth.Authenticate 的认证部分
// 保持一致，但不写设备活跃时间、不做发版门禁（由实际处理器按原语义处理）。
func (a *Auth) preReadJWT(ctx context.Context, authorizationHeader string) (AuthContext, *httpx.APIError) {
	token, err := auth.ParseBearer(authorizationHeader)
	if err != nil {
		if errors.Is(err, auth.ErrMissingBearer) {
			return AuthContext{}, unauthenticatedError()
		}
		return AuthContext{}, invalidTokenError()
	}
	if auth.ClassifyToken(token) == auth.TokenKindPAT {
		return AuthContext{}, forbidPATError()
	}
	claims, err := a.tokens.ParseAccessToken(token)
	if err != nil {
		return AuthContext{}, invalidTokenError()
	}
	user, err := a.st.UserByID(ctx, claims.Subject)
	if err != nil {
		mapped := a.appErrOrInternal(err)
		if apiErr, ok := errors.AsType[*httpx.APIError](mapped); ok && apiErr != nil {
			return AuthContext{}, apiErr
		}
		return AuthContext{}, httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
	if user == nil {
		return AuthContext{}, httpx.NewError(http.StatusUnauthorized, "User not found")
	}
	if !user.IsEnabled {
		return AuthContext{}, httpx.NewError(http.StatusForbidden, "User disabled")
	}
	return AuthContext{
		User:       user,
		Scopes:     append([]string(nil), claims.Scopes...),
		ScopeSet:   claims.ScopeSet(),
		Kind:       auth.TokenKindJWT,
		ClientType: claims.ClientType,
		JWTID:      claims.JTI,
	}, nil
}

func preReadScopeError(expr contract.ScopeExpr, authCtx AuthContext) *httpx.APIError {
	scopes := make(map[string]bool, len(authCtx.Scopes))
	for _, scope := range authCtx.Scopes {
		scopes[scope] = true
	}
	isAdmin := authCtx.User != nil && authCtx.User.IsAdmin
	if expr.Allows(scopes, isAdmin) {
		return nil
	}
	// 与 Auth.protectedScope 的拒绝优先级一致：先判普通 scope，再判缺 admin 原子。
	needsAdmin := false
	nonAdmin := make([]contract.ScopeAtom, 0, len(expr.Atoms))
	for _, atom := range expr.Atoms {
		if atom == contract.ScopeAdmin {
			needsAdmin = true
			continue
		}
		nonAdmin = append(nonAdmin, atom)
	}
	scopesSatisfied := false
	switch expr.Kind {
	case contract.ScopeAllOf:
		scopesSatisfied = true
		for _, atom := range nonAdmin {
			if !scopes[string(atom)] {
				scopesSatisfied = false
				break
			}
		}
	case contract.ScopeAnyOf:
		for _, atom := range nonAdmin {
			if scopes[string(atom)] {
				scopesSatisfied = true
				break
			}
		}
	case contract.ScopeIdentity:
		scopesSatisfied = true
	default:
		scopesSatisfied = true
	}
	if needsAdmin && scopesSatisfied && !isAdmin {
		return httpx.NewError(http.StatusForbidden, "Admin required")
	}
	return httpx.NewError(http.StatusForbidden, "Insufficient scope")
}
