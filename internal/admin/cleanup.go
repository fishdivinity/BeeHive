package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// 孤儿类型常量，取值即 JSON 字符串（对齐上游 OrphanType）。
const (
	OrphanTxMissingCategory       = "tx_missing_category"
	OrphanTxMissingAccount        = "tx_missing_account"
	OrphanTxMissingFromAccount    = "tx_missing_from_account"
	OrphanTxMissingToAccount      = "tx_missing_to_account"
	OrphanBudgetMissingCategory   = "budget_missing_category"
	OrphanCategoryMissingParent   = "category_missing_parent"
	OrphanSyncChangeMissingEntity = "sync_change_missing_entity"
	OrphanAttachmentNoRef         = "attachment_no_ref"
	OrphanAttachmentFileMissing   = "attachment_file_missing"
	OrphanDiskFileNoRow           = "disk_file_no_row"
	OrphanTxRefBrokenAttachment   = "tx_ref_broken_attachment"
)

var knownOrphanTypes = map[string]bool{
	OrphanTxMissingCategory:       true,
	OrphanTxMissingAccount:        true,
	OrphanTxMissingFromAccount:    true,
	OrphanTxMissingToAccount:      true,
	OrphanBudgetMissingCategory:   true,
	OrphanCategoryMissingParent:   true,
	OrphanSyncChangeMissingEntity: true,
	OrphanAttachmentNoRef:         true,
	OrphanAttachmentFileMissing:   true,
	OrphanDiskFileNoRow:           true,
	OrphanTxRefBrokenAttachment:   true,
}

// OrphanRecord 是扫描产出/清理入参。
type OrphanRecord struct {
	Type      string         `json:"type"`
	Title     string         `json:"title"`
	Subtitle  string         `json:"subtitle"`
	UserID    *string        `json:"user_id"`
	RowID     *string        `json:"row_id"`
	SyncID    *string        `json:"sync_id"`
	FilePath  *string        `json:"file_path"`
	SizeBytes *int64         `json:"size_bytes"`
	CanClean  bool           `json:"can_clean"`
	Extra     map[string]any `json:"extra"`
}

// UniqueKey 是 UI 勾选集合 + 去重键。
func (r OrphanRecord) UniqueKey() string {
	key := ""
	switch {
	case r.RowID != nil && *r.RowID != "":
		key = *r.RowID
	case r.SyncID != nil && *r.SyncID != "":
		key = *r.SyncID
	case r.FilePath != nil:
		key = *r.FilePath
	}
	return r.Type + ":" + key
}

// ScanReport 是一次扫描的全部结果。
type ScanReport struct {
	DBOrphans      []OrphanRecord `json:"db_orphans"`
	FileOrphans    []OrphanRecord `json:"file_orphans"`
	SyncOrphans    []OrphanRecord `json:"sync_orphans"`
	TotalCount     int            `json:"total_count"`
	TotalSizeBytes int64          `json:"total_size_bytes"`
}

// CleanFailure 是单条清理失败。
type CleanFailure struct {
	RecordKey string `json:"record_key"`
	Error     string `json:"error"`
}

// CleanResult 是批量清理结果。
type CleanResult struct {
	SuccessCount int            `json:"success_count"`
	Failures     []CleanFailure `json:"failures"`
}

//go:fix inline
func ptr(v string) *string { return new(v) }

//go:fix inline
func i64ptr(v int64) *int64 { return new(v) }

func shortID(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// fileIDStillReferenced 与 attach.gc 的判定一致：扫该用户 tx 附件引用与分类图标引用。
func fileIDStillReferenced(ctx context.Context, q rowQueryer, userID, fileID string) (bool, error) {
	patNoSpace := `%"cloudFileId":"` + fileID + `"%`
	patWithSpace := `%"cloudFileId": "` + fileID + `"%`
	patPending := `%` + `"` + fileID + `":%`
	var count int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_tx_projection
		WHERE user_id = ? AND (
			attachments_json LIKE ? OR attachments_json LIKE ? OR pending_attachment_gc_json LIKE ?
		)`, userID, patNoSpace, patWithSpace, patPending).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_category_projection
		WHERE user_id = ? AND icon_cloud_file_id = ?`, userID, fileID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Service) scanTxMissing(ctx context.Context, orphanType, syncColumn, nameColumn, titleVerb, subtitleLabel, accountTable string) ([]OrphanRecord, error) {
	db := s.st.DB()
	query := fmt.Sprintf(`SELECT tx.user_id, tx.ledger_id, tx.sync_id, tx.amount, tx.%s
		FROM read_tx_projection tx
		WHERE tx.%s IS NOT NULL
		AND NOT EXISTS (
			SELECT 1 FROM %s ref WHERE ref.user_id = tx.user_id AND ref.sync_id = tx.%s
		)`, syncColumn, syncColumn, accountTable, syncColumn)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OrphanRecord, 0)
	for rows.Next() {
		var (
			userID, ledgerID, syncID, refID string
			amount                          sql.NullFloat64
		)
		if err := rows.Scan(&userID, &ledgerID, &syncID, &amount, &refID); err != nil {
			return nil, err
		}
		title := fmt.Sprintf("%s %s (¥%.2f)", titleVerb, shortID(syncID, 8), amount.Float64)
		extra := map[string]any{"ledger_id": ledgerID, "sync_id": syncID}
		if syncColumn != "category_sync_id" {
			extra["field"] = syncColumn
		}
		out = append(out, OrphanRecord{
			Type:     orphanType,
			UserID:   new(userID),
			RowID:    new(ledgerID + ":" + syncID),
			SyncID:   new(syncID),
			Title:    title,
			Subtitle: subtitleLabel + "=" + shortID(refID, 8) + "…",
			CanClean: true,
			Extra:    extra,
		})
	}
	return out, rows.Err()
}

const orphanCategorySelect = `SELECT child.user_id, child.sync_id, COALESCE(child.name, ''),
	child.source_change_id,
	COALESCE(NULLIF(TRIM(child.parent_sync_id), ''), ''),
	COALESCE(NULLIF(TRIM(child.parent_name), ''), ''),
	NOT EXISTS (SELECT 1 FROM user_category_projection p2 WHERE p2.user_id = child.user_id AND p2.sync_id = NULLIF(TRIM(child.parent_sync_id), '')),
	EXISTS (SELECT 1 FROM change_log sc WHERE sc.user_id = child.user_id AND sc.scope = 'user'
		AND sc.entity_type = 'category' AND sc.entity_sync_id = NULLIF(TRIM(child.parent_sync_id), '')
		AND sc.action = 'delete'
		AND sc.seq = (SELECT MAX(sc2.seq) FROM change_log sc2 WHERE sc2.user_id = child.user_id
			AND sc2.scope = 'user' AND sc2.entity_type = 'category'
			AND sc2.entity_sync_id = NULLIF(TRIM(child.parent_sync_id), ''))
		AND sc.seq > child.source_change_id),
	(EXISTS (SELECT 1 FROM read_tx_projection tx WHERE tx.user_id = child.user_id
		AND (tx.category_sync_id = child.sync_id OR (tx.category_sync_id IS NULL AND tx.category_name = child.name)))
	 OR EXISTS (SELECT 1 FROM read_budget_projection b WHERE b.user_id = child.user_id AND b.category_sync_id = child.sync_id)
	 OR EXISTS (SELECT 1 FROM user_category_projection dep WHERE dep.user_id = child.user_id AND dep.sync_id != child.sync_id
		AND (dep.parent_sync_id = child.sync_id OR (dep.parent_sync_id IS NULL AND dep.parent_name = child.name AND dep.kind = child.kind))))
FROM user_category_projection child
WHERE (child.level = 2 OR NULLIF(TRIM(child.parent_sync_id), '') IS NOT NULL OR NULLIF(TRIM(child.parent_name), '') IS NOT NULL)
AND NOT EXISTS (
	SELECT 1 FROM user_category_projection parent
	WHERE parent.user_id = child.user_id
		AND parent.sync_id != child.sync_id
		AND parent.kind = child.kind
		AND COALESCE(parent.level, 1) = 1
		AND NULLIF(TRIM(parent.parent_sync_id), '') IS NULL
		AND NULLIF(TRIM(parent.parent_name), '') IS NULL
		AND (
			parent.sync_id = NULLIF(TRIM(child.parent_sync_id), '')
			OR (NULLIF(TRIM(child.parent_sync_id), '') IS NULL AND TRIM(parent.name) = NULLIF(TRIM(child.parent_name), ''))
		)
)`

type categoryOrphanRow struct {
	UserID, SyncID, Name string
	SourceChangeID       int64
	ParentID, ParentName string
	ParentGone           bool
	ParentDeletedEvent   bool
	Referenced           bool
}

func (r categoryOrphanRow) parentDeleted() bool {
	return r.ParentGone && r.ParentDeletedEvent && r.ParentID != ""
}

func scanCategoryOrphanRows(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, extraWhere string, args ...any) ([]categoryOrphanRow, error) {
	rows, err := q.QueryContext(ctx, orphanCategorySelect+extraWhere, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]categoryOrphanRow, 0)
	for rows.Next() {
		var (
			r                                 categoryOrphanRow
			gone, deletedEvent, referencedInt int
		)
		if err := rows.Scan(&r.UserID, &r.SyncID, &r.Name, &r.SourceChangeID,
			&r.ParentID, &r.ParentName, &gone, &deletedEvent, &referencedInt); err != nil {
			return nil, err
		}
		r.ParentGone = gone != 0
		r.ParentDeletedEvent = deletedEvent != 0
		r.Referenced = referencedInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) scanCategoriesMissingParent(ctx context.Context) ([]OrphanRecord, error) {
	rows, err := scanCategoryOrphanRows(ctx, s.st.DB(), "")
	if err != nil {
		return nil, err
	}
	records := make([]OrphanRecord, 0, len(rows))
	for _, row := range rows {
		parentLabel := row.ParentName
		if parentLabel == "" {
			parentLabel = row.ParentID
		}
		subtitle := "找不到父分类「" + parentLabel + "」"
		if parentLabel == "" {
			subtitle = "未关联父分类"
		}
		if row.Referenced {
			subtitle += " · 仍有数据引用，请先迁移"
		} else if row.parentDeleted() {
			subtitle += " · 已确认父分类删除"
		} else {
			subtitle += " · 请核对父子关系"
		}
		name := row.Name
		if name == "" {
			name = row.SyncID
		}
		records = append(records, OrphanRecord{
			Type:     OrphanCategoryMissingParent,
			UserID:   new(row.UserID),
			RowID:    new(row.UserID + ":" + row.SyncID),
			SyncID:   new(row.SyncID),
			Title:    "子分类「" + name + "」",
			Subtitle: subtitle,
			CanClean: row.parentDeleted() && !row.Referenced,
			Extra:    map[string]any{"source_change_id": row.SourceChangeID},
		})
	}
	return records, nil
}

func (s *Service) scanSyncChangeMissingEntity(ctx context.Context) ([]OrphanRecord, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT sc.seq, sc.user_id, sc.entity_type, sc.entity_sync_id, sc.action
		FROM change_log sc
		WHERE sc.action != 'delete'
		AND (
			(sc.entity_type = 'transaction' AND NOT EXISTS (SELECT 1 FROM read_tx_projection tx WHERE tx.user_id = sc.user_id AND tx.sync_id = sc.entity_sync_id))
			OR (sc.entity_type = 'account' AND NOT EXISTS (SELECT 1 FROM user_account_projection a WHERE a.user_id = sc.user_id AND a.sync_id = sc.entity_sync_id))
			OR (sc.entity_type = 'category' AND NOT EXISTS (SELECT 1 FROM user_category_projection c WHERE c.user_id = sc.user_id AND c.sync_id = sc.entity_sync_id))
			OR (sc.entity_type = 'tag' AND NOT EXISTS (SELECT 1 FROM user_tag_projection t WHERE t.user_id = sc.user_id AND t.sync_id = sc.entity_sync_id))
			OR (sc.entity_type = 'budget' AND NOT EXISTS (SELECT 1 FROM read_budget_projection b WHERE b.user_id = sc.user_id AND b.sync_id = sc.entity_sync_id))
		)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OrphanRecord, 0)
	for rows.Next() {
		var (
			seq                                int64
			userID, entityType, syncID, action string
		)
		if err := rows.Scan(&seq, &userID, &entityType, &syncID, &action); err != nil {
			return nil, err
		}
		out = append(out, OrphanRecord{
			Type:     OrphanSyncChangeMissingEntity,
			UserID:   new(userID),
			RowID:    new(itoa64(seq)),
			SyncID:   new(syncID),
			Title:    "SyncChange #" + itoa64(seq),
			Subtitle: fmt.Sprintf("%s · %s · 实体已删 %s…", entityType, action, shortID(syncID, 8)),
			CanClean: true,
			Extra:    map[string]any{"change_id": seq, "entity_type": entityType},
		})
	}
	return out, rows.Err()
}

func itoa64(v int64) string {
	return fmt.Sprintf("%d", v)
}

func (s *Service) scanAttachmentNoRef(ctx context.Context) ([]OrphanRecord, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT id, user_id, size_bytes, file_name, storage_path, attachment_kind
		FROM attachment_files`)
	if err != nil {
		return nil, err
	}
	type fileRow struct {
		id, userID, fileName, storagePath, kind string
		size                                    int64
	}
	list := make([]fileRow, 0)
	for rows.Next() {
		var (
			r                           fileRow
			fileName, storagePath, kind sql.NullString
		)
		if err := rows.Scan(&r.id, &r.userID, &r.size, &fileName, &storagePath, &kind); err != nil {
			rows.Close()
			return nil, err
		}
		r.fileName, r.storagePath, r.kind = fileName.String, storagePath.String, kind.String
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := make([]OrphanRecord, 0)
	for _, r := range list {
		referenced, err := fileIDStillReferenced(ctx, s.st.DB(), r.userID, r.id)
		if err != nil {
			return nil, err
		}
		if referenced {
			continue
		}
		title := r.fileName
		if title == "" {
			title = shortID(r.id, 12)
		}
		var filePath *string
		if r.storagePath != "" {
			filePath = new(r.storagePath)
		}
		out = append(out, OrphanRecord{
			Type:      OrphanAttachmentNoRef,
			UserID:    new(r.userID),
			RowID:     new(r.id),
			Title:     title,
			Subtitle:  "附件无引用 · " + r.kind,
			FilePath:  filePath,
			SizeBytes: new(r.size),
			CanClean:  true,
		})
	}
	return out, nil
}

func (s *Service) scanAttachmentFileMissing(ctx context.Context) ([]OrphanRecord, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT id, user_id, file_name, storage_path, size_bytes
		FROM attachment_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OrphanRecord, 0)
	for rows.Next() {
		var (
			id, userID           string
			fileName, storageRef sql.NullString
			size                 int64
		)
		if err := rows.Scan(&id, &userID, &fileName, &storageRef, &size); err != nil {
			return nil, err
		}
		storagePath := storageRef.String
		if storagePath == "" {
			continue
		}
		if _, err := os.Stat(storagePath); err == nil {
			continue
		}
		title := fileName.String
		if title == "" {
			title = shortID(id, 12)
		}
		out = append(out, OrphanRecord{
			Type:      OrphanAttachmentFileMissing,
			UserID:    new(userID),
			RowID:     new(id),
			Title:     title,
			Subtitle:  "磁盘文件丢失,DB 行残留",
			FilePath:  new(storagePath),
			SizeBytes: new(size),
			CanClean:  true,
		})
	}
	return out, rows.Err()
}

func (s *Service) scanTxRefBrokenAttachment(ctx context.Context) ([]OrphanRecord, error) {
	db := s.st.DB()
	idRows, err := db.QueryContext(ctx, `SELECT id FROM attachment_files`)
	if err != nil {
		return nil, err
	}
	allIDs := map[string]bool{}
	for idRows.Next() {
		var id string
		if err := idRows.Scan(&id); err != nil {
			idRows.Close()
			return nil, err
		}
		allIDs[id] = true
	}
	if err := idRows.Err(); err != nil {
		idRows.Close()
		return nil, err
	}
	idRows.Close()

	rows, err := db.QueryContext(ctx, `SELECT ledger_id, sync_id, user_id, attachments_json
		FROM read_tx_projection WHERE attachments_json IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OrphanRecord, 0)
	for rows.Next() {
		var (
			ledgerID, syncID, userID string
			attachmentsRaw           sql.NullString
		)
		if err := rows.Scan(&ledgerID, &syncID, &userID, &attachmentsRaw); err != nil {
			return nil, err
		}
		if strings.TrimSpace(attachmentsRaw.String) == "" {
			continue
		}
		var atts any
		if err := json.Unmarshal([]byte(attachmentsRaw.String), &atts); err != nil {
			continue
		}
		list, ok := atts.([]any)
		if !ok {
			continue
		}
		broken := make([]string, 0)
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fid, ok := m["cloudFileId"].(string)
			if ok && fid != "" && !allIDs[fid] {
				broken = append(broken, fid)
			}
		}
		if len(broken) == 0 {
			continue
		}
		out = append(out, OrphanRecord{
			Type:     OrphanTxRefBrokenAttachment,
			UserID:   new(userID),
			RowID:    new(ledgerID + ":" + syncID),
			SyncID:   new(syncID),
			Title:    fmt.Sprintf("交易 %s 引用 %d 个失效附件", shortID(syncID, 8), len(broken)),
			Subtitle: fmt.Sprintf("cloudFileId 不在 attachment_files 表:%s…", shortID(broken[0], 12)),
			CanClean: true,
			Extra: map[string]any{
				"ledger_id":       ledgerID,
				"sync_id":         syncID,
				"broken_file_ids": broken,
			},
		})
	}
	return out, rows.Err()
}

func (s *Service) scanDiskFileNoRow(ctx context.Context, root string) ([]OrphanRecord, error) {
	if root == "" {
		return nil, nil
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, nil
	}
	db := s.st.DB()
	rows, err := db.QueryContext(ctx, `SELECT storage_path FROM attachment_files WHERE storage_path IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	dbPaths := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		if p != "" {
			dbPaths[p] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make([]OrphanRecord, 0)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			rel, err := filepath.Rel(root, path)
			if err == nil && (rel == "profile-avatars" || rel == ".thumbnails") {
				return filepath.SkipDir
			}
			return nil
		}
		if dbPaths[path] {
			return nil
		}
		var size *int64
		if info, err := os.Stat(path); err == nil {
			v := info.Size()
			size = &v
		}
		rel, _ := filepath.Rel(root, path)
		out = append(out, OrphanRecord{
			Type:      OrphanDiskFileNoRow,
			Title:     entry.Name(),
			Subtitle:  "磁盘文件无 DB 行 · " + rel,
			FilePath:  new(path),
			SizeBytes: size,
			CanClean:  true,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Scan 跑全部孤儿扫描。
func (s *Service) Scan(ctx context.Context) (*ScanReport, error) {
	wrap := func(op string, err error) error { return s.internalErr("cleanup scan "+op, err) }
	txMissingCategory, err := s.scanTxMissing(ctx, OrphanTxMissingCategory, "category_sync_id", "category_name", "交易", "分类已删 categorySyncId", "user_category_projection")
	if err != nil {
		return nil, wrap("tx_missing_category", err)
	}
	txMissingAccount, err := s.scanTxMissing(ctx, OrphanTxMissingAccount, "account_sync_id", "account_name", "交易", "账户已删 accountSyncId", "user_account_projection")
	if err != nil {
		return nil, wrap("tx_missing_account", err)
	}
	txMissingFrom, err := s.scanTxMissing(ctx, OrphanTxMissingFromAccount, "from_account_sync_id", "from_account_name", "转账", "转出账户已删 fromAccountSyncId", "user_account_projection")
	if err != nil {
		return nil, wrap("tx_missing_from_account", err)
	}
	txMissingTo, err := s.scanTxMissing(ctx, OrphanTxMissingToAccount, "to_account_sync_id", "to_account_name", "转账", "转入账户已删 toAccountSyncId", "user_account_projection")
	if err != nil {
		return nil, wrap("tx_missing_to_account", err)
	}
	budgetMissing, err := s.scanBudgetMissingCategory(ctx)
	if err != nil {
		return nil, wrap("budget_missing_category", err)
	}
	categoryMissing, err := s.scanCategoriesMissingParent(ctx)
	if err != nil {
		return nil, wrap("category_missing_parent", err)
	}
	dbOrphans := make([]OrphanRecord, 0)
	dbOrphans = append(dbOrphans, txMissingCategory...)
	dbOrphans = append(dbOrphans, txMissingAccount...)
	dbOrphans = append(dbOrphans, txMissingFrom...)
	dbOrphans = append(dbOrphans, txMissingTo...)
	dbOrphans = append(dbOrphans, budgetMissing...)
	dbOrphans = append(dbOrphans, categoryMissing...)

	attNoRef, err := s.scanAttachmentNoRef(ctx)
	if err != nil {
		return nil, wrap("attachment_no_ref", err)
	}
	attFileMissing, err := s.scanAttachmentFileMissing(ctx)
	if err != nil {
		return nil, wrap("attachment_file_missing", err)
	}
	txBroken, err := s.scanTxRefBrokenAttachment(ctx)
	if err != nil {
		return nil, wrap("tx_ref_broken_attachment", err)
	}
	fileOrphans := make([]OrphanRecord, 0)
	fileOrphans = append(fileOrphans, attNoRef...)
	fileOrphans = append(fileOrphans, attFileMissing...)
	fileOrphans = append(fileOrphans, txBroken...)
	root := expandHome(s.cfg.AttachmentStorageDir)
	diskOrphans, err := s.scanDiskFileNoRow(ctx, root)
	if err != nil {
		return nil, wrap("disk_file_no_row", err)
	}
	fileOrphans = append(fileOrphans, diskOrphans...)

	syncOrphans, err := s.scanSyncChangeMissingEntity(ctx)
	if err != nil {
		return nil, wrap("sync_change_missing_entity", err)
	}
	var totalSize int64
	for _, r := range fileOrphans {
		if r.SizeBytes != nil {
			totalSize += *r.SizeBytes
		}
	}
	return &ScanReport{
		DBOrphans:      dbOrphans,
		FileOrphans:    fileOrphans,
		SyncOrphans:    syncOrphans,
		TotalCount:     len(dbOrphans) + len(fileOrphans) + len(syncOrphans),
		TotalSizeBytes: totalSize,
	}, nil
}

func (s *Service) scanBudgetMissingCategory(ctx context.Context) ([]OrphanRecord, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT b.user_id, b.ledger_id, b.sync_id, b.amount, b.category_sync_id
		FROM read_budget_projection b
		WHERE b.category_sync_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM user_category_projection cat
			WHERE cat.user_id = b.user_id AND cat.sync_id = b.category_sync_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OrphanRecord, 0)
	for rows.Next() {
		var (
			userID, ledgerID, syncID, categoryID string
			amount                               sql.NullFloat64
		)
		if err := rows.Scan(&userID, &ledgerID, &syncID, &amount, &categoryID); err != nil {
			return nil, err
		}
		out = append(out, OrphanRecord{
			Type:     OrphanBudgetMissingCategory,
			UserID:   new(userID),
			RowID:    new(ledgerID + ":" + syncID),
			SyncID:   new(syncID),
			Title:    fmt.Sprintf("预算 %s (¥%.0f)", shortID(syncID, 8), amount.Float64),
			Subtitle: "分类已删 categorySyncId=" + shortID(categoryID, 8) + "…",
			CanClean: true,
			Extra:    map[string]any{"ledger_id": ledgerID, "sync_id": syncID},
		})
	}
	return out, rows.Err()
}

func extraString(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	default:
		return fmt.Sprint(t)
	}
}

func extraInt64(extra map[string]any, key string) (int64, bool) {
	if extra == nil {
		return 0, false
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case int64:
		return t, true
	case int:
		return int64(t), true
	case float64:
		return int64(t), true
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case string:
		var n int64
		if _, err := fmt.Sscan(t, &n); err == nil {
			return n, true
		}
	}
	return 0, false
}

func extraStrings(extra map[string]any, key string) []string {
	if extra == nil {
		return nil
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return nil
	}
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func ledgerSyncFromRecord(r OrphanRecord) (string, string, error) {
	ledgerID := extraString(r.Extra, "ledger_id")
	syncID := extraString(r.Extra, "sync_id")
	if syncID == "" && r.SyncID != nil {
		syncID = *r.SyncID
	}
	if ledgerID == "" || syncID == "" {
		return "", "", fmt.Errorf("record %s 缺 ledger_id/sync_id", r.UniqueKey())
	}
	return ledgerID, syncID, nil
}

// Clean 批量清理；每条记录单独事务提交，失败继续，文件 IO 在 commit 后 best-effort。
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
	now := s.now()
	switch r.Type {
	case OrphanTxMissingCategory:
		return clearTxField(ctx, tx, r, "category_sync_id", "category_name")
	case OrphanTxMissingAccount:
		return clearTxField(ctx, tx, r, "account_sync_id", "account_name")
	case OrphanTxMissingFromAccount:
		return clearTxField(ctx, tx, r, "from_account_sync_id", "from_account_name")
	case OrphanTxMissingToAccount:
		return clearTxField(ctx, tx, r, "to_account_sync_id", "to_account_name")
	case OrphanBudgetMissingCategory:
		ledgerID, syncID, err := ledgerSyncFromRecord(r)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE read_budget_projection SET category_sync_id = NULL
			WHERE ledger_id = ? AND sync_id = ?`, ledgerID, syncID)
		return err
	case OrphanCategoryMissingParent:
		return deleteOrphanCategory(ctx, tx, r, actorUserID, now)
	case OrphanSyncChangeMissingEntity:
		if r.RowID == nil || *r.RowID == "" {
			return fmt.Errorf("sync_change record 缺 row_id (change_id)")
		}
		changeID, err := parseInt64(*r.RowID)
		if err != nil {
			return fmt.Errorf("sync_change record 的 row_id 非法: %w", err)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM change_log WHERE seq = ?`, changeID)
		return err
	case OrphanAttachmentNoRef:
		if r.RowID == nil || *r.RowID == "" {
			return fmt.Errorf("attachment record 缺 row_id")
		}
		var storagePath sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT storage_path FROM attachment_files WHERE id = ?`, *r.RowID).Scan(&storagePath)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ?`, *r.RowID); err != nil {
			return err
		}
		if storagePath.String != "" {
			path := storagePath.String
			*ops = append(*ops, func() error {
				if _, err := os.Stat(path); err == nil {
					if err := os.Remove(path); err != nil {
						return err
					}
				}
				removeEmptyParents(path, s.storageRoot())
				return nil
			})
		}
		return nil
	case OrphanAttachmentFileMissing:
		if r.RowID == nil || *r.RowID == "" {
			return fmt.Errorf("attachment record 缺 row_id")
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ?`, *r.RowID)
		return err
	case OrphanDiskFileNoRow:
		var filePath string
		if r.FilePath != nil {
			filePath = *r.FilePath
		}
		*ops = append(*ops, func() error {
			if filePath == "" {
				return fmt.Errorf("disk file record 缺 file_path")
			}
			if _, err := os.Stat(filePath); err == nil {
				if err := os.Remove(filePath); err != nil {
					return err
				}
			}
			removeEmptyParents(filePath, s.storageRoot())
			return nil
		})
		return nil
	case OrphanTxRefBrokenAttachment:
		ledgerID, syncID, err := ledgerSyncFromRecord(r)
		if err != nil {
			return err
		}
		broken := extraStrings(r.Extra, "broken_file_ids")
		if len(broken) == 0 {
			return nil
		}
		brokenSet := map[string]bool{}
		for _, id := range broken {
			brokenSet[id] = true
		}
		var attachmentsRaw sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT attachments_json FROM read_tx_projection
			WHERE ledger_id = ? AND sync_id = ?`, ledgerID, syncID).Scan(&attachmentsRaw)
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
			return nil
		}
		list, ok := parsed.([]any)
		if !ok {
			return nil
		}
		kept := make([]any, 0, len(list))
		for _, item := range list {
			if m, ok := item.(pyjson.Object); ok {
				if rawFID, ok := m.Get("cloudFileId"); ok {
					if fid, ok := rawFID.(string); ok && brokenSet[fid] {
						continue
					}
				}
			} else if m, ok := item.(map[string]any); ok {
				if fid, ok := m["cloudFileId"].(string); ok && brokenSet[fid] {
					continue
				}
			}
			kept = append(kept, item)
		}
		var value any
		if len(kept) > 0 {
			if raw, err := pyjson.Dumps(kept); err == nil {
				value = string(raw)
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE read_tx_projection SET attachments_json = ?
			WHERE ledger_id = ? AND sync_id = ?`, value, ledgerID, syncID)
		return err
	default:
		return fmt.Errorf("unknown OrphanType: %s", r.Type)
	}
}

func clearTxField(ctx context.Context, tx *sql.Tx, r OrphanRecord, syncColumn, nameColumn string) error {
	ledgerID, syncID, err := ledgerSyncFromRecord(r)
	if err != nil {
		return err
	}
	query := fmt.Sprintf("UPDATE read_tx_projection SET %s = NULL, %s = NULL WHERE ledger_id = ? AND sync_id = ?", syncColumn, nameColumn)
	_, err = tx.ExecContext(ctx, query, ledgerID, syncID)
	return err
}

func parseInt64(raw string) (int64, error) {
	var value int64
	if _, err := fmt.Sscan(strings.TrimSpace(raw), &value); err != nil {
		return 0, err
	}
	return value, nil
}

func deleteOrphanCategory(ctx context.Context, tx *sql.Tx, r OrphanRecord, actorUserID string, now time.Time) error {
	if r.UserID == nil || *r.UserID == "" || r.SyncID == nil || *r.SyncID == "" {
		return fmt.Errorf("分类清理缺少扫描版本，请重新扫描")
	}
	sourceChangeID, ok := extraInt64(r.Extra, "source_change_id")
	if !ok {
		return fmt.Errorf("分类清理缺少扫描版本，请重新扫描")
	}
	userID, syncID := *r.UserID, *r.SyncID
	rows, err := scanCategoryOrphanRows(ctx, &txQueryer{tx: tx},
		" AND child.user_id = ? AND child.sync_id = ?", userID, syncID)
	if err != nil {
		return err
	}
	canDelete := false
	if len(rows) > 0 {
		row := rows[0]
		canDelete = row.SourceChangeID == sourceChangeID && row.parentDeleted() && !row.Referenced
	}
	if !canDelete {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ? AND sync_id = ?`,
			userID, syncID).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			return fmt.Errorf("分类已变化、父分类删除未确认或仍有引用，请重新扫描")
		}
		return nil
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM user_category_projection
		WHERE user_id = ? AND sync_id = ? AND source_change_id = ?`, userID, syncID, sourceChangeID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("分类已变化、父分类删除未确认或仍有引用，请重新扫描")
	}
	deletePayload, err := payload.EncodeFields(nil)
	if err != nil {
		return err
	}
	change := &store.Change{
		Scope:             store.ScopeUser,
		ScopeKey:          userID,
		UserID:            userID,
		EntityType:        "category",
		EntitySyncID:      syncID,
		Action:            store.ActionDelete,
		Payload:           deletePayload,
		UpdatedAt:         now,
		UpdatedByDeviceID: new("admin-data-cleanup"),
	}
	if actorUserID != "" {
		change.UpdatedByUserID = &actorUserID
	}
	if err := store.Append(ctx, tx, change); err != nil {
		return err
	}
	// 实体彻底下线：清掉该分类的历史 upsert 事件，保留 delete 事件本身
	// （对齐 sync_applier._compact_entity_upsert_events）。
	_, err = tx.ExecContext(ctx, `DELETE FROM change_log
		WHERE user_id = ? AND entity_type = 'category' AND entity_sync_id = ? AND action != 'delete'`,
		userID, syncID)
	return err
}

type txQueryer struct{ tx *sql.Tx }

func (q *txQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.tx.QueryContext(ctx, query, args...)
}

func (s *Service) storageRoot() string {
	raw := expandHome(s.cfg.AttachmentStorageDir)
	if raw == "" {
		raw = "."
	}
	resolved, err := resolvePath(raw)
	if err != nil {
		return raw
	}
	return resolved
}

func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

// removeEmptyParents 从文件父目录向上删空目录；严格限制在 storage root 之下，不删根本身。
func removeEmptyParents(filePath, stopAt string) {
	if filePath == "" {
		return
	}
	root, err := resolvePath(stopAt)
	if err != nil {
		return
	}
	parent, err := resolvePath(filepath.Dir(filePath))
	if err != nil {
		return
	}
	for {
		if parent == root || strings.EqualFold(parent, root) {
			return
		}
		rel, err := filepath.Rel(root, parent)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return
		}
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}
