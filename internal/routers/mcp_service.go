package routers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gofiber/fiber/v3/middleware/adaptor"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/loggingring"
	mcp "github.com/fishdivinity/beehive/internal/mcp"
	"github.com/fishdivinity/beehive/internal/read"
	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/write"
)

// MCP 是 MCP 端点的运行时：持有协议/业务服务并负责 6 条路由与调度器生命周期。
type MCP struct {
	svc    *mcp.Service
	store  *store.Store
	cfg    *config.Config
	hub    *WSHub
	clock  func() time.Time
	logger *slog.Logger
}

// MCPDeps 是构造 MCP 运行时需要的进程内共享依赖。
type MCPDeps struct {
	Auth        *Auth
	Config      *config.Config
	WriteEngine *write.Engine
	Read        *read.Service
	Attachments *attach.Service
	AI          *ai.Service
	Hub         *WSHub
	Clock       func() time.Time
	Logger      *slog.Logger
	// BroadcastHook 是测试观测点：在真实 hub 广播之后调用（可选）。
	BroadcastHook func(userID string, payload map[string]any)
}

// NewMCP 构造 MCP 服务并注入全部 55 个 tool handler（不复制业务逻辑：共享 write/read/attach/ai 实例）。
func NewMCP(deps MCPDeps) (*MCP, error) {
	if deps.Auth == nil || deps.Auth.st == nil {
		return nil, errors.New("MCP 服务缺少认证/存储依赖")
	}
	if deps.Config == nil {
		deps.Config = deps.Auth.cfg
	}
	now := deps.Clock
	if now == nil {
		now = deps.Auth.now
	}
	logger := deps.Logger
	if logger == nil {
		logger = loggingring.Named(deps.Auth.logger, "mcp")
	}
	maxRequest := mcp.DefaultMaxRequestBytes
	if deps.Config != nil {
		maxRequest = mcp.MaxRequestBytesForUploadLimit(deps.Config.AttachmentMaxUploadBytes)
	}
	var broadcast func(userID string, payload map[string]any)
	if deps.Hub != nil {
		hub := deps.Hub
		broadcast = func(userID string, payload map[string]any) {
			_ = hub.BroadcastToUser(userID, payload)
			if deps.BroadcastHook != nil {
				deps.BroadcastHook(userID, payload)
			}
		}
	}
	svc, err := mcp.New(mcp.Options{
		Store:           deps.Auth.st,
		Clock:           now,
		Logger:          logger,
		Config:          deps.Config,
		WriteEngine:     deps.WriteEngine,
		ReadService:     deps.Read,
		Attachments:     deps.Attachments,
		AIService:       deps.AI,
		Broadcast:       broadcast,
		MaxRequestBytes: maxRequest,
	})
	if err != nil {
		return nil, err
	}
	if err := svc.RegisterDefaultHandlers(); err != nil {
		return nil, err
	}
	return &MCP{svc: svc, store: deps.Auth.st, cfg: deps.Config, hub: deps.Hub, clock: now, logger: logger}, nil
}

// Service 暴露底层 MCP 服务（测试/诊断）。
func (m *MCP) Service() *mcp.Service { return m.svc }

// Register 注册 6 条 MCP 路由（带/不带尾斜杠各自精确命中，不走普通 JWT auth 中间件）。
func (m *MCP) Register(r *Registrar) error {
	handler := adaptor.HTTPHandler(m.svc.Handler())
	for _, id := range []string{
		"GET /api/v1/mcp", "POST /api/v1/mcp", "DELETE /api/v1/mcp",
		"GET /api/v1/mcp/", "POST /api/v1/mcp/", "DELETE /api/v1/mcp/",
	} {
		if err := r.Handle(id, handler); err != nil {
			return err
		}
	}
	return nil
}

// StartSchedulers 启动调用日志清理（30 天/每 24h）与周期规则调度（按 MCP_RECURRING_ENABLED，30s）。
func (m *MCP) StartSchedulers(ctx context.Context) func() {
	recurring := false
	if m.cfg != nil {
		recurring = m.cfg.MCPRecurringEnabled
	}
	return mcp.StartSchedulers(ctx, mcp.SchedulerOptions{
		Clock:            m.clock,
		Store:            m.store,
		RecurringEnabled: recurring,
		RunRecurring:     m.svc.RunRecurring,
		Logger:           m.logger,
	})
}
