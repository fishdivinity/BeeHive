package routers

import (
	"fmt"
	"math"
	"net/http"
	"os"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/ledger"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/read"
)

// Options 是组装应用需要的输入。
type Options struct {
	Config        *config.Config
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
}

// Build 组装应用：错误出口 → 中间件链 → 已实现端点 → 启动自检 → 前端回退路由。
//
// 返回的 Registrar 保留给调用方查未实现清单，用于启动横幅与诊断。
func Build(opts Options) (*fiber.App, *Registrar, error) {
	cfg := opts.Config
	staticDir := cfg.WebStaticDir
	if staticDir != "" {
		if _, err := os.Stat(staticDir); err != nil {
			staticDir = ""
		}
	}
	app := fiber.New(fiber.Config{
		AppName:      cfg.AppName,
		ErrorHandler: httpx.ErrorHandler,
		BodyLimit:    bodyLimit(cfg),
	})
	httpx.Install(app, opts.Deps)

	registrar, err := NewRegistrar(app, cfg.APIPrefixOrDefault(), staticDir != "")
	if err != nil {
		return nil, nil, err
	}
	registrar.MustHandle("GET /healthz", opts.Probes.Healthz)
	registrar.MustHandle("GET /ready", opts.Probes.ReadyHandler)
	registrar.MustHandle("GET /metrics", opts.Probes.MetricsText)
	registrar.MustHandle("GET /api/v1/version", opts.Probes.VersionHandler)
	registrar.MustHandle("GET /api/v1/web-config", opts.Probes.WebConfig)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource", opts.Probes.OAuthProtectedResource)
	registrar.MustHandle("GET /.well-known/oauth-protected-resource/{path:path}", opts.Probes.OAuthProtectedResource)

	if opts.Auth == nil {
		return nil, nil, fmt.Errorf("认证服务未注入：无法注册认证端点")
	}
	if err := opts.Auth.Register(registrar); err != nil {
		return nil, nil, err
	}
	hub := opts.WSHub
	if hub == nil {
		hub = NewWSHub(opts.Deps.Metrics)
	}
	ragSvc := opts.RAG
	if ragSvc == nil {
		ragLogger := loggingring.Named(opts.Deps.Logger, loggingring.NameDocsRefresh)
		ragSvc, err = ragdocs.FromConfig(cfg, opts.Auth.now, ragLogger)
		if err != nil {
			return nil, nil, err
		}
	}
	imageCache := opts.ImageCache
	if imageCache == nil && opts.Write != nil {
		imageCache = opts.Write.ImageCache()
	}
	if imageCache == nil {
		attachmentDir := ""
		if cfg != nil {
			attachmentDir = cfg.AttachmentStorageDir
		}
		imageCache = attach.NewImageCache(opts.Auth.st, attachmentDir, opts.Auth.now, attach.DefaultImageCacheTTL)
	}
	syncSvc := opts.Sync
	if syncSvc == nil {
		syncSvc, err = NewSync(opts.Auth, hub, WithSyncMetrics(opts.Deps.Metrics))
		if err != nil {
			return nil, nil, err
		}
	}
	if err := syncSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	readSvc := opts.Read
	if readSvc == nil {
		readSvc = read.New(opts.Auth.st)
	}
	var readOpts []func(*ReadOptions)
	if cfg.ExchangeRateProxyEnabled && opts.ExchangeRates != nil {
		readOpts = append(readOpts, WithExchangeRatesProvider(opts.ExchangeRates))
	}
	readRouter, err := NewRead(opts.Auth, readSvc, readOpts...)
	if err != nil {
		return nil, nil, err
	}
	if err := readRouter.Register(registrar); err != nil {
		return nil, nil, err
	}
	writeSvc := opts.Write
	if writeSvc == nil {
		writeSvc, err = NewWrite(opts.Auth, hub, WithWriteImageCache(imageCache), WithWriteMetrics(opts.Deps.Metrics))
		if err != nil {
			return nil, nil, err
		}
	}
	if err := writeSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	sharedSvc, err := newSharedWith(opts.Auth, hub, ledger.Options{Metrics: opts.Deps.Metrics})
	if err != nil {
		return nil, nil, err
	}
	if err := sharedSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	attachmentsSvc := opts.Attachments
	if attachmentsSvc == nil {
		attachmentsSvc, err = NewAttachments(opts.Auth, hub, cfg)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := attachmentsSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	profileSvc := opts.Profile
	if profileSvc == nil {
		profileSvc, err = NewProfile(opts.Auth, hub, cfg)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := profileSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	notificationsRouter, err := NewNotifications(opts.Auth, opts.Deps.Logger)
	if err != nil {
		return nil, nil, err
	}
	if err := notificationsRouter.Register(registrar); err != nil {
		return nil, nil, err
	}
	aiSvc := opts.AI
	aiLogger := loggingring.Named(opts.Deps.Logger, "src.routers.ai")
	if aiSvc == nil {
		aiSvc = NewAIService(opts.Auth, cfg, ragSvc, imageCache, aiLogger)
	}
	aiRouter, err := NewAI(opts.Auth, hub, aiSvc, WithAILogger(aiLogger))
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
		importSvc, err = NewImport(opts.Auth, hub, writeSvc.engine, importOpts...)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := importSvc.Register(registrar); err != nil {
		return nil, nil, err
	}
	adminSvc := opts.Admin
	if adminSvc == nil {
		adminSvc, err = NewAdmin(opts.Auth, hub, WithAdminRAG(ragSvc))
		if err != nil {
			return nil, nil, err
		}
	}
	// 无论 Admin 是 Build 新建还是调用方注入（main.go），都接上缓存失效回调。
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
			Auth:        opts.Auth,
			Config:      cfg,
			WriteEngine: writeSvc.engine,
			Read:        readSvc,
			Attachments: attachmentsSvc.svc,
			AI:          aiSvc,
			Hub:         hub,
			Clock:       opts.Auth.now,
			Logger:      loggingring.Named(opts.Deps.Logger, "mcp"),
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
	return app, registrar, nil
}

// bodyLimit 取上传上限里的最大值再留一点余量。
//
// 框架层的太小会在业务校验之前先返回 413，客户端拿到的错误码与预期不符；
// 各端点自己的上限（头像 1 MiB、图片 5 MiB）仍由端点自己校验。
func bodyLimit(cfg *config.Config) int {
	limit := max(cfg.BackupMaxUploadBytes, cfg.AttachmentMaxUploadBytes)
	if limit <= 0 {
		limit = 64 << 20
	}
	// /api/v1/mcp 的 upload_attachment 走 base64（膨胀 4/3），框架层上限必须覆盖解码前的体积，
	// 否则合法附件会在进入 tool 之前被 Fiber 以 413 拒绝。
	if cfg != nil && cfg.AttachmentMaxUploadBytes > 0 {
		if mcpLimit := ((cfg.AttachmentMaxUploadBytes+2)/3)*4 + 1<<20; mcpLimit > limit {
			limit = mcpLimit
		}
	}
	limit += 1 << 20
	if limit > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(limit)
}
