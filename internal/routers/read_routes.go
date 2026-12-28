package routers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/read"
)

// ExchangeRatesProvider 是汇率代理的注入缝：实现返回 /read/exchange-rates 的响应体。
// 未注入时端点按上游 disabled 语义返回 404，不伪造实时汇率。
type ExchangeRatesProvider func(ctx context.Context, base string) (any, error)

// ReadOptions 是读路径路由的可选依赖。
type ReadOptions struct {
	Logger        *slog.Logger
	ExchangeRates ExchangeRatesProvider
}

// Read 是读路径端点的运行时：只做参数解析、鉴权、错误映射与流式输出。
type Read struct {
	auth          *Auth
	svc           *read.Service
	logger        *slog.Logger
	exchangeRates ExchangeRatesProvider
}

// NewRead 构造读路径路由运行时。
func NewRead(a *Auth, svc *read.Service, opts ...func(*ReadOptions)) (*Read, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("读路径缺少认证/存储依赖")
	}
	if svc == nil {
		return nil, errors.New("读路径缺少读服务")
	}
	options := ReadOptions{Logger: loggingring.Named(a.logger, loggingring.NameRead)}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.Logger == nil {
		options.Logger = loggingring.Named(slog.Default(), loggingring.NameRead)
	}
	return &Read{
		auth:          a,
		svc:           svc,
		logger:        options.Logger,
		exchangeRates: options.ExchangeRates,
	}, nil
}

// WithExchangeRatesProvider 在构造时注入汇率代理实现。
func WithExchangeRatesProvider(provider ExchangeRatesProvider) func(*ReadOptions) {
	return func(o *ReadOptions) {
		o.ExchangeRates = provider
	}
}

// scopeGuard 对齐上游 _READ_SCOPE_DEP：ALLOW_APP_RW_SCOPES 关闭时只接受 web_read。
func (r *Read) scopeGuard(next fiber.Handler) fiber.Handler {
	if r.auth.cfg != nil && r.auth.cfg.AllowAppRWScopes {
		return r.auth.protected([]string{auth.ScopeWebRead, auth.ScopeAppWrite}, nil, next)
	}
	return r.auth.protected(nil, []string{auth.ScopeWebRead}, next)
}

// Register 把读路径端点注册进契约账本。
func (r *Read) Register(reg *Registrar) error {
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"GET /api/v1/read/ledgers", r.listLedgers},
		{"GET /api/v1/read/ledgers/{ledger_external_id}", r.getLedger},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/annual-story", r.annualStory},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/stats", r.getLedgerStats},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/transactions", r.listTransactions},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/accounts", r.listAccounts},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/categories", r.listCategories},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/tags", r.listTags},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/budgets", r.listBudgets},
		{"GET /api/v1/read/ledgers/{ledger_external_id}/budgets/usage", r.getBudgetUsage},
		{"GET /api/v1/read/summary", r.getSummary},
		{"GET /api/v1/read/workspace/transactions", r.workspaceTransactions},
		{"GET /api/v1/read/workspace/transactions.csv", r.workspaceTransactionsCSV},
		{"GET /api/v1/read/workspace/attachments", r.workspaceAttachments},
		{"GET /api/v1/read/workspace/accounts", r.workspaceAccounts},
		{"GET /api/v1/read/workspace/categories", r.workspaceCategories},
		{"GET /api/v1/read/workspace/tags", r.workspaceTags},
		{"GET /api/v1/read/workspace/ledger-counts", r.workspaceLedgerCounts},
		{"GET /api/v1/read/workspace/analytics", r.workspaceAnalytics},
		{"GET /api/v1/read/workspace/net-worth-history", r.workspaceNetWorthHistory},
		{"GET /api/v1/read/exchange-rate-overrides", r.exchangeRateOverrides},
		{"GET /api/v1/read/exchange-rates", r.exchangeRatesHandler},
	}
	for _, entry := range entries {
		if err := reg.Handle(entry.id, r.scopeGuard(entry.handler)); err != nil {
			return fmt.Errorf("注册 %s：%w", entry.id, err)
		}
	}
	return nil
}

func (r *Read) currentUserID(c fiber.Ctx) (string, error) {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return "", unauthenticatedError()
	}
	return authCtx.User.ID, nil
}

func (r *Read) readError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, read.ErrLedgerNotFound):
		return httpx.NewError(http.StatusNotFound, "Ledger not found")
	case errors.Is(err, read.ErrInvalidAnalyticsPeriod):
		return httpx.NewError(http.StatusBadRequest, "Invalid analytics period")
	case errors.Is(err, read.ErrInvalidAnalyticsScope):
		return readQueryValidationError("scope", "Input should be 'month', 'year' or 'all'")
	case errors.Is(err, read.ErrInvalidAnalyticsMetric):
		return readQueryValidationError("metric", "Input should be 'expense', 'income' or 'balance'")
	case errors.Is(err, read.ErrInvalidTZOffset):
		return readQueryValidationError("tz_offset_minutes", "Input should be greater than or equal to -720 and less than or equal to 840")
	case errors.Is(err, read.ErrInvalidLimit):
		return readQueryValidationError("limit", "Input should be within range")
	case errors.Is(err, read.ErrInvalidOffset):
		return readQueryValidationError("offset", "Input should be greater than or equal to 0")
	default:
		r.logger.Error("读路径内部错误", "error", err)
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
}
