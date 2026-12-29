package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

// ErrCleanupStale marks a cleanup record whose server-side eligibility changed
// after the scan. The client must rescan before retrying.
var ErrCleanupStale = errors.New("清理记录已变化，请重新扫描")

func cleanupStale(detail string) error {
	if detail == "" {
		return ErrCleanupStale
	}
	return fmt.Errorf("%w：%s", ErrCleanupStale, detail)
}

// Clean 批量清理；每条记录单独事务提交，失败继续，文件 IO 在 commit 后完成。
// 请求里的 title/subtitle/size/file_path/can_clean/broken_file_ids 等均不作为
// 删除依据：每个 type 只按稳定键定位对象，并在事务内重跑扫描条件。
func (s *Service) Clean(ctx context.Context, records []OrphanRecord, actorUserID ...string) (*CleanResult, error) {
	actor := ""
	if len(actorUserID) > 0 {
		actor = actorUserID[0]
	}
	for _, r := range records {
		if !knownOrphanTypes[r.Type] {
			return nil, httpError(400, "unknown orphan type: "+r.Type)
		}
	}
	result := &CleanResult{SuccessCount: 0, Failures: make([]CleanFailure, 0)}
	for _, record := range records {
		var ops []func() error
		err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
			return s.dispatchClean(ctx, tx, record, actor, &ops)
		})
		if err != nil {
			if s.cleanupLogger != nil {
				s.cleanupLogger.Warn("clean record db failed", "record", record.UniqueKey(), "error", err)
			}
			result.Failures = append(result.Failures, CleanFailure{RecordKey: record.UniqueKey(), Error: err.Error()})
			continue
		}
		result.SuccessCount++
		for _, op := range ops {
			if op == nil {
				continue
			}
			if err := op(); err != nil {
				if s.cleanupLogger != nil {
					s.cleanupLogger.Warn("clean record file op failed", "record", record.UniqueKey(), "error", err)
				}
			}
		}
	}
	return result, nil
}

func (s *Service) dispatchClean(ctx context.Context, tx *sql.Tx, r OrphanRecord, actorUserID string, ops *[]func() error) error {
	switch r.Type {
	case OrphanTxMissingCategory:
		return clearTxFieldIfStillMissing(ctx, tx, r, "category_sync_id", "category_name", "user_category_projection")
	case OrphanTxMissingAccount:
		return clearTxFieldIfStillMissing(ctx, tx, r, "account_sync_id", "account_name", "user_account_projection")
	case OrphanTxMissingFromAccount:
		return clearTxFieldIfStillMissing(ctx, tx, r, "from_account_sync_id", "from_account_name", "user_account_projection")
	case OrphanTxMissingToAccount:
		return clearTxFieldIfStillMissing(ctx, tx, r, "to_account_sync_id", "to_account_name", "user_account_projection")
	case OrphanBudgetMissingCategory:
		return clearBudgetCategoryIfStillMissing(ctx, tx, r)
	case OrphanCategoryMissingParent:
		return deleteOrphanCategory(ctx, tx, r, actorUserID, s.now())
	case OrphanSyncChangeMissingEntity:
		return deleteSyncChangeIfStillMissing(ctx, tx, r)
	case OrphanAttachmentNoRef:
		return s.deleteAttachmentNoRef(ctx, tx, r, ops)
	case OrphanAttachmentFileMissing:
		return s.deleteAttachmentFileMissing(ctx, tx, r)
	case OrphanDiskFileNoRow:
		return s.planDiskFileRemoval(ctx, tx, r, ops)
	case OrphanTxRefBrokenAttachment:
		return s.stripBrokenAttachmentsIfStillBroken(ctx, tx, r)
	default:
		return fmt.Errorf("unknown OrphanType: %s", r.Type)
	}
}

func clearTxFieldIfStillMissing(ctx context.Context, tx *sql.Tx, r OrphanRecord, syncColumn, nameColumn, refTable string) error {
	ledgerID, syncID, err := ledgerSyncFromRecord(r)
	if err != nil {
		return err
	}
	var current sql.NullString
	err = tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT %s FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`, syncColumn),
		ledgerID, syncID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !current.Valid {
		return nil
	}
	var eligible int
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM read_tx_projection tx
		WHERE tx.ledger_id = ? AND tx.sync_id = ? AND tx.%s IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM %s ref WHERE ref.user_id = tx.user_id AND ref.sync_id = tx.%s)`,
		syncColumn, refTable, syncColumn), ledgerID, syncID).Scan(&eligible); err != nil {
		return err
	}
	if eligible == 0 {
		return cleanupStale("引用的分类或账户已存在")
	}
	res, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE read_tx_projection SET %s = NULL, %s = NULL
		WHERE ledger_id = ? AND sync_id = ? AND %s IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM %s ref WHERE ref.user_id = read_tx_projection.user_id AND ref.sync_id = read_tx_projection.%s)`,
		syncColumn, nameColumn, syncColumn, refTable, syncColumn), ledgerID, syncID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("引用的分类或账户已变化")
	}
	return nil
}

func clearBudgetCategoryIfStillMissing(ctx context.Context, tx *sql.Tx, r OrphanRecord) error {
	ledgerID, syncID, err := ledgerSyncFromRecord(r)
	if err != nil {
		return err
	}
	var userID string
	var category sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT user_id, category_sync_id FROM read_budget_projection WHERE ledger_id = ? AND sync_id = ?`,
		ledgerID, syncID).Scan(&userID, &category)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !category.Valid {
		return nil
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ? AND sync_id = ?`,
		userID, category.String).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return cleanupStale("引用的分类已存在")
	}
	res, err := tx.ExecContext(ctx, `UPDATE read_budget_projection SET category_sync_id = NULL
		WHERE ledger_id = ? AND sync_id = ? AND category_sync_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM user_category_projection cat
			WHERE cat.user_id = read_budget_projection.user_id AND cat.sync_id = read_budget_projection.category_sync_id)`,
		ledgerID, syncID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("预算引用的分类已变化")
	}
	return nil
}

func deleteSyncChangeIfStillMissing(ctx context.Context, tx *sql.Tx, r OrphanRecord) error {
	if r.RowID == nil || *r.RowID == "" {
		return fmt.Errorf("sync_change record 缺 row_id (change_id)")
	}
	changeID, err := parseInt64(*r.RowID)
	if err != nil {
		return fmt.Errorf("sync_change record 的 row_id 非法: %w", err)
	}
	var userID, entityType, entitySyncID, action string
	err = tx.QueryRowContext(ctx, `SELECT user_id, entity_type, entity_sync_id, action FROM change_log WHERE seq = ?`,
		changeID).Scan(&userID, &entityType, &entitySyncID, &action)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if action == "delete" {
		return cleanupStale("同步事件不是缺失实体的 upsert")
	}
	var table string
	switch entityType {
	case "transaction":
		table = "read_tx_projection"
	case "account":
		table = "user_account_projection"
	case "category":
		table = "user_category_projection"
	case "tag":
		table = "user_tag_projection"
	case "budget":
		table = "read_budget_projection"
	default:
		return cleanupStale("同步事件类型不在清理范围")
	}
	var exists int
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE user_id = ? AND sync_id = ?`, table),
		userID, entitySyncID).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return cleanupStale("缺失实体已存在")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM change_log WHERE seq = ? AND action != 'delete'
		AND entity_type = ? AND entity_sync_id = ?`, changeID, entityType, entitySyncID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("同步事件已变化")
	}
	return nil
}

func (s *Service) deleteAttachmentNoRef(ctx context.Context, tx *sql.Tx, r OrphanRecord, ops *[]func() error) error {
	if r.RowID == nil || *r.RowID == "" {
		return fmt.Errorf("attachment record 缺 row_id")
	}
	id := *r.RowID
	var userID string
	var storagePath sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT user_id, storage_path FROM attachment_files WHERE id = ?`, id).Scan(&userID, &storagePath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	referenced, err := attach.AttachmentReferencedByUser(ctx, tx, userID, id)
	if err != nil {
		return err
	}
	if referenced {
		return cleanupStale("附件仍被引用")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("附件记录已变化")
	}
	if strings.TrimSpace(storagePath.String) != "" {
		path := storagePath.String
		*ops = append(*ops, func() error {
			return s.unlinkAttachmentAfterCommit(ctx, userID, id, path)
		})
	}
	return nil
}

// unlinkAttachmentAfterCommit 在行事务提交后重新打开写事务检查引用，再删除
// 物理文件；删除与检查在同一写锁内完成，避免刚检查完又出现新引用。
func (s *Service) unlinkAttachmentAfterCommit(ctx context.Context, userID, id, storagePath string) error {
	root := s.storageRoot()
	return s.st.WithTx(ctx, func(tx *sql.Tx) error {
		var rows int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachment_files WHERE id = ? OR storage_path = ?`,
			id, storagePath).Scan(&rows); err != nil {
			return fmt.Errorf("读取附件行：%w", err)
		}
		if rows > 0 {
			return fmt.Errorf("附件记录仍然存在，跳过物理文件删除")
		}
		referenced, err := attach.AttachmentReferencedByUser(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if referenced {
			return fmt.Errorf("附件仍被引用，跳过物理文件删除")
		}
		removed, err := attach.RemoveStorageFile(root, storagePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		attach.RemoveEmptyParents(removed, root)
		return nil
	})
}

func attachmentFilePresent(root, storagePath string) bool {
	if strings.TrimSpace(storagePath) == "" {
		return false
	}
	_, _, err := attach.StatStorageFile(root, storagePath)
	return err == nil
}

func (s *Service) deleteAttachmentFileMissing(ctx context.Context, tx *sql.Tx, r OrphanRecord) error {
	if r.RowID == nil || *r.RowID == "" {
		return fmt.Errorf("attachment record 缺 row_id")
	}
	id := *r.RowID
	var storage sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT storage_path FROM attachment_files WHERE id = ?`, id).Scan(&storage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(storage.String) == "" {
		return cleanupStale("附件存储路径为空")
	}
	if attachmentFilePresent(s.storageRoot(), storage.String) {
		return cleanupStale("附件文件已存在")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("附件记录已变化")
	}
	return nil
}

func isSkippedStoragePath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return true
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return attach.IsNonAttachmentDir(first)
}

// attachmentPathHasRow 判断是否已有 attachment_files 行指向同一物理路径；
// 两边都按存储根规则解析后再比较，避免相对路径或符号链接造成漏判。
func attachmentPathHasRow(ctx context.Context, tx *sql.Tx, root, realPath string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT storage_path FROM attachment_files WHERE storage_path IS NOT NULL AND storage_path != ''`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return false, err
		}
		resolved, err := attach.ResolveStoragePath(root, stored)
		if err != nil {
			continue
		}
		if resolved == realPath {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Service) planDiskFileRemoval(ctx context.Context, tx *sql.Tx, r OrphanRecord, ops *[]func() error) error {
	if r.FilePath == nil || strings.TrimSpace(*r.FilePath) == "" {
		return fmt.Errorf("disk file record 缺 file_path")
	}
	root := s.storageRoot()
	realPath, err := attach.ResolveStoragePath(root, *r.FilePath)
	if err != nil {
		return fmt.Errorf("磁盘孤儿路径不合法: %w", err)
	}
	if isSkippedStoragePath(root, realPath) {
		return cleanupStale("目录不属于附件存储区")
	}
	info, err := os.Lstat(realPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return cleanupStale("目标不是普通文件")
	}
	hasRow, err := attachmentPathHasRow(ctx, tx, root, realPath)
	if err != nil {
		return err
	}
	if hasRow {
		return cleanupStale("磁盘文件已关联数据库行")
	}
	*ops = append(*ops, func() error {
		return s.removeDiskFileAtomically(ctx, realPath)
	})
	return nil
}

// removeDiskFileAtomically 在写事务内确认无数据库行、路径仍安全且仍是普通
// 文件后删除；单写连接保证确认与 unlink 之间不会插入新的附件行。
func (s *Service) removeDiskFileAtomically(ctx context.Context, realPath string) error {
	root := s.storageRoot()
	return s.st.WithTx(ctx, func(tx *sql.Tx) error {
		current, err := attach.ResolveStoragePath(root, realPath)
		if err != nil || current != realPath {
			return fmt.Errorf("磁盘路径已变化，跳过删除")
		}
		if isSkippedStoragePath(root, realPath) {
			return fmt.Errorf("目录不属于附件存储区，跳过删除")
		}
		hasRow, err := attachmentPathHasRow(ctx, tx, root, realPath)
		if err != nil {
			return err
		}
		if hasRow {
			return fmt.Errorf("磁盘文件已关联数据库行，跳过删除")
		}
		info, err := os.Lstat(realPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("目标不是普通文件，跳过删除")
		}
		if err := os.Remove(realPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		attach.RemoveEmptyParents(realPath, root)
		return nil
	})
}

func (s *Service) allAttachmentIDs(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM attachment_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func attachmentCloudFileID(item any) (string, bool) {
	switch m := item.(type) {
	case pyjson.Object:
		raw, ok := m.Get("cloudFileId")
		if !ok {
			return "", false
		}
		fid, ok := raw.(string)
		return fid, ok
	case map[string]any:
		fid, ok := m["cloudFileId"].(string)
		return fid, ok
	default:
		return "", false
	}
}

func (s *Service) stripBrokenAttachmentsIfStillBroken(ctx context.Context, tx *sql.Tx, r OrphanRecord) error {
	ledgerID, syncID, err := ledgerSyncFromRecord(r)
	if err != nil {
		return err
	}
	var attachmentsRaw sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT attachments_json FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`,
		ledgerID, syncID).Scan(&attachmentsRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(attachmentsRaw.String) == "" {
		return nil
	}
	parsed, err := pyjson.DecodeOrdered([]byte(attachmentsRaw.String))
	if err != nil {
		return cleanupStale("附件 JSON 无法解析")
	}
	list, ok := parsed.([]any)
	if !ok {
		return cleanupStale("附件 JSON 不是列表")
	}
	allIDs, err := s.allAttachmentIDs(ctx, tx)
	if err != nil {
		return err
	}
	kept := make([]any, 0, len(list))
	brokenCount := 0
	for _, item := range list {
		fid, ok := attachmentCloudFileID(item)
		if ok && fid != "" && !allIDs[fid] {
			brokenCount++
			continue
		}
		kept = append(kept, item)
	}
	if brokenCount == 0 {
		return cleanupStale("失效附件引用已不存在")
	}
	var value any
	if len(kept) > 0 {
		raw, err := pyjson.Dumps(kept)
		if err != nil {
			return err
		}
		value = string(raw)
	}
	res, err := tx.ExecContext(ctx, `UPDATE read_tx_projection SET attachments_json = ?
		WHERE ledger_id = ? AND sync_id = ? AND attachments_json = ?`, value, ledgerID, syncID, attachmentsRaw.String)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cleanupStale("交易附件引用已变化")
	}
	return nil
}

func (s *Service) storageRoot() string {
	return attach.ResolveStorageRoot(s.cfg.AttachmentStorageDir)
}
