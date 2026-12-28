package routers

import (
	"database/sql"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

type twoFAConfirmRequest struct {
	Code string `json:"code"`
}

type twoFAVerifyRequest struct {
	ChallengeToken optionalJSONString `json:"challenge_token"`
	Method         optionalJSONString `json:"method"`
	Code           *string            `json:"code"`
	ClientType     optionalJSONString `json:"client_type"`
	authDeviceFields
}

type twoFADisableRequest struct {
	Password *string `json:"password"`
	Code     *string `json:"code"`
}

type twoFARegenerateRequest struct {
	Code *string `json:"code"`
}

func (a *Auth) twoFAStatus(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"enabled":    authCtx.User.TOTPEnabled,
		"enabled_at": formatTimePtr(authCtx.User.TOTPEnabledAt),
	})
}

func (a *Auth) twoFASetup(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	secret, err := security.GenerateTOTPSecret()
	if err != nil {
		return a.appErrOrInternal(err)
	}
	encrypted, err := security.EncryptTOTPSecret(a.cfg.JWTSecret, secret)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	ctx := c.Context()
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
		user, err := store.UserByIDTx(ctx, tx, authCtx.User.ID)
		if err != nil {
			return err
		}
		if user == nil {
			return httpx.NewError(http.StatusUnauthorized, "User not found")
		}
		if user.TOTPEnabled {
			return httpx.NewError(http.StatusConflict, "2FA already enabled. Disable first to re-setup.")
		}
		user.TOTPSecretEncrypted = &encrypted
		user.TOTPEnabled = false
		user.TOTPEnabledAt = nil
		return store.UpdateUserTx(ctx, tx, user)
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	qrURI := security.BuildOTPAuthURI(secret, authCtx.User.Email, a.cfg.TOTPIssuerName, a.cfg.TOTPImageURL)
	if a.logger != nil {
		a.logger.Info("2FA 设置已生成", "user_id", authCtx.User.ID)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"secret":      secret,
		"qr_code_uri": qrURI,
		"expires_in":  300,
	})
}

func (a *Auth) twoFAConfirm(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	var req twoFAConfirmRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	if n := runeLen(req.Code); n < 6 || n > 8 {
		return validationError("code", "String should have at least 6 and at most 8 characters")
	}
	now := a.now()
	ctx := c.Context()
	var plainCodes []string
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		user, err := store.UserByIDTx(ctx, tx, authCtx.User.ID)
		if err != nil {
			return err
		}
		if user == nil {
			return httpx.NewError(http.StatusUnauthorized, "User not found")
		}
		if user.TOTPEnabled {
			return httpx.NewError(http.StatusConflict, "2FA already enabled.")
		}
		if user.TOTPSecretEncrypted == nil || *user.TOTPSecretEncrypted == "" {
			return httpx.NewError(http.StatusBadRequest, "No pending 2FA setup. Call /2fa/setup first.")
		}
		secret, err := security.DecryptTOTPSecret(a.cfg.JWTSecret, *user.TOTPSecretEncrypted)
		if err != nil {
			return err
		}
		if !security.VerifyTOTPCodeAt(secret, req.Code, now) {
			return httpx.NewError(http.StatusBadRequest, "Invalid TOTP code.")
		}
		user.TOTPEnabled = true
		enabledAt := now
		user.TOTPEnabledAt = &enabledAt
		if err := store.UpdateUserTx(ctx, tx, user); err != nil {
			return err
		}
		plainCodes, err = security.GenerateRecoveryCodes()
		if err != nil {
			return err
		}
		hashes := make([]string, len(plainCodes))
		for i, code := range plainCodes {
			hashes[i] = security.HashRecoveryCode(code)
		}
		return store.ReplaceRecoveryCodesTx(ctx, tx, user.ID, hashes, now)
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("2FA 已启用", "user_id", authCtx.User.ID)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{
		"enabled":        true,
		"recovery_codes": plainCodes,
	})
}

func twoFAVerifyRateKey(c fiber.Ctx, challengeToken string) string {
	suffix := challengeToken
	if len(suffix) > 32 {
		suffix = suffix[len(suffix)-32:]
	}
	return "2fa_verify:" + clientIP(c) + ":" + suffix
}

func twoFAVerifyScopePrefix(c fiber.Ctx) string {
	return "2fa_verify:" + clientIP(c) + ":"
}

// plausibleChallengeToken 在进入限流器前做轻量格式检查：非空、长度合理、
// 三段非空 base64url。畸形输入不建桶，避免攻击者用随机串撑爆限流键空间。
func plausibleChallengeToken(token string) bool {
	const (
		minLen = 20
		maxLen = 4096
	)
	if len(token) < minLen || len(token) > maxLen {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				return false
			}
		}
		if _, err := base64.RawURLEncoding.DecodeString(part); err != nil {
			return false
		}
	}
	return true
}

func (a *Auth) twoFAVerify(c fiber.Ctx) error {
	var req twoFAVerifyRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	if !req.ChallengeToken.Set {
		return validationError("challenge_token", "Field required")
	}
	if req.ChallengeToken.Null {
		return validationError("challenge_token", "Input should be a valid string")
	}
	if req.Code == nil {
		return validationError("code", "Field required")
	}
	method := "totp"
	if req.Method.Set {
		if req.Method.Null {
			return validationError("method", "Input should be a valid string")
		}
		method = req.Method.Value
		if method != "totp" && method != "recovery_code" {
			return validationError("method", "Input should be 'totp' or 'recovery_code'")
		}
	}
	clientType := auth.ClientTypeApp
	if req.ClientType.Set {
		if req.ClientType.Null {
			return validationError("client_type", "Input should be a valid string")
		}
		if req.ClientType.Value != auth.ClientTypeApp && req.ClientType.Value != auth.ClientTypeWeb {
			return validationError("client_type", "Input should be 'app' or 'web'")
		}
		clientType = req.ClientType.Value
	}
	if !plausibleChallengeToken(req.ChallengeToken.Value) {
		return httpx.NewError(http.StatusUnauthorized, "Invalid or expired challenge token.")
	}
	// 上游对 /2fa/verify 始终按 IP+challenge 限流，不随 APP_ENV=test 跳过。
	if !a.verifyLimiter.AllowScoped(twoFAVerifyRateKey(c, req.ChallengeToken.Value),
		twoFAVerifyScopePrefix(c), verifyMaxBucketsPerIP, verifyRateLimit, verifyRateWindow) {
		return httpx.NewError(http.StatusTooManyRequests, "Too many 2FA verification attempts, please re-login.")
	}
	claims, err := a.tokens.ParseTOTPChallengeToken(req.ChallengeToken.Value)
	if err != nil {
		return httpx.NewError(http.StatusUnauthorized, "Invalid or expired challenge token.")
	}
	now := a.now()
	ctx := c.Context()
	var issued *issuedTokens
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
		user, err := store.UserByIDTx(ctx, tx, claims.Subject)
		if err != nil {
			return err
		}
		if user == nil {
			return httpx.NewError(http.StatusUnauthorized, "User not found")
		}
		if !user.IsEnabled {
			return httpx.NewError(http.StatusForbidden, "User disabled")
		}
		if !user.TOTPEnabled || user.TOTPSecretEncrypted == nil || *user.TOTPSecretEncrypted == "" {
			return httpx.NewError(http.StatusBadRequest, "2FA not enabled for this account.")
		}

		codeOK := false
		switch method {
		case "totp":
			secret, err := security.DecryptTOTPSecret(a.cfg.JWTSecret, *user.TOTPSecretEncrypted)
			if err != nil {
				return err
			}
			codeOK = security.VerifyTOTPCodeAt(secret, *req.Code, now)
		case "recovery_code":
			targetHash := security.HashRecoveryCode(*req.Code)
			candidates, err := store.ListUnusedRecoveryCodesTx(ctx, tx, user.ID)
			if err != nil {
				return err
			}
			for _, candidate := range candidates {
				if security.ConstantTimeMatch(candidate.CodeHash, targetHash) {
					updated, err := a.markRecoveryCodeUsed(ctx, tx, candidate.ID, now)
					if err != nil {
						return err
					}
					if updated {
						codeOK = true
					}
					break
				}
			}
		}
		if !codeOK {
			if a.logger != nil {
				a.logger.Warn("2FA 校验失败", "user_id", user.ID, "method", method, "ip", clientIP(c))
			}
			return httpx.NewError(http.StatusUnauthorized, "Invalid 2FA code.")
		}

		device, err := store.UpsertDeviceTx(ctx, tx, user.ID, req.upsertInput(c), now)
		if err != nil {
			return err
		}
		issued, err = a.issueTokensTx(ctx, tx, user, device, clientType, auth.ResolveScopes(clientType), now)
		return err
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("2FA 校验成功", "user_id", issued.user.ID, "method", method, "device_id", issued.deviceID)
	}
	return httpx.JSON(c, http.StatusOK, loginSuccessBody(issued))
}

func (a *Auth) twoFADisable(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	var req twoFADisableRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	if req.Password == nil {
		return validationError("password", "Field required")
	}
	if req.Code == nil {
		return validationError("code", "Field required")
	}
	now := a.now()
	ctx := c.Context()
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		user, err := store.UserByIDTx(ctx, tx, authCtx.User.ID)
		if err != nil {
			return err
		}
		if user == nil {
			return httpx.NewError(http.StatusUnauthorized, "User not found")
		}
		if !user.TOTPEnabled {
			return httpx.NewError(http.StatusBadRequest, "2FA not enabled.")
		}
		ok, verifyErr := security.VerifyPassword(*req.Password, user.PasswordHash)
		if verifyErr != nil || !ok {
			return httpx.NewError(http.StatusUnauthorized, "Invalid password.")
		}
		if user.TOTPSecretEncrypted == nil || *user.TOTPSecretEncrypted == "" {
			return httpx.NewError(http.StatusBadRequest, "Invalid TOTP code.")
		}
		secret, err := security.DecryptTOTPSecret(a.cfg.JWTSecret, *user.TOTPSecretEncrypted)
		if err != nil {
			return err
		}
		if !security.VerifyTOTPCodeAt(secret, *req.Code, now) {
			return httpx.NewError(http.StatusBadRequest, "Invalid TOTP code.")
		}
		user.TOTPSecretEncrypted = nil
		user.TOTPEnabled = false
		user.TOTPEnabledAt = nil
		if err := store.UpdateUserTx(ctx, tx, user); err != nil {
			return err
		}
		return store.DeleteRecoveryCodesTx(ctx, tx, user.ID)
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("2FA 已停用", "user_id", authCtx.User.ID)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"disabled": true})
}

func (a *Auth) twoFARegenerate(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	var req twoFARegenerateRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	if req.Code == nil {
		return validationError("code", "Field required")
	}
	now := a.now()
	ctx := c.Context()
	var plainCodes []string
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		user, err := store.UserByIDTx(ctx, tx, authCtx.User.ID)
		if err != nil {
			return err
		}
		if user == nil {
			return httpx.NewError(http.StatusUnauthorized, "User not found")
		}
		if !user.TOTPEnabled || user.TOTPSecretEncrypted == nil || *user.TOTPSecretEncrypted == "" {
			return httpx.NewError(http.StatusBadRequest, "2FA not enabled.")
		}
		secret, err := security.DecryptTOTPSecret(a.cfg.JWTSecret, *user.TOTPSecretEncrypted)
		if err != nil {
			return err
		}
		if !security.VerifyTOTPCodeAt(secret, *req.Code, now) {
			return httpx.NewError(http.StatusBadRequest, "Invalid TOTP code.")
		}
		plainCodes, err = security.GenerateRecoveryCodes()
		if err != nil {
			return err
		}
		hashes := make([]string, len(plainCodes))
		for i, code := range plainCodes {
			hashes[i] = security.HashRecoveryCode(code)
		}
		return store.ReplaceRecoveryCodesTx(ctx, tx, user.ID, hashes, now)
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("2FA 恢复码已重生成", "user_id", authCtx.User.ID, "count", len(plainCodes))
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"recovery_codes": plainCodes})
}
