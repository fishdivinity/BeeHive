package backup

import (
	"context"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

type scheduledJob struct {
	scheduleID int64
	userID     string
	expr       *CronExpr
	next       time.Time
}

// Scheduler 是按分钟触发的备份调度器（对齐上游 APScheduler + scheduler.py 的 DB reload 语义）。
type Scheduler struct {
	svc *Service
	loc *time.Location

	mu       sync.Mutex
	started  bool
	stopCh   chan struct{}
	wg       sync.WaitGroup
	jobs     map[int64]scheduledJob
	inFlight map[int64]bool
}

// NewScheduler 构造调度器（尚未 Start）。
func NewScheduler(svc *Service) *Scheduler {
	loc := ResolveSchedulerLocation(svc.cfg.SchedulerTimezone, svc.logger)
	return &Scheduler{svc: svc, loc: loc, jobs: map[int64]scheduledJob{}, inFlight: map[int64]bool{}}
}

// ResolveSchedulerLocation 的解析顺序：显式 SCHEDULER_TIMEZONE → 本地时区 → UTC 回退。
func ResolveSchedulerLocation(explicit string, logger interface{ Warn(string, ...any) }) *time.Location {
	name := strings.TrimSpace(explicit)
	if name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		} else if logger != nil {
			logger.Warn("SCHEDULER_TIMEZONE is not a valid IANA TZ; falling back to local", "value", name)
		}
	}
	if time.Local != nil {
		return time.Local
	}
	return time.UTC
}

// Location 返回调度时区。
func (sc *Scheduler) Location() *time.Location {
	if sc == nil || sc.loc == nil {
		return time.UTC
	}
	return sc.loc
}

// Started 报告是否已启动。
func (sc *Scheduler) Started() bool {
	if sc == nil {
		return false
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.started
}

// Start 启动调度循环；BACKUP_SCHEDULER_ENABLED=false 时跳过。
func (sc *Scheduler) Start() {
	if sc == nil {
		return
	}
	if !sc.svc.cfg.BackupSchedulerEnabled {
		sc.svc.logger.Info("backup scheduler disabled by config")
		return
	}
	sc.mu.Lock()
	if sc.started {
		sc.mu.Unlock()
		return
	}
	sc.started = true
	sc.stopCh = make(chan struct{})
	sc.mu.Unlock()
	if err := sc.Reload(); err != nil {
		sc.svc.logger.Warn("backup scheduler initial reload failed", "error", err)
	}
	sc.wg.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sc.stopCh:
				return
			case <-ticker.C:
				sc.runDue(sc.svc.Now())
			}
		}
	})
}

// Stop 停止调度循环。
func (sc *Scheduler) Stop() {
	if sc == nil {
		return
	}
	sc.mu.Lock()
	if !sc.started {
		sc.mu.Unlock()
		return
	}
	sc.started = false
	close(sc.stopCh)
	sc.mu.Unlock()
	sc.wg.Wait()
}

// Reload 重新装载所有 enabled schedule 并重算 next_run_at；未启动时 no-op（对齐上游）。
func (sc *Scheduler) Reload() error {
	if sc == nil {
		return nil
	}
	sc.mu.Lock()
	if !sc.started {
		sc.mu.Unlock()
		return nil
	}
	sc.mu.Unlock()
	ctx := context.Background()
	now := sc.svc.Now()
	rows, err := sc.svc.st.DB().QueryContext(ctx, `SELECT id, user_id, cron_expr FROM backup_schedules WHERE enabled = 1`)
	if err != nil {
		return err
	}
	type rowSpec struct {
		id     int64
		userID string
		cron   string
	}
	rowsList := make([]rowSpec, 0)
	for rows.Next() {
		var r rowSpec
		if err := rows.Scan(&r.id, &r.userID, &r.cron); err != nil {
			_ = rows.Close()
			return err
		}
		rowsList = append(rowsList, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	newJobs := map[int64]scheduledJob{}
	for _, r := range rowsList {
		expr, err := ParseCrontab(r.cron)
		if err != nil {
			sc.svc.logger.Error("invalid cron_expr for schedule", "schedule_id", r.id, "cron_expr", r.cron, "error", err)
			_, _ = sc.svc.st.DB().ExecContext(ctx, `UPDATE backup_schedules SET next_run_at = NULL WHERE id = ?`, r.id)
			continue
		}
		next, ok := expr.Next(now, sc.loc)
		if !ok {
			sc.svc.logger.Warn("cron_expr has no next run time", "schedule_id", r.id, "cron_expr", r.cron)
			_, _ = sc.svc.st.DB().ExecContext(ctx, `UPDATE backup_schedules SET next_run_at = NULL WHERE id = ?`, r.id)
			continue
		}
		newJobs[r.id] = scheduledJob{scheduleID: r.id, userID: r.userID, expr: expr, next: next}
		// APScheduler 返回 scheduler 时区的 aware 时间；SQLite 落 UTC。
		nextUTC := next.UTC()
		if _, err := sc.svc.st.DB().ExecContext(ctx, `UPDATE backup_schedules SET next_run_at = ? WHERE id = ?`,
			storeFormatTime(nextUTC), r.id); err != nil {
			return err
		}
	}
	sc.mu.Lock()
	sc.jobs = newJobs
	sc.mu.Unlock()
	sc.svc.logger.Info("backup scheduler reloaded", "jobs", len(newJobs))
	return nil
}

func (sc *Scheduler) runDue(now time.Time) {
	sc.mu.Lock()
	if !sc.started {
		sc.mu.Unlock()
		return
	}
	type fire struct {
		scheduleID int64
		userID     string
	}
	fires := make([]fire, 0)
	for id, job := range sc.jobs {
		if job.next.After(now) {
			continue
		}
		// APScheduler coalesce=True：枚举 next..now 的所有错过触发点，只补最后一次。
		latest := job.next
		for {
			nxt, ok := job.expr.Next(latest.Add(time.Second), sc.loc)
			if !ok || nxt.After(now) {
				break
			}
			latest = nxt
		}
		// next 一律推进到严格 > now 的下一次（无论是否触发/跳过/misfire）。
		nextAfter, ok := job.expr.Next(now.Add(time.Second), sc.loc)
		if ok {
			job.next = nextAfter
			sc.jobs[id] = job
			_, _ = sc.svc.st.DB().ExecContext(context.Background(), `UPDATE backup_schedules SET next_run_at = ? WHERE id = ?`,
				storeFormatTime(nextAfter.UTC()), id)
		} else {
			delete(sc.jobs, id)
			_, _ = sc.svc.st.DB().ExecContext(context.Background(), `UPDATE backup_schedules SET next_run_at = NULL WHERE id = ?`, id)
			sc.svc.logger.Warn("cron_expr has no next run time", "schedule_id", id)
		}
		if sc.inFlight[id] {
			// max_instances=1：正在运行时跳过且不排队，next 已推进。
			continue
		}
		if now.Sub(latest) > time.Hour {
			// misfire_grace_time=3600：超过 1 小时的错过不补跑。
			sc.svc.logger.Warn("backup job misfired beyond grace time", "schedule_id", id, "missed_by", now.Sub(latest).String())
			continue
		}
		sc.inFlight[id] = true
		fires = append(fires, fire{scheduleID: id, userID: job.userID})
	}
	sc.mu.Unlock()
	for _, f := range fires {
		sc.svc.runWG.Go(func() {
			defer func() {
				sc.mu.Lock()
				delete(sc.inFlight, f.scheduleID)
				sc.mu.Unlock()
			}()
			_, _ = sc.svc.runBackupForSchedule(context.Background(), f.userID, f.scheduleID)
		})
	}
}

func storeFormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

// TimestampLabel 生成备份文件名时间戳（scheduler 时区本地时间 %Y%m%d-%H%M%S）。
func (sc *Scheduler) TimestampLabel(now time.Time) string {
	loc := sc.Location()
	if now.IsZero() {
		now = sc.svc.Now()
	}
	return now.In(loc).Format("20060102-150405")
}
