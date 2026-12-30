// Package notifications 汇总备份、设备同步与分类关系的异常提醒。
// 语义对齐上游云服务通知中心：通知是当前状态的派生视图，已读回执单独持久化。
package notifications

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/fishdivinity/beehive/internal/backup"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	syncFailureThreshold       = 3
	backupFullFailureThreshold = 2
	backupOverdueGrace         = time.Hour
	categoryPreviewLimit       = 5
)

// Options 是通知服务的可选注入项。
type Options struct {
	Now                    func() time.Time
	BackupSchedulerEnabled bool
	SchedulerTimezone      string
	Logger                 *slog.Logger
}

// Service 读取数据库中的当前状态生成通知，并读写已读回执。
type Service struct {
	st                     *store.Store
	now                    func() time.Time
	backupSchedulerEnabled bool
	schedulerLoc           *time.Location
	logger                 *slog.Logger
}

// New 构造通知服务。
func New(st *store.Store, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	var warnLogger interface{ Warn(string, ...any) }
	if opts.Logger != nil {
		warnLogger = opts.Logger
	}
	return &Service{
		st:                     st,
		now:                    now,
		backupSchedulerEnabled: opts.BackupSchedulerEnabled,
		schedulerLoc:           backup.ResolveSchedulerLocation(opts.SchedulerTimezone, warnLogger),
		logger:                 opts.Logger,
	}
}

// CategoryNoticeItem 是分类异常卡片中的单个分类摘要。
type CategoryNoticeItem struct {
	ID         string  `json:"id"`
	Name       *string `json:"name"`
	ParentName *string `json:"parent_name"`
}

// CategoryNotice 是无有效父分类的子分类提醒。
type CategoryNotice struct {
	ID         string               `json:"id"`
	Unread     bool                 `json:"unread"`
	Type       string               `json:"type"`
	Count      int                  `json:"count"`
	Categories []CategoryNoticeItem `json:"categories"`
}

// BackupNotice 是管理员启用中的备份计划异常提醒。
type BackupNotice struct {
	ID           string `json:"id"`
	Unread       bool   `json:"unread"`
	Type         string `json:"type"`
	ScheduleID   int64  `json:"schedule_id"`
	ScheduleName string `json:"schedule_name"`
	Reason       string `json:"reason"`
	Count        int    `json:"count"`
	RunID        *int64 `json:"run_id"`
	At           string `json:"at"`
}

// SyncFailureDetail 是某设备某个同步方向的连续失败摘要。
type SyncFailureDetail struct {
	Direction     string `json:"direction"`
	Count         int    `json:"count"`
	Reason        string `json:"reason"`
	FirstFailedAt string `json:"first_failed_at"`
	LastFailedAt  string `json:"last_failed_at"`
}

// DeviceSyncNotice 是一台设备持续同步失败的提醒。
type DeviceSyncNotice struct {
	ID         string              `json:"id"`
	Unread     bool                `json:"unread"`
	Type       string              `json:"type"`
	DeviceID   string              `json:"device_id"`
	DeviceName string              `json:"device_name"`
	Failures   []SyncFailureDetail `json:"failures"`
}

type noticeEntry struct {
	id       string
	readKeys []string
	view     any
}

func noticeID(kind string, identity ...any) (string, error) {
	opts := pyjson.DefaultOptions()
	opts.Separators = [2]string{",", ":"}
	raw, err := pyjson.Marshal(identity, opts)
	if err != nil {
		return "", fmt.Errorf("编码通知标识 %s：%w", kind, err)
	}
	sum := sha256.Sum256(raw)
	return kind + ":" + hex.EncodeToString(sum[:]), nil
}

// List 返回用户当前仍有效的通知，按备份、设备同步、分类异常的顺序排列。
func (s *Service) List(ctx context.Context, userID string, isAdmin bool) ([]any, error) {
	entries, err := s.activeEntries(ctx, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.readKeys...)
	}
	receipts := map[string]bool{}
	if len(keys) > 0 {
		receipts, err = s.st.NotificationReceipts(ctx, userID, uniqueStrings(keys))
		if err != nil {
			return nil, err
		}
	}
	out := make([]any, 0, len(entries))
	for _, entry := range entries {
		unread := false
		for _, key := range entry.readKeys {
			if !receipts[key] {
				unread = true
				break
			}
		}
		switch v := entry.view.(type) {
		case *CategoryNotice:
			v.Unread = unread
		case *BackupNotice:
			v.Unread = unread
		case *DeviceSyncNotice:
			v.Unread = unread
		}
		out = append(out, entry.view)
	}
	return out, nil
}

// MarkRead 只回执当前可见且被请求的通知；同组设备提醒按其中每个 incident 记录。
func (s *Service) MarkRead(ctx context.Context, userID string, isAdmin bool, ids []string) error {
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	entries, err := s.activeEntries(ctx, userID, isAdmin)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if requested[entry.id] {
			keys = append(keys, entry.readKeys...)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	keys = uniqueStrings(keys)
	if err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertNotificationReceipts(ctx, tx, userID, keys)
	}); err != nil {
		return err
	}
	return nil
}

func (s *Service) activeEntries(ctx context.Context, userID string, isAdmin bool) ([]noticeEntry, error) {
	entries := make([]noticeEntry, 0)
	backups, err := s.backupNotices(ctx, userID, isAdmin)
	if err != nil {
		return nil, err
	}
	entries = append(entries, backups...)
	devices, err := s.deviceNotices(ctx, userID)
	if err != nil {
		return nil, err
	}
	entries = append(entries, devices...)
	categories, err := s.categoryNotices(ctx, userID)
	if err != nil {
		return nil, err
	}
	entries = append(entries, categories...)
	return entries, nil
}

// ---- 备份异常 ----

type scheduleRow struct {
	ID        int64
	Name      string
	CronExpr  string
	Effective time.Time
}

type latestFailureRow struct {
	ID       int64
	Status   string
	Finished time.Time
}

func (s *Service) backupNotices(ctx context.Context, userID string, isAdmin bool) ([]noticeEntry, error) {
	if !isAdmin {
		return nil, nil
	}
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, name, cron_expr, COALESCE(cron_effective_at, created_at)
		FROM backup_schedules WHERE user_id = ? AND enabled = 1 ORDER BY id`, userID)
	if err != nil {
		return nil, fmt.Errorf("读取备份计划：%w", err)
	}
	schedules := make([]scheduleRow, 0)
	for rows.Next() {
		var (
			row       scheduleRow
			effective string
		)
		if err := rows.Scan(&row.ID, &row.Name, &row.CronExpr, &effective); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描备份计划：%w", err)
		}
		row.Effective, err = store.ParseTime(effective)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解析备份计划生效时间：%w", err)
		}
		schedules = append(schedules, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历备份计划：%w", err)
	}
	_ = rows.Close()

	out := make([]noticeEntry, 0)
	for _, row := range schedules {
		notice, ok, err := s.backupNotice(ctx, userID, row)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, notice)
		}
	}
	return out, nil
}

func (s *Service) backupNotice(ctx context.Context, userID string, row scheduleRow) (noticeEntry, bool, error) {
	effectiveText := store.FormatTime(row.Effective)
	var maxFinished sql.NullString
	if err := s.st.ReadDB().QueryRowContext(ctx, `SELECT MAX(finished_at) FROM backup_runs
		WHERE user_id = ? AND schedule_id = ? AND status = 'succeeded' AND started_at >= ?`,
		userID, row.ID, effectiveText).Scan(&maxFinished); err != nil {
		return noticeEntry{}, false, fmt.Errorf("读取备份成功时间：%w", err)
	}
	since := row.Effective
	if maxFinished.Valid && maxFinished.String != "" {
		parsed, err := store.ParseTime(maxFinished.String)
		if err != nil {
			return noticeEntry{}, false, fmt.Errorf("解析备份成功时间：%w", err)
		}
		since = parsed
	}
	sinceText := store.FormatTime(since)
	var failureCount int
	if err := s.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_runs
		WHERE user_id = ? AND schedule_id = ? AND started_at >= ? AND status IN ('failed', 'partial')
		AND finished_at > ?`, userID, row.ID, effectiveText, sinceText).Scan(&failureCount); err != nil {
		return noticeEntry{}, false, fmt.Errorf("统计备份失败次数：%w", err)
	}
	var (
		latest    latestFailureRow
		hasLatest bool
	)
	if failureCount > 0 {
		var finished string
		err := s.st.ReadDB().QueryRowContext(ctx, `SELECT id, status, finished_at FROM backup_runs
			WHERE user_id = ? AND schedule_id = ? AND started_at >= ? AND status IN ('failed', 'partial')
			AND finished_at > ? ORDER BY finished_at DESC, id DESC LIMIT 1`,
			userID, row.ID, effectiveText, sinceText).Scan(&latest.ID, &latest.Status, &finished)
		if errors.Is(err, sql.ErrNoRows) {
			hasLatest = false
		} else if err != nil {
			return noticeEntry{}, false, fmt.Errorf("读取最近备份失败：%w", err)
		} else {
			latest.Finished, err = store.ParseTime(finished)
			if err != nil {
				return noticeEntry{}, false, fmt.Errorf("解析最近备份失败时间：%w", err)
			}
			hasLatest = true
		}
	}

	var (
		reason string
		at     time.Time
		runID  *int64
	)
	if hasLatest {
		id := latest.ID
		runID = &id
	}
	if hasLatest && (latest.Status == "partial" || failureCount >= backupFullFailureThreshold) {
		reason = latest.Status
		at = latest.Finished
	} else {
		if !s.backupSchedulerEnabled {
			return noticeEntry{}, false, nil
		}
		expr, err := backup.ParseCrontab(row.CronExpr)
		if err != nil {
			return noticeEntry{}, false, nil
		}
		due, ok := expr.Next(since.Add(time.Microsecond), s.schedulerLoc)
		if !ok {
			return noticeEntry{}, false, nil
		}
		now := s.now().UTC()
		if now.Before(due.UTC().Add(backupOverdueGrace)) {
			return noticeEntry{}, false, nil
		}
		reason = "overdue"
		at = due.UTC()
	}
	id, err := noticeID("backup_schedule_issue", userID, row.ID, pythonISOFormat(since))
	if err != nil {
		return noticeEntry{}, false, err
	}
	view := &BackupNotice{
		ID:           id,
		Type:         "backup_schedule_issue",
		ScheduleID:   row.ID,
		ScheduleName: row.Name,
		Reason:       reason,
		Count:        failureCount,
		RunID:        runID,
		At:           httpx.FormatTime(at),
	}
	return noticeEntry{id: id, readKeys: []string{id}, view: view}, true, nil
}

// pythonISOFormat 对齐 UTC aware datetime.isoformat()：秒、仅在微秒非零时输出 6 位小数、+00:00。
func pythonISOFormat(t time.Time) string {
	utc := t.UTC()
	out := utc.Format("2006-01-02T15:04:05")
	if micro := utc.Nanosecond() / 1000; micro != 0 {
		out += fmt.Sprintf(".%06d", micro)
	}
	return out + "+00:00"
}

// ---- 设备同步异常 ----

func (s *Service) deviceNotices(ctx context.Context, userID string) ([]noticeEntry, error) {
	failures, err := s.st.ListActiveDeviceSyncFailures(ctx, userID, syncFailureThreshold)
	if err != nil {
		return nil, err
	}
	out := make([]noticeEntry, 0)
	for start := 0; start < len(failures); {
		deviceID := failures[start].DeviceID
		deviceName := failures[start].DeviceName
		end := start
		for end < len(failures) && failures[end].DeviceID == deviceID {
			end++
		}
		details := make([]SyncFailureDetail, 0, end-start)
		incidentIDs := make([]string, 0, end-start)
		readKeys := make([]string, 0, end-start)
		for _, f := range failures[start:end] {
			details = append(details, SyncFailureDetail{
				Direction:     f.Direction,
				Count:         f.FailureCount,
				Reason:        f.Reason,
				FirstFailedAt: httpx.FormatTime(f.FirstFailed),
				LastFailedAt:  httpx.FormatTime(f.LastFailed),
			})
			incidentIDs = append(incidentIDs, f.IncidentID)
			key, err := noticeID("device_sync_failure", f.IncidentID)
			if err != nil {
				return nil, err
			}
			readKeys = append(readKeys, key)
		}
		id, err := noticeID("device_sync_failure", userID, deviceID, incidentIDs)
		if err != nil {
			return nil, err
		}
		view := &DeviceSyncNotice{
			ID:         id,
			Type:       "device_sync_failure",
			DeviceID:   deviceID,
			DeviceName: deviceName,
			Failures:   details,
		}
		out = append(out, noticeEntry{id: id, readKeys: readKeys, view: view})
		start = end
	}
	return out, nil
}

// ---- 分类缺失父级 ----

const categoryParentIssuesSQL = `SELECT child.sync_id, child.name,
	NULLIF(TRIM(child.parent_sync_id), ''), NULLIF(TRIM(child.parent_name), ''),
	(SELECT MAX(seq) FROM change_log sc
		WHERE sc.user_id = child.user_id AND sc.scope = 'user'
		AND sc.entity_type = 'category'
		AND sc.entity_sync_id = NULLIF(TRIM(child.parent_sync_id), ''))
	FROM user_category_projection child
	WHERE child.user_id = ?
	AND (child.level = 2 OR NULLIF(TRIM(child.parent_sync_id), '') IS NOT NULL
		OR NULLIF(TRIM(child.parent_name), '') IS NOT NULL)
	AND NOT EXISTS (
		SELECT 1 FROM user_category_projection parent
		WHERE parent.user_id = child.user_id
			AND parent.sync_id != child.sync_id
			AND parent.kind = child.kind
			AND COALESCE(parent.level, 1) = 1
			AND NULLIF(TRIM(parent.parent_sync_id), '') IS NULL
			AND NULLIF(TRIM(parent.parent_name), '') IS NULL
			AND (parent.sync_id = NULLIF(TRIM(child.parent_sync_id), '')
				OR (NULLIF(TRIM(child.parent_sync_id), '') IS NULL
					AND TRIM(parent.name) = NULLIF(TRIM(child.parent_name), '')))
	)
	ORDER BY child.sync_id`

type categoryIssue struct {
	SyncID        string
	Name          sql.NullString
	ParentID      sql.NullString
	ParentName    sql.NullString
	ParentEventID sql.NullInt64
}

func (s *Service) categoryNotices(ctx context.Context, userID string) ([]noticeEntry, error) {
	rows, err := s.st.ReadDB().QueryContext(ctx, categoryParentIssuesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("读取分类父级异常：%w", err)
	}
	issues := make([]categoryIssue, 0)
	for rows.Next() {
		var issue categoryIssue
		if err := rows.Scan(&issue.SyncID, &issue.Name, &issue.ParentID, &issue.ParentName, &issue.ParentEventID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描分类父级异常：%w", err)
		}
		issues = append(issues, issue)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历分类父级异常：%w", err)
	}
	_ = rows.Close()
	if len(issues) == 0 {
		return nil, nil
	}
	identity := make([]any, 0, len(issues))
	for _, issue := range issues {
		identity = append(identity, []any{
			issue.SyncID,
			nullStringValue(issue.Name),
			nullStringValue(issue.ParentID),
			nullStringValue(issue.ParentName),
			nullInt64Value(issue.ParentEventID),
		})
	}
	id, err := noticeID("category_missing_parent", userID, identity)
	if err != nil {
		return nil, err
	}
	limit := min(len(issues), categoryPreviewLimit)
	categories := make([]CategoryNoticeItem, 0, limit)
	for _, issue := range issues[:limit] {
		var parentName *string
		if issue.ParentName.Valid {
			v := issue.ParentName.String
			parentName = &v
		}
		categories = append(categories, CategoryNoticeItem{
			ID:         issue.SyncID,
			Name:       nullableString(issue.Name),
			ParentName: parentName,
		})
	}
	view := &CategoryNotice{
		ID:         id,
		Type:       "category_missing_parent",
		Count:      len(issues),
		Categories: categories,
	}
	return []noticeEntry{{id: id, readKeys: []string{id}, view: view}}, nil
}

func nullableString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	out := v.String
	return &out
}

func nullStringValue(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

func nullInt64Value(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
