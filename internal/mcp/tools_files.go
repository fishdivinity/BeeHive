package mcp

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/pathutil"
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

func validExportID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// exportStorageRoot keeps CSV snapshots beside the SQLite database, outside the
// mcp_state_records payload and outside the attachment tree that backups copy.
// Locating it from PRAGMA database_list keeps the service and the background
// scheduler on the same directory without adding another configuration knob.
func exportStorageRoot(ctx context.Context, q queryer) (string, error) {
	var dbFile string
	rows, err := q.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var seq int64
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			_ = rows.Close()
			return "", err
		}
		if name == "main" {
			dbFile = file
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", err
	}
	_ = rows.Close()
	var root string
	if dbFile != "" && !strings.HasPrefix(dbFile, ":memory:") {
		abs, err := filepath.Abs(dbFile)
		if err != nil {
			return "", err
		}
		root = filepath.Join(filepath.Dir(abs), "mcp-exports")
	} else {
		root = filepath.Join(config.DataDir(), "mcp-exports")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	return root, nil
}

func exportFilePath(root, id string) (string, error) {
	if !validExportID(id) {
		return "", ValueError("Export not found")
	}
	return filepath.Join(root, id+".csv"), nil
}

func removeExportFile(root, id string) (bool, error) {
	path, err := exportFilePath(root, id)
	if err != nil {
		return false, nil
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// sweepExportOrphans removes CSV snapshots past the export TTL and abandoned
// staging files. Only regular files with these exact suffixes inside the export
// root are touched.
func sweepExportOrphans(root string, now time.Time) (int64, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		var ttl time.Duration
		switch {
		case strings.HasSuffix(name, ".csv"):
			ttl = mcpExportTTL
		case strings.HasSuffix(name, ".tmp"):
			ttl = mcpExportStageTTL
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return removed, err
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(now.Add(-ttl)) {
			continue
		}
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return removed, err
		}
		removed++
	}
	return removed, nil
}

var errExportTooLarge = errors.New("export CSV size limit exceeded")

type exportSink struct {
	dst  io.Writer
	hash hash.Hash
	n    int64
	max  int64
}

func (s *exportSink) Write(p []byte) (int, error) {
	if int64(len(p)) > s.max-s.n {
		return 0, errExportTooLarge
	}
	n, err := s.dst.Write(p)
	if n > 0 {
		_, _ = s.hash.Write(p[:n])
		s.n += int64(n)
	}
	return n, err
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
	rootAbs, err := filepath.Abs(pathutil.ExpandHome(s.attachmentRoot()))
	if err != nil {
		return meta, nil, ValueError("Attachment storage unavailable")
	}
	pathAbs, err := filepath.Abs(pathutil.ExpandHome(storagePath.String))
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
	if policy, ok := stateRetentionPolicyFor("export"); ok && policy.TTL > 0 &&
		row.CreatedAt.Add(policy.TTL).Before(s.nowUTC()) {
		return "", ValueError("Export has expired; run export_transactions again")
	}
	data := decodeJSONObject(row.DataJSON)
	if rawCSV, ok := data["csv"]; ok {
		csvText, _ := rawCSV.(string)
		return csvText, nil
	}
	root, err := exportStorageRoot(ctx, s.db())
	if err != nil {
		return "", err
	}
	path, err := exportFilePath(root, exportID)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > mcpExportMaxFileBytes {
		return "", ValueError("Export file is unavailable or has expired")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", ValueError("Export file is unavailable or has expired")
	}
	defer file.Close()
	var out strings.Builder
	if info.Size() > 0 {
		out.Grow(int(info.Size()))
	}
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(&out, hasher), io.LimitReader(file, mcpExportMaxFileBytes+1))
	if err != nil || n > mcpExportMaxFileBytes {
		return "", ValueError("Export file exceeds the size limit")
	}
	if expected, _ := data["sha256"].(string); expected != "" {
		if hex.EncodeToString(hasher.Sum(nil)) != expected {
			return "", ValueError("Export integrity check failed")
		}
	}
	return out.String(), nil
}

const (
	maxAttachmentGroupTransactions = 1000
	maxAttachmentPageRefs          = 20000
	// attachmentListCTE expands attachment arrays inside SQLite so ordering,
	// grouping and pagination never require loading the ledger's transactions
	// into Go memory. Invalid JSON, non-array payloads, non-object entries and
	// entries without a string fileName are skipped just like the decoded view.
	attachmentListCTE = `
	WITH raw_refs AS (
		SELECT t.*,
			CASE
				WHEN json_valid(t.attachments_json) THEN CASE
					WHEN json_type(t.attachments_json) = 'array'
						AND NOT EXISTS (
							SELECT 1 FROM json_each(t.attachments_json) bad
							WHERE json_type(bad.value) NOT IN ('object', 'null')
						)
					THEN t.attachments_json
					ELSE '[]'
				END
				ELSE '[]'
			END AS ref_attachments
		FROM read_tx_projection t
		WHERE t.ledger_id = ? AND t.attachments_json IS NOT NULL AND trim(t.attachments_json) <> ''
	),
	refs AS (
		SELECT r.sync_id, r.happened_at, r.tx_type, r.amount, r.note, r.category_sync_id,
			r.category_name, r.account_sync_id, r.account_name, r.currency_code, r.native_amount,
			r.source_change_id, e.key AS att_index,
			CASE WHEN json_type(e.value) = 'object' THEN e.value END AS attachment_json
		FROM raw_refs r, json_each(r.ref_attachments) e
	),
	valid_refs AS (
		SELECT refs.*,
			CASE WHEN json_type(attachment_json, '$.cloudFileId') = 'text'
				THEN json_extract(attachment_json, '$.cloudFileId') END AS cloud_file_id,
			CASE WHEN json_type(attachment_json, '$.fileName') = 'text'
				THEN json_extract(attachment_json, '$.fileName') END AS file_name
		FROM refs
		WHERE attachment_json IS NOT NULL AND json_type(attachment_json, '$.fileName') = 'text'
	),
	keyed AS (
		SELECT valid_refs.*,
			CASE WHEN cloud_file_id IS NOT NULL AND trim(cloud_file_id) <> '' THEN cloud_file_id
				ELSE 'local:' || sync_id || ':' || att_index END AS key
		FROM valid_refs
	)`
)

func (s *Service) toolListAttachments(ctx context.Context, call *ToolCall) (any, error) {
	args := call.Arguments
	led, err := s.requireLedger(ctx, s.db(), call.Auth.UserID, argString(args, "ledger_id"), false, false)
	if err != nil {
		return nil, err
	}
	limit := min(max(argInt(args, "limit", 40), 1), 100)
	offset := max(argInt(args, "offset", 0), 0)
	query := strings.ToLower(strings.TrimSpace(argString(args, "q")))
	baseArgs := []any{led.ID}
	matchSQL := ""
	if query != "" {
		matchSQL = ` AND (
			instr(lower(COALESCE(CASE WHEN json_type(attachment_json, '$.originalName') = 'text'
				THEN json_extract(attachment_json, '$.originalName') END, '')), ?) > 0
			OR instr(lower(file_name), ?) > 0
			OR instr(lower(COALESCE(note, '')), ?) > 0
			OR instr(lower(COALESCE(category_name, '')), ?) > 0
			OR instr(lower(COALESCE(account_name, '')), ?) > 0
			OR instr(lower(CAST(amount AS TEXT)), ?) > 0
		)`
		for range 6 {
			baseArgs = append(baseArgs, query)
		}
	}
	cte := attachmentListCTE + `, matched AS (SELECT * FROM keyed WHERE 1=1` + matchSQL + `)`
	var total, transactionTotal int
	if err := s.db().QueryRowContext(ctx, cte+`
		SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM matched GROUP BY key)),
			(SELECT COUNT(DISTINCT sync_id) FROM matched)`, baseArgs...).Scan(&total, &transactionTotal); err != nil {
		return nil, err
	}
	type pageGroup struct {
		key, happened string
	}
	pageRows, err := s.db().QueryContext(ctx, cte+`
		SELECT key, MAX(happened_at) AS happened_at FROM matched
		GROUP BY key ORDER BY happened_at DESC, key ASC LIMIT ? OFFSET ?`,
		append(append([]any{}, baseArgs...), limit, offset)...)
	if err != nil {
		return nil, err
	}
	page := make([]pageGroup, 0, limit)
	for pageRows.Next() {
		var g pageGroup
		if err := pageRows.Scan(&g.key, &g.happened); err != nil {
			_ = pageRows.Close()
			return nil, err
		}
		page = append(page, g)
	}
	if err := pageRows.Err(); err != nil {
		_ = pageRows.Close()
		return nil, err
	}
	_ = pageRows.Close()
	if len(page) == 0 {
		return map[string]any{
			"items": []any{}, "total": total, "transaction_total": transactionTotal,
			"limit": limit, "offset": offset,
		}, nil
	}

	pageKeys := make([]string, 0, len(page))
	for _, g := range page {
		pageKeys = append(pageKeys, g.key)
	}
	type attRef struct {
		key, syncID, txType, happened, attachmentJSON string
		amount                                        float64
		native                                        sql.NullFloat64
		note, categoryID, categoryName                sql.NullString
		accountID, accountName, currencyCode          sql.NullString
		sourceChangeID                                int64
	}
	refArgs := append([]any{led.ID}, anySlice(pageKeys)...)
	// Reject oversized pages before materializing references: one attachment may
	// be referenced by very many transactions, and a large page could otherwise
	// pull an unbounded number of rows into Go memory.
	countRows, err := s.db().QueryContext(ctx, attachmentListCTE+`
		SELECT key, COUNT(DISTINCT sync_id), COUNT(*) FROM keyed
		WHERE key IN (`+placeholders(len(pageKeys))+`) GROUP BY key`, refArgs...)
	if err != nil {
		return nil, err
	}
	totalRefs := 0
	for countRows.Next() {
		var key string
		var txCount, refCount int
		if err := countRows.Scan(&key, &txCount, &refCount); err != nil {
			_ = countRows.Close()
			return nil, err
		}
		if txCount > maxAttachmentGroupTransactions {
			_ = countRows.Close()
			return nil, ValueError("Attachment %s is linked to more than %d transactions; narrow the transaction query or use export_transactions",
				key, maxAttachmentGroupTransactions)
		}
		totalRefs += refCount
	}
	if err := countRows.Err(); err != nil {
		_ = countRows.Close()
		return nil, err
	}
	_ = countRows.Close()
	if totalRefs > maxAttachmentPageRefs {
		return nil, ValueError("Attachment listing page expands to more than %d references; reduce limit or narrow the query", maxAttachmentPageRefs)
	}
	refRows, err := s.db().QueryContext(ctx, attachmentListCTE+`
		SELECT key, sync_id, happened_at, tx_type, amount, note, category_sync_id, category_name,
			account_sync_id, account_name, currency_code, native_amount, source_change_id, attachment_json
		FROM keyed WHERE key IN (`+placeholders(len(pageKeys))+`)
		ORDER BY happened_at DESC, sync_id ASC, att_index ASC`, refArgs...)
	if err != nil {
		return nil, err
	}
	byKey := map[string][]attRef{}
	for refRows.Next() {
		var ref attRef
		if err := refRows.Scan(&ref.key, &ref.syncID, &ref.happened, &ref.txType, &ref.amount,
			&ref.note, &ref.categoryID, &ref.categoryName, &ref.accountID, &ref.accountName,
			&ref.currencyCode, &ref.native, &ref.sourceChangeID, &ref.attachmentJSON); err != nil {
			_ = refRows.Close()
			return nil, err
		}
		byKey[ref.key] = append(byKey[ref.key], ref)
	}
	if err := refRows.Err(); err != nil {
		_ = refRows.Close()
		return nil, err
	}
	_ = refRows.Close()

	// Only page groups are decoded; the stored mime lookup is bounded by the page.
	cloudIDs := map[string]bool{}
	for _, g := range page {
		refs := byKey[g.key]
		if len(refs) == 0 {
			continue
		}
		att := decodeJSONObject(refs[0].attachmentJSON)
		if id, ok := att["cloudFileId"].(string); ok && strings.TrimSpace(id) != "" {
			cloudIDs[id] = true
		}
	}
	stored := map[string]sql.NullString{}
	if len(cloudIDs) > 0 {
		ids := make([]string, 0, len(cloudIDs))
		for id := range cloudIDs {
			ids = append(ids, id)
		}
		qargs := append([]any{led.ID}, anySlice(ids)...)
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
			stored[id] = mime
		}
		if err := fileRows.Err(); err != nil {
			_ = fileRows.Close()
			return nil, err
		}
		_ = fileRows.Close()
	}
	items := make([]any, 0, len(page))
	for _, g := range page {
		refs := byKey[g.key]
		if len(refs) == 0 {
			continue
		}
		first := refs[0]
		attachment := decodeJSONObject(first.attachmentJSON)
		cloudID, _ := attachment["cloudFileId"].(string)
		status := "ready"
		var mimeOut any
		if strings.TrimSpace(cloudID) == "" {
			status = "pending"
		} else if mime, ok := stored[cloudID]; ok {
			if mime.Valid {
				mimeOut = mime.String
			}
		} else {
			status = "missing"
		}
		txList := make([]any, 0)
		seen := map[string]bool{}
		for _, ref := range refs {
			if seen[ref.syncID] {
				continue
			}
			seen[ref.syncID] = true
			if len(txList) >= maxAttachmentGroupTransactions {
				return nil, ValueError("Attachment %s is linked to more than %d transactions; narrow the transaction query or use export_transactions",
					g.key, maxAttachmentGroupTransactions)
			}
			happened, _ := parseStoredTime(ref.happened)
			txList = append(txList, map[string]any{
				"id": ref.syncID, "ledger_id": led.ExternalID, "note": nullableString(ref.note),
				"category_name": nullableString(ref.categoryName), "category_id": nullableString(ref.categoryID),
				"amount": ref.amount, "tx_type": ref.txType,
				"currency_code": nullableString(ref.currencyCode), "native_amount": nullableFloat(ref.native),
				"happened_at": formatISO(happened),
			})
		}
		happened, _ := parseStoredTime(g.happened)
		items = append(items, map[string]any{
			"key": g.key, "attachment": attachment, "happened_at": formatISO(happened),
			"mime_type": mimeOut, "status": status, "transactions": txList,
		})
	}
	return map[string]any{
		"items": items, "total": total, "transaction_total": transactionTotal,
		"limit": limit, "offset": offset,
	}, nil
}

func nullableString(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

func nullableFloat(v sql.NullFloat64) any {
	if !v.Valid {
		return nil
	}
	return v.Float64
}

func anySlice(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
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
	if tagID := argString(args, "tag_id"); tagID != "" {
		cond, targs := tagMembershipSQL(tagID)
		where = append(where, cond)
		params = append(params, targs...)
	}
	order := " ORDER BY happened_at ASC, sync_id ASC"
	keys := []string{"sync_id", "tx_type", "amount", "happened_at", "note", "category_id", "category_name",
		"account_id", "account_name", "from_account_id", "from_account_name", "to_account_id",
		"to_account_name", "tags", "currency_code", "native_amount", "exclude_from_stats", "exclude_from_budget"}
	root, err := exportStorageRoot(ctx, s.db())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("prepare export storage: %w", err)
	}
	exportID := newUUID()
	finalPath, err := exportFilePath(root, exportID)
	if err != nil {
		return nil, err
	}
	tmpPath := filepath.Join(root, ".export-"+exportID+".tmp")
	file, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create export file: %w", err)
	}
	removeTmp, removeFinal := true, false
	defer func() {
		_ = file.Close()
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
		if removeFinal {
			_ = os.Remove(finalPath)
		}
	}()
	buffered := bufio.NewWriterSize(file, 64<<10)
	sink := &exportSink{dst: buffered, hash: sha256.New(), max: mcpExportMaxFileBytes}
	if _, err := sink.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		return nil, err
	}
	writer := csv.NewWriter(sink)
	writer.UseCRLF = true
	if err := writer.Write(keys); err != nil {
		return nil, exportCSVError(err)
	}
	qargs := append(append([]any{}, params...), 50001)
	rows, err := s.db().QueryContext(ctx, "SELECT "+txColumns+" FROM read_tx_projection WHERE "+
		strings.Join(where, " AND ")+order+" LIMIT ?", qargs...)
	if err != nil {
		return nil, err
	}
	rowCount := 0
	for rows.Next() {
		if rowCount >= 50000 {
			_ = rows.Close()
			return nil, ValueError("Export exceeds 50000 rows; narrow the date range")
		}
		row, err := scanTxRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		rowCount++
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
			_ = rows.Close()
			return nil, exportCSVError(err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, exportCSVError(err)
	}
	if err := buffered.Flush(); err != nil {
		return nil, exportCSVError(err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	sha := hex.EncodeToString(sink.hash.Sum(nil))
	size := sink.n
	after, err := s.revision(ctx, s.db(), []string{led.ID}, led.UserID)
	if err != nil {
		return nil, err
	}
	if after != baseline {
		return nil, ValueError("REVISION_CONFLICT: data changed during export; retry")
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, fmt.Errorf("store export file: %w", err)
	}
	removeTmp = false
	removeFinal = true
	now := s.nowUTC()
	var evicted []string
	if err := s.opts.Store.WithTx(ctx, func(tx *sql.Tx) error {
		policy, _ := stateRetentionPolicyFor("export")
		trim, trimErr := trimStateKindTx(ctx, tx, userID, "export", policy, now, "", 0, 0, 1, size, true)
		if trimErr != nil {
			return trimErr
		}
		evicted = trim.ids
		var globalCount, globalBytes int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(`+stateRecordSizeSQL+`), 0)
			FROM mcp_state_records WHERE kind = 'export'`).Scan(&globalCount, &globalBytes); err != nil {
			return err
		}
		if globalCount+1 > mcpExportMaxRowsGlobal || globalBytes+size > mcpExportMaxBytesGlobal {
			return ValueError("Export storage is full; older exports expire automatically")
		}
		rec := &store.MCPStateRecord{
			ID: exportID, UserID: userID, LedgerID: led.ID, Kind: "export", Revision: 1, Status: "ready",
			DataJSON: encodeJSON(map[string]any{
				"row_count": rowCount, "dataset_revision": baseline, "sha256": sha, "file_bytes": size,
			}),
			CreatedAt: now, UpdatedAt: now,
		}
		return store.InsertMCPStateRecordTx(ctx, tx, rec)
	}); err != nil {
		return nil, err
	}
	removeFinal = false
	for _, id := range evicted {
		if _, rmErr := removeExportFile(root, id); rmErr != nil {
			s.logger.Warn("mcp: remove evicted export failed", "error", rmErr)
		}
	}
	return map[string]any{
		"export_id": exportID, "row_count": rowCount, "revision": baseline,
		"sha256": sha, "resource_uri": "beecount://exports/" + exportID,
	}, nil
}

func exportCSVError(err error) error {
	if errors.Is(err, errExportTooLarge) {
		return ValueError("Export exceeds the 64 MiB CSV size limit; narrow the date range")
	}
	return err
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
		parsed, err = importdata.ParseCSVTextChecked(text)
		if err != nil {
			return nil, ValueError("%s", err.Error())
		}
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
