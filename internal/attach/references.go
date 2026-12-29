package attach

import (
	"context"
	"database/sql"
	"fmt"
)

// Queryer is the SQL subset used by attachment reference checks. Both
// *sql.DB and *sql.Tx satisfy it.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// AttachmentReferencedByUser reports whether fileID is referenced by a
// transaction projection or category icon of userID. The JSON columns are
// parsed as JSON (guarded by json_valid) so file IDs containing LIKE
// wildcards or other special characters are matched literally.
func AttachmentReferencedByUser(ctx context.Context, q Queryer, userID, fileID string) (bool, error) {
	if userID == "" || fileID == "" {
		return false, nil
	}
	var count int
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM read_tx_projection tx
		WHERE tx.user_id = ? AND (
			(json_valid(tx.attachments_json) AND EXISTS (
				SELECT 1 FROM json_each(tx.attachments_json) e
				WHERE json_extract(e.value, '$.cloudFileId') = ?
			))
			OR (json_valid(tx.pending_attachment_gc_json) AND EXISTS (
				SELECT 1 FROM json_each(tx.pending_attachment_gc_json) e
				WHERE e.key = ?
			))
		)`, userID, fileID, fileID).Scan(&count); err != nil {
		return false, fmt.Errorf("扫描附件引用：%w", err)
	}
	if count > 0 {
		return true, nil
	}
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM user_category_projection
		WHERE user_id = ? AND icon_cloud_file_id = ?`, userID, fileID).Scan(&count); err != nil {
		return false, fmt.Errorf("扫描分类图标引用：%w", err)
	}
	return count > 0, nil
}

// AttachmentReferencedInLedger reports whether fileID is referenced by a
// transaction projection in ledgerID. Category icons are user-scoped and are
// not considered here.
func AttachmentReferencedInLedger(ctx context.Context, q Queryer, ledgerID, fileID string) (bool, error) {
	if ledgerID == "" || fileID == "" {
		return false, nil
	}
	var count int
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM read_tx_projection tx
		WHERE tx.ledger_id = ? AND (
			(json_valid(tx.attachments_json) AND EXISTS (
				SELECT 1 FROM json_each(tx.attachments_json) e
				WHERE json_extract(e.value, '$.cloudFileId') = ?
			))
			OR (json_valid(tx.pending_attachment_gc_json) AND EXISTS (
				SELECT 1 FROM json_each(tx.pending_attachment_gc_json) e
				WHERE e.key = ?
			))
		)`, ledgerID, fileID, fileID).Scan(&count); err != nil {
		return false, fmt.Errorf("扫描账本附件引用：%w", err)
	}
	return count > 0, nil
}
