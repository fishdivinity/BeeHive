package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func adminQueryError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"query", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func adminQueryInt(c fiber.Ctx, key string, def, min, max int) (int, *httpx.APIError) {
	if !sharedQueryHas(c, key) {
		return def, nil
	}
	value, ok := sharedParseLaxIntString(sharedQueryString(c, key))
	if !ok {
		return 0, adminQueryError(key, "Input should be a valid integer")
	}
	if value < int64(min) {
		return 0, adminQueryError(key, "Input should be greater than or equal to "+itoaTest(min))
	}
	if value > int64(max) {
		return 0, adminQueryError(key, "Input should be less than or equal to "+itoaTest(max))
	}
	return int(value), nil
}

func adminQueryBool(c fiber.Ctx, key string, def bool) (bool, *httpx.APIError) {
	if !sharedQueryHas(c, key) {
		return def, nil
	}
	raw := sharedQueryString(c, key)
	// Pydantic v2 bool：大小写不敏感精确 token，不 trim。
	switch strings.ToLower(raw) {
	case "1", "on", "t", "true", "y", "yes":
		return true, nil
	case "0", "off", "f", "false", "n", "no":
		return false, nil
	default:
		return false, adminQueryError(key, "Input should be a valid boolean")
	}
}

func adminCurrentUser(c fiber.Ctx) (*store.User, error) {
	user, ok := CurrentUser(c)
	if !ok || user == nil {
		return nil, unauthenticatedError()
	}
	return user, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// ---- users ----

func (s *Admin) listUsers(c fiber.Ctx) error {
	q := readQueryString(c, "q")
	status := "enabled"
	if sharedQueryHas(c, "status") {
		status = sharedQueryString(c, "status")
	}
	switch status {
	case "enabled", "disabled", "all":
	default:
		return adminQueryError("status", "Input should be 'enabled', 'disabled' or 'all'")
	}
	limit, apiErr := adminQueryInt(c, "limit", 100, 1, 500)
	if apiErr != nil {
		return apiErr
	}
	offset, apiErr := adminQueryInt(c, "offset", 0, 0, int(^uint(0)>>1))
	if apiErr != nil {
		return apiErr
	}
	out, err := s.svc.ListUsers(c.Context(), q, status, limit, offset)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) patchUser(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	input := admin.PatchUserInput{}
	if rawEmail, ok := body["email"]; ok && !isJSONNull(rawEmail) {
		var email string
		if err := json.Unmarshal(rawEmail, &email); err != nil {
			return validationError("email", "Input should be a valid string")
		}
		input.Email = &email
	}
	if rawEnabled, ok := body["is_enabled"]; ok && !isJSONNull(rawEnabled) {
		enabled, err := backupParseBool(rawEnabled, "is_enabled")
		if err != nil {
			return err
		}
		input.IsEnabled = &enabled
	}
	out, err := s.svc.PatchUser(c.Context(), actor, c.Params("user_id"), input)
	if err != nil {
		return err
	}
	if input.IsEnabled != nil && !*input.IsEnabled && s.hub != nil {
		s.hub.CloseUser(c.Params("user_id"))
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) changeUserPassword(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var body struct {
		AdminPassword *string `json:"admin_password"`
		NewPassword   *string `json:"new_password"`
	}
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	if body.AdminPassword == nil {
		return validationError("admin_password", "Field required")
	}
	if *body.AdminPassword == "" {
		return validationError("admin_password", "String should have at least 1 character")
	}
	if body.NewPassword == nil {
		return validationError("new_password", "Field required")
	}
	if utf8.RuneCountInString(*body.NewPassword) < 6 {
		return validationError("new_password", "String should have at least 6 characters")
	}
	out, err := s.svc.ChangeUserPassword(c.Context(), actor, c.Params("user_id"), *body.AdminPassword, *body.NewPassword)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) deleteUser(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	out, err := s.svc.DeleteUser(c.Context(), actor, c.Params("user_id"))
	if err != nil {
		return err
	}
	if s.hub != nil {
		s.hub.CloseUser(c.Params("user_id"))
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) createUser(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	emailRaw, ok := body["email"]
	if !ok {
		return validationError("email", "Field required")
	}
	var email string
	if isJSONNull(emailRaw) || json.Unmarshal(emailRaw, &email) != nil {
		return validationError("email", "Input should be a valid string")
	}
	passwordRaw, ok := body["password"]
	if !ok {
		return validationError("password", "Field required")
	}
	var password string
	if isJSONNull(passwordRaw) || json.Unmarshal(passwordRaw, &password) != nil {
		return validationError("password", "Input should be a valid string")
	}
	if utf8.RuneCountInString(password) < 6 {
		return validationError("password", "String should have at least 6 characters")
	}
	normalizedEmail, apiErr := normalizeEmail(email)
	if apiErr != nil {
		return apiErr
	}
	requestedIsAdmin := false
	if raw, present := body["is_admin"]; present {
		v, err := backupParseBool(raw, "is_admin")
		if err != nil {
			return err
		}
		requestedIsAdmin = v
	}
	isEnabled := true
	if raw, present := body["is_enabled"]; present {
		v, err := backupParseBool(raw, "is_enabled")
		if err != nil {
			return err
		}
		isEnabled = v
	}
	out, err := s.svc.CreateUser(c.Context(), actor, normalizedEmail, password, requestedIsAdmin, isEnabled)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusCreated, out)
}

func (s *Admin) overview(c fiber.Ctx) error {
	out, err := s.svc.Overview(c.Context())
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

// ---- data cleanup ----

func (s *Admin) dataCleanupScan(c fiber.Ctx) error {
	report, err := s.svc.Scan(c.Context())
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, report)
}

func parseCleanupRecords(c fiber.Ctx) ([]admin.OrphanRecord, error) {
	var body struct {
		Records []map[string]json.RawMessage `json:"records"`
	}
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return nil, apiErr
	}
	if body.Records == nil {
		return nil, validationError("records", "Field required")
	}
	out := make([]admin.OrphanRecord, 0, len(body.Records))
	for i, raw := range body.Records {
		prefix := "records." + itoaTest(i) + "."
		required := func(field string) (string, error) {
			value, ok := raw[field]
			if !ok || isJSONNull(value) {
				return "", validationError("records", "Field required: "+prefix+field)
			}
			var s string
			if err := json.Unmarshal(value, &s); err != nil {
				return "", validationError("records", "Input should be a valid string: "+prefix+field)
			}
			return s, nil
		}
		record := admin.OrphanRecord{CanClean: true}
		var err error
		if record.Type, err = required("type"); err != nil {
			return nil, err
		}
		if record.Title, err = required("title"); err != nil {
			return nil, err
		}
		if record.Subtitle, err = required("subtitle"); err != nil {
			return nil, err
		}
		optionalString := func(field string) (*string, error) {
			value, ok := raw[field]
			if !ok || isJSONNull(value) {
				return nil, nil
			}
			var s string
			if err := json.Unmarshal(value, &s); err != nil {
				return nil, validationError("records", "Input should be a valid string: "+prefix+field)
			}
			return &s, nil
		}
		if record.UserID, err = optionalString("user_id"); err != nil {
			return nil, err
		}
		if record.RowID, err = optionalString("row_id"); err != nil {
			return nil, err
		}
		if record.SyncID, err = optionalString("sync_id"); err != nil {
			return nil, err
		}
		if record.FilePath, err = optionalString("file_path"); err != nil {
			return nil, err
		}
		if value, ok := raw["size_bytes"]; ok && !isJSONNull(value) {
			size, apiErr := sharedParseIntField(value, prefix+"size_bytes")
			if apiErr != nil {
				return nil, apiErr
			}
			record.SizeBytes = &size
		}
		if value, ok := raw["can_clean"]; ok {
			canClean, err := backupParseBool(value, prefix+"can_clean")
			if err != nil {
				return nil, err
			}
			record.CanClean = canClean
		}
		if value, ok := raw["extra"]; ok && !isJSONNull(value) {
			var extra map[string]any
			if err := json.Unmarshal(value, &extra); err != nil {
				return nil, validationError("records", "Input should be a valid dictionary: "+prefix+"extra")
			}
			record.Extra = extra
		}
		out = append(out, record)
	}
	return out, nil
}

func itoaTest(v int) string {
	return strconv.Itoa(v)
}

func (s *Admin) dataCleanupClean(c fiber.Ctx) error {
	records, err := parseCleanupRecords(c)
	if err != nil {
		return err
	}
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	result, err := s.svc.Clean(c.Context(), records, actor.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, result)
}

// ---- health / rag / devices / sync errors ----

func (s *Admin) health(c fiber.Ctx) error {
	online := 0
	if s.hub != nil {
		online = s.hub.OnlineUsers()
	}
	out, err := s.svc.Health(c.Context(), online)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) ragStatus(c fiber.Ctx) error {
	checkLatest, apiErr := adminQueryBool(c, "check_latest", false)
	if apiErr != nil {
		return apiErr
	}
	status, err := s.svc.RAGStatus(c.Context(), checkLatest)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, status)
}

func (s *Admin) ragRefresh(c fiber.Ctx) error {
	status, err := s.svc.RAGRefresh(c.Context())
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, status)
}

func (s *Admin) onlineDevices(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	out, err := s.svc.OnlineDevices(c.Context(), actor.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) listDevices(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	onlineOnly := false
	onlineOnly, apiErr := adminQueryBool(c, "online_only", false)
	if apiErr != nil {
		return apiErr
	}
	activeWithinDays, apiErr := adminQueryInt(c, "active_within_days", 30, 0, 3650)
	if apiErr != nil {
		return apiErr
	}
	limit, apiErr := adminQueryInt(c, "limit", 100, 1, 500)
	if apiErr != nil {
		return apiErr
	}
	offset, apiErr := adminQueryInt(c, "offset", 0, 0, int(^uint(0)>>1))
	if apiErr != nil {
		return apiErr
	}
	out, err := s.svc.ListDevices(c.Context(), actor.ID, actor.IsAdmin, admin.DeviceListFilter{
		Q:                readQueryString(c, "q"),
		UserID:           readQueryString(c, "user_id"),
		OnlineOnly:       onlineOnly,
		ActiveWithinDays: activeWithinDays,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) syncErrors(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	out, err := s.svc.SyncErrors(c.Context(), actor.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

// ---- backups ----

// backupSnapshotBodySlack 与路由层/服务层共用同一包装余量口径。
const backupSnapshotBodySlack int64 = admin.BackupUploadBodySlackBytes

// backupSnapshotUploadSem bounds snapshot upload parsing to one at a time per
// process so two large decoded object trees cannot coexist.
var backupSnapshotUploadSem = make(chan struct{}, 1)

// readBackupSnapshotBodyBounded 在 semaphore 内读取 snapshot 请求体：已缓冲的请求
// 直接检查长度；流式请求只读取 budget+1 字节，超限不会先把整包读入内存。
func readBackupSnapshotBodyBounded(c fiber.Ctx, budget int64) ([]byte, *httpx.APIError) {
	if stream := c.Request().BodyStream(); stream != nil {
		limit := budget + 1
		if limit <= 0 {
			limit = budget
		}
		data, err := io.ReadAll(io.LimitReader(stream, limit))
		if err != nil {
			return nil, validationError("body", "Invalid JSON body")
		}
		if int64(len(data)) > budget {
			return nil, httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
		}
		return data, nil
	}
	body := c.Request().Body()
	if int64(len(body)) > budget {
		return nil, httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
	}
	return body, nil
}

// decodeJSONObjectBytes 与 decodeJSONBody 保持相同的空体/非对象/坏 JSON 校验文案，
// 但消费已按预算读取的字节，避免再次从请求体读取。
func decodeJSONObjectBytes(raw []byte, dst any) *httpx.APIError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return validationError("body", "Field required")
	}
	if bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return validationError("body", "Input should be a valid JSON object")
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return validationError("body", "Invalid JSON body")
	}
	return nil
}

// decodeBackupSnapshotBodyFields 校验快照上传请求体是 JSON 对象，并返回指向 raw
// 的顶层字段切片。payload 可能有数十 MiB，不能经 map[string]json.RawMessage
// 解码后再复制一份；这里先用 json.Valid 按 encoding/json 语义完成整包语法校验，
// 再在已验证的文本上定位字段边界，字段值直接复用 raw 的底层数组。
func decodeBackupSnapshotBodyFields(raw []byte) (map[string]json.RawMessage, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, validationError("body", "Field required")
	}
	if bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return nil, validationError("body", "Input should be a valid JSON object")
	}
	if !json.Valid(trimmed) {
		return nil, validationError("body", "Invalid JSON body")
	}
	fields := make(map[string]json.RawMessage, 4)
	i := skipJSONSpace(trimmed, 1)
	if i < len(trimmed) && trimmed[i] == '}' {
		return fields, nil
	}
	for {
		if i >= len(trimmed) || trimmed[i] != '"' {
			return nil, validationError("body", "Invalid JSON body")
		}
		keyEnd := jsonStringEnd(trimmed, i)
		if keyEnd < 0 {
			return nil, validationError("body", "Invalid JSON body")
		}
		var key string
		if err := json.Unmarshal(trimmed[i:keyEnd], &key); err != nil {
			return nil, validationError("body", "Invalid JSON body")
		}
		i = skipJSONSpace(trimmed, keyEnd)
		if i >= len(trimmed) || trimmed[i] != ':' {
			return nil, validationError("body", "Invalid JSON body")
		}
		i = skipJSONSpace(trimmed, i+1)
		valueEnd := jsonValueEnd(trimmed, i)
		if valueEnd <= i {
			return nil, validationError("body", "Invalid JSON body")
		}
		fields[key] = json.RawMessage(trimmed[i:valueEnd])
		i = skipJSONSpace(trimmed, valueEnd)
		if i >= len(trimmed) {
			return nil, validationError("body", "Invalid JSON body")
		}
		switch trimmed[i] {
		case ',':
			i = skipJSONSpace(trimmed, i+1)
		case '}':
			return fields, nil
		default:
			return nil, validationError("body", "Invalid JSON body")
		}
	}
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// jsonStringEnd 返回 data[start] 处的 JSON 字符串闭合引号之后的位置；未闭合返回 -1。
func jsonStringEnd(data []byte, start int) int {
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

// jsonValueEnd 返回 data[start] 处已校验 JSON 值的结束位置。
func jsonValueEnd(data []byte, start int) int {
	if start >= len(data) {
		return -1
	}
	switch data[start] {
	case '"':
		return jsonStringEnd(data, start)
	case '{', '[':
		depth := 0
		for i := start; i < len(data); i++ {
			switch data[i] {
			case '"':
				end := jsonStringEnd(data, i)
				if end < 0 {
					return -1
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	default:
		for i := start; i < len(data); i++ {
			switch data[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i
			}
		}
		return -1
	}
}

func (s *Admin) uploadBackupDB(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	bodyBudget := s.svc.BackupUploadBodyBudget()
	if int64(c.Request().Header.ContentLength()) > bodyBudget {
		return httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
	}
	form, formErr := c.RequestCtx().Request.MultipartFormWithLimit(intLimitFromConfig(bodyBudget))
	if formErr != nil {
		if errors.Is(formErr, fasthttp.ErrBodyTooLarge) {
			return httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
		}
		return validationError("body", "Input should be a valid multipart form")
	}
	ledgerID, ok := formString(form, "ledger_id")
	if !ok {
		return validationError("ledger_id", "Field required")
	}
	fileHeader, apiErr := formFile(form, "file")
	if apiErr != nil {
		return apiErr
	}
	raw, tooLarge, apiErr := readUploadFileLimited(fileHeader, s.svc.BackupMaxUploadBytes())
	if apiErr != nil {
		return apiErr
	}
	if tooLarge {
		return httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
	}
	note, _ := formString(form, "note")
	metadata, _ := formString(form, "metadata")
	contentType := fileHeader.Header.Get("Content-Type")
	out, err := s.svc.UploadDB(c.Context(), actor, ledgerID, fileHeader.Filename, contentType, raw, note, metadata)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) uploadBackupSnapshot(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	// Reject oversized bodies before decoding JSON or constructing the payload
	// object tree. Content-Length covers normal clients without reading the
	// body; chunked requests are checked after the slot is acquired below.
	bodyBudget := s.svc.BackupUploadBodyBudget()
	if int64(c.Request().Header.ContentLength()) > bodyBudget {
		return httpx.NewError(http.StatusRequestEntityTooLarge, "Backup upload too large")
	}
	select {
	case backupSnapshotUploadSem <- struct{}{}:
		defer func() { <-backupSnapshotUploadSem }()
	default:
		return httpx.NewError(http.StatusTooManyRequests, "Backup upload already in progress")
	}
	rawBody, apiErr := readBackupSnapshotBodyBounded(c, bodyBudget)
	if apiErr != nil {
		return apiErr
	}
	body, apiErr := decodeBackupSnapshotBodyFields(rawBody)
	if apiErr != nil {
		return apiErr
	}
	rawLedger, ok := body["ledger_id"]
	if !ok {
		return validationError("ledger_id", "Field required")
	}
	var ledgerID string
	if isJSONNull(rawLedger) || json.Unmarshal(rawLedger, &ledgerID) != nil {
		return validationError("ledger_id", "Input should be a valid string")
	}
	rawPayload, ok := body["payload"]
	if !ok {
		return validationError("payload", "Field required")
	}
	if isJSONNull(rawPayload) {
		return validationError("payload", "Input should be a valid dictionary")
	}
	rawNote, hasNote := body["note"]
	rawMeta, hasMeta := body["metadata"]
	// 顶层字段切片都指向 rawBody；释放字段 map，只保留当前 payload 切片直到
	// 有序解码完成，避免其他字段与对象树同时存活。
	body = nil
	decodedPayload, payloadErr := pyjson.DecodeOrdered(rawPayload)
	rawPayload = nil
	payload, payloadOK := decodedPayload.(pyjson.Object)
	if payloadErr != nil || !payloadOK {
		return validationError("payload", "Input should be a valid dictionary")
	}
	var note *string
	if hasNote && !isJSONNull(rawNote) {
		var v string
		if err := json.Unmarshal(rawNote, &v); err != nil {
			return validationError("note", "Input should be a valid string")
		}
		note = &v
	}
	metadata := pyjson.Object{}
	if hasMeta {
		if isJSONNull(rawMeta) {
			return validationError("metadata", "Input should be a valid dictionary")
		}
		decodedMeta, metaErr := pyjson.DecodeOrdered(rawMeta)
		metaObj, metaOK := decodedMeta.(pyjson.Object)
		if metaErr != nil || !metaOK {
			return validationError("metadata", "Input should be a valid dictionary")
		}
		metadata = metaObj
	}
	out, err := s.svc.UploadSnapshot(c.Context(), actor, ledgerID, payload, note, metadata)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) listBackupArtifacts(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	ledgerID := readQueryString(c, "ledger_id")
	var kind *string
	if readQueryHas(c, "kind") {
		raw := readQueryString(c, "kind")
		if raw != "db" && raw != "snapshot" {
			return adminQueryError("kind", "Input should be 'db' or 'snapshot'")
		}
		kind = &raw
	}
	limit, apiErr := adminQueryInt(c, "limit", 100, 1, 500)
	if apiErr != nil {
		return apiErr
	}
	out, err := s.svc.ListArtifacts(c.Context(), actor, ledgerID, kind, limit)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) createBackup(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var body struct {
		LedgerID *string `json:"ledger_id"`
		Note     *string `json:"note"`
	}
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	if body.LedgerID == nil {
		return validationError("ledger_id", "Field required")
	}
	out, err := s.svc.CreateBackup(c.Context(), actor, *body.LedgerID, body.Note)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) restoreBackup(c fiber.Ctx) error {
	actor, err := adminCurrentUser(c)
	if err != nil {
		return err
	}
	var body struct {
		SnapshotID *string `json:"snapshot_id"`
		DeviceID   *string `json:"device_id"`
	}
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	if body.SnapshotID == nil {
		return validationError("snapshot_id", "Field required")
	}
	out, err := s.svc.RestoreBackup(c.Context(), actor, *body.SnapshotID, body.DeviceID)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}

// ---- logs / debug snapshot ----

func (s *Admin) readLogs(c fiber.Ctx) error {
	limit, apiErr := adminQueryInt(c, "limit", 200, 1, 1000)
	if apiErr != nil {
		return apiErr
	}
	var since *int64
	if sharedQueryHas(c, "since_seq") {
		value, ok := sharedParseLaxIntString(sharedQueryString(c, "since_seq"))
		if !ok {
			return adminQueryError("since_seq", "Input should be a valid integer")
		}
		if value < 0 {
			return adminQueryError("since_seq", "Input should be greater than or equal to 0")
		}
		v := value
		since = &v
	}
	source := readQueryString(c, "source")
	var sources []string
	if source != "" {
		for part := range strings.SplitSeq(source, ",") {
			if strings.TrimSpace(part) != "" {
				sources = append(sources, part)
			}
		}
	}
	query := loggingring.Query{
		Limit:    limit,
		Level:    readQueryString(c, "level"),
		Q:        readQueryString(c, "q"),
		SinceSeq: since,
		Sources:  sources,
	}
	out := s.svc.Logs(query)
	return httpx.JSON(c, http.StatusOK, out)
}

func (s *Admin) debugSnapshot(c fiber.Ctx) error {
	recentChanges, apiErr := adminQueryInt(c, "recent_changes", 20, 1, 100)
	if apiErr != nil {
		return apiErr
	}
	out, err := s.svc.DebugSnapshot(c.Context(), c.Params("ledger_external_id"), recentChanges)
	if err != nil {
		return err
	}
	return httpx.JSON(c, http.StatusOK, out)
}
