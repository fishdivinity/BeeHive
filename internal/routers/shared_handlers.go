package routers

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/ledger"
	"github.com/fishdivinity/beehive/internal/read/aggregate"
)

func sharedQueryValidationError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"query", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func sharedQueryHas(c fiber.Ctx, key string) bool {
	return c.Request().URI().QueryArgs().Has(key)
}

func sharedQueryString(c fiber.Ctx, key string) string {
	if !sharedQueryHas(c, key) {
		return ""
	}
	return string(c.Request().URI().QueryArgs().Peek(key))
}

func (s *Shared) currentUserID(c fiber.Ctx) (string, error) {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return "", unauthenticatedError()
	}
	return authCtx.User.ID, nil
}

// sharedDecodeObject 解析 JSON 对象请求体；空体/非对象/畸形 JSON 均 422。
func sharedDecodeObject(c fiber.Ctx) (map[string]json.RawMessage, *httpx.APIError) {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		return nil, validationError("body", "Field required")
	}
	if raw[0] != '{' {
		return nil, validationError("body", "Input should be a valid JSON object")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, validationError("body", "Invalid JSON body")
	}
	return body, nil
}

// sharedDecimalNumber 限定十进制数字文本（可带小数/指数），不接受 NaN/Inf/十六进制/下划线。
var sharedDecimalNumber = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$`)

// sharedLaxIntStringPattern 是 Pydantic 字符串/query int 的形态：可选符号、十进制数字
// （可带数字间下划线）、可选的全零小数部分；不接受指数、尾随点或前导点。
var sharedLaxIntStringPattern = regexp.MustCompile(`^[+-]?\d(?:_?\d)*(?:\.0+)?$`)

// sharedParseLaxIntText 复刻 Pydantic 宽容整数：有限且无小数部分的数字文本转 int64。
// 空串、非数字、NaN/Inf、带小数部分的值一律拒绝。超出 int64 范围的正/负值饱和到边界，
// 让调用方仍能按范围校验返回 422。
func sharedParseLaxIntText(text string) (int64, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || !sharedDecimalNumber.MatchString(trimmed) {
		return 0, false
	}
	if parsed, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return parsed, true
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f >= float64(math.MaxInt64) {
		return math.MaxInt64, true
	}
	if f <= float64(math.MinInt64) {
		return math.MinInt64, true
	}
	return int64(f), true
}

// sharedParseLaxIntString 解析字符串/query 形态的 Pydantic 宽容整数。
func sharedParseLaxIntString(text string) (int64, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || !sharedLaxIntStringPattern.MatchString(trimmed) {
		return 0, false
	}
	cleaned := strings.ReplaceAll(trimmed, "_", "")
	if parsed, err := strconv.ParseInt(cleaned, 10, 64); err == nil {
		return parsed, true
	}
	f, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f >= float64(math.MaxInt64) {
		return math.MaxInt64, true
	}
	if f <= float64(math.MinInt64) {
		return math.MinInt64, true
	}
	return int64(f), true
}

// sharedParseIntField 解析整型 JSON 字段：接受整数/无小数有限浮点/数字字符串与布尔
// （Pydantic 宽容模式 true→1、false→0），拒绝 null、带小数、NaN/Inf、非数字与数组/对象。
func sharedParseIntField(raw json.RawMessage, field string) (int64, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, validationError(field, "Input should be a valid integer")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, validationError(field, "Input should be a valid integer")
	}
	switch value := v.(type) {
	case bool:
		if value {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if parsed, ok := sharedParseLaxIntText(value.String()); ok {
			return parsed, nil
		}
	case string:
		if parsed, ok := sharedParseLaxIntString(value); ok {
			return parsed, nil
		}
	}
	return 0, validationError(field, "Input should be a valid integer")
}

// sharedParseStringField 解析字符串 JSON 字段；null/非字符串均 422。
func sharedParseStringField(raw json.RawMessage, field string) (string, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return "", validationError(field, "Input should be a valid string")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", validationError(field, "Input should be a valid string")
	}
	return s, nil
}

// ---- 邀请 ----

func (s *Shared) createInvite(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	body, apiErr := sharedDecodeObject(c)
	if apiErr != nil {
		return apiErr
	}
	role := ledger.RoleEditor
	if raw, ok := body["role"]; ok {
		value, apiErr := sharedParseStringField(raw, "role")
		if apiErr != nil {
			return apiErr
		}
		if value != ledger.RoleEditor {
			return validationError("role", "Input should be 'editor'")
		}
		role = value
	}
	expiresInHours := int64(24)
	if raw, ok := body["expires_in_hours"]; ok {
		value, apiErr := sharedParseIntField(raw, "expires_in_hours")
		if apiErr != nil {
			return apiErr
		}
		if value < 1 {
			return validationError("expires_in_hours", "Input should be greater than or equal to 1")
		}
		if value > 168 {
			return validationError("expires_in_hours", "Input should be less than or equal to 168")
		}
		expiresInHours = value
	}
	created, err := s.svc.CreateInvite(c.Context(), userID, c.Params("ledger_external_id"),
		ledger.CreateInviteInput{Role: role, ExpiresInHours: int(expiresInHours)})
	if err != nil {
		return s.sharedError(err)
	}
	created.ShareURL = inviteShareURL(c, s.auth.cfg.InviteShareOrigin, created.Code)
	return httpx.JSON(c, http.StatusCreated, created)
}

func (s *Shared) listInvites(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	items, err := s.svc.ListInvites(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return s.sharedError(err)
	}
	for i := range items {
		items[i].ShareURL = inviteShareURL(c, s.auth.cfg.InviteShareOrigin, items[i].Code)
	}
	return httpx.JSON(c, http.StatusOK, items)
}

func (s *Shared) revokeInvite(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	if err := s.svc.RevokeInvite(c.Context(), userID, c.Params("ledger_external_id"), c.Params("code")); err != nil {
		return s.sharedError(err)
	}
	c.Status(http.StatusNoContent)
	return nil
}

func (s *Shared) previewInvite(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := s.svc.PreviewInvite(c.Context(), userID, clientIP(c), c.Params("code"))
	if err != nil {
		return s.sharedError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Shared) acceptInvite(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	accepted, err := s.svc.AcceptInvite(c.Context(), userID, clientIP(c), c.Params("code"))
	if err != nil {
		return s.sharedError(err)
	}
	s.broadcastToLedger(c.Context(), accepted.LedgerID, map[string]any{
		"type":        "member_change",
		"ledgerId":    accepted.LedgerExternalID,
		"changeType":  "joined",
		"userId":      userID,
		"displayName": accepted.DisplayName,
		"role":        accepted.Role,
	})
	return httpx.JSON(c, http.StatusOK, accepted)
}

// ---- 成员 ----

func (s *Shared) listMembers(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	items, err := s.svc.ListMembers(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return s.sharedError(err)
	}
	return httpx.JSON(c, http.StatusOK, items)
}

func (s *Shared) updateMemberRole(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	body, apiErr := sharedDecodeObject(c)
	if apiErr != nil {
		return apiErr
	}
	rawRole, ok := body["role"]
	if !ok {
		return validationError("role", "Field required")
	}
	role, apiErr := sharedParseStringField(rawRole, "role")
	if apiErr != nil {
		return apiErr
	}
	if role != ledger.RoleEditor {
		return validationError("role", "Input should be 'editor'")
	}
	ledgerExternal := c.Params("ledger_external_id")
	targetUserID := c.Params("user_id")
	change, err := s.svc.UpdateMemberRole(c.Context(), userID, ledgerExternal, targetUserID, role)
	if err != nil {
		return s.sharedError(err)
	}
	s.broadcastToLedger(c.Context(), change.LedgerID, map[string]any{
		"type":       "member_change",
		"ledgerId":   ledgerExternal,
		"changeType": "role_changed",
		"userId":     targetUserID,
		"newRole":    role,
	})
	return httpx.JSON(c, http.StatusOK, change.Member)
}

func (s *Shared) removeMember(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	removed, err := s.svc.RemoveMember(c.Context(), userID, c.Params("ledger_external_id"), c.Params("user_id"))
	if err != nil {
		return s.sharedError(err)
	}
	s.broadcastToLedger(c.Context(), removed.LedgerID, map[string]any{
		"type":       "member_change",
		"ledgerId":   removed.LedgerExternalID,
		"changeType": "removed",
		"userId":     removed.RemovedUserID,
		"isSelf":     removed.IsSelf,
	}, removed.RemovedUserID)
	c.Status(http.StatusNoContent)
	return nil
}

func (s *Shared) transferOwnership(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	body, apiErr := sharedDecodeObject(c)
	if apiErr != nil {
		return apiErr
	}
	rawTarget, ok := body["new_owner_user_id"]
	if !ok {
		return validationError("new_owner_user_id", "Field required")
	}
	target, apiErr := sharedParseStringField(rawTarget, "new_owner_user_id")
	if apiErr != nil {
		return apiErr
	}
	if runeLen(target) == 0 {
		return validationError("new_owner_user_id", "String should have at least 1 character")
	}
	transfer, err := s.svc.TransferOwnership(c.Context(), userID, c.Params("ledger_external_id"), target)
	if err != nil {
		return s.sharedError(err)
	}
	// 所有权转移不写 change_log，不会改变 /sync/full 的 version；在返回响应
	// 与广播之前主动失效该账本缓存，避免新 owner/旧 owner 复用旧 owner 视图。
	for _, hook := range s.ownershipHooks {
		if hook != nil {
			hook(transfer.LedgerID)
		}
	}
	for _, ev := range []struct {
		userID string
		role   string
	}{
		{transfer.ToUserID, ledger.RoleOwner},
		{transfer.FromUserID, ledger.RoleEditor},
	} {
		s.broadcastToLedger(c.Context(), transfer.LedgerID, map[string]any{
			"type":       "member_change",
			"ledgerId":   transfer.LedgerExternalID,
			"changeType": "role_changed",
			"userId":     ev.userID,
			"newRole":    ev.role,
		})
	}
	return httpx.JSON(c, http.StatusOK, transfer.Members)
}

// ---- 共享资源 / 成员统计 ----

func (s *Shared) sharedResources(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := s.svc.SharedResources(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return s.sharedError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Shared) memberStats(c fiber.Ctx) error {
	userID, err := s.currentUserID(c)
	if err != nil {
		return err
	}
	scope := aggregate.ScopeMonth
	if sharedQueryHas(c, "scope") {
		scope = sharedQueryString(c, "scope")
		switch scope {
		case aggregate.ScopeMonth, aggregate.ScopeYear, aggregate.ScopeAll:
		default:
			return sharedQueryValidationError("scope", "Input should be 'month', 'year' or 'all'")
		}
	}
	var period *string
	if sharedQueryHas(c, "period") {
		value := sharedQueryString(c, "period")
		period = &value
	}
	tzOffset := int64(0)
	if sharedQueryHas(c, "tz_offset_minutes") {
		value, ok := sharedParseLaxIntString(sharedQueryString(c, "tz_offset_minutes"))
		if !ok {
			return sharedQueryValidationError("tz_offset_minutes", "Input should be a valid integer")
		}
		if value < -720 || value > 840 {
			return sharedQueryValidationError("tz_offset_minutes", "Input should be greater than or equal to -720 and less than or equal to 840")
		}
		tzOffset = value
	}
	out, err := s.svc.MemberStats(c.Context(), userID, c.Params("ledger_external_id"), ledger.StatsFilter{
		Scope:           scope,
		Period:          period,
		TZOffsetMinutes: int(tzOffset),
	})
	if err != nil {
		return s.sharedError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}
