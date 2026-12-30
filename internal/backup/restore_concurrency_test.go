package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

func prepareRestoreRun(t *testing.T) (*backupTestEnv, RunOut) {
	t.Helper()
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "succeeded" {
		t.Fatalf("run = %+v", run)
	}
	return env, run
}

// installGatedDownload 让恢复下载阻塞在 release，并产生 100 次高频进度回调（每次 sleep tick）。
func installGatedDownload(env *backupTestEnv, tick time.Duration) (started chan struct{}, release chan struct{}, calls *int32) {
	started = make(chan struct{}, 8)
	release = make(chan struct{})
	var n int32
	calls = &n
	env.fake.mu.Lock()
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		atomic.AddInt32(&n, 1)
		env.fake.mu.Lock()
		data, ok := env.fake.objects[src]
		env.fake.mu.Unlock()
		if !ok {
			return 1, "object not found: " + src
		}
		started <- struct{}{}
		<-release
		if onProgress != nil {
			for i := 1; i <= 100; i++ {
				onProgress(Progress{BytesTransferred: int64(len(data)) * int64(i) / 100, BytesTotal: int64(len(data)), Speed: 1})
				time.Sleep(tick)
			}
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return 1, err.Error()
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return 1, err.Error()
		}
		return 0, "ok"
	}
	env.fake.mu.Unlock()
	return started, release, calls
}

// 并发 2 个 PrepareRestore 同一 run → 恰好 1 个 202（nil error）、1 个 409，只有一个 goroutine。
func TestRestoreConcurrentPrepareOnlyOneWins(t *testing.T) {
	env, run := prepareRestoreRun(t)
	ctx := context.Background()
	started, release, calls := installGatedDownload(env, time.Millisecond)
	type prepareResult struct {
		st  *RestoreStatus
		err error
	}
	results := make(chan prepareResult, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			st, err := env.svc.PrepareRestore(ctx, "u1", run.ID)
			results <- prepareResult{st, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var okCount, conflictCount int
	for res := range results {
		if res.err == nil {
			okCount++
			if res.st == nil || res.st.Phase != "downloading" || res.st.RunID != run.ID {
				t.Fatalf("winner initial status = %+v", res.st)
			}
			continue
		}
		var api *httpx.APIError
		if errors.As(res.err, &api) && api.Status == 409 && api.Message == "restore for this run is already in progress" {
			conflictCount++
			continue
		}
		t.Fatalf("unexpected prepare error: %v", res.err)
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("prepare results: ok=%d conflict=%d, want 1/1", okCount, conflictCount)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore download goroutine did not start")
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("download calls = %d, want 1", got)
	}
	close(release)
	env.svc.Wait()
	st, err := env.svc.GetRestore(ctx, run.ID)
	if err != nil || st.Phase != "done" {
		t.Fatalf("final restore status = %+v err=%v", st, err)
	}
	assertNoRestoreTempFiles(t, env.svc.restoreDir(run.ID))
}

// 进度高频写 status 期间并发 GET/List 从不 404/空项/坏 JSON；运行中并发 DELETE 始终 409 且目录未删。
func TestRestoreConcurrentGetDeleteDuringProgress(t *testing.T) {
	env, run := prepareRestoreRun(t)
	ctx := context.Background()
	started, release, _ := installGatedDownload(env, 2*time.Millisecond)
	if _, err := env.svc.PrepareRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore download did not start")
	}
	// 运行中并发 DELETE 始终 409，目录/status 未被删。
	delErrs := make(chan error, 5)
	var dwg sync.WaitGroup
	for range 5 {
		dwg.Go(func() {
			delErrs <- env.svc.DeleteRestore(ctx, "u1", run.ID)
		})
	}
	dwg.Wait()
	close(delErrs)
	for err := range delErrs {
		var api *httpx.APIError
		if !errors.As(err, &api) || api.Status != 409 || api.Message != "cannot delete a restore that is still running" {
			t.Fatalf("delete during running err = %v", err)
		}
	}
	if _, err := os.Stat(env.svc.statusPath(run.ID)); err != nil {
		t.Fatalf("running restore status deleted: %v", err)
	}
	// 并发高频 GET/List。
	stop := make(chan struct{})
	readErrs := make(chan error, 8)
	var reads atomic.Int64
	var rwg sync.WaitGroup
	for range 4 {
		rwg.Go(func() {
			var local int64
			for {
				select {
				case <-stop:
					reads.Add(local)
					return
				default:
				}
				st, err := env.svc.GetRestore(ctx, run.ID)
				if err != nil || st == nil || st.RunID != run.ID || st.Phase == "" {
					if err != nil {
						readErrs <- fmt.Errorf("GetRestore during progress: st=%+v err=%w", st, err)
					} else {
						readErrs <- fmt.Errorf("GetRestore during progress: st=%+v err=<nil>", st)
					}
					return
				}
				items, err := env.svc.ListRestores(ctx)
				if err != nil || len(items) == 0 {
					if err != nil {
						readErrs <- fmt.Errorf("ListRestores during progress: items=%d err=%w", len(items), err)
					} else {
						readErrs <- fmt.Errorf("ListRestores during progress: items=%d err=<nil>", len(items))
					}
					return
				}
				local++
				time.Sleep(time.Millisecond)
			}
		})
	}
	close(release)
	env.svc.Wait()
	time.Sleep(15 * time.Millisecond)
	close(stop)
	rwg.Wait()
	close(readErrs)
	for err := range readErrs {
		t.Fatal(err)
	}
	if got := reads.Load(); got < 100 {
		t.Fatalf("concurrent reads = %d, want >= 100", got)
	}
	st, err := env.svc.GetRestore(ctx, run.ID)
	if err != nil || st.Phase != "done" {
		t.Fatalf("final restore status = %+v err=%v", st, err)
	}
	// 完成后 DELETE 204。
	if err := env.svc.DeleteRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("delete after done: %v", err)
	}
	if _, err := os.Stat(env.svc.restoreDir(run.ID)); !os.IsNotExist(err) {
		t.Fatalf("restore dir still exists after delete: %v", err)
	}
}

// 审计失败 → 500 且无目录创建/改动、无 goroutine 启动、inFlight 复位。
func TestRestorePrepareAuditFailureHasNoSideEffects(t *testing.T) {
	env, run := prepareRestoreRun(t)
	ctx := context.Background()
	if _, err := os.Stat(env.svc.restoreRoot()); !os.IsNotExist(err) {
		t.Fatalf("restore root unexpectedly exists before prepare: %v", err)
	}
	env.fake.mu.Lock()
	copiesBefore := len(env.fake.copies)
	env.fake.mu.Unlock()
	if _, err := env.st.DB().ExecContext(context.Background(), `DROP TABLE audit_logs`); err != nil {
		t.Fatal(err)
	}
	_, err := env.svc.PrepareRestore(ctx, "u1", run.ID)
	mustAPIStatus(t, err, 500, "Internal server error")
	if _, statErr := os.Stat(env.svc.restoreRoot()); !os.IsNotExist(statErr) {
		t.Fatalf("audit failure created restore root: %v", statErr)
	}
	env.svc.restoreMu.Lock()
	inFlight := len(env.svc.restoreInFlight)
	env.svc.restoreMu.Unlock()
	if inFlight != 0 {
		t.Fatalf("inFlight after audit failure = %d, want 0", inFlight)
	}
	env.fake.mu.Lock()
	copiesAfter := len(env.fake.copies)
	env.fake.mu.Unlock()
	if copiesAfter != copiesBefore {
		t.Fatalf("audit failure started download goroutine: copies %d -> %d", copiesBefore, copiesAfter)
	}
	// 恢复审计表后同一 run 可再次 PrepareRestore（inFlight 已复位）。
	if _, err := env.st.DB().ExecContext(context.Background(), `CREATE TABLE audit_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT,
		ledger_id TEXT,
		action TEXT NOT NULL,
		metadata_json TEXT NOT NULL,
		created_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.PrepareRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("prepare after audit table restored: %v", err)
	}
	env.svc.Wait()
	st, err := env.svc.GetRestore(ctx, run.ID)
	if err != nil || st.Phase != "done" {
		t.Fatalf("restore after retry = %+v err=%v", st, err)
	}
	assertNoRestoreTempFiles(t, env.svc.restoreDir(run.ID))
}

func assertNoRestoreTempFiles(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := filepath.Base(path)
		if strings.HasPrefix(name, ".status-") || strings.HasPrefix(name, ".extract-") {
			t.Errorf("leftover temp file: %s", path)
		}
		return nil
	})
}
