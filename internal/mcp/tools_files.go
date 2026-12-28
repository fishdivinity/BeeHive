package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *Service) attachmentRoot() string {
	if s.opts.Config != nil && strings.TrimSpace(s.opts.Config.AttachmentStorageDir) != "" {
		return s.opts.Config.AttachmentStorageDir
	}
	if s.opts.Attachments != nil {
		return s.opts.Attachments.Root()
	}
	return "./data/attachments"
}

func (s *Service) attachmentMaxBytes() int64 {
	if s.opts.Config != nil && s.opts.Config.AttachmentMaxUploadBytes > 0 {
		return s.opts.Config.AttachmentMaxUploadBytes
	}
	if s.opts.Attachments != nil && s.opts.Attachments.MaxUploadBytes() > 0 {
		return s.opts.Attachments.MaxUploadBytes()
	}
	return 64 << 20
}

type attachmentMeta struct {
	FileID      string
	LedgerID    string
	LedgerName  string
	FileName    string
	MimeType    string
	SizeBytes   int64
	SHA256      string
	ResourceURI string
}

// attachmentBytes 对齐上游 file_tools.attachment_bytes。
func (s *Service) attachmentBytes(ctx context.Context, userID, fileID string) (attachmentMeta, []byte, error) {
	var meta attachmentMeta
	var (
		ledgerID, fileName, mimeType, storagePath, kind sql.NullString
		sizeBytes                                       int64
		sha                                             string
	)
	err := s.db().QueryRowContext(ctx, `SELECT ledger_id, sha256, size_bytes, mime_type, file_name,
		storage_path, attachment_kind FROM attachment_files WHERE id = ?`, fileID).
		Scan(&ledgerID, &sha, &sizeBytes, &mimeType, &fileName, &storagePath, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return meta, nil, ValueError("Attachment not found")
	}
	if err != nil {
		return meta, nil, err
	}
	if !ledgerID.Valid || ledgerID.String == "" || kind.String != "transaction" {
		return meta, nil, ValueError("Attachment not found")
	}
	led, err := s.ledgerByInternalID(ctx, s.db(), ledgerID.String)
	if err != nil {
		return meta, nil, err
	}
	if led == nil {
		return meta, nil, ValueError("Attachment not found")
	}
	if _, err := s.requireLedger(ctx, s.db(), userID, led.ExternalID, false, false); err != nil {
		return meta, nil, ValueError("Attachment not found")
	}
	rootAbs, err := filepath.Abs(expandHome(s.attachmentRoot()))
	if err != nil {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	pathAbs, err := filepath.Abs(expandHome(storagePath.String))
	if err != nil {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	rel, relErr := filepath.Rel(rootAbs, pathAbs)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	info, statErr := os.Stat(pathAbs)
	if statErr != nil || !info.Mode().IsRegular() {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	if info.Size() > s.attachmentMaxBytes() {
		return meta, nil, ValueError("Attachment exceeds configured size limit")
	}
	raw, readErr := os.ReadFile(pathAbs)
	if readErr != nil {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != sizeBytes || hex.EncodeToString(sum[:]) != sha {
		return meta, nil, ValueError("Attachment integrity check failed")
	}
	mimeVal := "application/octet-stream"
	if mimeType.Valid && strings.TrimSpace(mimeType.String) != "" {
		mimeVal = mimeType.String
	}
	meta = attachmentMeta{
		FileID: fileID, LedgerID: led.ExternalID, LedgerName: led.Name,
		FileName: fileName.String, MimeType: mimeVal, SizeBytes: sizeBytes, SHA256: sha,
		ResourceURI: "beecount://attachments/" + fileID,
	}
	return meta, raw, nil
}

func optionalStringValue(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func expandHome(path string) string {
	if after, ok := strings.CutPrefix(path, "~"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, after)
		}
	}
	return path
}

func (s *Service) toolReadAttachment(ctx context.Context, call *ToolCall) (any, error) {
	meta, raw, err := s.attachmentBytes(ctx, call.Auth.UserID, argString(call.Arguments, "file_id"))
	if err != nil {
		return nil, err
	}
	metaText := formatAttachmentMetadata(meta)
	content := []sdk.Content{&sdk.TextContent{Text: metaText}}
	isImage := meta.MimeType == "image/png" || meta.MimeType == "image/jpeg" || meta.MimeType == "image/webp" || meta.MimeType == "image/gif"
	if isImage && len(raw) <= 8*1024*1024 {
		content = append(content, &sdk.ImageContent{Data: raw, MIMEType: meta.MimeType})
	} else if len(raw) <= 65536 && (strings.HasPrefix(meta.MimeType, "text/") || meta.MimeType == "application/json") {
		text := strings.TrimPrefix(string(raw), "\uFEFF")
		content = append(content, &sdk.TextContent{Text: text})
	} else {
		name := meta.FileName
		if name == "" {
			name = meta.FileID
		}
		content = append(content, &sdk.ResourceLink{
			URI: meta.ResourceURI, Name: name, MIMEType: meta.MimeType,
		})
	}
	return &sdk.CallToolResult{Content: content}, nil
}

// formatAttachmentMetadata 对齐上游 file_tools.py:82 的 json.dumps(metadata, ensure_ascii=False)：
// 插入序、", "/": " 分隔、不转义非 ASCII 与 HTML 字符。
func formatAttachmentMetadata(meta attachmentMeta) string {
	var obj pyjson.Object
	obj.Set("file_id", meta.FileID)
	obj.Set("ledger_id", meta.LedgerID)
	obj.Set("file_name", meta.FileName)
	obj.Set("mime_type", meta.MimeType)
	obj.Set("size_bytes", meta.SizeBytes)
	obj.Set("sha256", meta.SHA256)
	obj.Set("resource_uri", meta.ResourceURI)
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	raw, err := pyjson.Marshal(obj, opts)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// ReadAttachment 实现 ResourceBackend：beecount://attachments/{file_id}。
func (s *Service) ReadAttachment(ctx context.Context, auth *AuthContext, fileID string) ([]byte, error) {
	_, raw, err := s.attachmentBytes(ctx, auth.UserID, fileID)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// ReadExport 实现 ResourceBackend：beecount://exports/{export_id}。
func (s *Service) ReadExport(ctx context.Context, auth *AuthContext, exportID string) (string, error) {
	row, _, err := s.loadRecord(ctx, s.db(), auth.UserID, exportID, "export", false)
	if err != nil {
		return "", err
	}
	data := decodeJSONObject(row.DataJSON)
	csvText, _ := data["csv"].(string)
	return csvText, nil
}

func (s *Service) toolListAttachments(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	led, err := s.requireLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"), false, false)
	if err != nil {
		return nil, err
	}
	limit := min(max(argInt(args, "limit", 40), 1), 100)
	offset := max(argInt(args, "offset", 0), 0)
	query := argString(args, "q")
	rows, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE ledger_id = ? ORDER BY happened_at DESC, sync_id ASC", led.ID)
	if err != nil {
		return nil, err
	}
	type refRow struct {
		key, fileName, originalName string
		attachment                  map[string]any
		tx                          txRow
		order                       int
	}
	all := make([]refRow, 0)
	matched := make([]refRow, 0)
	for _, row := range rows {
		if row.AttachmentsJSON == nil || strings.TrimSpace(*row.AttachmentsJSON) == "" {
			continue
		}
		var attachments []map[string]any
		if err := decodeJSONUseNumber([]byte(*row.AttachmentsJSON), &attachments); err != nil {
			continue
		}
		for index, att := range attachments {
			fileName, ok := att["fileName"].(string)
			if !ok {
				continue
			}
			original, _ := att["originalName"].(string)
			cloudID, _ := att["cloudFileId"].(string)
			key := "local:" + row.SyncID + ":" + strconv.Itoa(index)
			if strings.TrimSpace(cloudID) != "" {
				key = cloudID
			}
			ref := refRow{key: key, fileName: fileName, originalName: original, attachment: att, tx: row, order: len(all)}
			all = append(all, ref)
			if strings.TrimSpace(query) != "" {
				q := strings.ToLower(strings.TrimSpace(query))
				amountText := pyFloat(row.Amount)
				fields := []string{original, fileName, derefString(row.Note), derefString(row.CategoryName), derefString(row.AccountName), amountText}
				match := false
				for _, f := range fields {
					if strings.Contains(strings.ToLower(f), q) {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
			matched = append(matched, ref)
		}
	}
	type group struct {
		key        string
		happened   time.Time
		refs       []refRow
		firstOrder int
	}
	groups := map[string]*group{}
	for _, ref := range matched {
		g, ok := groups[ref.key]
		if !ok {
			g = &group{key: ref.key, happened: ref.tx.HappenedAt, firstOrder: ref.order}
			groups[ref.key] = g
		}
		if ref.tx.HappenedAt.After(g.happened) {
			g.happened = ref.tx.HappenedAt
		}
		g.refs = append(g.refs, ref)
	}
	ordered := make([]*group, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if !ordered[i].happened.Equal(ordered[j].happened) {
			return ordered[i].happened.After(ordered[j].happened)
		}
		return ordered[i].key < ordered[j].key
	})
	total := len(ordered)
	txSet := map[string]bool{}
	for _, ref := range matched {
		txSet[ref.tx.SyncID] = true
	}
	transactionTotal := len(txSet)
	page := ordered
	if offset >= len(page) {
		page = nil
	} else {
		page = page[offset:]
	}
	if len(page) > limit {
		page = page[:limit]
	}
	// 同页文件的全部关联交易（不受 q 过滤）。
	pageKeys := map[string]bool{}
	for _, g := range page {
		pageKeys[g.key] = true
	}
	allByKey := map[string][]refRow{}
	for _, ref := range all {
		if pageKeys[ref.key] {
			allByKey[ref.key] = append(allByKey[ref.key], ref)
		}
	}
	cloudIDs := map[string]bool{}
	for _, ref := range matched {
		if id, ok := ref.attachment["cloudFileId"].(string); ok && id != "" {
			cloudIDs[id] = true
		}
	}
	type storedInfo struct {
		mime sql.NullString
	}
	stored := map[string]storedInfo{}
	if len(cloudIDs) > 0 {
		ids := make([]string, 0, len(cloudIDs))
		for id := range cloudIDs {
			ids = append(ids, id)
		}
		qargs := []any{led.ID}
		for _, id := range ids {
			qargs = append(qargs, id)
		}
		fileRows, err := s.db().QueryContext(ctx, `SELECT id, mime_type FROM attachment_files
			WHERE ledger_id = ? AND attachment_kind = 'transaction' AND id IN (`+placeholders(len(ids))+`)`, qargs...)
		if err != nil {
			return nil, err
		}
		for fileRows.Next() {
			var id string
			var mime sql.NullString
			if err := fileRows.Scan(&id, &mime); err != nil {
				_ = fileRows.Close()
				return nil, err
			}
			stored[id] = storedInfo{mime: mime}
		}
		_ = fileRows.Close()
	}
	items := make([]any, 0, len(page))
	for _, g := range page {
		refs := allByKey[g.key]
		first := refs[0]
		cloudID, _ := first.attachment["cloudFileId"].(string)
		status := "ready"
		var mimeOut any
		if strings.TrimSpace(cloudID) == "" {
			status = "pending"
		} else if info, ok := stored[cloudID]; ok {
			if info.mime.Valid {
				mimeOut = info.mime.String
			}
		} else {
			status = "missing"
		}
		txList := make([]any, 0)
		seen := map[string]bool{}
		for _, ref := range refs {
			if seen[ref.tx.SyncID] {
				continue
			}
			seen[ref.tx.SyncID] = true
			txList = append(txList, map[string]any{
				"id": ref.tx.SyncID, "ledger_id": led.ExternalID, "note": ref.tx.Note,
				"category_name": ref.tx.CategoryName, "category_id": ref.tx.CategorySyncID,
				"amount": ref.tx.Amount, "tx_type": ref.tx.TxType,
				"currency_code": ref.tx.CurrencyCode, "native_amount": ref.tx.NativeAmount,
				"happened_at": formatISO(ref.tx.HappenedAt),
			})
		}
		items = append(items, map[string]any{
			"key": g.key, "attachment": first.attachment, "happened_at": formatISO(g.happened),
			"mime_type": mimeOut, "status": status, "transactions": txList,
		})
	}
	return map[string]any{
		"items": items, "total": total, "transaction_total": transactionTotal,
		"limit": limit, "offset": offset,
	}, nil
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// pyFloat 输出 Python str(float) 风格（整数补 .0）。
func pyFloat(f float64) string {
	text := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(text, ".eE") {
		text += ".0"
	}
	return text
}

func (s *Service) toolExportTransactions(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	ledgerArg := argString(args, "ledger_id")
	led, err := s.requireLedger(ctx, s.db(), userID, ledgerArg, false, false)
	if err != nil {
		return nil, err
	}
	baseline, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	timeZone := argString(args, "time_zone")
	where := []string{"ledger_id = ?"}
	params := []any{led.ID}
	if v := argString(args, "date_from"); v != "" {
		boundary, err := s.dateBoundary(v, false, timeZone)
		if err != nil {
			return nil, err
		}
		where = append(where, "happened_at >= ?")
		params = append(params, storeFormatTime(boundary))
	}
	if v := argString(args, "date_to"); v != "" {
		boundary, err := s.dateBoundary(v, true, timeZone)
		if err != nil {
			return nil, err
		}
		where = append(where, "happened_at < ?")
		params = append(params, storeFormatTime(boundary))
	}
	if v := argString(args, "tx_type"); v != "" {
		if v != "income" && v != "expense" && v != "transfer" {
			return nil, ValueError("Invalid tx_type")
		}
		where = append(where, "tx_type = ?")
		params = append(params, v)
	}
	if v := argString(args, "category_id"); v != "" {
		where = append(where, "category_sync_id = ?")
		params = append(params, v)
	}
	if v := argString(args, "account_id"); v != "" {
		where = append(where, "(account_sync_id = ? OR from_account_sync_id = ? OR to_account_sync_id = ?)")
		params = append(params, v, v, v)
	}
	order := " ORDER BY happened_at ASC, sync_id ASC"
	var rows []txRow
	if tagID := argString(args, "tag_id"); tagID != "" {
		all, err := queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE "+strings.Join(where, " AND ")+order, params...)
		if err != nil {
			return nil, err
		}
		for _, row := range all {
			for _, raw := range parseTagIDsJSON(row.TagSyncIDsJSON) {
				if id, ok := raw.(string); ok && id == tagID {
					rows = append(rows, row)
					break
				}
			}
		}
	} else {
		qargs := append(append([]any{}, params...), 50001)
		rows, err = queryTxRows(ctx, s.db(), "SELECT "+txColumns+" FROM read_tx_projection WHERE "+strings.Join(where, " AND ")+order+" LIMIT ?", qargs...)
		if err != nil {
			return nil, err
		}
	}
	if len(rows) > 50000 {
		return nil, ValueError("Export exceeds 50000 rows; narrow the date range")
	}
	keys := []string{"sync_id", "tx_type", "amount", "happened_at", "note", "category_id", "category_name",
		"account_id", "account_name", "from_account_id", "from_account_name", "to_account_id",
		"to_account_name", "tags", "currency_code", "native_amount", "exclude_from_stats", "exclude_from_budget"}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	writer.UseCRLF = true
	if err := writer.Write(keys); err != nil {
		return nil, err
	}
	for _, row := range rows {
		item := jsonNormalizedMap(serializeTx(row, row.CategoryName))
		currency := led.Currency
		if row.CurrencyCode != nil && *row.CurrencyCode != "" {
			currency = *row.CurrencyCode
		}
		item["currency_code"] = currency
		record := make([]string, len(keys))
		for i, key := range keys {
			value := item[key]
			var text string
			switch v := value.(type) {
			case nil:
				text = ""
			case string:
				text = v
				if trimmed := strings.TrimLeft(v, " \t"); strings.HasPrefix(trimmed, "=") || strings.HasPrefix(trimmed, "+") ||
					strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "@") ||
					strings.HasPrefix(v, "\t") || strings.HasPrefix(v, "\r") {
					text = "'" + v
				}
			case float64:
				text = pyFloat(v)
			case json.Number:
				text = v.String()
			case bool:
				if v {
					text = "True"
				} else {
					text = "False"
				}
			default:
				text = fmt.Sprint(v)
			}
			record[i] = text
		}
		if err := writer.Write(record); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	after, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	if after != baseline {
		return nil, ValueError("REVISION_CONFLICT: data changed during export; retry")
	}
	csvData := "\uFEFF" + buf.String()
	exportID := newUUID()
	now := s.nowUTC()
	rec := &store.MCPStateRecord{
		ID: exportID, UserID: userID, LedgerID: led.ID, Kind: "export", Revision: 1, Status: "ready",
		DataJSON:  encodeJSON(map[string]any{"csv": csvData, "row_count": len(rows), "dataset_revision": baseline}),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertMCPStateRecordTx(ctx, tx, rec)
	}); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(csvData))
	return map[string]any{
		"export_id": exportID, "row_count": len(rows), "revision": baseline,
		"sha256": hex.EncodeToString(sum[:]), "resource_uri": "beecount://exports/" + exportID,
	}, nil
}

func (s *Service) toolParseReceipt(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	meta, raw, err := s.attachmentBytes(ctx, call.Auth.UserID, argString(args, "file_id"))
	if err != nil {
		return nil, err
	}
	if s.opts.AIService == nil {
		return nil, newMCPRequestError(503, "AI service is not configured")
	}
	locale := argString(args, "locale")
	if locale == "" {
		locale = "zh"
	}
	ledgerID := meta.LedgerID
	result, apiErr := s.opts.AIService.ParseTxImage(ctx, call.Auth.UserID, ai.ParseTxImageInput{
		ImageBytes: raw, ContentType: meta.MimeType, LedgerID: &ledgerID, Locale: locale,
	})
	if apiErr != nil {
		return nil, newMCPRequestError(apiErr.Status, apiErr.Message)
	}
	out := mapFromAny(result)
	out["file_id"] = argString(args, "file_id")
	out["ledger_id"] = meta.LedgerID
	out["writes_performed"] = false
	out["attachments"] = []any{argString(args, "file_id")}
	return out, nil
}

func (s *Service) toolPreviewTextTransactions(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	ledgerArg := argString(args, "ledger_id")
	if _, err := s.requireLedger(ctx, s.db(), userID, ledgerArg, false, false); err != nil {
		return nil, err
	}
	if s.opts.AIService == nil {
		return nil, newMCPRequestError(503, "AI service is not configured")
	}
	locale := argString(args, "locale")
	if locale == "" {
		locale = "zh"
	}
	ledgerID := ledgerArg
	result, apiErr := s.opts.AIService.ParseTxText(ctx, userID, ai.ParseTxTextInput{
		Text: argString(args, "text"), LedgerID: &ledgerID, Locale: locale,
	})
	if apiErr != nil {
		return nil, newMCPRequestError(apiErr.Status, apiErr.Message)
	}
	out := mapFromAny(result)
	out["writes_performed"] = false
	return out, nil
}

func naiveISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		base += fmt.Sprintf(".%06d", micro)
	}
	return base
}

func (s *Service) toolPreviewImportFile(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	userID := call.Auth.UserID
	fileID := argString(args, "file_id")
	meta, raw, err := s.attachmentBytes(ctx, userID, fileID)
	if err != nil {
		return nil, err
	}
	if len(raw) > 16*1024*1024 {
		return nil, ValueError("Import files must be at most 16 MiB")
	}
	var parsed *importdata.ImportData
	fileName := strings.ToLower(meta.FileName)
	if strings.HasSuffix(fileName, ".xlsx") || (len(raw) >= 4 && bytes.Equal(raw[:4], []byte{'P', 'K', 0x03, 0x04})) {
		zr, zerr := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if zerr == nil {
			var expanded uint64
			for _, f := range zr.File {
				expanded += f.UncompressedSize64
			}
			if expanded > 128*1024*1024 {
				return nil, ValueError("Expanded workbook exceeds 128 MiB")
			}
		}
		parsed, err = importdata.ParseExcelBytes(raw)
		if err != nil {
			return nil, ValueError("%s", err.Error())
		}
	} else {
		text, derr := importdata.DecodeTextBytes(raw)
		if derr != nil {
			return nil, ValueError("file is neither valid utf-8 nor gbk")
		}
		parsed = importdata.ParseCSVText(text)
	}
	if len(parsed.Rows) > 50000 {
		return nil, ValueError("Import files may contain at most 50000 rows")
	}
	selected := parsed.SuggestedMapping
	if rawMapping, ok := args["mapping"]; ok && rawMapping != nil {
		encoded, _ := json.Marshal(rawMapping)
		var payload importdata.FieldMappingPayload
		if err := json.Unmarshal(encoded, &payload); err != nil {
			return nil, ValueError("Invalid import mapping")
		}
		selected = payload.ToInternal()
	}
	mappingOut := mapFromAny(importdata.MappingToPayload(selected))
	offset := argInt(args, "offset", 0)
	start := max(offset, 0)
	limit := min(max(argInt(args, "limit", 200), 1), 200)
	end := start + limit
	if start > len(parsed.Rows) {
		start = len(parsed.Rows)
	}
	if end > len(parsed.Rows) {
		end = len(parsed.Rows)
	}
	selectedRows := parsed.Rows[start:end]
	if selected.DatetimeFormat != nil && strings.TrimSpace(*selected.DatetimeFormat) != "" && selected.HappenedAt != nil {
		for _, row := range selectedRows {
			raw := strings.TrimSpace(row.Cells[*selected.HappenedAt])
			if raw == "" {
				continue
			}
			if _, _, ok := importdata.ParseSourceDatetime(raw, selected.DatetimeFormat); !ok {
				return nil, ValueError("time data '%s' does not match format '%s'", raw, *selected.DatetimeFormat)
			}
		}
	}
	txs, importErrors, warnings := importdata.ApplyMapping(selectedRows, selected)
	var nextOffset any
	if end < len(parsed.Rows) {
		nextOffset = end
	}
	errList := make([]any, 0, len(importErrors))
	for _, e := range importErrors {
		errList = append(errList, mapFromAny(e))
	}
	warnList := make([]any, 0, len(warnings))
	for _, w := range warnings {
		warnList = append(warnList, mapFromAny(w))
	}
	headers := make([]any, 0, len(parsed.Headers))
	for _, h := range parsed.Headers {
		headers = append(headers, h)
	}
	out := map[string]any{
		"file_id": fileID, "file_sha256": meta.SHA256, "headers": headers,
		"suggested_mapping": mappingOut, "total_rows": len(parsed.Rows),
		"offset": start, "next_offset": nextOffset, "errors": errList, "warnings": warnList,
	}
	if len(importErrors) > 0 || len(txs) == 0 {
		out["status"] = "mapping_or_data_errors"
		out["plan"] = nil
		return out, nil
	}
	rowsByNumber := map[int]importdata.ParsedRow{}
	for _, row := range selectedRows {
		rowsByNumber[row.RowNumber] = row
	}
	timeZone := argString(args, "time_zone")
	sourceSystem := argString(args, "source_system")
	if sourceSystem == "" {
		sourceSystem = "file"
	}
	sourceIDColumn := argString(args, "source_id_column")
	candidates := make([]map[string]any, 0, len(txs))
	for _, tx := range txs {
		happened := tx.HappenedAt
		row := rowsByNumber[tx.SourceRowNumber]
		if selected.TZOffsetMinutes == nil {
			sourceTime := ""
			if selected.HappenedAt != nil {
				sourceTime = strings.TrimSpace(row.Cells[*selected.HappenedAt])
			}
			var format *string
			if selected.DatetimeFormat != nil {
				if strings.TrimSpace(*selected.DatetimeFormat) != "" {
					format = selected.DatetimeFormat
				}
			}
			parsedTime, aware, ok := importdata.ParseSourceDatetime(sourceTime, format)
			if format != nil && !ok {
				return nil, ValueError("time data '%s' does not match format '%s'", sourceTime, *format)
			}
			if ok {
				if aware {
					happened = parsedTime.UTC()
				} else {
					resolved, perr := s.parseTransactionDatetime(naiveISO(parsedTime), timeZone)
					if perr != nil {
						return nil, perr
					}
					happened = resolved
				}
			}
		}
		sourceID := ""
		if sourceIDColumn != "" {
			sourceID = strings.TrimSpace(row.Cells[sourceIDColumn])
		} else {
			sourceID = fmt.Sprintf("%s:%d", meta.SHA256, tx.SourceRowNumber)
		}
		if sourceID == "" {
			errList = append(errList, map[string]any{"row_number": tx.SourceRowNumber, "code": "EMPTY_SOURCE_ID"})
			continue
		}
		transaction := map[string]any{
			"amount": tx.Amount.Float64(), "tx_type": tx.TxType,
			"happened_at": importdata.FormatISO(happened), "note": optionalStringValue(tx.Note),
			"category": optionalStringValue(tx.CategoryName), "account": optionalStringValue(tx.AccountName),
			"from_account": optionalStringValue(tx.FromAccountName), "to_account": optionalStringValue(tx.ToAccountName),
			"currency": optionalStringValue(tx.CurrencyCode), "tags": tx.TagNames,
		}
		candidates = append(candidates, map[string]any{
			"transaction": transaction,
			"sources": []any{map[string]any{
				"source_system": sourceSystem, "source_id": sourceID,
				"file_sha256": meta.SHA256, "row_number": tx.SourceRowNumber,
			}},
			"action": "create", "existing_sync_id": nil, "allow_similar": false,
		})
	}
	out["errors"] = errList
	if len(errList) > 0 {
		out["status"] = "mapping_or_data_errors"
		out["plan"] = nil
		return out, nil
	}
	plan, err := s.previewImport(ctx, userID, meta.LedgerID, candidates, timeZone, "", nil)
	if err != nil {
		return nil, err
	}
	out["status"] = plan["status"]
	out["plan"] = plan
	return out, nil
}

var _ = io.EOF
