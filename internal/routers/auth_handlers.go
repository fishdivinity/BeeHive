package routers

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

type registerRequest struct {
	Email      string  `json:"email"`
	Password   string  `json:"password"`
	ClientType *string `json:"client_type"`
	authDeviceFields
}

type loginRequest struct {
	Email      string  `json:"email"`
	Password   *string `json:"password"`
	ClientType *string `json:"client_type"`
	authDeviceFields
}

type refreshRequest struct {
	RefreshToken *string `json:"refresh_token"`
}

type logoutRequest struct {
	RefreshToken *string `json:"refresh_token"`
}

func (a *Auth) register(c fiber.Ctx) error {
	var req registerRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	email, apiErr := normalizeEmail(req.Email)
	if apiErr != nil {
		return apiErr
	}
	if runeLen(req.Password) < 6 {
		return validationError("password", "String should have at least 6 characters")
	}
	clientType, apiErr := resolveClientType(req.ClientType)
	if apiErr != nil {
		return apiErr
	}
	if !a.cfg.RegistrationEnabled {
		return httpx.NewError(http.StatusForbidden, "Registration disabled")
	}
	if !a.skipAuthRateLimit() {
		if !a.authLimiter.Allow("register:"+clientIP(c), a.rateMax(), a.rateWindow()) {
			return httpx.NewError(http.StatusTooManyRequests, "Too many requests")
		}
	}

	passwordHash, err := security.HashPassword(req.Password)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	now := a.now()
	user := &store.User{
		ID:           uuid.NewString(),
		Email:        email,
		PasswordHash: passwordHash,
		IsEnabled:    true,
		CreatedAt:    now,
	}
	ctx := c.Context()
	var issued *issuedTokens
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
		existing, err := store.UserByEmailTx(ctx, tx, email)
		if err != nil {
			return err
		}
		if existing != nil {
			return httpx.NewError(http.StatusConflict, "Email already exists")
		}
		if err := store.InsertUserTx(ctx, tx, user); err != nil {
			return mapUserInsertError(err)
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
		a.logger.Info("认证注册", "user_id", user.ID, "device_id", issued.deviceID, "client_type", clientType)
	}
	return httpx.JSON(c, http.StatusOK, authTokenBody(issued))
}

func (a *Auth) login(c fiber.Ctx) error {
	var req loginRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	email, apiErr := normalizeEmail(req.Email)
	if apiErr != nil {
		return apiErr
	}
	if req.Password == nil {
		return validationError("password", "Field required")
	}
	clientType, apiErr := resolveClientType(req.ClientType)
	if apiErr != nil {
		return apiErr
	}
	if !a.skipAuthRateLimit() {
		if !a.authLimiter.Allow("login:"+clientIP(c), a.rateMax(), a.rateWindow()) {
			return httpx.NewError(http.StatusTooManyRequests, "Too many requests")
		}
	}

	ctx := c.Context()
	user, err := a.st.UserByEmail(ctx, email)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if user == nil {
		return httpx.NewError(http.StatusUnauthorized, "Invalid credentials")
	}
	ok, verifyErr := security.VerifyPassword(*req.Password, user.PasswordHash)
	if verifyErr != nil || !ok {
		return httpx.NewError(http.StatusUnauthorized, "Invalid credentials")
	}
	if !user.IsEnabled {
		return httpx.NewError(http.StatusForbidden, "User disabled")
	}
	if user.TOTPEnabled {
		challenge, err := a.tokens.CreateTOTPChallengeToken(user.ID, clientType, challengeTTL)
		if err != nil {
			return a.appErrOrInternal(err)
		}
		if a.logger != nil {
			a.logger.Info("认证登录需要 2FA", "user_id", user.ID, "client_type", clientType)
		}
		return httpx.JSON(c, http.StatusOK, loginChallengeBody(challenge))
	}

	now := a.now()
	var issued *issuedTokens
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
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
		a.logger.Info("认证登录", "user_id", user.ID, "device_id", issued.deviceID, "client_type", clientType)
	}
	return httpx.JSON(c, http.StatusOK, loginSuccessBody(issued))
}

func (a *Auth) refresh(c fiber.Ctx) error {
	var req refreshRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	if req.RefreshToken == nil {
		return validationError("refresh_token", "Field required")
	}
	claims, err := a.tokens.ParseRefreshToken(*req.RefreshToken)
	if err != nil {
		if errors.Is(err, auth.ErrTokenType) {
			return httpx.NewError(http.StatusUnauthorized, "Invalid token type")
		}
		return httpx.NewError(http.StatusUnauthorized, "Invalid refresh token")
	}
	clientType, scopes := auth.ResolveRefreshPolicy(claims)
	tokenHash := auth.HashToken(*req.RefreshToken)
	now := a.now()
	ctx := c.Context()
	var issued *issuedTokens
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
		tokenRow, err := store.ActiveRefreshTokenTx(ctx, tx, tokenHash, claims.Subject, now)
		if err != nil {
			return err
		}
		if tokenRow == nil {
			return httpx.NewError(http.StatusUnauthorized, "Refresh token expired")
		}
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
		var device *store.Device
		if tokenRow.DeviceID != nil && *tokenRow.DeviceID != "" {
			device, err = store.DeviceByIDTx(ctx, tx, user.ID, *tokenRow.DeviceID)
			if err != nil {
				return err
			}
			if device != nil && device.RevokedAt != nil {
				return httpx.NewError(http.StatusUnauthorized, "Device revoked")
			}
		}
		if device == nil {
			device, err = store.UpsertDeviceTx(ctx, tx, user.ID, store.UpsertDeviceInput{
				ID:       tokenRow.DeviceID,
				Name:     new("Unknown Device"),
				Platform: new("unknown"),
				LastIP:   lastIPPtr(c),
			}, now)
			if err != nil {
				return err
			}
		} else {
			if _, err := store.TouchDeviceTx(ctx, tx, user.ID, device.ID, now, lastIPPtr(c)); err != nil {
				return err
			}
			device.LastSeenAt = now
		}
		revoked, err := store.RevokeRefreshTokenByHashTx(ctx, tx, user.ID, tokenHash, now)
		if err != nil {
			return err
		}
		if !revoked {
			return httpx.NewError(http.StatusUnauthorized, "Refresh token expired")
		}
		issued, err = a.issueTokensTx(ctx, tx, user, device, clientType, scopes, now)
		return err
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("认证刷新", "user_id", issued.user.ID, "device_id", issued.deviceID, "client_type", clientType)
	}
	return httpx.JSON(c, http.StatusOK, authTokenBody(issued))
}

func (a *Auth) logout(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	var req logoutRequest
	if apiErr := decodeJSONBody(c, &req, true); apiErr != nil {
		return apiErr
	}
	revoked := false
	if req.RefreshToken != nil && *req.RefreshToken != "" {
		tokenHash := auth.HashToken(*req.RefreshToken)
		now := a.now()
		ctx := c.Context()
		err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			revoked, err = store.RevokeRefreshTokenByHashTx(ctx, tx, authCtx.User.ID, tokenHash, now)
			return err
		})
		if err != nil {
			return a.appErrOrInternal(err)
		}
	}
	if a.logger != nil {
		a.logger.Info("认证登出", "user_id", authCtx.User.ID, "refresh_revoked", revoked)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"ok": true})
}
