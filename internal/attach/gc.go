package attach

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// ---------------------------------------------------------------------------
// 事务级 GC 收集器
// ---------------------------------------------------------------------------

type gcKey struct{}

// GCCollector 收集同一事务里调度删除的附件 id，事务提交前统一检查引用并删行，
// 提交成功后再 unlink 物理文件。后续变更恢复引用时，检查会发现仍被引用而保留。
type GCCollector struct {
	user        map[string]map[string]bool
	ledger      map[string]map[string]bool
	unlinks     []string
	created     []string
	storageRoot string
}

func newGCCollector(storageRoot ...string) *GCCollector {
	root := ""
	if len(storageRoot) > 0 {
		// Passing a root slot (even an empty configured value) opts into
		// containment checks. Empty resolves to the same default root used by
		// attachment storage, while omitting the slot keeps the legacy unrooted
		// behavior used only by low-level unit tests.
		candidate := ""
		for _, value := range storageRoot {
			if strings.TrimSpace(value) != "" {
				candidate = value
				break
			}
		}
		root = ResolveStorageRoot(candidate)
	}
	return &GCCollector{
		user:        map[string]map[string]bool{},
		ledger:      map[string]map[string]bool{},
		storageRoot: root,
	}
}

// WithGCCollector 把收集器挂到 context；write/sync 事务入口各挂一个。
// 传入附件存储根（空值按默认附件根解析）后，Unlink/Rollback 只删除解析后
// 仍位于根内的普通文件；根外路径、末级符号链接（含指向根内目标的链接）与
// 非普通文件跳过并记 warning。只有完全不传参数时才保留旧的直接 unlink 行为，
// 供内部单元测试使用；生产装配必须至少传一个根参数（可为空配置值）。
func WithGCCollector(ctx context.Context, storageRoot ...string) (context.Context, *GCCollector) {
	c := newGCCollector(storageRoot...)
	return context.WithValue(ctx, gcKey{}, c), c
}

func collectorFrom(ctx context.Context) *GCCollector {
	c, _ := ctx.Value(gcKey{}).(*GCCollector)
	return c
}

// ScheduleUserGC 按用户作用域调度 GC（tx 更新移除附件 / 分类图标）。
func ScheduleUserGC(ctx context.Context, userID string, fileIDs []string) {
	c := collectorFrom(ctx)
	if c == nil || strings.TrimSpace(userID) == "" {
		return
	}
	for _, id := range fileIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if c.user[userID] == nil {
			c.user[userID] = map[string]bool{}
		}
		c.user[userID][id] = true
	}
}

// ScheduleLedgerGC 按账本作用域调度 GC（删除交易时扫该账本所有用户的投影）。
func ScheduleLedgerGC(ctx context.Context, ledgerID string, fileIDs []string) {
	c := collectorFrom(ctx)
	if c == nil || strings.TrimSpace(ledgerID) == "" {
		return
	}
	for _, id := range fileIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if c.ledger[ledgerID] == nil {
			c.ledger[ledgerID] = map[string]bool{}
		}
		c.ledger[ledgerID][id] = true
	}
}

// Flush 在事务内检查引用并删除孤儿 attachment_files 行；物理路径留到提交后 Unlink。
func (c *GCCollector) Flush(ctx context.Context, tx *sql.Tx) error {
	if c == nil {
		return nil
	}
	for userID, ids := range c.user {
		list := sortedSet(ids)
		paths, err := gcOrphanAttachmentsUser(ctx, tx, userID, list)
		if err != nil {
			return err
		}
		c.unlinks = append(c.unlinks, paths...)
	}
	for ledgerID, ids := range c.ledger {
		list := sortedSet(ids)
		paths, err := gcOrphanAttachmentsForLedger(ctx, tx, ledgerID, list)
		if err != nil {
			return err
		}
		c.unlinks = append(c.unlinks, paths...)
	}
	return nil
}

// Unlink 在事务提交后删除物理文件；失败只记 warning。
func (c *GCCollector) Unlink(logger *slog.Logger) {
	if c == nil {
		return
	}
	c.unlinkFiles(logger, c.unlinks)
}

// TrackCreatedFile 登记本事务新写入的物理文件；事务失败时 Rollback 删除，
// 成功提交则保留（已由 attachment_files 行接管）。
func TrackCreatedFile(ctx context.Context, path string) {
	if c := collectorFrom(ctx); c != nil && strings.TrimSpace(path) != "" {
		c.created = append(c.created, path)
	}
}

// Rollback 在事务回滚后清理本事务新写入但未入库的物理文件。
func (c *GCCollector) Rollback(logger *slog.Logger) {
	if c == nil || len(c.created) == 0 {
		return
	}
	c.unlinkFiles(logger, c.created)
}

// unlinkFiles 按收集器的存储根校验每个路径：根非空时只删除解析后仍位于根内
// 的普通文件，末级符号链接与非普通文件一律跳过；解析失败或越界只记 warning，
// 不执行 os.Remove。
func (c *GCCollector) unlinkFiles(logger *slog.Logger, paths []string) {
	if logger == nil {
		logger = loggingring.Named(slog.Default(), loggingring.NameAttachments)
	}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		target := p
		if c.storageRoot != "" {
			resolved, _, err := StatStorageFile(c.storageRoot, p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				logger.Warn("attachment gc unlink skipped: path outside storage root",
					"path", p, "root", c.storageRoot, "error", err)
				continue
			}
			target = resolved
		} else {
			// Unrooted mode is a low-level test compatibility path; it still must
			// not follow a final symlink or remove a non-regular file.
			info, err := os.Lstat(p)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					logger.Warn("attachment gc unlink failed", "path", p, "error", err)
				}
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				logger.Warn("attachment gc unlink skipped: path outside storage root",
					"path", p, "error", "not a regular file")
				continue
			}
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Warn("attachment gc unlink failed", "path", p, "error", err)
		}
	}
}

// UnlinkFiles 逐个删除物理文件；失败只记 warning 不回滚 DB。
// 调用方若持有事务级 GCCollector 应使用其 Unlink/Rollback 以获得存储根约束。
func UnlinkFiles(logger *slog.Logger, paths []string) {
	if logger == nil {
		logger = loggingring.Named(slog.Default(), loggingring.NameAttachments)
	}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Warn("attachment gc unlink failed", "path", p, "error", err)
		}
	}
}

// RemoveEmptyParents 从文件所在目录向上逐级 rmdir，直到 storageRoot；不删根、
// 不越过根、遇到非空目录即停。路径解析使用与写入相同的根与包含规则，
// 解析失败或越界时静默返回。
func RemoveEmptyParents(filePath, storageRoot string) {
	if strings.TrimSpace(storageRoot) == "" || strings.TrimSpace(filePath) == "" {
		return
	}
	root := ResolveStorageRoot(storageRoot)
	resolved, err := ResolveStoragePath(root, filePath)
	if err != nil {
		return
	}
	parent := filepath.Dir(resolved)
	for {
		rel, err := filepath.Rel(root, parent)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// GC orphan 行（user scope）：引用扫描同 user 的 tx 投影 + 分类图标，删除条件
// attachment_files.user_id = userID。返回待 unlink 的物理路径。
func gcOrphanAttachmentsUser(ctx context.Context, tx *sql.Tx, userID string, fileIDs []string) ([]string, error) {
	var paths []string
	seen := map[string]bool{}
	for _, raw := range fileIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		referenced, err := AttachmentReferencedByUser(ctx, tx, userID, id)
		if err != nil {
			return nil, err
		}
		if referenced {
			continue
		}
		var path sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT storage_path FROM attachment_files WHERE id = ? AND user_id = ?`, id, userID).Scan(&path)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("查待清理附件：%w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ? AND user_id = ?`, id, userID); err != nil {
			return nil, fmt.Errorf("删除附件行：%w", err)
		}
		if path.Valid && strings.TrimSpace(path.String) != "" {
			paths = append(paths, path.String)
		}
	}
	return paths, nil
}

// gcOrphanAttachmentsForLedger 按账本作用域扫描所有用户投影，删除条件
// attachment_files.ledger_id = ledgerID。
func gcOrphanAttachmentsForLedger(ctx context.Context, tx *sql.Tx, ledgerID string, fileIDs []string) ([]string, error) {
	var paths []string
	seen := map[string]bool{}
	for _, raw := range fileIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		referenced, err := AttachmentReferencedInLedger(ctx, tx, ledgerID, id)
		if err != nil {
			return nil, err
		}
		if referenced {
			continue
		}
		var path sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT storage_path FROM attachment_files WHERE id = ? AND ledger_id = ?`, id, ledgerID).Scan(&path)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("查待清理账本附件：%w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM attachment_files WHERE id = ? AND ledger_id = ?`, id, ledgerID); err != nil {
			return nil, fmt.Errorf("删除账本附件行：%w", err)
		}
		if path.Valid && strings.TrimSpace(path.String) != "" {
			paths = append(paths, path.String)
		}
	}
	return paths, nil
}

// ---------------------------------------------------------------------------
// 投影附件引用追踪（write 与 sync 共享）
// ---------------------------------------------------------------------------

// parseAttachmentsValue 把 payload 的 attachments（切片或 JSON 字符串）转成切片。
func parseAttachmentsValue(v any) []any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		parsed, err := pyjson.DecodeOrdered([]byte(x))
		if err != nil {
			return nil
		}
		return parseAttachmentsValue(parsed)
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	default:
		return nil
	}
}

// attachmentEntryGet 兼容 map 与保序 Object 的附件对象字段读取。
func attachmentEntryGet(raw any, key string) (any, bool) {
	switch m := raw.(type) {
	case map[string]any:
		v, ok := m[key]
		return v, ok
	case pyjson.Object:
		return m.Get(key)
	default:
		return nil, false
	}
}

func isAttachmentEntry(raw any) bool {
	switch raw.(type) {
	case map[string]any, pyjson.Object:
		return true
	default:
		return false
	}
}

// nilIfEmptyString 让可选字符串列与 NULL 对齐。
func nilIfEmptyString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// attachmentLocalNames 返回 cloudFileId → 伴随 fileName 集合（对齐 _attachment_local_names）。
func attachmentLocalNames(attachments any) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, raw := range parseAttachmentsValue(attachments) {
		rawFID, ok := attachmentEntryGet(raw, "cloudFileId")
		if !ok {
			continue
		}
		fid, ok := rawFID.(string)
		fid = strings.TrimSpace(fid)
		if !ok || fid == "" {
			continue
		}
		names := out[fid]
		if names == nil {
			names = map[string]bool{}
			out[fid] = names
		}
		rawName, _ := attachmentEntryGet(raw, "fileName")
		if name, ok := rawName.(string); ok && name != "" {
			names[name] = true
		}
	}
	return out
}

func truthyAny(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case float32:
		return x != 0
	case json.Number:
		return pyjson.NumberTruthy(x)
	default:
		return true
	}
}

func parsePendingJSON(raw string) map[string][]string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return map[string][]string{}
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(raw), &generic); err != nil {
		return map[string][]string{}
	}
	out := map[string][]string{}
	for fid, val := range generic {
		var names []string
		switch x := val.(type) {
		case []any:
			for _, item := range x {
				if s, ok := item.(string); ok && s != "" {
					names = append(names, s)
				}
			}
		case []string:
			names = append(names, x...)
		case string:
			if x != "" {
				names = append(names, x)
			}
		}
		out[fid] = sortedUnique(names)
	}
	return out
}

func sortedUnique(items []string) []string {
	set := map[string]bool{}
	for _, s := range items {
		if s != "" {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// PrepareTxAttachmentGC 在 upsert read_tx_projection 之前读旧行并计算：
//   - pendingJSON / gcAfter：应写入新 projection 行的两列（nil 表示 NULL）；
//   - removed：旧引用集合中被新 attachments 移除的 fileId（可能被 hold）。
//
// 调用方在 upsert 后若 pendingJSON == nil 且 removed 非空，应按 user 作用域调度 GC。
func PrepareTxAttachmentGC(ctx context.Context, tx *sql.Tx, ledgerID, syncID string, newAttachments any, now time.Time) (pendingJSON any, gcAfter any, removed []string, err error) {
	var (
		attachmentsJSON sql.NullString
		pendingRaw      sql.NullString
		gcAfterRaw      sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT attachments_json, pending_attachment_gc_json, attachment_gc_after
		FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`,
		ledgerID, syncID).Scan(&attachmentsJSON, &pendingRaw, &gcAfterRaw)
	existing := true
	if errors.Is(err, sql.ErrNoRows) {
		existing = false
		err = nil
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("读交易附件投影：%w", err)
	}

	known := map[string]map[string]bool{}
	if existing {
		for fid, names := range parsePendingJSON(pendingRaw.String) {
			set := known[fid]
			if set == nil {
				set = map[string]bool{}
				known[fid] = set
			}
			for _, n := range names {
				set[n] = true
			}
		}
		for fid, names := range attachmentLocalNames(attachmentsJSON.String) {
			set := known[fid]
			if set == nil {
				set = map[string]bool{}
				known[fid] = set
			}
			for n := range names {
				set[n] = true
			}
		}
	}
	newNames := attachmentLocalNames(newAttachments)
	for fid := range known {
		if _, ok := newNames[fid]; !ok {
			removed = append(removed, fid)
		}
	}
	sort.Strings(removed)

	incomplete := false
	for _, raw := range parseAttachmentsValue(newAttachments) {
		if !isAttachmentEntry(raw) {
			continue
		}
		rawFID, _ := attachmentEntryGet(raw, "cloudFileId")
		if !truthyAny(rawFID) {
			incomplete = true
			break
		}
	}
	if !incomplete {
		return nil, nil, removed, nil
	}
	if len(removed) == 0 {
		return nil, nil, nil, nil
	}
	hold := make(map[string][]string, len(removed))
	for _, fid := range removed {
		names := make([]string, 0, len(known[fid]))
		for n := range known[fid] {
			names = append(names, n)
		}
		sort.Strings(names)
		hold[fid] = names
	}
	encoded, err := pyjson.Dumps(hold)
	if err != nil {
		return nil, nil, nil, err
	}
	var deadline string
	if existing && gcAfterRaw.Valid && strings.TrimSpace(gcAfterRaw.String) != "" {
		deadline = gcAfterRaw.String
	} else {
		deadline = store.FormatTime(now.UTC().Add(24 * time.Hour))
	}
	return string(encoded), deadline, removed, nil
}

// CollectTxAttachmentFileIDs 在删除投影行之前取 attachments_json + pending 中的 fileId。
func CollectTxAttachmentFileIDs(ctx context.Context, tx *sql.Tx, ledgerID, syncID string) ([]string, error) {
	var attachmentsJSON, pendingRaw sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT attachments_json, pending_attachment_gc_json
		FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`,
		ledgerID, syncID).Scan(&attachmentsJSON, &pendingRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读待删交易附件：%w", err)
	}
	set := map[string]bool{}
	for fid := range attachmentLocalNames(attachmentsJSON.String) {
		set[fid] = true
	}
	for fid := range parsePendingJSON(pendingRaw.String) {
		set[fid] = true
	}
	return sortedSet(set), nil
}

// CollectCategoryIconFileIDs 在删除分类投影之前取自身 + 子分类的 icon_cloud_file_id。
func CollectCategoryIconFileIDs(ctx context.Context, tx *sql.Tx, userID, syncID string) ([]string, error) {
	out := map[string]bool{}
	var selfIcon, ownName sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT icon_cloud_file_id, name FROM user_category_projection
		WHERE user_id = ? AND sync_id = ?`, userID, syncID).Scan(&selfIcon, &ownName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读分类图标：%w", err)
	}
	if selfIcon.Valid && strings.TrimSpace(selfIcon.String) != "" {
		out[strings.TrimSpace(selfIcon.String)] = true
	}
	if ownName.Valid && ownName.String != "" {
		rows, err := tx.QueryContext(ctx, `
			SELECT icon_cloud_file_id FROM user_category_projection
			WHERE user_id = ? AND parent_name = ?`, userID, ownName.String)
		if err != nil {
			return nil, fmt.Errorf("读子分类图标：%w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var icon sql.NullString
			if err := rows.Scan(&icon); err != nil {
				return nil, err
			}
			if icon.Valid && strings.TrimSpace(icon.String) != "" {
				out[strings.TrimSpace(icon.String)] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return sortedSet(out), nil
}

// ---------------------------------------------------------------------------
// 延迟 GC（pending_attachment_gc_json / attachment_gc_after）
// ---------------------------------------------------------------------------

// ExpirePendingAttachmentGC 释放到期候选（最多 limit 条/批）。若 pending 的 sha256
// 或文件名仍匹配现存 attachment_files 则保留；其余事务内删行，提交后 unlink。
// 返回处理的行数。
func ExpirePendingAttachmentGC(ctx context.Context, st *store.Store, now time.Time, limit int, logger *slog.Logger, storageRoot ...string) (int, error) {
	if limit <= 0 {
		limit = 128
	}
	if logger == nil {
		logger = loggingring.Named(slog.Default(), loggingring.NameAttachments)
	}
	processed := 0
	var collector *GCCollector
	err := st.WithTx(ctx, func(tx *sql.Tx) error {
		collector = newGCCollector(storageRoot...)
		nowText := store.FormatTime(now.UTC())
		rows, err := tx.QueryContext(ctx, `
			SELECT ledger_id, sync_id, user_id, attachments_json, pending_attachment_gc_json
			FROM read_tx_projection
			WHERE attachment_gc_after IS NOT NULL AND attachment_gc_after != '' AND attachment_gc_after <= ?
			ORDER BY attachment_gc_after ASC
			LIMIT ?`, nowText, limit)
		if err != nil {
			return fmt.Errorf("查到期附件 GC：%w", err)
		}
		type pendingRow struct {
			ledgerID, syncID, userID string
			attachments              sql.NullString
			pending                  sql.NullString
		}
		var list []pendingRow
		for rows.Next() {
			var r pendingRow
			if err := rows.Scan(&r.ledgerID, &r.syncID, &r.userID, &r.attachments, &r.pending); err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, r := range list {
			held := parsePendingJSON(r.pending.String)
			pendingHashes := map[string]bool{}
			pendingLocalNames := map[string]bool{}
			for _, raw := range parseAttachmentsValue(r.attachments.String) {
				if !isAttachmentEntry(raw) {
					continue
				}
				rawFID, _ := attachmentEntryGet(raw, "cloudFileId")
				// 对齐上游 projection.py: 仅 truthy cloudFileId 跳过；缺 cloudFileId 的未完成项
				// 仍需按 fileName/cloudSha256 保留 pending hold。
				if truthyAny(rawFID) {
					continue
				}
				filename := ""
				rawName, _ := attachmentEntryGet(raw, "fileName")
				if s, ok := rawName.(string); ok {
					filename = s
				}
				rawSHA, _ := attachmentEntryGet(raw, "cloudSha256")
				if sha, ok := rawSHA.(string); ok && sha != "" {
					pendingHashes[sha] = true
				} else if strings.HasPrefix(filename, "sha_") {
					part := filename[4:]
					if dot := strings.Index(part, "."); dot >= 0 {
						part = part[:dot]
					}
					if len(part) == 64 {
						pendingHashes[part] = true
					} else if filename != "" {
						pendingLocalNames[filename] = true
					}
				} else if filename != "" {
					pendingLocalNames[filename] = true
				}
			}
			retained := map[string]bool{}
			if len(held) > 0 && len(pendingHashes) > 0 {
				ids := make([]string, 0, len(held))
				for fid := range held {
					ids = append(ids, fid)
				}
				sort.Strings(ids)
				hashes := make([]string, 0, len(pendingHashes))
				for sha := range pendingHashes {
					hashes = append(hashes, sha)
				}
				sort.Strings(hashes)
				args := make([]any, 0, len(ids)+len(hashes))
				for _, id := range ids {
					args = append(args, id)
				}
				for _, sha := range hashes {
					args = append(args, sha)
				}
				q := `SELECT id FROM attachment_files WHERE id IN (` + placeholders(len(ids)) +
					`) AND sha256 IN (` + placeholders(len(hashes)) + `)`
				rs, err := tx.QueryContext(ctx, q, args...)
				if err != nil {
					return fmt.Errorf("查延迟 GC 保留项：%w", err)
				}
				for rs.Next() {
					var id string
					if err := rs.Scan(&id); err != nil {
						rs.Close()
						return err
					}
					retained[id] = true
				}
				if err := rs.Err(); err != nil {
					rs.Close()
					return err
				}
				rs.Close()
			}
			for fid, names := range held {
				for _, n := range names {
					if pendingLocalNames[n] {
						retained[fid] = true
						break
					}
				}
			}
			var pendingArg any
			if len(retained) > 0 {
				kept := map[string][]string{}
				fids := make([]string, 0, len(retained))
				for fid := range retained {
					fids = append(fids, fid)
				}
				sort.Strings(fids)
				for _, fid := range fids {
					kept[fid] = held[fid]
				}
				encoded, err := pyjson.Dumps(kept)
				if err != nil {
					return err
				}
				pendingArg = string(encoded)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE read_tx_projection
				SET pending_attachment_gc_json = ?, attachment_gc_after = NULL
				WHERE ledger_id = ? AND sync_id = ?`, pendingArg, r.ledgerID, r.syncID); err != nil {
				return fmt.Errorf("更新到期附件 GC 行：%w", err)
			}
			var release []string
			for fid := range held {
				if !retained[fid] {
					release = append(release, fid)
				}
			}
			sort.Strings(release)
			if len(release) > 0 {
				// 同一批里同一 user 的其它到期行可能已并入候选；只合并不得覆盖。
				if collector.user[r.userID] == nil {
					collector.user[r.userID] = map[string]bool{}
				}
				for _, fid := range release {
					collector.user[r.userID][fid] = true
				}
			}
		}
		processed = len(list)
		return collector.Flush(ctx, tx)
	})
	if err != nil {
		return 0, err
	}
	collector.Unlink(logger)
	return processed, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
