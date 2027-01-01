package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

var safeFileNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// BackupUploadBodySlackBytes 是备份上传请求体相对业务上限的固定包装余量，
// 覆盖 multipart 边界/字段与 snapshot 的 JSON 外层字段、空白和转义开销。
const BackupUploadBodySlackBytes int64 = 64 << 10

// BackupUploadBodyBudget 返回备份上传（upload-db / upload-snapshot）统一的请求体预算。
func BackupUploadBodyBudget(maxUploadBytes int64) int64 {
	if maxUploadBytes <= 0 {
		maxUploadBytes = 64 << 20
	}
	if maxUploadBytes > math.MaxInt64-BackupUploadBodySlackBytes {
		return math.MaxInt64
	}
	return maxUploadBytes + BackupUploadBodySlackBytes
}

// safeFileName 对齐上游 _safe_file_name：取 basename、去空白、非法字符替换为 _、截断 255。
func safeFileName(raw, fallback string) string {
	candidate := raw
	if candidate != "" {
		if idx := strings.LastIndexAny(candidate, `/\`); idx >= 0 {
			candidate = candidate[idx+1:]
		}
		candidate = strings.TrimSpace(candidate)
	}
	if candidate == "" {
		candidate = fallback
	}
	cleaned := safeFileNameRe.ReplaceAllString(candidate, "_")
	runes := []rune(cleaned)
	if len(runes) > 255 {
		cleaned = string(runes[:255])
	}
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

func expandBackupRoot(cfg *Service) string {
	root := expandHome(cfg.cfg.BackupStorageDir)
	if root == "" {
		root = "./data/backups"
	}
	return root
}

func (s *Service) backupRoot() (string, error) {
	root := expandBackupRoot(s)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return root, nil
}

// backupUploadDir 返回备份根内由服务端账本内部 ID 与产物类型组成的目录。
// 客户端 external_id 不参与磁盘路径；内部 ID 若不能作为单段目录，或清理后
// 越出备份根，返回错误，调用方不得再创建目录。
func backupUploadDir(root, ledgerInternalID, kind string) (string, error) {
	if ledgerInternalID == "" || ledgerInternalID == "." || ledgerInternalID == ".." ||
		strings.ContainsAny(ledgerInternalID, `/\`) || strings.ContainsRune(ledgerInternalID, 0) ||
		filepath.IsAbs(ledgerInternalID) || filepath.VolumeName(ledgerInternalID) != "" {
		return "", errors.New("invalid backup ledger directory")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absRoot = filepath.Clean(absRoot)
	target := filepath.Clean(filepath.Join(absRoot, ledgerInternalID, kind))
	rel, err := filepath.Rel(absRoot, target)
	if err != nil || filepath.IsAbs(rel) || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("backup path outside storage root")
	}
	rootPrefix := absRoot
	if !strings.HasSuffix(rootPrefix, string(filepath.Separator)) {
		rootPrefix += string(filepath.Separator)
	}
	if !strings.HasPrefix(target, rootPrefix) {
		return "", errors.New("backup path outside storage root")
	}
	return filepath.Join(filepath.Clean(root), ledgerInternalID, kind), nil
}

type ledgerRow struct {
	ID         string
	UserID     string
	ExternalID string
}

func (s *Service) accessibleLedgerByExternalID(ctx context.Context, userID, externalID string) (*ledgerRow, error) {
	var row ledgerRow
	err := s.st.ReadDB().QueryRowContext(ctx, `SELECT l.id, l.user_id, l.external_id
		FROM ledgers l JOIN ledger_members m ON m.ledger_id = l.id
		WHERE l.external_id = ? AND m.user_id = ?`, externalID, userID).Scan(&row.ID, &row.UserID, &row.ExternalID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// BackupArtifactOut 是备份产物响应。
type BackupArtifactOut struct {
	ID          string         `json:"id"`
	LedgerID    string         `json:"ledger_id"`
	Kind        string         `json:"kind"`
	FileName    string         `json:"file_name"`
	ContentType *string        `json:"content_type"`
	Checksum    string         `json:"checksum"`
	Size        int64          `json:"size"`
	CreatedAt   string         `json:"created_at"`
	CreatedBy   string         `json:"created_by"`
	Note        *string        `json:"note"`
	Metadata    map[string]any `json:"metadata"`
}

// BackupArtifactUploadOut 是上传响应：产物字段 + snapshot_id。
type BackupArtifactUploadOut struct {
	BackupArtifactOut
	SnapshotID *string `json:"snapshot_id"`
}

func artifactPayload(metadataJSON string, artifact BackupArtifactOut) BackupArtifactOut {
	metadata := map[string]any{}
	if strings.TrimSpace(metadataJSON) != "" {
		var parsed any
		if err := pyjson.DecodeUseNumber([]byte(metadataJSON), &parsed); err == nil {
			if m, ok := parsed.(map[string]any); ok {
				metadata = m
			}
		}
	}
	metadataCopy := make(map[string]any, len(metadata))
	maps.Copy(metadataCopy, metadata)
	if noteVal, ok := metadataCopy["note"]; ok {
		if note, ok := noteVal.(string); ok {
			artifact.Note = &note
		}
		delete(metadataCopy, "note")
	}
	artifact.Metadata = metadataCopy
	if artifact.Metadata == nil {
		artifact.Metadata = map[string]any{}
	}
	return artifact
}

func pyMarshalDefault(v any) ([]byte, error) { return pyjson.Dumps(v) }

func pyMarshalNoEscape(v any) ([]byte, error) {
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	return pyjson.Marshal(v, opts)
}

// BackupMaxUploadBytes 返回备份上传端点接受的
// 最大序列化数据大小。
func (s *Service) BackupMaxUploadBytes() int64 { return s.backupMaxUpload() }

// BackupUploadBodyBudget 返回当前配置下的备份上传请求体预算。
func (s *Service) BackupUploadBodyBudget() int64 {
	return BackupUploadBodyBudget(s.backupMaxUpload())
}

// UploadDB 对应 POST /admin/backups/upload-db。
func (s *Service) UploadDB(ctx context.Context, actor *store.User, ledgerExternalID, rawFileName, contentType string, raw []byte, note, metadata string) (*BackupArtifactUploadOut, error) {
	ledger, err := s.accessibleLedgerByExternalID(ctx, actor.ID, ledgerExternalID)
	if err != nil {
		return nil, s.internalErr("upload db ledger", err)
	}
	if ledger == nil {
		return nil, httpError(404, "Ledger not found")
	}
	if len(raw) == 0 {
		return nil, httpError(400, "Backup file is empty")
	}
	if int64(len(raw)) > s.backupMaxUpload() {
		return nil, httpError(413, "Backup upload too large")
	}
	metadataObj := pyjson.Object{}
	if strings.TrimSpace(metadata) != "" {
		ordered, oerr := pyjson.DecodeOrdered([]byte(metadata))
		if oerr != nil {
			return nil, httpError(400, "Backup metadata must be valid JSON")
		}
		obj, ok := ordered.(pyjson.Object)
		if !ok {
			return nil, httpError(400, "Backup metadata must be a JSON object")
		}
		for _, m := range obj {
			metadataObj.Set(m.Key, m.Value)
		}
	}
	if note != "" {
		metadataObj.Set("note", note)
	}
	artifactID := uuid.NewString()
	fileName := safeFileName(rawFileName, "backup.sqlite3")
	root, err := s.backupRoot()
	if err != nil {
		return nil, s.internalErr("upload db root", err)
	}
	targetDir, err := backupUploadDir(root, ledger.ID, "db")
	if err != nil {
		return nil, s.internalErr("upload db dir", err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, s.internalErr("upload db dir", err)
	}
	targetPath := filepath.Join(targetDir, artifactID+"_"+fileName)
	if err := os.WriteFile(targetPath, raw, 0o600); err != nil {
		return nil, s.internalErr("upload db write", err)
	}
	sum := sha256.Sum256(raw)
	now := s.now()
	var contentTypePtr *string
	if contentType != "" {
		contentTypePtr = &contentType
	}
	metadataJSON, err := pyMarshalDefault(metadataObj)
	if err != nil {
		_ = os.Remove(targetPath)
		return nil, s.internalErr("upload db metadata", err)
	}
	artifact := BackupArtifactOut{
		ID:          artifactID,
		LedgerID:    ledger.ExternalID,
		Kind:        "db",
		FileName:    fileName,
		ContentType: contentTypePtr,
		Checksum:    hex.EncodeToString(sum[:]),
		Size:        int64(len(raw)),
		CreatedAt:   formatTime(now),
		CreatedBy:   actor.ID,
		Metadata:    nil,
	}
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_artifacts(
			id, user_id, ledger_id, kind, file_name, storage_path, content_type,
			checksum_sha256, size_bytes, metadata_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			artifactID, actor.ID, ledger.ID, "db", fileName, targetPath, nullableText(contentTypePtr),
			artifact.Checksum, artifact.Size, string(metadataJSON), store.FormatTime(now)); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, &ledger.ID, "backup_upload_db",
			map[string]any{"ledgerId": ledger.ExternalID, "artifactId": artifactID, "size": artifact.Size}, now)
	})
	if err != nil {
		_ = os.Remove(targetPath)
		return nil, s.internalErr("upload db tx", err)
	}
	base := artifactPayload(string(metadataJSON), artifact)
	return &BackupArtifactUploadOut{BackupArtifactOut: base, SnapshotID: nil}, nil
}

// 备份快照是保持字段插入序的 JSON 文档，不是实体载荷；按有序对象读写以保持格式与字节布局。
func normalizeSnapshotPayload(payload, metadata pyjson.Object) (pyjson.Object, error) {
	var normalized pyjson.Object
	if rawContent, ok := payload.Get("content"); ok {
		if content, ok := rawContent.(string); ok && strings.TrimSpace(content) != "" {
			if verr := pyjson.ValidateObjectString(content); verr != nil {
				if errors.Is(verr, pyjson.ErrNotObject) {
					return nil, httpError(400, "Snapshot content must be a JSON object")
				}
				return nil, httpError(400, "Snapshot content is not valid JSON")
			}
			// 等价于 dict(payload)：复制顶层成员并保持插入序。
			for _, m := range payload {
				normalized.Set(m.Key, m.Value)
			}
		}
	}
	if normalized == nil {
		opts := pyjson.DefaultOptions()
		opts.EnsureASCII = false
		raw, err := pyjson.EncodeString(payload, opts)
		if err != nil {
			return nil, err
		}
		normalized = pyjson.Object{{Key: "content", Value: raw}}
	}
	payloadMetadata := pyjson.Object{}
	if existingRaw, ok := normalized.Get("metadata"); ok {
		if existing, ok := existingRaw.(pyjson.Object); ok {
			for _, m := range existing {
				payloadMetadata.Set(m.Key, m.Value)
			}
		}
	}
	for _, m := range metadata {
		payloadMetadata.Set(m.Key, m.Value)
	}
	normalized.Set("metadata", payloadMetadata)
	return normalized, nil
}

func nullableText(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

var errBackupArtifactTooLarge = errors.New("backup artifact exceeds upload limit")

// backupArtifactWriter 将编码结果直接写入 artifact 文件，同时累计字节数与
// SHA-256；超过上传上限时在写入该块前返回 errBackupArtifactTooLarge。
type backupArtifactWriter struct {
	dst  io.Writer
	hash hash.Hash
	max  int64
	size int64
}

func (w *backupArtifactWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.max-w.size {
		return 0, errBackupArtifactTooLarge
	}
	n, err := w.dst.Write(p)
	if n > 0 {
		_, _ = w.hash.Write(p[:n])
		w.size += int64(n)
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// writeBackupSnapshotArtifact 流式写入排序后的快照 artifact，边写边算 checksum
// 与大小。失败时删除可能留下的部分文件，成功时文件已关闭并落盘。
func writeBackupSnapshotArtifact(path string, normalized pyjson.Object, opts pyjson.Options, maxBytes int64) (string, int64, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	writer := &backupArtifactWriter{dst: file, hash: sha256.New(), max: maxBytes}
	encodeErr := pyjson.Write(writer, normalized, opts)
	if encodeErr == nil {
		encodeErr = file.Close()
	} else {
		_ = file.Close()
	}
	if encodeErr != nil {
		_ = os.Remove(path)
		return "", 0, encodeErr
	}
	return hex.EncodeToString(writer.hash.Sum(nil)), writer.size, nil
}

// UploadSnapshot 对应 POST /admin/backups/upload-snapshot。
func (s *Service) UploadSnapshot(ctx context.Context, actor *store.User, ledgerID string, payload pyjson.Object, note *string, metadata pyjson.Object) (*BackupArtifactUploadOut, error) {
	ledger, err := s.accessibleLedgerByExternalID(ctx, actor.ID, ledgerID)
	if err != nil {
		return nil, s.internalErr("upload snapshot ledger", err)
	}
	if ledger == nil {
		return nil, httpError(404, "Ledger not found")
	}
	metadataObj := pyjson.Object{}
	for _, m := range metadata {
		metadataObj.Set(m.Key, m.Value)
	}
	if note != nil && *note != "" {
		metadataObj.Set("note", *note)
	}
	normalized, err := normalizeSnapshotPayload(payload, metadataObj)
	if err != nil {
		return nil, err
	}
	artifactID := uuid.NewString()
	fileName := safeFileName(ledger.ExternalID+"-"+artifactID+".json", "snapshot.json")
	root, err := s.backupRoot()
	if err != nil {
		return nil, s.internalErr("upload snapshot root", err)
	}
	targetDir, err := backupUploadDir(root, ledger.ID, "snapshot")
	if err != nil {
		return nil, s.internalErr("upload snapshot dir", err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, s.internalErr("upload snapshot dir", err)
	}
	targetPath := filepath.Join(targetDir, fileName)
	artifactOpts := pyjson.DefaultOptions()
	artifactOpts.EnsureASCII = false
	artifactOpts.SortKeys = true
	checksum, payloadSize, err := writeBackupSnapshotArtifact(targetPath, normalized, artifactOpts, s.backupMaxUpload())
	if err != nil {
		var pathErr *os.PathError
		switch {
		case errors.Is(err, errBackupArtifactTooLarge):
			return nil, httpError(413, "Backup upload too large")
		case errors.As(err, &pathErr):
			return nil, s.internalErr("upload snapshot write", err)
		default:
			return nil, s.internalErr("upload snapshot marshal", err)
		}
	}
	now := s.now()
	contentType := "application/json"
	artifact := BackupArtifactOut{
		ID:          artifactID,
		LedgerID:    ledger.ExternalID,
		Kind:        "snapshot",
		FileName:    fileName,
		ContentType: &contentType,
		Checksum:    checksum,
		Size:        payloadSize,
		CreatedAt:   formatTime(now),
		CreatedBy:   actor.ID,
		Metadata:    nil,
	}
	metadataJSON, err := pyMarshalDefault(metadataObj)
	if err != nil {
		_ = os.Remove(targetPath)
		return nil, s.internalErr("upload snapshot metadata", err)
	}
	// 数据库列保持 normalized 的键插入序，直接追加编码得到 []byte，避免
	// strings.Builder 到 []byte 的整份复制；排序与插入序字节数相同，用
	// artifact 大小预分配可避免追加扩容与临时缓冲。
	insertionOpts := pyjson.DefaultOptions()
	insertionOpts.EnsureASCII = false
	snapshotJSONBytes, err := pyjson.Append(make([]byte, 0, int(payloadSize)), normalized, insertionOpts)
	if err != nil {
		_ = os.Remove(targetPath)
		return nil, s.internalErr("upload snapshot json", err)
	}
	snapshotID := uuid.NewString()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_artifacts(
			id, user_id, ledger_id, kind, file_name, storage_path, content_type,
			checksum_sha256, size_bytes, metadata_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			artifactID, actor.ID, ledger.ID, "snapshot", fileName, targetPath, contentType,
			artifact.Checksum, artifact.Size, string(metadataJSON), store.FormatTime(now)); err != nil {
			return err
		}
		// 直接把 JSON 字节作为绑定参数，让 SQLite 转换为 TEXT，避免
		// 再复制一份等大的 Go 字符串 snapshot_json。
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_snapshots(id, user_id, ledger_id, snapshot_json, note, created_at)
			VALUES (?, ?, ?, CAST(? AS TEXT), ?, ?)`, snapshotID, actor.ID, ledger.ID, snapshotJSONBytes,
			nullableText(note), store.FormatTime(now)); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, &ledger.ID, "backup_upload_snapshot",
			map[string]any{
				"ledgerId":   ledger.ExternalID,
				"artifactId": artifactID,
				"snapshotId": snapshotID,
				"size":       artifact.Size,
			}, now)
	})
	if err != nil {
		_ = os.Remove(targetPath)
		return nil, s.internalErr("upload snapshot tx", err)
	}
	base := artifactPayload(string(metadataJSON), artifact)
	return &BackupArtifactUploadOut{BackupArtifactOut: base, SnapshotID: &snapshotID}, nil
}

// ListArtifacts 对应 GET /admin/backups/artifacts；按 Ledger.user_id == caller（owner 维度）。
func (s *Service) ListArtifacts(ctx context.Context, actor *store.User, ledgerID string, kind *string, limit int) ([]BackupArtifactOut, error) {
	query := `SELECT a.id, l.external_id, a.kind, a.file_name, a.content_type, a.checksum_sha256,
		a.size_bytes, a.created_at, a.user_id, a.metadata_json
		FROM backup_artifacts a JOIN ledgers l ON l.id = a.ledger_id
		WHERE l.user_id = ?`
	args := []any{actor.ID}
	if ledgerID != "" {
		ledger, err := s.accessibleLedgerByExternalID(ctx, actor.ID, ledgerID)
		if err != nil {
			return nil, s.internalErr("list artifacts ledger", err)
		}
		if ledger == nil {
			return nil, httpError(404, "Ledger not found")
		}
		query += " AND a.ledger_id = ?"
		args = append(args, ledger.ID)
	}
	if kind != nil {
		query += " AND a.kind = ?"
		args = append(args, *kind)
	}
	query += " ORDER BY a.created_at DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.st.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, s.internalErr("list artifacts", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]BackupArtifactOut, 0)
	for rows.Next() {
		var (
			artifact                 BackupArtifactOut
			contentType              *string
			createdRaw, metadataJSON string
		)
		if err := rows.Scan(&artifact.ID, &artifact.LedgerID, &artifact.Kind, &artifact.FileName,
			&contentType, &artifact.Checksum, &artifact.Size, &createdRaw, &artifact.CreatedBy, &metadataJSON); err != nil {
			return nil, s.internalErr("scan artifact", err)
		}
		artifact.ContentType = contentType
		created, err := store.ParseTime(createdRaw)
		if err != nil {
			return nil, s.internalErr("parse artifact created_at", err)
		}
		artifact.CreatedAt = formatTime(created)
		out = append(out, artifactPayload(metadataJSON, artifact))
	}
	if err := rows.Err(); err != nil {
		return nil, s.internalErr("list artifacts rows", err)
	}
	return out, nil
}

// BackupCreateOut 是 POST /admin/backups/create 响应。
type BackupCreateOut struct {
	SnapshotID string `json:"snapshot_id"`
	LedgerID   string `json:"ledger_id"`
	CreatedAt  string `json:"created_at"`
}

// CreateBackup 取最新 ledger_snapshot upsert 生成 BackupSnapshot。
func (s *Service) CreateBackup(ctx context.Context, actor *store.User, ledgerExternalID string, note *string) (*BackupCreateOut, error) {
	ledger, err := s.accessibleLedgerByExternalID(ctx, actor.ID, ledgerExternalID)
	if err != nil {
		return nil, s.internalErr("create backup ledger", err)
	}
	if ledger == nil {
		return nil, httpError(404, "Ledger not found")
	}
	db := s.st.ReadDB()
	var payloadText string
	err = db.QueryRowContext(ctx, `SELECT payload FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot' AND action = 'upsert'
		ORDER BY seq DESC LIMIT 1`, ledger.ID).Scan(&payloadText)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, httpError(404, "No snapshot for ledger")
		}
		return nil, s.internalErr("create backup snapshot lookup", err)
	}
	snapshotJSON := payloadText
	if parsed, err := pyjson.DecodeOrdered([]byte(payloadText)); err == nil {
		if raw, err := pyMarshalNoEscape(parsed); err == nil {
			snapshotJSON = string(raw)
		}
	}
	snapshotID := uuid.NewString()
	now := s.now()
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_snapshots(id, user_id, ledger_id, snapshot_json, note, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, snapshotID, actor.ID, ledger.ID, snapshotJSON, nullableText(note), store.FormatTime(now)); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, &ledger.ID, "backup_create",
			map[string]any{"ledgerId": ledgerExternalID, "snapshotId": snapshotID}, now)
	})
	if err != nil {
		return nil, s.internalErr("create backup tx", err)
	}
	return &BackupCreateOut{SnapshotID: snapshotID, LedgerID: ledgerExternalID, CreatedAt: formatTime(now)}, nil
}

// BackupRestoreOut 是 POST /admin/backups/restore 响应。
type BackupRestoreOut struct {
	Restored bool   `json:"restored"`
	LedgerID string `json:"ledger_id"`
	ChangeID int64  `json:"change_id"`
}

// RestoreBackup 恢复快照：追加 ledger_snapshot_restore 事件、重建投影、审计并广播。
func (s *Service) RestoreBackup(ctx context.Context, actor *store.User, snapshotID string, deviceID *string) (*BackupRestoreOut, error) {
	db := s.st.ReadDB()
	var (
		userID, backupLedgerID, snapshotJSON string
		note                                 sql.NullString
	)
	err := db.QueryRowContext(ctx, `SELECT user_id, ledger_id, snapshot_json, note
		FROM backup_snapshots WHERE id = ?`, snapshotID).Scan(&userID, &backupLedgerID, &snapshotJSON, &note)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, httpError(404, "Snapshot not found")
		}
		return nil, s.internalErr("restore snapshot lookup", err)
	}
	var ledgerID, ledgerOwner, externalID string
	err = db.QueryRowContext(ctx, `SELECT id, user_id, external_id FROM ledgers WHERE id = ?`, backupLedgerID).
		Scan(&ledgerID, &ledgerOwner, &externalID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, httpError(404, "Ledger not found")
		}
		return nil, s.internalErr("restore ledger lookup", err)
	}
	if ledgerOwner != actor.ID && !actor.IsAdmin {
		return nil, httpError(404, "Ledger not found")
	}
	ordered, oerr := pyjson.DecodeOrdered([]byte(snapshotJSON))
	if oerr != nil {
		ordered = pyjson.Object{}
	}
	payloadBytes, err := pyMarshalDefault(ordered)
	if err != nil {
		return nil, s.internalErr("restore payload marshal", err)
	}
	now := s.now()
	var device *string
	if deviceID != nil {
		v := *deviceID
		device = &v
	}
	actorID := actor.ID
	var seq int64
	gcRoot := ""
	if s.cfg != nil {
		gcRoot = attach.ResolveStorageRoot(s.cfg.AttachmentStorageDir)
	}
	gcCtx, collector := attach.WithGCCollector(ctx, gcRoot)
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		change := &store.Change{
			Scope:             store.ScopeLedger,
			ScopeKey:          ledgerID,
			LedgerID:          &ledgerID,
			UserID:            actor.ID,
			EntityType:        "ledger_snapshot",
			EntitySyncID:      "ledger_snapshot_restore",
			Action:            store.ActionUpsert,
			Payload:           payloadBytes,
			UpdatedAt:         now,
			UpdatedByDeviceID: device,
			UpdatedByUserID:   &actorID,
		}
		if err := store.Append(ctx, tx, change); err != nil {
			return err
		}
		seq = change.Seq
		if restored, ok := extractSnapshotContent(ordered); ok {
			if err := rebuildProjectionFromSnapshot(gcCtx, tx, ledgerID, ledgerOwner, restored, seq, now); err != nil {
				return err
			}
		}
		if err := collector.Flush(gcCtx, tx); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &actor.ID, &ledgerID, "backup_restore",
			map[string]any{"snapshotId": snapshotID}, now)
	})
	if err != nil {
		return nil, s.internalErr("restore tx", err)
	}
	for _, hook := range s.onRestored {
		hook(ledgerID)
	}
	collector.Unlink(s.logger)
	if s.hub != nil {
		_ = s.hub.BroadcastToUser(ledgerOwner, map[string]any{
			"type":            "backup_restore",
			"serverCursor":    seq,
			"serverTimestamp": formatTime(now),
		})
	}
	return &BackupRestoreOut{Restored: true, LedgerID: externalID, ChangeID: seq}, nil
}

func extractSnapshotContent(payload any) (map[string]any, bool) {
	payloadMap, ok := snapshotObjectMap(payload)
	if !ok {
		return nil, false
	}
	content, ok := payloadMap["content"].(string)
	if !ok || strings.TrimSpace(content) == "" {
		return nil, false
	}
	parsed, err := pyjson.DecodeOrdered([]byte(content))
	if err != nil {
		return nil, false
	}
	m, ok := snapshotObjectMap(parsed)
	return m, ok
}

var _ = time.Now
