package routers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/write"
)

const (
	maxImportMultipartOverhead = 1 << 20
	maxImportMultipartBytes    = importdata.MaxFileBytes + maxImportMultipartOverhead
	maxImportFieldBytes        = 64 << 10
	maxImportFields            = 64
)

var errImportPartTooLarge = errors.New("import multipart part too large")

type importUpload struct {
	fileName string
	data     []byte
	fields   map[string]string
}

func (s *Import) internalError(op string, err error) *httpx.APIError {
	if s.logger != nil {
		s.logger.Error("导入端点内部错误", "op", op, "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

func (s *Import) currentUserID(c fiber.Ctx) (string, *httpx.APIError) {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return "", unauthenticatedError()
	}
	return authCtx.User.ID, nil
}

func rawIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func (s *Import) resolveLedger(ctx context.Context, userID, externalID string) (*write.ImportLedgerInfo, *httpx.APIError) {
	info, err := s.engine.ResolveImportLedger(ctx, userID, externalID)
	if err != nil {
		if errors.Is(err, write.ErrLedgerNotFound) {
			return nil, importdata.ErrImportLedgerNotFound()
		}
		return nil, s.internalError("resolve ledger", err)
	}
	return info, nil
}

func (s *Import) parseUploadTimezone(formHasValue bool, raw string) (*int, *httpx.APIError) {
	if !formHasValue {
		return nil, nil
	}
	parsed, ok := sharedParseLaxIntString(raw)
	if !ok || parsed < -1<<31 || parsed > 1<<31-1 {
		return nil, validationError("tz_offset_minutes", "Input should be a valid integer")
	}
	v := int(parsed)
	return &v, nil
}

func (s *Import) upload(c fiber.Ctx) error {
	userID, apiErr := s.currentUserID(c)
	if apiErr != nil {
		return apiErr
	}
	up, apiErr := s.parseUpload(c)
	if apiErr != nil {
		return apiErr
	}
	var targetExtID *string
	if raw, ok := up.fields["target_ledger_id"]; ok {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			targetExtID = &trimmed
		}
	}
	rawTZ, hasTZ := up.fields["tz_offset_minutes"]
	tzOffset, apiErr := s.parseUploadTimezone(hasTZ, rawTZ)
	if apiErr != nil {
		return apiErr
	}
	payload := up.data
	if len(payload) == 0 {
		return importdata.ErrUploadEmptyFile()
	}

	filenameLower := strings.ToLower(up.fileName)
	isXLSX := strings.HasSuffix(filenameLower, ".xlsx") || bytes.HasPrefix(payload, []byte{0x50, 0x4B, 0x03, 0x04})
	var data *importdata.ImportData
	if isXLSX {
		parsed, err := importdata.ParseExcelBytes(payload)
		if err != nil {
			return s.internalError("parse xlsx", err)
		}
		data = parsed
	} else {
		text, err := importdata.DecodeTextBytes(payload)
		if err != nil {
			return importdata.ErrUploadDecodeFailed()
		}
		parsed, err := importdata.ParseCSVTextChecked(text)
		if err != nil {
			if errors.Is(err, importdata.ErrCSVTooManyRows) {
				return importdata.ErrUploadTooManyRows()
			}
			if limitErr, ok := errors.AsType[*importdata.CSVLimitError](err); ok {
				return importdata.ErrUploadParseLimitExceeded(limitErr.Kind, limitErr.Limit)
			}
			return s.internalError("parse csv", err)
		}
		data = parsed
	}
	if len(data.Rows) == 0 {
		return importdata.ErrUploadNoRows()
	}
	if len(data.Rows) > importdata.MaxRowCount {
		return importdata.ErrUploadTooManyRows()
	}
	data.SuggestedMapping.TZOffsetMinutes = tzOffset

	if targetExtID != nil {
		if _, apiErr := s.resolveLedger(c.Context(), userID, *targetExtID); apiErr != nil {
			return apiErr
		}
	}

	dedupStrategy := importdata.DefaultDedupStrategy
	autoTagNames := []string{}
	token, expiresAt, err := s.cache.SaveTokenData(userID, data, data.SuggestedMapping, targetExtID, dedupStrategy, autoTagNames)
	if err != nil {
		if errors.Is(err, importdata.ErrTokenCacheBudget) {
			return importdata.ErrUploadPayloadTooLarge(s.cache.UserByteLimit())
		}
		return s.internalError("save import token", err)
	}

	var existing *importdata.ExistingSets
	if targetExtID != nil && *targetExtID != "" {
		_, sets, err := s.engine.ImportExistingSets(c.Context(), userID, *targetExtID)
		if err != nil {
			if errors.Is(err, write.ErrLedgerNotFound) {
				existing = importdata.EmptyExistingSets()
			} else {
				return s.internalError("load import existing sets", err)
			}
		} else {
			existing = sets
		}
	} else {
		existing = importdata.EmptyExistingSets()
	}
	summary := importdata.BuildSummary(token, expiresAt, data, data.SuggestedMapping, targetExtID, dedupStrategy, autoTagNames, existing)
	return httpx.JSON(c, http.StatusOK, summary)
}

// parseUpload 在解析 multipart 前先按端点上界检查声明的 Content-Length；
// 流式请求直接按 multipart 顺序读取并限制文件/non-file 分片，不先 ReadAll 整个请求。
func (s *Import) parseUpload(c fiber.Ctx) (*importUpload, *httpx.APIError) {
	contentLength := int64(c.ContentLength())
	if contentLength > maxImportMultipartBytes {
		return nil, importdata.ErrUploadFileTooLarge()
	}
	if stream := c.BodyStream(); stream != nil {
		return parseImportMultipartStream(stream, string(c.Request().Header.ContentType()), contentLength)
	}
	form, apiErr := parseMultipart(c)
	if apiErr != nil {
		return nil, apiErr
	}
	fh, apiErr := formFile(form, "file")
	if apiErr != nil {
		return nil, apiErr
	}
	data, apiErr := readFileHeaderBounded(fh)
	if apiErr != nil {
		return nil, apiErr
	}
	fields := map[string]string{}
	for _, key := range []string{"target_ledger_id", "tz_offset_minutes"} {
		if value, ok := formString(form, key); ok {
			fields[key] = value
		}
	}
	return &importUpload{fileName: fh.Filename, data: data, fields: fields}, nil
}

// parseImportMultipartStream 从流中解析导入表单：文件分片最多读 MaxFileBytes+1 字节，
// 其他分片与整体请求都有独立上限；超限在读完整个文件前返回 413。
func parseImportMultipartStream(r io.Reader, contentType string, contentLength int64) (*importUpload, *httpx.APIError) {
	if contentLength > maxImportMultipartBytes {
		return nil, importdata.ErrUploadFileTooLarge()
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.EqualFold(mediaType, "multipart/form-data") {
		return nil, validationError("body", "Input should be a valid multipart form")
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, validationError("body", "Input should be a valid multipart form")
	}
	limited := &io.LimitedReader{R: r, N: int64(maxImportMultipartBytes) + 1}
	reader := multipart.NewReader(limited, boundary)
	upload := &importUpload{fields: map[string]string{}}
	bodyError := func(readErr error) *httpx.APIError {
		if limited.N <= 0 || errors.Is(readErr, errImportPartTooLarge) {
			return importdata.ErrUploadFileTooLarge()
		}
		return validationError("body", "Input should be a valid multipart form")
	}
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, bodyError(err)
		}
		name := part.FormName()
		fileName := part.FileName()
		switch {
		case name == "file" && fileName != "":
			if upload.fileName == "" {
				data, readErr := readBoundedPart(part, importdata.MaxFileBytes)
				if readErr != nil {
					return nil, bodyError(readErr)
				}
				upload.fileName = fileName
				upload.data = data
			} else if _, readErr := io.Copy(io.Discard, part); readErr != nil {
				return nil, bodyError(readErr)
			}
		case name != "":
			if len(upload.fields) < maxImportFields {
				value, readErr := readBoundedPart(part, maxImportFieldBytes)
				if readErr != nil {
					return nil, bodyError(readErr)
				}
				if _, exists := upload.fields[name]; !exists {
					upload.fields[name] = string(value)
				}
			} else if _, readErr := io.Copy(io.Discard, part); readErr != nil {
				return nil, bodyError(readErr)
			}
		default:
			if _, readErr := io.Copy(io.Discard, part); readErr != nil {
				return nil, bodyError(readErr)
			}
		}
		_ = part.Close()
	}
	if limited.N <= 0 {
		return nil, importdata.ErrUploadFileTooLarge()
	}
	if upload.fileName == "" {
		return nil, validationError("file", "Field required")
	}
	return upload, nil
}

// readFileHeaderBounded 先按 multipart 头声明的大小判断，再用有界读取兜底，
// 超限时不会把完整文件读入内存。
func readFileHeaderBounded(fh *multipart.FileHeader) ([]byte, *httpx.APIError) {
	if fh == nil {
		return nil, validationError("file", "Input should be a valid file")
	}
	if fh.Size > importdata.MaxFileBytes {
		return nil, importdata.ErrUploadFileTooLarge()
	}
	f, err := fh.Open()
	if err != nil {
		return nil, validationError("file", "Input should be a valid file")
	}
	defer func() { _ = f.Close() }()
	data, err := readBoundedPart(f, importdata.MaxFileBytes)
	if err != nil {
		if errors.Is(err, errImportPartTooLarge) {
			return nil, importdata.ErrUploadFileTooLarge()
		}
		return nil, validationError("file", "Input should be a valid file")
	}
	return data, nil
}

// readBoundedPart 最多读取 limit+1 字节，多出的 1 字节用于区分恰好等于上限与超限。
func readBoundedPart(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errImportPartTooLarge
	}
	return data, nil
}

func parseFieldMappingPayload(raw json.RawMessage) (*importdata.FieldMappingPayload, *httpx.APIError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, validationError("mapping", "Input should be a valid dictionary or instance of FieldMappingPayload")
	}
	out := &importdata.FieldMappingPayload{}
	strPtrFields := []struct {
		key string
		dst **string
	}{
		{"tx_type", &out.TxType},
		{"amount", &out.Amount},
		{"happened_at", &out.HappenedAt},
		{"category_name", &out.CategoryName},
		{"subcategory_name", &out.SubcategoryName},
		{"account_name", &out.AccountName},
		{"from_account_name", &out.FromAccountName},
		{"to_account_name", &out.ToAccountName},
		{"note", &out.Note},
		{"currency", &out.Currency},
		{"datetime_format", &out.DatetimeFormat},
	}
	for _, item := range strPtrFields {
		rawField, ok := fields[item.key]
		if !ok {
			continue
		}
		if rawIsNull(rawField) {
			*item.dst = nil
			continue
		}
		value, apiErr := parseDTOString(rawField, item.key, fieldSpec{}, false)
		if apiErr != nil {
			return nil, withValidationLoc(apiErr, "body", "mapping", item.key)
		}
		v := value.(string)
		*item.dst = &v
	}
	if rawField, ok := fields["tags"]; ok {
		value, apiErr := parseDTOStringList(rawField, "tags", fieldSpec{}, false)
		if apiErr != nil {
			return nil, withValidationLoc(apiErr, "body", "mapping", "tags")
		}
		items := value.([]any)
		tags := make([]string, len(items))
		for i, item := range items {
			tags[i] = item.(string)
		}
		out.Tags = tags
	}
	if rawField, ok := fields["strip_currency_symbols"]; ok {
		value, apiErr := parseDTOBool(rawField, "strip_currency_symbols", fieldSpec{}, false)
		if apiErr != nil {
			return nil, withValidationLoc(apiErr, "body", "mapping", "strip_currency_symbols")
		}
		v := value.(bool)
		out.StripCurrencySymbols = &v
	}
	if rawField, ok := fields["expense_is_negative"]; ok {
		value, apiErr := parseDTOBool(rawField, "expense_is_negative", fieldSpec{}, false)
		if apiErr != nil {
			return nil, withValidationLoc(apiErr, "body", "mapping", "expense_is_negative")
		}
		v := value.(bool)
		out.ExpenseIsNegative = &v
	}
	if rawField, ok := fields["tz_offset_minutes"]; ok {
		if !rawIsNull(rawField) {
			value, apiErr := sharedParseIntField(rawField, "tz_offset_minutes")
			if apiErr != nil {
				return nil, withValidationLoc(apiErr, "body", "mapping", "tz_offset_minutes")
			}
			v := int(value)
			out.TZOffsetMinutes = &v
		}
	}
	return out, nil
}

func (s *Import) decodePreviewRequest(c fiber.Ctx) (*importdata.PreviewRequest, *httpx.APIError) {
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return nil, apiErr
	}
	req := &importdata.PreviewRequest{}
	if rawField, ok := body["mapping"]; ok {
		if !rawIsNull(rawField) {
			trimmed := bytes.TrimSpace(rawField)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				return nil, validationError("mapping", "Input should be a valid dictionary or instance of FieldMappingPayload")
			}
			mapping, apiErr := parseFieldMappingPayload(rawField)
			if apiErr != nil {
				return nil, apiErr
			}
			req.Mapping = mapping
		}
	}
	if rawField, ok := body["target_ledger_id"]; ok {
		if !rawIsNull(rawField) {
			value, apiErr := parseDTOString(rawField, "target_ledger_id", fieldSpec{}, false)
			if apiErr != nil {
				return nil, apiErr
			}
			v := value.(string)
			req.TargetLedgerID = &v
		}
	}
	if rawField, ok := body["dedup_strategy"]; ok {
		if !rawIsNull(rawField) {
			value, apiErr := parseDTOLiteral(rawField, "dedup_strategy",
				fieldSpec{enum: []string{"skip_duplicates", "insert_all"}}, false)
			if apiErr != nil {
				return nil, apiErr
			}
			v := value.(string)
			req.DedupStrategy = &v
		}
	}
	if rawField, ok := body["auto_tag_names"]; ok {
		if !rawIsNull(rawField) {
			value, apiErr := parseDTOStringList(rawField, "auto_tag_names", fieldSpec{}, false)
			if apiErr != nil {
				return nil, apiErr
			}
			items := value.([]any)
			tags := make([]string, len(items))
			for i, item := range items {
				tags[i] = item.(string)
			}
			req.AutoTagNames = &tags
		}
	}
	return req, nil
}

func (s *Import) loadExistingForSummary(c fiber.Ctx, userID string, target *string) (*importdata.ExistingSets, *httpx.APIError) {
	if target == nil || *target == "" {
		return importdata.EmptyExistingSets(), nil
	}
	_, sets, err := s.engine.ImportExistingSets(c.Context(), userID, *target)
	if err != nil {
		if errors.Is(err, write.ErrLedgerNotFound) {
			return importdata.EmptyExistingSets(), nil
		}
		return nil, s.internalError("load preview existing sets", err)
	}
	return sets, nil
}

func (s *Import) preview(c fiber.Ctx) error {
	userID, apiErr := s.currentUserID(c)
	if apiErr != nil {
		return apiErr
	}
	// 对齐上游 FastAPI：PreviewRequest 校验先于 handler 内的 token 查询，
	// 非法 body 即使 token 未知/过期也返回 422。
	req, apiErr := s.decodePreviewRequest(c)
	if apiErr != nil {
		return apiErr
	}
	token := c.Params("token")
	entry := s.cache.GetTokenData(token, userID)
	if entry == nil {
		return importdata.ErrImportTokenExpired()
	}
	newMapping := entry.Mapping
	if req.Mapping != nil {
		newMapping = req.Mapping.ToInternal()
	}
	newTarget := entry.TargetLedgerID
	if req.TargetLedgerID != nil {
		v := *req.TargetLedgerID
		newTarget = &v
	}
	newDedup := entry.DedupStrategy
	if req.DedupStrategy != nil {
		newDedup = *req.DedupStrategy
	}
	newAutoTags := entry.AutoTagNames
	if req.AutoTagNames != nil {
		newAutoTags = append([]string{}, (*req.AutoTagNames)...)
	}
	if newTarget != nil && *newTarget != "" {
		externalID := *newTarget
		if _, apiErr := s.resolveLedger(c.Context(), userID, externalID); apiErr != nil {
			return apiErr
		}
	}
	s.cache.UpdateToken(token, userID, importdata.TokenUpdate{
		Mapping:        &newMapping,
		TargetSet:      true,
		TargetLedgerID: newTarget,
		DedupStrategy:  &newDedup,
		AutoTagSet:     true,
		AutoTagNames:   newAutoTags,
	})
	existing, apiErr := s.loadExistingForSummary(c, userID, newTarget)
	if apiErr != nil {
		return apiErr
	}
	summary := importdata.BuildSummary(token, s.cache.ExpiresAtFor(), entry.Data, newMapping, newTarget, newDedup, newAutoTags, existing)
	return httpx.JSON(c, http.StatusOK, summary)
}

func (s *Import) execute(c fiber.Ctx) error {
	userID, apiErr := s.currentUserID(c)
	if apiErr != nil {
		return apiErr
	}
	ctx := c.Context()
	token := c.Params("token")
	entry := s.cache.GetTokenData(token, userID)
	if entry == nil {
		return importdata.ErrImportTokenExpired()
	}
	unlock := s.lockToken(token)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(unlock) }
	transferred := false
	defer func() {
		if !transferred {
			release()
		}
	}()
	// 并发第二请求在首请求完成后重新读取，已消费 → 410。
	entry = s.cache.GetTokenData(token, userID)
	if entry == nil {
		return importdata.ErrImportTokenExpired()
	}
	if entry.TargetLedgerID == nil || *entry.TargetLedgerID == "" {
		return importdata.ErrImportNoTargetLedger()
	}
	if _, apiErr := s.resolveLedger(ctx, userID, *entry.TargetLedgerID); apiErr != nil {
		return apiErr
	}
	txs, errorsList, _ := importdata.ApplyMapping(entry.Data.Rows, entry.Mapping)
	if len(errorsList) > 0 {
		frame, err := importdata.PreflightErrorEvent(errorsList[0], len(errorsList))
		if err != nil {
			return s.internalError("encode preflight error", err)
		}
		c.Set("Content-Type", "text/event-stream; charset=utf-8")
		c.Status(http.StatusOK)
		return c.SendStreamWriter(func(w *bufio.Writer) {
			if _, werr := w.Write(frame); werr != nil {
				return
			}
			_ = w.Flush()
		})
	}

	c.Set("Content-Type", "text/event-stream; charset=utf-8")
	c.Status(http.StatusOK)
	sc := write.Scope{
		UserID:           userID,
		DeviceID:         "web-import",
		LedgerExternalID: *entry.TargetLedgerID,
		Method:           c.Method(),
		Path:             c.Path(),
	}
	transferred = true
	streamErr := c.SendStreamWriter(func(w *bufio.Writer) {
		defer release()
		streamFailed := false
		writeFrame := func(frame []byte) error {
			if _, err := w.Write(frame); err != nil {
				streamFailed = true
				return err
			}
			if err := w.Flush(); err != nil {
				streamFailed = true
				return err
			}
			return nil
		}
		progress := func(stage string, done, total, skipped int) error {
			var (
				frame []byte
				err   error
			)
			if stage == "transactions" {
				frame, err = importdata.StageTransactionsEvent(done, total, skipped)
			} else {
				frame, err = importdata.StageEntityEvent(stage, done, total)
			}
			if err != nil {
				return err
			}
			return writeFrame(frame)
		}
		result, err := s.engine.ExecuteImport(ctx, sc, write.ImportInput{
			Transactions:  txs,
			AutoTagNames:  entry.AutoTagNames,
			DedupStrategy: entry.DedupStrategy,
		}, progress)
		if err != nil {
			if streamFailed {
				return
			}
			var (
				code      = importdata.CodeWriteUnknown
				rowNumber int
				fieldName *string
				message   = err.Error()
				rawLine   string
			)
			if runErr, ok := write.AsImportRunError(err); ok {
				code = runErr.Code
				rowNumber = runErr.RowNumber
				fieldName = runErr.FieldName
				message = runErr.Message
				rawLine = runErr.RawLine
			} else if s.logger != nil {
				s.logger.Error("import.execute failed", "user_id", userID, "token", token, "error", err)
			}
			frame, ferr := importdata.RuntimeErrorEvent(code, rowNumber, fieldName, message, rawLine)
			if ferr != nil {
				return
			}
			_ = writeFrame(frame)
			return
		}
		frame, ferr := importdata.CompleteEvent(result.CreatedTxCount, result.SkippedCount, result.NewChangeID)
		if ferr == nil {
			_ = writeFrame(frame)
		}
		s.cache.ConsumeToken(token, userID)
		if s.hub != nil {
			if berr := s.hub.BroadcastToUser(result.LedgerOwnerUserID, map[string]any{
				"type":            "sync_change",
				"ledgerId":        result.LedgerExternalID,
				"serverTimestamp": httpx.FormatTime(time.Now()),
			}); berr != nil && s.logger != nil {
				s.logger.Warn("import.broadcast failed", "error", berr)
			}
		}
	})
	if streamErr != nil {
		release()
		return streamErr
	}
	return nil
}

func (s *Import) cancel(c fiber.Ctx) error {
	userID, apiErr := s.currentUserID(c)
	if apiErr != nil {
		return apiErr
	}
	ok := s.cache.CancelToken(c.Params("token"), userID)
	return httpx.JSON(c, http.StatusOK, map[string]any{"cancelled": ok})
}
