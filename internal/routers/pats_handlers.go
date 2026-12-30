package routers

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

type optionalInt struct {
	Set   bool
	Null  bool
	Value int64
}

// UnmarshalJSON 解析可为 null 的 JSON 整数，并记录 Set/Null 状态。
func (o *optionalInt) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Null = true
		return nil
	}
	var value int64
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return err
	}
	o.Value = value
	return nil
}

type patCreateRequest struct {
	Name          json.RawMessage `json:"name"`
	Scopes        json.RawMessage `json:"scopes"`
	ExpiresInDays optionalInt     `json:"expires_in_days"`
}

type patUpdateRequest struct {
	Name   json.RawMessage `json:"name"`
	Scopes json.RawMessage `json:"scopes"`
}

func patScopeAllowed(scope string) bool {
	return scope == auth.ScopeMCPRead || scope == auth.ScopeMCPWrite
}

func formatScopeList(scopes []string) string {
	quoted := make([]string, len(scopes))
	for i, scope := range scopes {
		quoted[i] = "'" + scope + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// parsePATScopes 解析 scopes 数组并校验只能是 mcp:read / mcp:write。
// defaultRead=true 表示字段缺省时执行上游默认 ["mcp:read"]（创建）；显式 null 一律非法。
func parsePATScopes(raw json.RawMessage, defaultRead bool) ([]string, *httpx.APIError) {
	if len(bytes.TrimSpace(raw)) == 0 {
		if defaultRead {
			return []string{auth.ScopeMCPRead}, nil
		}
		return []string{}, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, validationError("scopes", "Input should be a valid list")
	}
	var scopes []string
	if err := json.Unmarshal(trimmed, &scopes); err != nil {
		return nil, validationError("scopes", "Input should be a valid list")
	}
	if len(scopes) == 0 {
		return nil, httpx.NewError(http.StatusUnprocessableEntity, "At least one scope required")
	}
	bad := make([]string, 0)
	for _, scope := range scopes {
		if !patScopeAllowed(scope) {
			bad = append(bad, scope)
		}
	}
	if len(bad) > 0 {
		return nil, httpx.NewError(http.StatusUnprocessableEntity, "Unknown scopes: "+formatScopeList(bad))
	}
	return scopes, nil
}

func parseRequiredPATName(raw json.RawMessage) (string, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", validationError("name", "Field required")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return "", validationError("name", "Input should be a valid string")
	}
	var name string
	if err := json.Unmarshal(trimmed, &name); err != nil {
		return "", validationError("name", "Input should be a valid string")
	}
	if n := runeLen(name); n < 1 || n > 128 {
		return "", validationError("name", "String should have at least 1 and at most 128 characters")
	}
	return strings.TrimSpace(name), nil
}

// parseOptionalPATName 返回 (是否提供, 新值, 错误)。显式 null 视为未提供（上游 Optional）。
func parseOptionalPATName(raw json.RawMessage) (bool, string, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, "", nil
	}
	var name string
	if err := json.Unmarshal(trimmed, &name); err != nil {
		return false, "", validationError("name", "Input should be a valid string")
	}
	if n := runeLen(name); n < 1 || n > 128 {
		return false, "", validationError("name", "String should have at least 1 and at most 128 characters")
	}
	return true, strings.TrimSpace(name), nil
}

func patScopesFromJSON(raw string) []string {
	var scopes []string
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil || scopes == nil {
		return []string{}
	}
	return scopes
}

func patListBody(row store.PersonalAccessToken) map[string]any {
	return map[string]any{
		"id":           row.ID,
		"name":         row.Name,
		"prefix":       row.Prefix,
		"scopes":       patScopesFromJSON(row.ScopesJSON),
		"expires_at":   formatTimePtr(row.ExpiresAt),
		"last_used_at": formatTimePtr(row.LastUsedAt),
		"last_used_ip": stringOrNil(row.LastUsedIP),
		"created_at":   httpx.FormatTime(row.CreatedAt),
		"revoked_at":   formatTimePtr(row.RevokedAt),
	}
}

func (a *Auth) createPAT(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	var req patCreateRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	name, apiErr := parseRequiredPATName(req.Name)
	if apiErr != nil {
		return apiErr
	}
	scopes, apiErr := parsePATScopes(req.Scopes, true)
	if apiErr != nil {
		return apiErr
	}
	expiresDays := int64(90)
	if req.ExpiresInDays.Set {
		if req.ExpiresInDays.Null {
			expiresDays = 0
		} else {
			if req.ExpiresInDays.Value < 1 || req.ExpiresInDays.Value > 3650 {
				return validationError("expires_in_days", "Input should be between 1 and 3650")
			}
			expiresDays = req.ExpiresInDays.Value
		}
	}
	generated, err := auth.GeneratePAT()
	if err != nil {
		return a.appErrOrInternal(err)
	}
	now := a.now()
	var expiresAt *time.Time
	if req.ExpiresInDays.Set && req.ExpiresInDays.Null {
		expiresAt = nil
	} else {
		value := now.Add(time.Duration(expiresDays) * 24 * time.Hour)
		expiresAt = &value
	}
	scopesJSON, err := pyjson.Dumps(scopes)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	row := &store.PersonalAccessToken{
		ID:         uuid.NewString(),
		UserID:     authCtx.User.ID,
		Name:       name,
		TokenHash:  generated.Hash,
		Prefix:     generated.Prefix,
		ScopesJSON: string(scopesJSON),
		ExpiresAt:  expiresAt,
		CreatedAt:  now,
	}
	ctx := c.Context()
	err = a.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertPATTx(ctx, tx, row)
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("PAT 已创建", "user_id", authCtx.User.ID, "pat_id", row.ID, "name", row.Name, "scopes", scopes)
	}
	return httpx.JSON(c, http.StatusCreated, map[string]any{
		"id":         row.ID,
		"name":       row.Name,
		"token":      generated.Token,
		"prefix":     row.Prefix,
		"scopes":     scopes,
		"expires_at": formatTimePtr(row.ExpiresAt),
		"created_at": httpx.FormatTime(row.CreatedAt),
	})
}

func (a *Auth) listPATs(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	rows, err := a.st.ListPATs(c.Context(), authCtx.User.ID)
	if err != nil {
		return a.appErrOrInternal(err)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, patListBody(row))
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (a *Auth) updatePAT(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	patID := strings.Clone(c.Params("pat_id"))
	var req patUpdateRequest
	if apiErr := decodeJSONBody(c, &req, false); apiErr != nil {
		return apiErr
	}
	ctx := c.Context()
	var updated store.PersonalAccessToken
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := store.PATByIDTx(ctx, tx, authCtx.User.ID, patID)
		if err != nil {
			return err
		}
		if row == nil {
			return httpx.NewError(http.StatusNotFound, "PAT not found")
		}
		if row.RevokedAt != nil {
			return httpx.NewError(http.StatusConflict, "Cannot edit a revoked token")
		}
		changed := false
		hasName, newName, apiErr := parseOptionalPATName(req.Name)
		if apiErr != nil {
			return apiErr
		}
		if hasName && newName != "" && newName != row.Name {
			row.Name = newName
			changed = true
		}
		if len(bytes.TrimSpace(req.Scopes)) > 0 {
			trimmed := bytes.TrimSpace(req.Scopes)
			if !bytes.Equal(trimmed, []byte("null")) {
				scopes, apiErr := parsePATScopes(trimmed, false)
				if apiErr != nil {
					return apiErr
				}
				scopesJSON, err := pyjson.Dumps(scopes)
				if err != nil {
					return err
				}
				if string(scopesJSON) != row.ScopesJSON {
					row.ScopesJSON = string(scopesJSON)
					changed = true
				}
			}
		}
		if changed {
			if err := store.UpdatePATTx(ctx, tx, authCtx.User.ID, row.ID, row.Name, row.ScopesJSON); err != nil {
				return err
			}
		}
		updated = *row
		return nil
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("PAT 已更新", "user_id", authCtx.User.ID, "pat_id", updated.ID)
	}
	return httpx.JSON(c, http.StatusOK, patListBody(updated))
}

func (a *Auth) deletePAT(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	patID := strings.Clone(c.Params("pat_id"))
	ctx := c.Context()
	err := a.st.WithTx(ctx, func(tx *sql.Tx) error {
		found, err := store.DeletePATTx(ctx, tx, authCtx.User.ID, patID)
		if err != nil {
			return err
		}
		if !found {
			return httpx.NewError(http.StatusNotFound, "PAT not found")
		}
		return nil
	})
	if err != nil {
		return a.appErrOrInternal(err)
	}
	if a.logger != nil {
		a.logger.Info("PAT 已删除", "user_id", authCtx.User.ID, "pat_id", patID)
	}
	c.Status(http.StatusNoContent)
	return nil
}

func (a *Auth) patScopeGuard(next fiber.Handler) fiber.Handler {
	return a.protected([]string{auth.ScopeAppWrite, auth.ScopeWebRead, auth.ScopeWebWrite}, nil, next)
}
