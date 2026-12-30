package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// ImageCache 是图片缓存接缝：写路径先独占预留，事务提交后提交租约，
// 失败/回滚时释放租约，避免事务重试把一次性图片令牌提前消费掉。
type ImageCache interface {
	ReserveImage(userID, imageID string) (data []byte, mimeType, lease string, ok bool)
	CommitImage(lease string) bool
	ReleaseImage(lease string) bool
}

// AttachmentResolver 把缓存图片落为 attachment_files；未注入时不执行图片落盘。
type AttachmentResolver interface {
	ResolveImageToAttachment(ctx context.Context, tx *sql.Tx, ledgerID, userID, imageID, mimeType string, data []byte) (string, error)
}

// resolveTransactionAttachments 按上游 mcp/attachments.py 语义解析条目级附件：
// 保持传入顺序，拒绝空 ID/重复/跨账本/非 transaction/未知文件。
func resolveTransactionAttachments(ctx context.Context, tx *sql.Tx, ledgerID string, attachments any) ([]any, error) {
	items, _ := toAnySlice(attachments)
	fileIDs := make([]string, 0, len(items))
	for idx, raw := range items {
		var (
			rawID any
			has   bool
		)
		switch entry := raw.(type) {
		case map[string]any:
			rawID, has = entry["cloudFileId"]
		case pyjson.Object:
			rawID, has = entry.Get("cloudFileId")
		default:
			return nil, validationf("attachments[%d] must be an object", idx)
		}
		id := ""
		if has && rawID != nil {
			id = strings.TrimSpace(stringValue(rawID))
		}
		if id == "" {
			return nil, validationf("attachments must contain non-empty uploaded file IDs")
		}
		fileIDs = append(fileIDs, id)
	}
	if len(fileIDs) == 0 {
		return []any{}, nil
	}
	seen := map[string]bool{}
	for _, id := range fileIDs {
		if seen[id] {
			return nil, validationf("Duplicate attachment file IDs are not allowed")
		}
		seen[id] = true
	}
	placeholders := make([]string, len(fileIDs))
	args := make([]any, 0, len(fileIDs)+1)
	for i, id := range fileIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, ledgerID)
	rows, err := tx.QueryContext(ctx, `
		SELECT id, file_name, size_bytes, mime_type, sha256
		FROM attachment_files
		WHERE id IN (`+strings.Join(placeholders, ",")+`)
		  AND ledger_id = ? AND attachment_kind = 'transaction'`,
		args...)
	if err != nil {
		return nil, &UnexpectedError{Err: fmt.Errorf("查交易附件：%w", err)}
	}
	defer func() { _ = rows.Close() }()
	type fileRow struct {
		name, mime, sha sql.NullString
		size            int64
	}
	found := map[string]fileRow{}
	for rows.Next() {
		var (
			id string
			fr fileRow
		)
		if err := rows.Scan(&id, &fr.name, &fr.size, &fr.mime, &fr.sha); err != nil {
			return nil, &UnexpectedError{Err: err}
		}
		found[id] = fr
	}
	if err := rows.Err(); err != nil {
		return nil, &UnexpectedError{Err: err}
	}
	if len(found) != len(fileIDs) {
		return nil, validationf("Attachment not found in the target ledger; upload it there first")
	}
	out := make([]any, 0, len(fileIDs))
	for idx, id := range fileIDs {
		fr := found[id]
		original := "attachment.bin"
		if fr.name.Valid && strings.TrimSpace(fr.name.String) != "" {
			original = fr.name.String
		}
		var mime any
		if fr.mime.Valid {
			mime = fr.mime.String
		}
		var sha any
		if fr.sha.Valid {
			sha = fr.sha.String
		}
		out = append(out, map[string]any{
			"fileName":     id + "_" + original,
			"originalName": original,
			"fileSize":     fr.size,
			"mimeType":     mime,
			"cloudFileId":  id,
			"cloudSha256":  sha,
			"sortOrder":    idx,
		})
	}
	return out, nil
}

var _ = errors.Is
