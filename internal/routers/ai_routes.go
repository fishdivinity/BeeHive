package routers

import (
	"errors"
	"log/slog"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/store"
)

// AI 是 AI 域的路由运行时；业务核心在 internal/ai，路由层负责
// scope/请求校验/SSE 与错误信封。
type AI struct {
	auth   *Auth
	hub    *WSHub
	svc    *ai.Service
	logger *slog.Logger

	statusScope contract.ScopeExpr
	askScope    contract.ScopeExpr
	parseScope  contract.ScopeExpr
	authScope   contract.ScopeExpr
}

// AIOption 配置 AI 路由构造。
type AIOption func(*AI)

// WithAIService 注入 AI 核心服务（测试用 fake HTTP/embedding/时钟）。
func WithAIService(svc *ai.Service) AIOption {
	return func(a *AI) {
		if svc != nil {
			a.svc = svc
		}
	}
}

// WithAILogger 注入 AI 路由日志。
func WithAILogger(logger *slog.Logger) AIOption {
	return func(a *AI) {
		if logger != nil {
			a.logger = logger
		}
	}
}

// NewAIService 按进程配置构造 AI 核心服务（共享 ragdocs 与 ImageCache）。
func NewAIService(a *Auth, cfg *config.Config, rag *ragdocs.Service, cache *attach.ImageCache, logger *slog.Logger) *ai.Service {
	if a == nil {
		return nil
	}
	if cfg == nil {
		cfg = a.cfg
	}
	embedTimeout := 10 * time.Second
	baseURL := ""
	model := ""
	apiKey := ""
	verify := true
	if cfg != nil {
		if cfg.EmbeddingTimeout > 0 {
			embedTimeout = time.Duration(cfg.EmbeddingTimeout * float64(time.Second))
		}
		baseURL = cfg.EmbeddingBaseURL
		model = cfg.EmbeddingModel
		apiKey = cfg.EmbeddingAPIKey
		verify = cfg.AIHTTPVerifySSL
	}
	if logger == nil && a.logger != nil {
		logger = loggingring.Named(a.logger, "src.routers.ai")
	}
	allowlist := ""
	if cfg != nil {
		allowlist = cfg.AIPrivateNetworkAllowlist
	}
	return ai.New(ai.Options{
		Store:                     a.st,
		RAG:                       rag,
		HTTPClient:                ai.NewHTTPClient(verify, allowlist),
		EmbeddingBaseURL:          baseURL,
		EmbeddingAPIKey:           apiKey,
		EmbeddingModel:            model,
		EmbeddingTimeout:          embedTimeout,
		HTTPVerifySSL:             &verify,
		AIDomesticOnly:            cfg.AIDomesticOnly,
		AIPrivateNetworkAllowlist: allowlist,
		Clock:                     a.now,
		Logger:                    logger,
		ImageCache:                cache,
	})
}

// NewAI 构造 AI 路由；svc 为 nil 时按配置自行构造（测试通过 Options.AI 注入）。
func NewAI(a *Auth, hub *WSHub, svc *ai.Service, opts ...AIOption) (*AI, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("AI 路由缺少认证/存储依赖")
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	logger := loggingring.Named(a.logger, "src.routers.ai")
	out := &AI{auth: a, hub: hub, svc: svc, logger: logger}
	if out.svc == nil {
		out.svc = NewAIService(a, a.cfg, nil, nil, logger)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(out)
		}
	}
	var err error
	if out.statusScope, err = contract.ParseScope("any(app_write,web_read,web_write)"); err != nil {
		return nil, err
	}
	out.askScope = out.statusScope
	if out.parseScope, err = contract.ParseScope("any(app_write,web_write)"); err != nil {
		return nil, err
	}
	if out.authScope, err = contract.ParseScope("authenticated"); err != nil {
		return nil, err
	}
	return out, nil
}

// Register 注册 AI 域契约端点。
func (a *AI) Register(r *Registrar) error {
	if a.svc == nil {
		return errors.New("AI 路由缺少 AI 服务")
	}
	entries := []struct {
		id      string
		handler fiber.Handler
		expr    contract.ScopeExpr
	}{
		{"GET /api/v1/ai/docs-index/status", a.docsIndexStatus, a.statusScope},
		{"POST /api/v1/ai/discover-models", a.discoverModels, a.statusScope},
		{"POST /api/v1/ai/ask", a.ask, a.askScope},
		{"POST /api/v1/ai/parse-tx-image", a.parseTxImage, a.parseScope},
		{"POST /api/v1/ai/parse-tx-text", a.parseTxText, a.parseScope},
		{"POST /api/v1/ai/test-provider", a.testProvider, a.authScope},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, a.auth.protectedScope(entry.expr, entry.handler)); err != nil {
			return err
		}
	}
	return nil
}

func aiCurrentUser(c fiber.Ctx) (*store.User, error) {
	user, ok := CurrentUser(c)
	if !ok || user == nil {
		return nil, unauthenticatedError()
	}
	return user, nil
}
