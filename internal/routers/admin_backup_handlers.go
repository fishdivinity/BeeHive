package routers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/backup"
	"github.com/fishdivinity/beehive/internal/httpx"
)

var backupRemoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func backupPathInt(c fiber.Ctx, name string) (int64, error) {
	raw := c.Params(name)
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, httpx.ValidationError([]any{map[string]any{
			"loc": []any{"path", name}, "msg": "Input should be a valid integer", "type": "int_parsing",
		}})
	}
	return v, nil
}

func backupBodyObject(c fiber.Ctx) (map[string]json.RawMessage, error) {
	var body map[string]json.RawMessage
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return nil, apiErr
	}
	if body == nil {
		body = map[string]json.RawMessage{}
	}
	return body, nil
}

func backupParseString(raw json.RawMessage, field string, minLen, maxLen int, pattern *regexp.Regexp, patternText string) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", validationError(field, "Input should be a valid string")
	}
	n := utf8.RuneCountInString(s)
	if n < minLen {
		if minLen == 1 {
			return "", validationError(field, "String should have at least 1 character")
		}
		return "", validationError(field, fmt.Sprintf("String should have at least %d characters", minLen))
	}
	if maxLen > 0 && n > maxLen {
		if maxLen == 1 {
			return "", validationError(field, "String should have at most 1 character")
		}
		return "", validationError(field, fmt.Sprintf("String should have at most %d characters", maxLen))
	}
	if pattern != nil && !pattern.MatchString(s) {
		return "", validationError(field, "String should match pattern '"+patternText+"'")
	}
	return s, nil
}

// backupParseBool 对齐 Pydantic v2 lax bool：bool；字符串 6+6 大小写不敏感精确 token；数值 0/1。
func backupParseBool(raw json.RawMessage, field string) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return false, validationError(field, "Input should be a valid boolean")
	}
	switch value := v.(type) {
	case bool:
		return value, nil
	case string:
		switch strings.ToLower(value) {
		case "1", "on", "t", "true", "y", "yes":
			return true, nil
		case "0", "off", "f", "false", "n", "no":
			return false, nil
		}
	case json.Number:
		if f, err := value.Float64(); err == nil {
			if f == 1 {
				return true, nil
			}
			if f == 0 {
				return false, nil
			}
		}
	}
	return false, validationError(field, "Input should be a valid boolean")
}

func backupCheckIntRange(v, min, max int64, field string) error {
	if v < min {
		return validationError(field, fmt.Sprintf("Input should be greater than or equal to %d", min))
	}
	if v > max {
		return validationError(field, fmt.Sprintf("Input should be less than or equal to %d", max))
	}
	return nil
}

// backupParseInt 对齐 Pydantic lax int（JSON 整数/整值浮点/数字字符串/布尔）。
func backupParseInt(raw json.RawMessage, field string, min, max int64) (int64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, validationError(field, "Input should be a valid integer")
	}
	var out int64
	switch value := v.(type) {
	case bool:
		if value {
			out = 1
		}
	case json.Number:
		text := value.String()
		if strings.ContainsAny(text, ".eE") {
			f, err := value.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return 0, validationError(field, "Input should be a valid integer")
			}
			if math.Trunc(f) != f {
				return 0, validationError(field, "Input should be a valid integer, got a number with a fractional part")
			}
			if f > float64(math.MaxInt64) || f < float64(math.MinInt64) {
				return 0, validationError(field, "Input should be a valid integer")
			}
			out = int64(f)
		} else {
			n, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return 0, validationError(field, "Input should be a valid integer")
			}
			out = n
		}
	case string:
		n, ok := sharedParseLaxIntString(value)
		if !ok {
			return 0, validationError(field, "Input should be a valid integer, unable to parse string as an integer")
		}
		out = n
	default:
		return 0, validationError(field, "Input should be a valid integer")
	}
	if err := backupCheckIntRange(out, min, max, field); err != nil {
		return 0, err
	}
	return out, nil
}

func backupParseStringMap(raw json.RawMessage, field string) (map[string]string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, validationError(field, "Input should be a valid dictionary")
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, validationError(field+"."+k, "Input should be a valid string")
		}
		out[k] = s
	}
	return out, nil
}

func backupParseIntList(raw json.RawMessage, field string, minItems int) ([]int64, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, validationError(field, "Input should be a valid list")
	}
	if minItems > 0 && len(items) < minItems {
		return nil, validationError(field, fmt.Sprintf("List should have at least %d item after validation, not %d", minItems, len(items)))
	}
	out := make([]int64, 0, len(items))
	for i, item := range items {
		v, err := backupParseInt(item, fmt.Sprintf("%s.%d", field, i), math.MinInt64, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func backupQueryInt64(c fiber.Ctx, key string, def int64) (int64, bool, error) {
	if !sharedQueryHas(c, key) {
		return def, false, nil
	}
	raw := sharedQueryString(c, key)
	n, ok := sharedParseLaxIntString(raw)
	if !ok {
		return 0, true, adminQueryError(key, "Input should be a valid integer")
	}
	return n, true, nil
}

// ---- remotes ----

func (s *Admin) listBackupRemotes(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	out, err := s.backup.ListRemotes(c.Context(), actor.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) createBackupRemote(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	body, apiErr := backupBodyObject(c)
	if apiErr != nil {
		return apiErr
	}
	rawName, ok := body["name"]
	if !ok {
		return validationError("name", "Field required")
	}
	name, err := backupParseString(rawName, "name", 1, 64, backupRemoteNamePattern, `^[A-Za-z0-9_\-]+$`)
	if err != nil {
		return err
	}
	rawBackend, ok := body["backend_type"]
	if !ok {
		return validationError("backend_type", "Field required")
	}
	backendType, err := backupParseString(rawBackend, "backend_type", 1, 32, nil, "")
	if err != nil {
		return err
	}
	cfg := map[string]string{}
	if rawCfg, present := body["config"]; present {
		cfg, err = backupParseStringMap(rawCfg, "config")
		if err != nil {
			return err
		}
	}
	encrypted := false
	if rawEnc, present := body["encrypted"]; present {
		encrypted, err = backupParseBool(rawEnc, "encrypted")
		if err != nil {
			return err
		}
	}
	var agePassphrase *string
	if rawAge, present := body["age_passphrase"]; present && !isJSONNull(rawAge) {
		var v string
		if err := json.Unmarshal(rawAge, &v); err != nil {
			return validationError("age_passphrase", "Input should be a valid string")
		}
		agePassphrase = &v
	}
	out, err := s.backup.CreateRemote(c.Context(), actor.ID, backup.RemoteCreateInput{
		Name: name, BackendType: backendType, Config: cfg, Encrypted: encrypted, AgePassphrase: agePassphrase,
	})
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusCreated, out)
}

func (s *Admin) updateBackupRemote(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	body, apiErr := backupBodyObject(c)
	if apiErr != nil {
		return apiErr
	}
	in := backup.RemoteUpdateInput{}
	if rawCfg, present := body["config"]; present && !isJSONNull(rawCfg) {
		cfg, err := backupParseStringMap(rawCfg, "config")
		if err != nil {
			return err
		}
		in.Config = &cfg
	}
	if rawAge, present := body["age_passphrase"]; present && !isJSONNull(rawAge) {
		var v string
		if err := json.Unmarshal(rawAge, &v); err != nil {
			return validationError("age_passphrase", "Input should be a valid string")
		}
		in.AgePassphrase = &v
	}
	if rawEnc, present := body["encrypted"]; present && !isJSONNull(rawEnc) {
		v, err := backupParseBool(rawEnc, "encrypted")
		if err != nil {
			return err
		}
		in.Encrypted = &v
	}
	out, err := s.backup.UpdateRemote(c.Context(), actor.ID, id, in)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) deleteBackupRemote(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	if err := s.backup.DeleteRemote(c.Context(), actor.ID, id); err != nil {
		return err
	}
	c.Status(http.StatusNoContent)
	return nil
}

func (s *Admin) revealBackupRemote(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	out, err := s.backup.RevealRemote(c.Context(), actor.ID, id)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) testBackupRemote(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	out, err := s.backup.TestRemote(c.Context(), actor.ID, id)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) backupRcloneConfig(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	text, err := s.backup.ReadRcloneConfig(c.Context(), actor.ID)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, "text/plain; charset=utf-8")
	c.Set(fiber.HeaderContentDisposition, `attachment; filename="rclone.conf"`)
	return c.Status(http.StatusOK).SendString(text)
}

// ---- schedules ----

func (s *Admin) listBackupSchedules(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	out, err := s.backup.ListSchedules(c.Context(), actor.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) createBackupSchedule(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	body, apiErr := backupBodyObject(c)
	if apiErr != nil {
		return apiErr
	}
	rawName, ok := body["name"]
	if !ok {
		return validationError("name", "Field required")
	}
	name, err := backupParseString(rawName, "name", 1, 128, nil, "")
	if err != nil {
		return err
	}
	rawCron, ok := body["cron_expr"]
	if !ok {
		return validationError("cron_expr", "Field required")
	}
	cronExpr, err := backupParseString(rawCron, "cron_expr", 1, 64, nil, "")
	if err != nil {
		return err
	}
	retentionDays := int64(30)
	if raw, present := body["retention_days"]; present {
		retentionDays, err = backupParseInt(raw, "retention_days", 1, 3650)
		if err != nil {
			return err
		}
	}
	includeAttachments := true
	if raw, present := body["include_attachments"]; present {
		includeAttachments, err = backupParseBool(raw, "include_attachments")
		if err != nil {
			return err
		}
	}
	enabled := true
	if raw, present := body["enabled"]; present {
		enabled, err = backupParseBool(raw, "enabled")
		if err != nil {
			return err
		}
	}
	rawIDs, ok := body["remote_ids"]
	if !ok {
		return validationError("remote_ids", "Field required")
	}
	remoteIDs, err := backupParseIntList(rawIDs, "remote_ids", 1)
	if err != nil {
		return err
	}
	out, err := s.backup.CreateSchedule(c.Context(), actor.ID, backup.ScheduleCreateInput{
		Name: name, CronExpr: cronExpr, RetentionDays: retentionDays,
		IncludeAttachments: includeAttachments, Enabled: enabled, RemoteIDs: remoteIDs,
	})
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusCreated, out)
}

func (s *Admin) updateBackupSchedule(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	body, apiErr := backupBodyObject(c)
	if apiErr != nil {
		return apiErr
	}
	in := backup.ScheduleUpdateInput{}
	if raw, present := body["name"]; present && !isJSONNull(raw) {
		v, err := backupParseString(raw, "name", 1, 128, nil, "")
		if err != nil {
			return err
		}
		in.Name = &v
	}
	if raw, present := body["cron_expr"]; present && !isJSONNull(raw) {
		v, err := backupParseString(raw, "cron_expr", 1, 64, nil, "")
		if err != nil {
			return err
		}
		in.CronExpr = &v
	}
	if raw, present := body["retention_days"]; present && !isJSONNull(raw) {
		v, err := backupParseInt(raw, "retention_days", 1, 3650)
		if err != nil {
			return err
		}
		in.RetentionDays = &v
	}
	if raw, present := body["include_attachments"]; present && !isJSONNull(raw) {
		v, err := backupParseBool(raw, "include_attachments")
		if err != nil {
			return err
		}
		in.IncludeAttachments = &v
	}
	if raw, present := body["enabled"]; present && !isJSONNull(raw) {
		v, err := backupParseBool(raw, "enabled")
		if err != nil {
			return err
		}
		in.Enabled = &v
	}
	if raw, present := body["remote_ids"]; present && !isJSONNull(raw) {
		v, err := backupParseIntList(raw, "remote_ids", 0)
		if err != nil {
			return err
		}
		in.RemoteIDs = &v
	}
	out, err := s.backup.UpdateSchedule(c.Context(), actor.ID, id, in)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) deleteBackupSchedule(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	if err := s.backup.DeleteSchedule(c.Context(), actor.ID, id); err != nil {
		return err
	}
	c.Status(http.StatusNoContent)
	return nil
}

func (s *Admin) runBackupScheduleNow(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	out, err := s.backup.RunScheduleNow(c.Context(), actor.ID, id)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusAccepted, out)
}

// ---- runs ----

func (s *Admin) listBackupRuns(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var scheduleID *int64
	if sharedQueryHas(c, "schedule_id") {
		raw := sharedQueryString(c, "schedule_id")
		v, ok := sharedParseLaxIntString(raw)
		if !ok {
			return adminQueryError("schedule_id", "Input should be a valid integer")
		}
		scheduleID = &v
	}
	limit, _, err := backupQueryInt64(c, "limit", 50)
	if err != nil {
		return err
	}
	if limit < 1 || limit > 200 {
		return adminQueryError("limit", "Input should be within range")
	}
	offset, _, err := backupQueryInt64(c, "offset", 0)
	if err != nil {
		return err
	}
	if offset < 0 {
		return adminQueryError("offset", "Input should be greater than or equal to 0")
	}
	items, total, err := s.backup.ListRuns(c.Context(), actor.ID, scheduleID, limit, offset)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"items": items, "total": total})
}

func (s *Admin) getBackupRun(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	out, err := s.backup.GetRun(c.Context(), actor.ID, id)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) prepareBackupRestore(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	id, err := backupPathInt(c, "id")
	if err != nil {
		return err
	}
	out, err := s.backup.PrepareRestore(c.Context(), actor.ID, id)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusAccepted, out)
}

func (s *Admin) listBackupRestores(c fiber.Ctx) error {
	if _, err := adminCurrentUser(c); err != nil {
		return err
	}
	items, err := s.backup.ListRestores(c.Context())
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"items": items})
}

func (s *Admin) getBackupRestore(c fiber.Ctx) error {
	if _, err := adminCurrentUser(c); err != nil {
		return err
	}
	runID, err := backupPathInt(c, "run_id")
	if err != nil {
		return err
	}
	out, err := s.backup.GetRestore(c.Context(), runID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) deleteBackupRestore(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	runID, err := backupPathInt(c, "run_id")
	if err != nil {
		return err
	}
	if err := s.backup.DeleteRestore(c.Context(), actor.ID, runID); err != nil {
		return err
	}
	c.Status(http.StatusNoContent)
	return nil
}
