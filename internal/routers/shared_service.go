package routers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/ledger"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/read/aggregate"
	"github.com/fishdivinity/beehive/internal/store"
)

// Shared 是共享账本端点的运行时：持有共享业务服务、时钟、WS hub 与日志。
type Shared struct {
	auth           *Auth
	st             *store.Store
	svc            *ledger.Service
	hub            *WSHub
	logger         *slog.Logger
	ownershipHooks []func(ledgerID string)
}

// NewShared 构造共享账本服务。
func NewShared(a *Auth, hub *WSHub) (*Shared, error) {
	return newSharedWith(a, hub, ledger.Options{})
}

// AddLedgerOwnershipTransferredHook 追加所有权转移事务成功提交后的回调，
// 用于使 /sync/full 快照缓存失效；失败回滚不调用。
func (s *Shared) AddLedgerOwnershipTransferredHook(fn func(ledgerID string)) {
	if s == nil || fn == nil {
		return
	}
	s.ownershipHooks = append(s.ownershipHooks, fn)
}

// newSharedWith 允许测试注入邀请码生成器等选项（NewShared 用默认值）。
func newSharedWith(a *Auth, hub *WSHub, opts ledger.Options) (*Shared, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("共享账本服务缺少认证/存储依赖")
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	if opts.Metrics == nil && hub != nil {
		opts.Metrics = hub.metrics
	}
	logger := loggingring.Named(a.logger, loggingring.NameShared)
	if opts.Now == nil {
		opts.Now = a.now
	}
	if opts.ShareOrigin == "" && a.cfg != nil {
		opts.ShareOrigin = a.cfg.InviteShareOrigin
	}
	if opts.APIPrefix == "" && a.cfg != nil {
		opts.APIPrefix = a.cfg.APIPrefixOrDefault()
	}
	if a.cfg != nil {
		opts.InviteRateLimit = ledger.InviteRateLimitConfig{
			WindowSeconds:          a.cfg.InviteRateLimitWindowSeconds,
			UserMaxRequests:        a.cfg.InviteRateLimitMaxRequests,
			IPMaxRequests:          a.cfg.InviteIPRateLimitMaxRequests,
			LockoutWindowSeconds:   a.cfg.InviteLockoutWindowSeconds,
			UserMaxFailures:        a.cfg.InviteLockoutMaxFailures,
			IPMaxFailures:          a.cfg.InviteIPLockoutMaxFailures,
			LockoutDurationSeconds: a.cfg.InviteLockoutDurationSeconds,
		}
	}
	return &Shared{
		auth:   a,
		st:     a.st,
		svc:    ledger.New(a.st, opts),
		hub:    hub,
		logger: logger,
	}, nil
}

// Register 注册共享账本的 11 条契约端点。
// scope 守卫直接取契约端点表里的 scope 字符串并解析，保证与文档逐字一致。
func (s *Shared) Register(r *Registrar) error {
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"POST /api/v1/ledgers/{ledger_external_id}/invites", s.createInvite},
		{"GET /api/v1/ledgers/{ledger_external_id}/invites", s.listInvites},
		{"DELETE /api/v1/ledgers/{ledger_external_id}/invites/{code}", s.revokeInvite},
		{"POST /api/v1/invites/{code}/preview", s.previewInvite},
		{"POST /api/v1/invites/{code}/accept", s.acceptInvite},
		{"GET /api/v1/ledgers/{ledger_external_id}/members", s.listMembers},
		{"PATCH /api/v1/ledgers/{ledger_external_id}/members/{user_id}", s.updateMemberRole},
		{"DELETE /api/v1/ledgers/{ledger_external_id}/members/{user_id}", s.removeMember},
		{"POST /api/v1/ledgers/{ledger_external_id}/transfer", s.transferOwnership},
		{"GET /api/v1/ledgers/{ledger_external_id}/shared-resources", s.sharedResources},
		{"GET /api/v1/ledgers/{ledger_external_id}/member-stats", s.memberStats},
	}
	byID := contract.EndpointByID()
	for _, entry := range entries {
		ep, ok := byID[entry.id]
		if !ok {
			return fmt.Errorf("共享账本端点 %s 不在契约端点表里", entry.id)
		}
		expr, err := contract.ParseScope(ep.Scope)
		if err != nil {
			return fmt.Errorf("端点 %s 的 scope 无法解析：%w", entry.id, err)
		}
		if err := r.Handle(entry.id, s.auth.protectedScope(expr, entry.handler)); err != nil {
			return fmt.Errorf("注册 %s：%w", entry.id, err)
		}
	}
	return nil
}

// sharedError 把共享业务错误映射回 HTTP 信封；未知错误折叠成 500 并记日志。
func (s *Shared) sharedError(err error) error {
	if err == nil {
		return nil
	}
	if lerr, ok := errors.AsType[*ledger.Error](err); ok {
		apiErr := httpx.NewError(lerr.Status, lerr.Message)
		for name, value := range lerr.Headers {
			apiErr = apiErr.WithHeader(name, value)
		}
		return apiErr
	}
	switch {
	case errors.Is(err, aggregate.ErrInvalidAnalyticsPeriod):
		return httpx.NewError(http.StatusBadRequest, "Invalid analytics period")
	case errors.Is(err, aggregate.ErrInvalidAnalyticsScope):
		return sharedQueryValidationError("scope", "Input should be 'month', 'year' or 'all'")
	case errors.Is(err, ledger.ErrInvalidTZOffset):
		return sharedQueryValidationError("tz_offset_minutes", "Input should be greater than or equal to -720 and less than or equal to 840")
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	if s.logger != nil {
		s.logger.Error("共享账本内部错误", "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

// broadcastToLedger 把事件推给账本全部当前成员与额外指定的用户（如被移除者）。
func (s *Shared) broadcastToLedger(ctx context.Context, ledgerInternalID string, payload map[string]any, extraUserIDs ...string) {
	if s.hub == nil || ledgerInternalID == "" {
		return
	}
	targets := make(map[string]bool, len(extraUserIDs)+2)
	for _, id := range extraUserIDs {
		if id != "" {
			targets[id] = true
		}
	}
	var memberIDs []string
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		ids, err := store.SharedLedgerMemberUserIDsTx(ctx, tx, ledgerInternalID)
		if err != nil {
			return err
		}
		memberIDs = ids
		return nil
	})
	if err != nil && s.logger != nil {
		s.logger.Warn("WS 账本成员查询失败", "ledger_id", ledgerInternalID, "error", err)
	}
	for _, id := range memberIDs {
		targets[id] = true
	}
	for uid := range targets {
		_ = s.hub.BroadcastToUser(uid, payload)
	}
}
