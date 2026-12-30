package backup

import (
	"context"
	"testing"
	"time"
)

func newSchedulerDueTest(t *testing.T, cron string) (*backupTestEnv, *ScheduleOut) {
	t.Helper()
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "loc", BackendType: "local", Config: map[string]string{}})
	env.cfg.BackupSchedulerEnabled = true
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: cron, RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	sc := env.svc.Scheduler()
	sc.mu.Lock()
	sc.started = true
	sc.stopCh = make(chan struct{})
	sc.mu.Unlock()
	t.Cleanup(func() {
		sc.Stop()
		env.svc.Wait()
	})
	if err := sc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	return env, sch
}

func setSchedulerJobNext(t *testing.T, sc *Scheduler, id int64, next time.Time) {
	t.Helper()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	job, ok := sc.jobs[id]
	if !ok {
		t.Fatalf("job %d not loaded", id)
	}
	job.next = next
	sc.jobs[id] = job
}

func scheduleNextRunAt(t *testing.T, env *backupTestEnv, id int64) *time.Time {
	t.Helper()
	sch, err := env.svc.scheduleByID(context.Background(), id)
	if err != nil {
		t.Fatalf("scheduleByID: %v", err)
	}
	if sch.NextRunAt == nil {
		return nil
	}
	ts, err := time.Parse(time.RFC3339, *sch.NextRunAt)
	if err != nil {
		t.Fatalf("parse next_run_at %q: %v", *sch.NextRunAt, err)
	}
	return &ts
}

func countScheduleRuns(t *testing.T, env *backupTestEnv, scheduleID int64) int {
	t.Helper()
	var n int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_runs WHERE schedule_id = ?`, scheduleID).Scan(&n); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	return n
}

func installCountingCopy(env *backupTestEnv) {
	env.fake.mu.Lock()
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		if onProgress != nil {
			onProgress(Progress{BytesTransferred: 1, BytesTotal: 1, Speed: 1})
		}
		return 0, ""
	}
	env.fake.mu.Unlock()
}

// 每小时 cron，next=now-3h → 一次 runDue 只补跑 1 次（coalesce），后续 tick 不再触发。
func TestSchedulerRunDueCoalesceHourly(t *testing.T) {
	env, sch := newSchedulerDueTest(t, "0 * * * *")
	installCountingCopy(env)
	base := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	env.now = base
	sc := env.svc.Scheduler()
	setSchedulerJobNext(t, sc, sch.ID, time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC))
	sc.runDue(base)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after coalesce = %d, want 1", n)
	}
	next := scheduleNextRunAt(t, env, sch.ID)
	if next == nil || !next.After(base) {
		t.Fatalf("next_run_at = %v, want > %s", next, base)
	}
	if want := time.Date(2026, 3, 4, 13, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Fatalf("next_run_at = %s, want %s", next, want)
	}
	// 同一 now 再 tick 不重复触发。
	sc.runDue(base)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after second tick = %d, want 1", n)
	}
}

// */5 停机 2h，最后一次错过在 30s 前（grace 以最后一次错过点计）→ 补跑 1 次。
func TestSchedulerRunDueCoalesceUsesLatestForGrace(t *testing.T) {
	env, sch := newSchedulerDueTest(t, "*/5 * * * *")
	installCountingCopy(env)
	base := time.Date(2026, 3, 4, 12, 0, 30, 0, time.UTC)
	env.now = base
	sc := env.svc.Scheduler()
	setSchedulerJobNext(t, sc, sch.ID, base.Add(-2*time.Hour))
	sc.runDue(base)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after */5 coalesce = %d, want 1", n)
	}
	next := scheduleNextRunAt(t, env, sch.ID)
	if next == nil || !next.After(base) || !next.Equal(time.Date(2026, 3, 4, 12, 5, 0, 0, time.UTC)) {
		t.Fatalf("next_run_at = %v, want 2026-03-04T12:05:00Z", next)
	}
}

// 0 4 * * * 停机 5h，最后一次也超过 1h → 不补跑，但 next_run_at 推进到明天 04:00。
func TestSchedulerRunDueMisfireSkipsButAdvancesNext(t *testing.T) {
	env, sch := newSchedulerDueTest(t, "0 4 * * *")
	installCountingCopy(env)
	base := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	env.now = base
	sc := env.svc.Scheduler()
	setSchedulerJobNext(t, sc, sch.ID, time.Date(2026, 3, 4, 4, 0, 0, 0, time.UTC))
	sc.runDue(base)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 0 {
		t.Fatalf("misfired runs = %d, want 0", n)
	}
	next := scheduleNextRunAt(t, env, sch.ID)
	want := time.Date(2026, 3, 5, 4, 0, 0, 0, time.UTC)
	if next == nil || !next.Equal(want) {
		t.Fatalf("next_run_at = %v, want %s", next, want)
	}
}

// 第一次 run 阻塞（max_instances=1），推进 now 越过下一触发点仍只 1 个 run，跳过的点不补跑。
func TestSchedulerRunDueMaxInstancesSkipsWhileInFlight(t *testing.T) {
	env, sch := newSchedulerDueTest(t, "* * * * *")
	base := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	env.now = base
	sc := env.svc.Scheduler()
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	env.fake.mu.Lock()
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		started <- struct{}{}
		<-release
		return 0, ""
	}
	env.fake.mu.Unlock()
	setSchedulerJobNext(t, sc, sch.ID, base)
	sc.runDue(base)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first backup did not start")
	}
	now1 := base.Add(3 * time.Minute)
	env.now = now1
	sc.runDue(now1)
	// 运行中：不是新 goroutine，不应有第二 run。
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs while in-flight = %d, want 1", n)
	}
	next := scheduleNextRunAt(t, env, sch.ID)
	if next == nil || !next.After(now1) {
		t.Fatalf("next_run_at = %v, want strictly > %s", next, now1)
	}
	if want := base.Add(4 * time.Minute); !next.Equal(want) {
		t.Fatalf("next_run_at = %s, want %s", next, want)
	}
	// 运行中再次 tick 仍不新增。
	sc.runDue(now1)
	close(release)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after release = %d, want 1", n)
	}
	select {
	case <-started:
		t.Fatal("unexpected second backup goroutine")
	default:
	}
	// 跳过的 12:01/12:02/12:03 不补跑。
	sc.runDue(now1)
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after skipped points = %d, want 1", n)
	}
}

// run 中调用 Reload，in-flight 保留，再 tick 不重复启动；next_run_at 仍 > now。
func TestSchedulerRunDueInFlightSurvivesReload(t *testing.T) {
	env, sch := newSchedulerDueTest(t, "* * * * *")
	base := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	env.now = base
	sc := env.svc.Scheduler()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	env.fake.mu.Lock()
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		started <- struct{}{}
		<-release
		return 0, ""
	}
	env.fake.mu.Unlock()
	setSchedulerJobNext(t, sc, sch.ID, base)
	sc.runDue(base)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first backup did not start")
	}
	now1 := base.Add(2 * time.Minute)
	env.now = now1
	if err := sc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	sc.mu.Lock()
	inFlight := sc.inFlight[sch.ID]
	sc.mu.Unlock()
	if !inFlight {
		t.Fatal("inFlight cleared by Reload")
	}
	sc.runDue(now1)
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after reload+tick = %d, want 1", n)
	}
	next := scheduleNextRunAt(t, env, sch.ID)
	if next == nil || !next.After(now1) {
		t.Fatalf("next_run_at = %v, want strictly > %s", next, now1)
	}
	close(release)
	env.svc.Wait()
	select {
	case <-started:
		t.Fatal("Reload caused a duplicate backup goroutine")
	default:
	}
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("runs after release = %d, want 1", n)
	}
}

// run-now 不走调度器、不受 max_instances/in-flight 约束。
func TestRunScheduleNowBypassesSchedulerInFlight(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "loc", BackendType: "local", Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "* * * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	installCountingCopy(env)
	sc := env.svc.Scheduler()
	sc.mu.Lock()
	sc.inFlight[sch.ID] = true // 模拟调度器触发仍在运行
	sc.mu.Unlock()
	if _, err := env.svc.RunScheduleNow(ctx, "u1", sch.ID); err != nil {
		t.Fatalf("run-now: %v", err)
	}
	env.svc.Wait()
	if n := countScheduleRuns(t, env, sch.ID); n != 1 {
		t.Fatalf("run-now runs = %d, want 1", n)
	}
	sc.mu.Lock()
	still := sc.inFlight[sch.ID]
	sc.mu.Unlock()
	if !still {
		t.Fatal("run-now cleared/used scheduler inFlight guard")
	}
}
