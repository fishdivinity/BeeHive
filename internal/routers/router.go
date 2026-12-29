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
	"github.com/fishdivinity/beehive/internal/config"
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
	if deps.RouteLimits == nil {
		deps.RouteLimits = policy
	}
	if deps.MaxHeaderCount <= 0 {
		deps.MaxHeaderCount = transport.MaxHeaderCount
	}
	app := fiber.New(fiber.Config{
		AppName:        cfg.AppName,
		ErrorHandler:   backupUploadErrorHandler(cfg.APIPrefixOrDefault()),
		BodyLimit:      policy.MaxBodyBytes(),
		ReadTimeout:    transport.ReadTimeout,
		WriteTimeout:   transport.WriteTimeout,
		IdleTimeout:    transport.IdleTimeout,
		ReadBufferSize: transport.MaxHeaderBytes,
	})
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

// transportConfigFor 把 Config 中非空的传输限额覆盖到 httpx 的环境/默认值上。
// 空字段继续回退到 HTTP_* 环境变量或内置默认值，兼容直接构造 Config 的调用方。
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
