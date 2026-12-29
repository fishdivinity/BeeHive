package routers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/write"
)

// Write 是写路径端点的运行时：持有真实写引擎、时钟、WS hub 与日志。
type Write struct {
	auth       *Auth
	engine     *write.Engine
	hub        *WSHub
	logger     *slog.Logger
	imageCache *attach.ImageCache
}

// WriteOptions 是写路径的可选依赖。
type WriteOptions struct {
	RateLookup            write.RateLookup
	ImageCache            *attach.ImageCache
	Metrics               *httpx.Metrics
	AttachmentStorageRoot string
}

// WriteOption 配置写路径构造。
type WriteOption func(*WriteOptions)

// WithWriteRateLookup 注入与读路径共享的汇率代理实例。
func WithWriteRateLookup(lookup write.RateLookup) WriteOption {
	return func(o *WriteOptions) {
		o.RateLookup = lookup
	}
}

// WithWriteImageCache 注入与 AI parse-tx-image 共享的图片缓存实例。
func WithWriteImageCache(cache *attach.ImageCache) WriteOption {
	return func(o *WriteOptions) {
		o.ImageCache = cache
	}
}

// WithWriteMetrics 注入指标注册表，用于载荷边界计数。
func WithWriteMetrics(counter *httpx.Metrics) WriteOption {
	return func(o *WriteOptions) {
		if counter != nil {
			o.Metrics = counter
		}
	}
}

// WithWriteAttachmentStorageRoot 显式覆盖事务级附件 GC 的存储根（默认取配置）。
func WithWriteAttachmentStorageRoot(root string) WriteOption {
	return func(o *WriteOptions) { o.AttachmentStorageRoot = root }
}

// NewWrite 构造写路径服务；默认接入 SQL 幂等回执与共享账本成员访问。
func NewWrite(a *Auth, hub *WSHub, opts ...WriteOption) (*Write, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("写路径服务缺少认证/存储依赖")
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	options := WriteOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	strict := false
	attachmentDir := ""
	if a.cfg != nil {
		strict = a.cfg.StrictBaseChangeID
		attachmentDir = a.cfg.AttachmentStorageDir
	}
	if options.AttachmentStorageRoot != "" {
		attachmentDir = options.AttachmentStorageRoot
	}
	// Empty configured directory resolves to the same default root as attachment
	// storage; never leave the GC/ledger cleanup unrooted in production wiring.
	storageRoot := attach.ResolveStorageRoot(attachmentDir)
	attachmentDir = storageRoot
	logger := loggingring.Named(a.logger, loggingring.NameWrite)
	var counter payload.Counter
	if options.Metrics != nil {
		counter = options.Metrics
	}
	engineOpts := []write.Option{
		write.WithClock(a.now),
		write.WithStrictBaseChangeID(strict),
		write.WithAttachmentStorageDir(attachmentDir),
		write.WithAttachmentStorageRoot(storageRoot),
		write.WithLogger(logger),
		write.WithPayloadObserver(payload.NewObserver(logger, counter)),
	}
	imageCache := options.ImageCache
	if imageCache == nil {
		imageCache = attach.NewImageCache(a.st, attachmentDir, a.now, attach.DefaultImageCacheTTL)
	}
	engineOpts = append(engineOpts,
		write.WithImageCache(imageCache),
		write.WithAttachmentResolver(imageCache))
	if a.cfg != nil {
		engineOpts = append(engineOpts, write.WithRateTTL(time.Duration(a.cfg.ExchangeRateCacheTTLHours)*time.Hour))
	}
	if options.RateLookup != nil {
		engineOpts = append(engineOpts, write.WithRateLookup(options.RateLookup))
	}
	engine, err := write.New(a.st, engineOpts...)
	if err != nil {
		return nil, err
	}
	return &Write{auth: a, engine: engine, hub: hub, logger: logger, imageCache: imageCache}, nil
}

// ImageCache 返回写路径共享的图片缓存实例（供 AI parse-tx-image 共享）。
func (w *Write) ImageCache() *attach.ImageCache {
	if w == nil {
		return nil
	}
	return w.imageCache
}

// Register 注册全部 /api/v1/write/* 契约端点。
func (w *Write) Register(r *Registrar) error {
	guard := func(h fiber.Handler) fiber.Handler {
		if w.auth.cfg != nil && w.auth.cfg.AllowAppRWScopes {
			return w.auth.protected([]string{auth.ScopeWebWrite, auth.ScopeAppWrite}, nil, h)
		}
		return w.auth.protected([]string{auth.ScopeWebWrite}, nil, h)
	}
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"POST /api/v1/write/ledgers", w.createLedger},
		{"PATCH /api/v1/write/ledgers/{id}/meta", w.updateLedgerMeta},
		{"DELETE /api/v1/write/ledgers/{id}", w.deleteLedger},
		{"POST /api/v1/write/ledgers/{id}/transactions", w.createTransaction},
		{"PATCH /api/v1/write/ledgers/{id}/transactions/{tx_id}", w.updateTransaction},
		{"DELETE /api/v1/write/ledgers/{id}/transactions/{tx_id}", w.deleteTransaction},
		{"POST /api/v1/write/ledgers/{id}/transactions/batch", w.batchCreateTransactions},
		{"POST /api/v1/write/ledgers/{id}/transactions/batch/delete", w.batchDeleteTransactions},
		{"POST /api/v1/write/ledgers/{id}/accounts", w.createAccount},
		{"PATCH /api/v1/write/ledgers/{id}/accounts/{account_id}", w.updateAccount},
		{"DELETE /api/v1/write/ledgers/{id}/accounts/{account_id}", w.deleteAccount},
		{"POST /api/v1/write/ledgers/{id}/categories", w.createCategory},
		{"PATCH /api/v1/write/ledgers/{id}/categories/{category_id}", w.updateCategory},
		{"DELETE /api/v1/write/ledgers/{id}/categories/{category_id}", w.deleteCategory},
		{"POST /api/v1/write/ledgers/{id}/tags", w.createTag},
		{"PATCH /api/v1/write/ledgers/{id}/tags/{tag_id}", w.updateTag},
		{"DELETE /api/v1/write/ledgers/{id}/tags/{tag_id}", w.deleteTag},
		{"POST /api/v1/write/ledgers/{id}/budgets", w.createBudget},
		{"PATCH /api/v1/write/ledgers/{id}/budgets/{budget_id}", w.updateBudget},
		{"DELETE /api/v1/write/ledgers/{id}/budgets/{budget_id}", w.deleteBudget},
		{"PUT /api/v1/write/exchange-rate-overrides", w.putExchangeRateOverride},
		{"DELETE /api/v1/write/exchange-rate-overrides", w.deleteExchangeRateOverride},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, guard(entry.handler)); err != nil {
			return fmt.Errorf("注册 %s：%w", entry.id, err)
		}
	}
	return nil
}

func (w *Write) writeError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	if batchErr, ok := errors.AsType[*write.BatchItemError](err); ok {
		return &httpx.APIError{
			Status:  http.StatusBadRequest,
			Message: batchErr.Error(),
			Code:    "BAD_REQUEST",
			Extra: map[string]any{
				"error_code":   "BATCH_TX_INVALID",
				"failed_index": batchErr.Index,
			},
		}
	}
	if validationErr, ok := errors.AsType[*write.ValidationError](err); ok {
		return httpx.NewError(http.StatusBadRequest, validationErr.Message)
	}
	if notFound, ok := errors.AsType[*write.NotFoundError](err); ok {
		return httpx.NewError(http.StatusNotFound, notFound.Error())
	}
	if conflict, ok := errors.AsType[*write.ConflictError](err); ok {
		return httpx.NewError(http.StatusConflict, conflict.Error())
	}
	if writeConflict, ok := errors.AsType[*write.WriteConflictError](err); ok {
		return httpx.NewError(http.StatusConflict, "Write conflict").
			WithExtra("latest_change_id", writeConflict.LatestChangeID)
	}
	if revisionConflict, ok := errors.AsType[*write.RevisionConflictError](err); ok {
		return httpx.NewError(http.StatusConflict, revisionConflict.Error())
	}
	switch {
	case errors.Is(err, write.ErrIdempotencyReused):
		return httpx.NewError(http.StatusConflict, err.Error())
	case errors.Is(err, write.ErrLedgerNotFound):
		return httpx.NewError(http.StatusNotFound, "Ledger not found")
	case errors.Is(err, write.ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "write role forbidden")
	case errors.Is(err, write.ErrEntityNotFound):
		return httpx.NewError(http.StatusNotFound, "Entity not found")
	case errors.Is(err, write.ErrWriteConflict):
		return httpx.NewError(http.StatusConflict, "Write conflict")
	default:
		if w.logger != nil {
			w.logger.Error("写路径内部错误", "error", err)
		}
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
}

func (w *Write) baseScope(c fiber.Ctx, ledgerExternal string, roles []string, dto map[string]any, fingerprint any) (write.Scope, error) {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return write.Scope{}, unauthenticatedError()
	}
	deviceID := strings.TrimSpace(c.Get("X-Device-ID"))
	if deviceID == "" {
		deviceID = "web-console"
	}
	var base int64
	if dto != nil {
		switch v := dto["base_change_id"].(type) {
		case int64:
			base = v
		case int:
			base = int64(v)
		case float64:
			base = int64(v)
		}
	}
	return write.Scope{
		UserID:             authCtx.User.ID,
		DeviceID:           deviceID,
		LedgerExternalID:   ledgerExternal,
		IdempotencyKey:     c.Get("Idempotency-Key"),
		Method:             c.Method(),
		Path:               c.Path(),
		BaseChangeID:       base,
		RequiredRoles:      roles,
		FingerprintPayload: fingerprint,
	}, nil
}

func (w *Write) broadcastLedger(c fiber.Ctx, userID, ledgerExternal string, cursor int64, timestamp string) {
	if w.hub == nil || cursor == 0 || ledgerExternal == "" {
		return
	}
	members, err := w.engine.LedgerMemberUserIDs(c.Context(), userID, ledgerExternal)
	if err != nil || len(members) == 0 {
		members = []string{userID}
	}
	payload := map[string]any{
		"type":            "sync_change",
		"ledgerId":        ledgerExternal,
		"serverCursor":    cursor,
		"serverTimestamp": timestamp,
	}
	for _, member := range members {
		_ = w.hub.BroadcastToUser(member, payload)
	}
}

func (w *Write) broadcastUserGlobal(c fiber.Ctx, userID string, cursor int64, timestamp string) {
	if w.hub == nil || cursor == 0 {
		return
	}
	_ = w.hub.BroadcastToUser(userID, map[string]any{
		"type":            "sync_change",
		"ledgerId":        "__user_global__",
		"serverCursor":    cursor,
		"serverTimestamp": timestamp,
	})
}

func (w *Write) broadcastSharedResource(c fiber.Ctx, ownerID, entityType, action, syncID string) {
	if w.hub == nil || syncID == "" {
		return
	}
	recipients, err := w.engine.SharedResourceRecipients(c.Context(), ownerID)
	if err != nil || len(recipients) == 0 {
		return
	}
	payload := map[string]any{"syncId": syncID}
	if action == "upsert" {
		if row, err := w.engine.UserEntityPayload(c.Context(), ownerID, entityType, syncID); err == nil && row != nil {
			payload = make(map[string]any, len(row))
			for k, v := range row {
				if v != nil {
					payload[k] = v
				}
			}
			payload["syncId"] = syncID
		}
	}
	if entityType == "account" && action != "delete" {
		payload["initialBalance"] = 0.0
	}
	for _, recipient := range recipients {
		_ = w.hub.BroadcastToUser(recipient.UserID, map[string]any{
			"type":         "shared_resource_change",
			"ledgerId":     recipient.LedgerExternalID,
			"resourceType": entityType,
			"action":       action,
			"payload":      payload,
		})
	}
}

func (w *Write) afterCommit(c fiber.Ctx, sc write.Scope, meta *write.CommitMeta, entityType, action string) {
	if meta == nil || meta.IdempotencyReplayed {
		return
	}
	w.broadcastLedger(c, sc.UserID, meta.LedgerID, meta.NewChangeID, meta.ServerTimestamp)
	if entityType == "account" || entityType == "category" || entityType == "tag" {
		syncID := ""
		if meta.EntityID != nil {
			syncID = *meta.EntityID
		}
		w.broadcastSharedResource(c, sc.UserID, entityType, action, syncID)
	}
}

func (w *Write) entityDeleteFields() []fieldSpec { return baseFields() }

func (w *Write) broadcastLedgerMembersBefore(c context.Context, userID, ledgerExternal string) []string {
	ids, _ := w.engine.LedgerMemberUserIDs(c, userID, ledgerExternal)
	return ids
}
