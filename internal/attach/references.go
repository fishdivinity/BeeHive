package attach

import (
	"context"
	"database/sql"
	"fmt"
)

// Queryer 是附件引用检查使用的 SQL 子集。
// *sql.DB 与 *sql.Tx 都满足它。
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// AttachmentReferencedByUser 报告 fileID 是否被 userID 的
// 交易投影或分类图标引用。JSON 列按 JSON 解析（由 json_valid 兜底），
// 因此包含 LIKE 通配符或其他特殊字符的文件 ID
// 都按字面量匹配。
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

// AttachmentReferencedInLedger 报告 fileID 是否被 ledgerID 中的
// 交易投影引用。分类图标属于用户作用域，
// 不在此处考虑。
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
