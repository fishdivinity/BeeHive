package routers

import (
	"database/sql"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

func stringOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func deviceOut(d store.Device, sessionCount int) map[string]any {
	return map[string]any{
		"id":            d.ID,
		"name":          d.Name,
		"platform":      d.Platform,
		"app_version":   stringOrNil(d.AppVersion),
		"os_version":    stringOrNil(d.OSVersion),
		"device_model":  stringOrNil(d.DeviceModel),
		"last_ip":       stringOrNil(d.LastIP),
		"last_seen_at":  httpx.FormatTime(d.LastSeenAt),
		"created_at":    httpx.FormatTime(d.CreatedAt),
		"session_count": sessionCount,
	}
}

func normalizeDeviceDimension(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "" {
		return "__empty__"
	}
	return normalized
}

func (a *Auth) listDevices(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	view := c.Query("view", "deduped")
	if view != "deduped" && view != "sessions" {
		return readQueryValidationError("view", "Input should be 'deduped' or 'sessions'")
	}
	daysRaw := c.Query("active_within_days", "30")
	activeDays, err := strconv.Atoi(daysRaw)
	if err != nil || activeDays < 0 {
		return readQueryValidationError("active_within_days", "Input should be a non-negative integer")
	}
	rows, err := a.st.ListDevices(c.Context(), authCtx.User.ID, activeDays, a.now())
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if view == "sessions" {
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, deviceOut(row, 1))
		}
		return httpx.JSON(c, http.StatusOK, out)
	}

	type groupKey struct {
		UserID, Name, Platform, Model, OS, App string
	}
	type bucket struct {
		key  groupKey
		rows []store.Device
	}
	buckets := make([]*bucket, 0)
	byKey := map[groupKey]*bucket{}
	for _, row := range rows {
		key := groupKey{
			UserID:   normalizeDeviceDimension(row.UserID),
			Name:     normalizeDeviceDimension(row.Name),
			Platform: normalizeDeviceDimension(row.Platform),
			Model:    normalizeDeviceDimension(stringOrNilString(row.DeviceModel)),
			OS:       normalizeDeviceDimension(stringOrNilString(row.OSVersion)),
			App:      normalizeDeviceDimension(stringOrNilString(row.AppVersion)),
		}
		b, exists := byKey[key]
		if !exists {
			b = &bucket{key: key}
			byKey[key] = b
			buckets = append(buckets, b)
		}
		b.rows = append(b.rows, row)
	}
	out := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		sort.SliceStable(b.rows, func(i, j int) bool {
			return b.rows[i].LastSeenAt.After(b.rows[j].LastSeenAt)
		})
		primary := b.rows[0]
		out = append(out, deviceOut(primary, len(b.rows)))
	}
	sort.SliceStable(out, func(i, j int) bool {
		left, _ := out[i]["last_seen_at"].(string)
		right, _ := out[j]["last_seen_at"].(string)
		return left > right
	})
	return httpx.JSON(c, http.StatusOK, out)
}

func stringOrNilString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (a *Auth) revokeDevice(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	deviceID := strings.Clone(c.Params("device_id"))
	now := a.now()
	ctx := c.Context()
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		found, err := store.RevokeDeviceTx(ctx, tx, authCtx.User.ID, deviceID, now)
		if err != nil {
			return err
		}
		if !found {
			return httpx.NewError(http.StatusNotFound, "Device not found")
		}
		return nil
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("设备已撤销", "user_id", authCtx.User.ID, "device_id", deviceID)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"ok": true, "device_id": deviceID})
}

func (a *Auth) deviceScopeGuard(next fiber.Handler) fiber.Handler {
	if a.cfg.AllowAppRWScopes {
		return a.protected([]string{auth.ScopeOpsWrite, auth.ScopeAppWrite}, nil, next)
	}
	return a.protected(nil, []string{auth.ScopeOpsWrite}, next)
}
