package backup

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// ScheduleOut 是 BackupScheduleOut。
type ScheduleOut struct {
	ID                 int64   `json:"id"`
	Name               string  `json:"name"`
	CronExpr           string  `json:"cron_expr"`
	RetentionDays      int64   `json:"retention_days"`
	IncludeAttachments bool    `json:"include_attachments"`
	Enabled            bool    `json:"enabled"`
	NextRunAt          *string `json:"next_run_at"`
	LastRunAt          *string `json:"last_run_at"`
	LastRunStatus      *string `json:"last_run_status"`
	RemoteIDs          []int64 `json:"remote_ids"`
	CreatedAt          string  `json:"created_at"`
}

// ScheduleCreateInput 是创建 schedule 的已校验输入。
type ScheduleCreateInput struct {
	Name               string
	CronExpr           string
	RetentionDays      int64
	IncludeAttachments bool
	Enabled            bool
	RemoteIDs          []int64
}

// ScheduleUpdateInput 是 PATCH schedule 的输入（nil 表示缺省/显式 null）。
type ScheduleUpdateInput struct {
	Name               *string
	CronExpr           *string
	RetentionDays      *int64
	IncludeAttachments *bool
	Enabled            *bool
	RemoteIDs          *[]int64
}

func formatTimePtr(s *string, f func(time.Time) string) *string {
	if s == nil {
		return nil
	}
	if t, err := store.ParseTime(*s); err == nil {
		v := f(t)
		return &v
	}
	v := *s
	return &v
}

func (s *Service) scheduleRemoteIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, scheduleID int64,
) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT remote_id FROM backup_schedule_remotes
		WHERE schedule_id = ? ORDER BY sort_order ASC`, scheduleID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) buildScheduleOut(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, rowScheduleID int64, name, cronExpr string, retentionDays int64, includeAttachments, enabled bool,
	nextRunAt, lastRunAt, lastRunStatus *string, createdAt string,
) (ScheduleOut, error) {
	remoteIDs, err := s.scheduleRemoteIDs(ctx, q, rowScheduleID)
	if err != nil {
		return ScheduleOut{}, err
	}
	out := ScheduleOut{
		ID: rowScheduleID, Name: name, CronExpr: cronExpr, RetentionDays: retentionDays,
		IncludeAttachments: includeAttachments, Enabled: enabled,
		NextRunAt: formatTimePtr(nextRunAt, s.formatTime),
		LastRunAt: formatTimePtr(lastRunAt, s.formatTime),
		RemoteIDs: remoteIDs,
	}
	if lastRunStatus != nil {
		out.LastRunStatus = lastRunStatus
	}
	if t, err := store.ParseTime(createdAt); err == nil {
		out.CreatedAt = s.formatTime(t)
	} else {
		out.CreatedAt = createdAt
	}
	return out, nil
}

type scheduleRow struct {
	id                 int64
	userID             string
	name               string
	enabled            bool
	cronExpr           string
	cronEffectiveAt    *string
	retentionDays      int64
	includeAttachments bool
	nextRunAt          *string
	lastRunAt          *string
	lastRunStatus      *string
	createdAt          string
	updatedAt          string
}

func scanScheduleRow(scanner interface{ Scan(dest ...any) error }) (*scheduleRow, error) {
	var (
		r                                     scheduleRow
		enabled, includeAtt                   int64
		cronEff, nextRun, lastRun, lastStatus sql.NullString
	)
	err := scanner.Scan(&r.id, &r.userID, &r.name, &enabled, &r.cronExpr, &cronEff,
		&r.retentionDays, &includeAtt, &nextRun, &lastRun, &lastStatus, &r.createdAt, &r.updatedAt)
	if err != nil {
		return nil, err
	}
	r.enabled = enabled != 0
	r.includeAttachments = includeAtt != 0
	if cronEff.Valid {
		v := cronEff.String
		r.cronEffectiveAt = &v
	}
	if nextRun.Valid {
		v := nextRun.String
		r.nextRunAt = &v
	}
	if lastRun.Valid {
		v := lastRun.String
		r.lastRunAt = &v
	}
	if lastStatus.Valid {
		v := lastStatus.String
		r.lastRunStatus = &v
	}
	return &r, nil
}

const scheduleSelectCols = `id, user_id, name, enabled, cron_expr, cron_effective_at,
	retention_days, include_attachments, next_run_at, last_run_at, last_run_status, created_at, updated_at`

// ListSchedules 列当前用户自己的 schedule（id ASC）。
func (s *Service) ListSchedules(ctx context.Context, userID string) ([]ScheduleOut, error) {
	rows, err := s.st.DB().QueryContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules
		WHERE user_id = ? ORDER BY id ASC`, userID)
	if err != nil {
		return nil, s.internalErr("list schedules", err)
	}
	collected := make([]*scheduleRow, 0)
	for rows.Next() {
		row, err := scanScheduleRow(rows)
		if err != nil {
			_ = rows.Close()
			return nil, s.internalErr("scan schedule", err)
		}
		collected = append(collected, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, s.internalErr("list schedules rows", err)
	}
	_ = rows.Close()
	out := make([]ScheduleOut, 0, len(collected))
	for _, row := range collected {
		sch, err := s.buildScheduleOut(ctx, s.st.DB(), row.id, row.name, row.cronExpr, row.retentionDays,
			row.includeAttachments, row.enabled, row.nextRunAt, row.lastRunAt, row.lastRunStatus, row.createdAt)
		if err != nil {
			return nil, s.internalErr("build schedule", err)
		}
		out = append(out, sch)
	}
	return out, nil
}

func pyIntList(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func (s *Service) validateOwnerRemotes(ctx context.Context, tx *sql.Tx, userID string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, userID)
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM backup_remotes WHERE user_id = ? AND id IN (`+
		strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	found := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	missing := make([]int64, 0)
	for _, id := range ids {
		if !found[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return apiErr(http.StatusBadRequest, "remote ids not found: "+pyIntList(missing))
	}
	return nil
}

// CreateSchedule 创建 schedule（cron 校验 → remote 归属校验 → 行/映射/审计 → reload）。
func (s *Service) CreateSchedule(ctx context.Context, userID string, in ScheduleCreateInput) (*ScheduleOut, error) {
	if _, err := ParseCrontab(in.CronExpr); err != nil {
		return nil, apiErr(http.StatusBadRequest, "invalid cron: "+err.Error())
	}
	now := s.Now()
	nowText := store.FormatTime(now)
	var scheduleID int64
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.validateOwnerRemotes(ctx, tx, userID, in.RemoteIDs); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO backup_schedules
			(user_id, name, enabled, cron_expr, cron_effective_at, retention_days, include_attachments, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			userID, in.Name, boolInt(in.Enabled), in.CronExpr, nowText, in.RetentionDays,
			boolInt(in.IncludeAttachments), nowText, nowText)
		if err != nil {
			return err
		}
		scheduleID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		for idx, rid := range in.RemoteIDs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO backup_schedule_remotes(schedule_id, remote_id, sort_order)
				VALUES (?, ?, ?)`, scheduleID, rid, idx); err != nil {
				return err
			}
		}
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_schedule_create",
			map[string]any{"scheduleId": scheduleID, "name": in.Name, "remotes": in.RemoteIDs}, now)
	})
	if err != nil {
		return nil, s.internalErr("create schedule", err)
	}
	_ = s.sched.Reload()
	out, err := s.scheduleByID(ctx, scheduleID)
	if err != nil {
		return nil, s.internalErr("load created schedule", err)
	}
	return out, nil
}

func (s *Service) scheduleByID(ctx context.Context, id int64) (*ScheduleOut, error) {
	row, err := scanScheduleRow(s.st.DB().QueryRowContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := s.buildScheduleOut(ctx, s.st.DB(), row.id, row.name, row.cronExpr, row.retentionDays,
		row.includeAttachments, row.enabled, row.nextRunAt, row.lastRunAt, row.lastRunStatus, row.createdAt)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSchedule 部分更新 schedule；remote_ids 全量覆盖；写 cron_effective_at 条件对齐上游。
func (s *Service) UpdateSchedule(ctx context.Context, userID string, id int64, in ScheduleUpdateInput) (*ScheduleOut, error) {
	now := s.Now()
	nowText := store.FormatTime(now)
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := scanScheduleRow(tx.QueryRowContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) || (row != nil && row.userID != userID) {
			return apiErr(http.StatusNotFound, "schedule not found")
		}
		if err != nil {
			return err
		}
		effectiveAt := row.cronEffectiveAt
		if (in.Enabled != nil && *in.Enabled && !row.enabled) || (in.CronExpr != nil && *in.CronExpr != row.cronExpr) {
			v := nowText
			effectiveAt = &v
		}
		name, cronExpr := row.name, row.cronExpr
		if in.Name != nil {
			name = *in.Name
		}
		if in.CronExpr != nil {
			if _, err := ParseCrontab(*in.CronExpr); err != nil {
				return apiErr(http.StatusBadRequest, "invalid cron: "+err.Error())
			}
			cronExpr = *in.CronExpr
		}
		retentionDays := row.retentionDays
		if in.RetentionDays != nil {
			retentionDays = *in.RetentionDays
		}
		includeAttachments := row.includeAttachments
		if in.IncludeAttachments != nil {
			includeAttachments = *in.IncludeAttachments
		}
		enabled := row.enabled
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		if in.RemoteIDs != nil {
			if err := s.validateOwnerRemotes(ctx, tx, userID, *in.RemoteIDs); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM backup_schedule_remotes WHERE schedule_id = ?`, id); err != nil {
				return err
			}
			for idx, rid := range *in.RemoteIDs {
				if _, err := tx.ExecContext(ctx, `INSERT INTO backup_schedule_remotes(schedule_id, remote_id, sort_order)
					VALUES (?, ?, ?)`, id, rid, idx); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE backup_schedules SET name = ?, cron_expr = ?, cron_effective_at = ?,
			retention_days = ?, include_attachments = ?, enabled = ?, updated_at = ? WHERE id = ?`,
			name, cronExpr, nullableStringPtr(effectiveAt), retentionDays, boolInt(includeAttachments),
			boolInt(enabled), nowText, id); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_schedule_update",
			map[string]any{"scheduleId": id}, now)
	})
	if err != nil {
		return nil, s.internalErr("update schedule", err)
	}
	_ = s.sched.Reload()
	out, err := s.scheduleByID(ctx, id)
	if err != nil {
		return nil, s.internalErr("load updated schedule", err)
	}
	return out, nil
}

// DeleteSchedule 删除 schedule（先显式删 M2M 行）。
func (s *Service) DeleteSchedule(ctx context.Context, userID string, id int64) error {
	now := s.Now()
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := scanScheduleRow(tx.QueryRowContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) || (row != nil && row.userID != userID) {
			return apiErr(http.StatusNotFound, "schedule not found")
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM backup_schedule_remotes WHERE schedule_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM backup_schedules WHERE id = ?`, id); err != nil {
			return err
		}
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_schedule_delete",
			map[string]any{"scheduleId": id}, now)
	})
	if err != nil {
		return s.internalErr("delete schedule", err)
	}
	_ = s.sched.Reload()
	return nil
}

// RunTargetOut 是备份运行中单个远端目标的输出。
type RunTargetOut struct {
	ID               int64   `json:"id"`
	RemoteID         int64   `json:"remote_id"`
	RemoteName       *string `json:"remote_name"`
	Status           string  `json:"status"`
	StartedAt        *string `json:"started_at"`
	FinishedAt       *string `json:"finished_at"`
	BytesTransferred *int64  `json:"bytes_transferred"`
	ErrorMessage     *string `json:"error_message"`
}

// RunOut 汇总一次备份运行的结果及各远端目标状态。
type RunOut struct {
	ID             int64          `json:"id"`
	ScheduleID     *int64         `json:"schedule_id"`
	ScheduleName   *string        `json:"schedule_name"`
	StartedAt      string         `json:"started_at"`
	FinishedAt     *string        `json:"finished_at"`
	Status         string         `json:"status"`
	BackupFilename *string        `json:"backup_filename"`
	BytesTotal     *int64         `json:"bytes_total"`
	ErrorMessage   *string        `json:"error_message"`
	LogText        *string        `json:"log_text"`
	Targets        []RunTargetOut `json:"targets"`
}

func (s *Service) buildRunOut(ctx context.Context, runID int64, scheduleID *int64, startedAt string,
	finishedAt *string, status string, backupFilename *string, bytesTotal *int64,
	errorMessage *string, logText *string,
) (*RunOut, error) {
	targets := make([]RunTargetOut, 0)
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, remote_id, status, started_at, finished_at,
		bytes_transferred, error_message FROM backup_run_targets WHERE run_id = ? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	remoteNames := map[int64]string{}
	for rows.Next() {
		var (
			t                         RunTargetOut
			started, finished, errMsg sql.NullString
			bytes                     sql.NullInt64
		)
		if err := rows.Scan(&t.ID, &t.RemoteID, &t.Status, &started, &finished, &bytes, &errMsg); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if started.Valid {
			t.StartedAt = formatTimePtr(&started.String, s.formatTime)
		}
		if finished.Valid {
			t.FinishedAt = formatTimePtr(&finished.String, s.formatTime)
		}
		if bytes.Valid {
			v := bytes.Int64
			t.BytesTransferred = &v
		}
		if errMsg.Valid {
			v := errMsg.String
			t.ErrorMessage = &v
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for i := range targets {
		rid := targets[i].RemoteID
		if name, ok := remoteNames[rid]; ok {
			targets[i].RemoteName = &name
			continue
		}
		var name sql.NullString
		err := s.st.ReadDB().QueryRowContext(ctx, `SELECT name FROM backup_remotes WHERE id = ?`, rid).Scan(&name)
		if err == nil && name.Valid {
			v := name.String
			remoteNames[rid] = v
			targets[i].RemoteName = &v
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	var scheduleName *string
	if scheduleID != nil {
		var name sql.NullString
		err := s.st.ReadDB().QueryRowContext(ctx, `SELECT name FROM backup_schedules WHERE id = ?`, *scheduleID).Scan(&name)
		if err == nil && name.Valid {
			v := name.String
			scheduleName = &v
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	startedFormatted := startedAt
	if t, err := store.ParseTime(startedAt); err == nil {
		startedFormatted = s.formatTime(t)
	}
	return &RunOut{
		ID: runID, ScheduleID: scheduleID, ScheduleName: scheduleName, StartedAt: startedFormatted,
		FinishedAt: formatTimePtr(finishedAt, s.formatTime), Status: status,
		BackupFilename: backupFilename, BytesTotal: bytesTotal, ErrorMessage: errorMessage,
		LogText: logText, Targets: targets,
	}, nil
}

// RunScheduleNow 立即占位返回并在后台线程跑一次备份。
func (s *Service) RunScheduleNow(ctx context.Context, userID string, id int64) (*RunOut, error) {
	row, err := scanScheduleRow(s.st.DB().QueryRowContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apiErr(http.StatusNotFound, "schedule not found")
	}
	if err != nil {
		return nil, s.internalErr("load schedule run-now", err)
	}
	if row.userID != userID {
		return nil, apiErr(http.StatusNotFound, "schedule not found")
	}
	remoteIDs, err := s.scheduleRemoteIDs(ctx, s.st.DB(), id)
	if err != nil {
		return nil, s.internalErr("schedule remotes", err)
	}
	if len(remoteIDs) == 0 {
		return nil, apiErr(http.StatusBadRequest, "schedule has no target remotes")
	}
	schedID := row.id
	name := row.name
	s.runWG.Go(func() {
		_, _ = s.runBackupForSchedule(context.Background(), userID, schedID)
	})
	nowText := s.formatTime(s.Now())
	return &RunOut{
		ID: 0, ScheduleID: &schedID, ScheduleName: &name, StartedAt: nowText,
		Status: "running", Targets: []RunTargetOut{},
	}, nil
}

// ListRuns 分页列当前用户 runs（id DESC）。
//
// limit 限制在 1..200，offset 负值归零，避免无界查询；targets、remote 名与
// schedule 名按页批量取，不为每个 run 重查单连接。
func (s *Service) ListRuns(ctx context.Context, userID string, scheduleID *int64, limit, offset int64) ([]RunOut, int64, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	where := `user_id = ?`
	args := []any{userID}
	if scheduleID != nil {
		where += ` AND schedule_id = ?`
		args = append(args, *scheduleID)
	}
	var total int64
	if err := s.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_runs WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, s.internalErr("count runs", err)
	}
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, schedule_id, started_at, finished_at, status,
		backup_filename, bytes_total, error_message, log_text FROM backup_runs WHERE `+where+
		` ORDER BY id DESC LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, 0, s.internalErr("list runs", err)
	}
	type runRow struct {
		id                                    int64
		scheduleID                            sql.NullInt64
		startedAt                             string
		finishedAt, filename, errMsg, logText sql.NullString
		status                                string
		bytesTotal                            sql.NullInt64
	}
	list := make([]runRow, 0)
	for rows.Next() {
		var r runRow
		if err := rows.Scan(&r.id, &r.scheduleID, &r.startedAt, &r.finishedAt, &r.status,
			&r.filename, &r.bytesTotal, &r.errMsg, &r.logText); err != nil {
			_ = rows.Close()
			return nil, 0, s.internalErr("scan run", err)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, s.internalErr("list runs rows", err)
	}
	_ = rows.Close()
	if len(list) == 0 {
		return []RunOut{}, total, nil
	}
	runIDs := make([]any, len(list))
	scheduleIDs := map[int64]struct{}{}
	for i, r := range list {
		runIDs[i] = r.id
		if r.scheduleID.Valid {
			scheduleIDs[r.scheduleID.Int64] = struct{}{}
		}
	}
	targetsByRun := map[int64][]RunTargetOut{}
	remoteIDs := map[int64]struct{}{}
	targs, err := s.st.ReadDB().QueryContext(ctx, `SELECT run_id, id, remote_id, status, started_at,
		finished_at, bytes_transferred, error_message FROM backup_run_targets
		WHERE run_id IN (`+placeholderList(len(runIDs))+`) ORDER BY id ASC`, runIDs...)
	if err != nil {
		return nil, 0, s.internalErr("list run targets", err)
	}
	for targs.Next() {
		var (
			runID                     int64
			t                         RunTargetOut
			started, finished, errMsg sql.NullString
			bytes                     sql.NullInt64
		)
		if err := targs.Scan(&runID, &t.ID, &t.RemoteID, &t.Status, &started, &finished, &bytes, &errMsg); err != nil {
			_ = targs.Close()
			return nil, 0, s.internalErr("scan run target", err)
		}
		if started.Valid {
			t.StartedAt = formatTimePtr(&started.String, s.formatTime)
		}
		if finished.Valid {
			t.FinishedAt = formatTimePtr(&finished.String, s.formatTime)
		}
		if bytes.Valid {
			v := bytes.Int64
			t.BytesTransferred = &v
		}
		if errMsg.Valid {
			v := errMsg.String
			t.ErrorMessage = &v
		}
		targetsByRun[runID] = append(targetsByRun[runID], t)
		remoteIDs[t.RemoteID] = struct{}{}
	}
	if err := targs.Err(); err != nil {
		_ = targs.Close()
		return nil, 0, s.internalErr("list run targets rows", err)
	}
	_ = targs.Close()
	remoteNames, err := s.remoteNameMap(ctx, remoteIDs)
	if err != nil {
		return nil, 0, s.internalErr("list run remote names", err)
	}
	for runID, targets := range targetsByRun {
		for i := range targets {
			if name, ok := remoteNames[targets[i].RemoteID]; ok {
				targets[i].RemoteName = &name
			}
		}
		targetsByRun[runID] = targets
	}
	scheduleNames, err := s.scheduleNameMap(ctx, scheduleIDs)
	if err != nil {
		return nil, 0, s.internalErr("list run schedule names", err)
	}
	out := make([]RunOut, 0, len(list))
	for _, r := range list {
		var schedPtr *int64
		var scheduleName *string
		if r.scheduleID.Valid {
			v := r.scheduleID.Int64
			schedPtr = &v
			if name, ok := scheduleNames[v]; ok {
				scheduleName = &name
			}
		}
		startedAt := r.startedAt
		if t, err := store.ParseTime(startedAt); err == nil {
			startedAt = s.formatTime(t)
		}
		out = append(out, RunOut{
			ID: r.id, ScheduleID: schedPtr, ScheduleName: scheduleName, StartedAt: startedAt,
			FinishedAt: formatTimePtr(optionalStringFromNull(r.finishedAt), s.formatTime),
			Status:     r.status, BackupFilename: optionalStringFromNull(r.filename),
			BytesTotal: optionalInt64FromNull(r.bytesTotal), ErrorMessage: optionalStringFromNull(r.errMsg),
			LogText: optionalStringFromNull(r.logText), Targets: targetsByRun[r.id],
		})
		if out[len(out)-1].Targets == nil {
			out[len(out)-1].Targets = []RunTargetOut{}
		}
	}
	return out, total, nil
}

func placeholderList(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func (s *Service) remoteNameMap(ctx context.Context, ids map[int64]struct{}) (map[int64]string, error) {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, name FROM backup_remotes
		WHERE id IN (`+placeholderList(len(args))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var name sql.NullString
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if name.Valid {
			out[id] = name.String
		}
	}
	return out, rows.Err()
}

func (s *Service) scheduleNameMap(ctx context.Context, ids map[int64]struct{}) (map[int64]string, error) {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	rows, err := s.st.ReadDB().QueryContext(ctx, `SELECT id, name FROM backup_schedules
		WHERE id IN (`+placeholderList(len(args))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var name sql.NullString
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if name.Valid {
			out[id] = name.String
		}
	}
	return out, rows.Err()
}

func optionalStringFromNull(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func optionalInt64FromNull(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

// GetRun 返回单个 run；不属于当前用户按 404。
func (s *Service) GetRun(ctx context.Context, userID string, id int64) (*RunOut, error) {
	var (
		ownerID                               string
		scheduleID                            sql.NullInt64
		startedAt                             string
		finishedAt, filename, errMsg, logText sql.NullString
		status                                string
		bytesTotal                            sql.NullInt64
	)
	err := s.st.DB().QueryRowContext(ctx, `SELECT user_id, schedule_id, started_at, finished_at, status,
		backup_filename, bytes_total, error_message, log_text FROM backup_runs WHERE id = ?`, id).
		Scan(&ownerID, &scheduleID, &startedAt, &finishedAt, &status, &filename, &bytesTotal, &errMsg, &logText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apiErr(http.StatusNotFound, "run not found")
	}
	if err != nil {
		return nil, s.internalErr("load run", err)
	}
	if ownerID != userID {
		return nil, apiErr(http.StatusNotFound, "run not found")
	}
	var schedPtr *int64
	if scheduleID.Valid {
		v := scheduleID.Int64
		schedPtr = &v
	}
	var finished, filenamePtr, errMsgPtr, logPtr *string
	if finishedAt.Valid {
		v := finishedAt.String
		finished = &v
	}
	if filename.Valid {
		v := filename.String
		filenamePtr = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		errMsgPtr = &v
	}
	if logText.Valid {
		v := logText.String
		logPtr = &v
	}
	var bytesPtr *int64
	if bytesTotal.Valid {
		v := bytesTotal.Int64
		bytesPtr = &v
	}
	out, err := s.buildRunOut(ctx, id, schedPtr, startedAt, finished, status, filenamePtr, bytesPtr, errMsgPtr, logPtr)
	if err != nil {
		return nil, s.internalErr("build run", err)
	}
	return out, nil
}
