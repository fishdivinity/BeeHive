package routers

import (
	"fmt"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
)

// Register 把认证、2FA、设备与 PAT 端点注册进契约账本。
// 任一契约 ID 缺失或重复注册都会返回错误，由 Build 在启动期拒绝服务。
func (a *Auth) Register(r *Registrar) error {
	authenticated := func(h fiber.Handler) fiber.Handler { return a.protected(nil, nil, h) }
	entries := []struct {
		id      string
		handler fiber.Handler
	}{
		{"POST /api/v1/auth/register", a.register},
		{"POST /api/v1/auth/login", a.login},
		{"POST /api/v1/auth/refresh", a.refresh},
		{"POST /api/v1/auth/logout", authenticated(a.logout)},
		{"GET /api/v1/auth/2fa/status", authenticated(a.twoFAStatus)},
		{"POST /api/v1/auth/2fa/setup", authenticated(a.twoFASetup)},
		{"POST /api/v1/auth/2fa/confirm", authenticated(a.twoFAConfirm)},
		{"POST /api/v1/auth/2fa/verify", a.twoFAVerify},
		{"POST /api/v1/auth/2fa/disable", authenticated(a.twoFADisable)},
		{"POST /api/v1/auth/2fa/recovery-codes/regenerate", authenticated(a.twoFARegenerate)},
		{"GET /api/v1/devices", a.deviceScopeGuard(a.listDevices)},
		{"GET /api/v1/devices/{device_id}/sync-health", a.protected(nil, []string{auth.ScopeWebRead}, a.deviceSyncHealth)},
		{"POST /api/v1/devices/{device_id}/revoke", a.deviceScopeGuard(a.revokeDevice)},
		{"POST /api/v1/profile/pats", a.patScopeGuard(a.createPAT)},
		{"GET /api/v1/profile/pats", a.patScopeGuard(a.listPATs)},
		{"PATCH /api/v1/profile/pats/{pat_id}", a.patScopeGuard(a.updatePAT)},
		{"DELETE /api/v1/profile/pats/{pat_id}", a.patScopeGuard(a.deletePAT)},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, entry.handler); err != nil {
			return fmt.Errorf("注册 %s：%w", entry.id, err)
		}
	}
	return nil
}
