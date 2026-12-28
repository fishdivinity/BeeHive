package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/notifications"
)

// Notifications 是通知中心 HTTP 入口。
type Notifications struct {
	auth   *Auth
	svc    *notifications.Service
	logger *slog.Logger
}

// NewNotifications 构造通知中心路由；时钟与配置复用认证服务的注入值。
func NewNotifications(a *Auth, logger *slog.Logger) (*Notifications, error) {
	if a == nil || a.st == nil || a.cfg == nil {
		return nil, errors.New("通知服务缺少认证/存储/配置依赖")
	}
	svc := notifications.New(a.st, notifications.Options{
		Now:                    a.now,
		BackupSchedulerEnabled: a.cfg.BackupSchedulerEnabled,
		SchedulerTimezone:      a.cfg.SchedulerTimezone,
		Logger:                 logger,
	})
	return &Notifications{auth: a, svc: svc, logger: logger}, nil
}

// Register 注册通知中心的 Web-only 端点。
func (n *Notifications) Register(r *Registrar) error {
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"GET /api/v1/notifications", n.auth.protected(nil, []string{auth.ScopeWebRead}, n.list)},
		{"POST /api/v1/notifications/read", n.auth.protected(nil, []string{auth.ScopeWebWrite}, n.markRead)},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, entry.handler); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifications) list(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	items, err := n.svc.List(c.Context(), authCtx.User.ID, authCtx.User.IsAdmin)
	if err != nil {
		if n.logger != nil {
			n.logger.Error("读取通知中心失败", "user_id", authCtx.User.ID, "error", err)
		}
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
	c.Set("Cache-Control", "no-store")
	return httpx.JSON(c, http.StatusOK, items)
}

func (n *Notifications) markRead(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	ids, apiErr := parseMarkNotificationsRead(c)
	if apiErr != nil {
		return apiErr
	}
	if err := n.svc.MarkRead(c.Context(), authCtx.User.ID, authCtx.User.IsAdmin, ids); err != nil {
		if n.logger != nil {
			n.logger.Error("标记通知已读失败", "user_id", authCtx.User.ID, "error", err)
		}
		return httpx.NewError(http.StatusInternalServerError, "Internal server error")
	}
	c.Status(http.StatusNoContent)
	return nil
}

func parseMarkNotificationsRead(c fiber.Ctx) ([]string, *httpx.APIError) {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		return nil, validationError("body", "Field required")
	}
	if bytes.Equal(raw, []byte("null")) || raw[0] != '{' {
		return nil, validationError("body", "Input should be a valid JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, validationError("body", "Invalid JSON body")
	}
	rawIDs, exists := fields["ids"]
	if !exists {
		return nil, validationError("ids", "Field required")
	}
	trimmed := bytes.TrimSpace(rawIDs)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, validationError("ids", "Input should be a valid list")
	}
	var ids []string
	if err := json.Unmarshal(trimmed, &ids); err != nil {
		return nil, validationError("ids", "Input should be a valid list")
	}
	if len(ids) < 1 {
		return nil, validationError("ids", "List should have at least 1 item after validation, not 0")
	}
	if len(ids) > 200 {
		return nil, validationError("ids", "List should have at most 200 items after validation")
	}
	for _, id := range ids {
		n := runeLen(id)
		if n < 1 {
			return nil, validationError("ids", "String should have at least 1 character")
		}
		if n > 128 {
			return nil, validationError("ids", "String should have at most 128 characters")
		}
	}
	return ids, nil
}

func (a *Auth) deviceSyncHealth(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	deviceID := c.Params("device_id")
	device, err := a.st.DeviceByID(c.Context(), authCtx.User.ID, deviceID)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if device == nil || device.RevokedAt != nil {
		return httpx.NewError(http.StatusNotFound, "Device not found")
	}
	failures, err := a.st.ListDeviceSyncFailures(c.Context(), device.ID)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	details := make([]notifications.SyncFailureDetail, 0, len(failures))
	for _, failure := range failures {
		details = append(details, notifications.SyncFailureDetail{
			Direction:     failure.Direction,
			Count:         failure.FailureCount,
			Reason:        failure.Reason,
			FirstFailedAt: httpx.FormatTime(failure.FirstFailed),
			LastFailedAt:  httpx.FormatTime(failure.LastFailed),
		})
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"device_id":   device.ID,
		"device_name": device.Name,
		"failures":    details,
	})
}
