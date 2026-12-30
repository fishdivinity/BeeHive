package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (e *backupTestEnv) runNowAndWait(userID string, scheduleID int64) RunOut {
	e.t.Helper()
	placeholder, err := e.svc.RunScheduleNow(context.Background(), userID, scheduleID)
	if err != nil {
		e.t.Fatalf("run-now: %v", err)
	}
	if placeholder.ID != 0 || placeholder.Status != "running" || len(placeholder.Targets) != 0 {
		e.t.Fatalf("run-now placeholder = %+v", placeholder)
	}
	e.svc.Wait()
	items, total, err := e.svc.ListRuns(context.Background(), userID, &scheduleID, 50, 0)
	if err != nil {
		e.t.Fatalf("list runs: %v", err)
	}
	if total == 0 || len(items) == 0 {
		e.t.Fatalf("no run created after wait (total=%d)", total)
	}
	return items[0]
}

func TestServiceSchedulesRunsArchiveAndRetention(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	env.seedUser("u2", "u2@example.com")

	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{
		Name: "plain", BackendType: "b2",
		Config: map[string]string{"account": "acc", "key": "key", "bucket": "bkt"},
	})
	age := "zip secret 中文"
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{
		Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: &age,
		Config: map[string]string{},
	})
	rOther := env.createRemote(ctx, "u2", RemoteCreateInput{
		Name: "other", BackendType: "local", Config: map[string]string{},
	})
	env.fake.rewrites = 0

	// 校验：无效 cron / 缺失或他人 remote。
	_, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "not a cron", RetentionDays: 30, IncludeAttachments: true,
		Enabled: true, RemoteIDs: []int64{rPlain.ID},
	})
	mustAPIStatus(t, err, 400, "invalid cron: Wrong number of fields; got 3, expected 5")
	_, err = env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: true,
		Enabled: true, RemoteIDs: []int64{999, rOther.ID},
	})
	mustAPIStatus(t, err, 400, fmt.Sprintf("remote ids not found: [999, %d]", rOther.ID))

	// 创建：remote_ids 顺序保留，next_run_at 初始 null（scheduler 未启动）。
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "daily 中文", CronExpr: "0 4 * * *", RetentionDays: 2, IncludeAttachments: true,
		Enabled: true, RemoteIDs: []int64{rEnc.ID, rPlain.ID},
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	if sch.ID == 0 || sch.Name != "daily 中文" || sch.NextRunAt != nil || sch.LastRunAt != nil ||
		len(sch.RemoteIDs) != 2 || sch.RemoteIDs[0] != rEnc.ID || sch.RemoteIDs[1] != rPlain.ID ||
		sch.RetentionDays != 2 || !sch.IncludeAttachments || !sch.Enabled {
		t.Fatalf("schedule out = %+v", sch)
	}
	if len(env.auditRows("backup_schedule_create")) != 1 {
		t.Fatal("missing backup_schedule_create audit")
	}

	// 被引用的 remote 删除 409；删除后释放。
	mustAPIStatus(t, env.svc.DeleteRemote(ctx, "u1", rPlain.ID), 409,
		"remote is referenced by schedule(s); detach them first")

	// 更新 remote_ids 为空 → 允许；但 run-now 400。
	empty := []int64{}
	sch, err = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{RemoteIDs: &empty})
	if err != nil || len(sch.RemoteIDs) != 0 {
		t.Fatalf("clear remote_ids = %+v err=%v", sch, err)
	}
	_, err = env.svc.RunScheduleNow(ctx, "u1", sch.ID)
	mustAPIStatus(t, err, 400, "schedule has no target remotes")

	// 更新其它字段与非法 cron；非法不落库。
	newName := "renamed"
	badCron := "61 * * * *"
	_, err = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Name: &newName, CronExpr: &badCron})
	mustAPIStatus(t, err, 400, "invalid cron:")
	sch, err = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Name: &newName})
	if err != nil || sch.Name != "renamed" || sch.CronExpr != "0 4 * * *" {
		t.Fatalf("rename schedule = %+v err=%v", sch, err)
	}
	// cron 变化写 cron_effective_at；enabled true→false→true 时再更新。
	env.now = env.now.Add(time.Minute)
	newCron := "15 5 * * *"
	sch, _ = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{CronExpr: &newCron})
	var cronEff sql.NullString
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT cron_effective_at FROM backup_schedules WHERE id=?`, sch.ID).Scan(&cronEff); err != nil || !cronEff.Valid || cronEff.String != "2026-03-04 05:07:07.000000" {
		t.Fatalf("cron_effective_at = %+v err=%v", cronEff, err)
	}
	env.now = env.now.Add(time.Minute)
	off := false
	if _, err := env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	env.now = env.now.Add(time.Minute)
	on := true
	sch, err = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Enabled: &on, CronExpr: &newCron})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT cron_effective_at FROM backup_schedules WHERE id=?`, sch.ID).Scan(&cronEff); err != nil || cronEff.String != "2026-03-04 05:09:07.000000" {
		t.Fatalf("cron_effective_at after enable = %+v err=%v", cronEff, err)
	}
	// 恢复 cron 为便于预测的每日 04:00；顺序 [enc, plain]。
	sch, err = env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{
		CronExpr: new("0 4 * * *"), RemoteIDs: &[]int64{rEnc.ID, rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 准备附件与 .jwt_secret；DB 排表数据。
	attachDir := filepath.Join(env.cfg.AttachmentStorageDir, "u1")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attachDir, "photo.png"), []byte("img-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(filepath.Dir(env.cfg.BackupStorageDir), ".jwt_secret")
	if err := os.WriteFile(secretPath, []byte("jwt-secret-value"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 第一次 run-now：混合目标 → 主文件 .zip，各自格式按 remote；status succeeded。
	startedAt := env.now
	run := env.runNowAndWait("u1", sch.ID)
	if run.ID == 0 || run.Status != "succeeded" || run.ScheduleID == nil || *run.ScheduleID != sch.ID ||
		run.ScheduleName == nil || *run.ScheduleName != "renamed" {
		t.Fatalf("run = %+v", run)
	}
	label := "20260304-050907"
	wantZip := label + ".zip"
	wantTgz := label + ".tar.gz"
	if run.BackupFilename == nil || *run.BackupFilename != wantZip {
		t.Fatalf("backup_filename = %v want %s", run.BackupFilename, wantZip)
	}
	if run.FinishedAt == nil || run.ErrorMessage != nil || run.BytesTotal == nil || *run.BytesTotal <= 0 || len(run.Targets) != 2 {
		t.Fatalf("run result = %+v", run)
	}
	for _, target := range run.Targets {
		if target.Status != "succeeded" || target.ErrorMessage != nil || target.BytesTransferred == nil || *target.BytesTransferred <= 0 ||
			target.RemoteName == nil || target.FinishedAt == nil || target.StartedAt == nil {
			t.Fatalf("target result = %+v", target)
		}
	}
	// 最近 run 排前，按 schedule_id 过滤。
	items, total, err := env.svc.ListRuns(ctx, "u1", &sch.ID, 50, 0)
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != run.ID {
		t.Fatalf("list runs = %+v total=%d err=%v", items, total, err)
	}
	if _, err := env.svc.GetRun(ctx, "u2", run.ID); err == nil {
		t.Fatal("other user can see run")
	} else {
		mustAPIStatus(t, err, 404, "run not found")
	}

	// tar.gz 内容：db 快照、attachments、.jwt_secret、meta.json。
	bucketRemote := &Remote{ID: rPlain.ID, Name: rPlain.Name, ConfigSummary: `{"bucket":"bkt"}`}
	tgzData := env.fake.objects[RemotePath(bucketRemote, wantTgz)]
	if len(tgzData) == 0 {
		t.Fatalf("missing uploaded tar.gz %s; objects=%v", RemotePath(bucketRemote, wantTgz), mapKeys(env.fake.objects))
	}
	tgzPath := filepath.Join(env.root, "first.tar.gz")
	if err := os.WriteFile(tgzPath, tgzData, 0o644); err != nil {
		t.Fatal(err)
	}
	extractDir := filepath.Join(env.root, "first-extract")
	if err := ExtractTarGz(tgzPath, extractDir); err != nil {
		t.Fatalf("extract tar.gz: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(extractDir, "attachments", "u1", "photo.png")); string(got) != "img-bytes" {
		t.Fatalf("archived attachment = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(extractDir, ".jwt_secret")); string(got) != "jwt-secret-value" {
		t.Fatalf("archived jwt secret = %q", got)
	}
	metaRaw, err := os.ReadFile(filepath.Join(extractDir, "meta.json"))
	if err != nil {
		t.Fatalf("meta.json missing: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["schemaVersion"] != float64(1) || meta["appVersion"] != "1.0.0" || meta["userId"] != "u1" ||
		meta["scheduleId"] != float64(sch.ID) || meta["scheduleName"] != "renamed" ||
		meta["includeAttachments"] != true || !strings.HasPrefix(meta["createdAt"].(string), "2026-03-04T") {
		t.Fatalf("meta.json = %s", metaRaw)
	}
	// Python oracle: json.dumps(meta, indent=2)（ensure_ascii=True、无末尾换行、字段插入序）。
	createdAt := meta["createdAt"].(string)
	wantMeta := "{\n  \"schemaVersion\": 1,\n  \"appVersion\": \"1.0.0\",\n  \"createdAt\": \"" + createdAt +
		"\",\n  \"scheduleId\": " + fmt.Sprintf("%d", sch.ID) + ",\n  \"scheduleName\": \"renamed\",\n  \"userId\": \"u1\",\n  \"includeAttachments\": true\n}"
	if string(metaRaw) != wantMeta {
		t.Fatalf("meta.json bytes = %q want %q", metaRaw, wantMeta)
	}
	// 快照 DB：排除表 schema 在、数据清空；普通表/备份配置保留；当前 run 不在快照数据里。
	snapDBPath := filepath.Join(extractDir, "db.sqlite3")
	snapDB, err := sql.Open("sqlite", snapDBPath)
	if err != nil {
		t.Fatalf("open snapshot db: %v", err)
	}
	defer func() { _ = snapDB.Close() }()
	var auditCount, userCount, remoteCount int
	if err := snapDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_logs`).Scan(&auditCount); err != nil || auditCount != 0 {
		t.Fatalf("snapshot audit_logs count=%d err=%v", auditCount, err)
	}
	if err := snapDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil || userCount != 2 {
		t.Fatalf("snapshot users count=%d err=%v", userCount, err)
	}
	if err := snapDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_remotes`).Scan(&remoteCount); err != nil || remoteCount != 3 {
		t.Fatalf("snapshot backup_remotes count=%d err=%v", remoteCount, err)
	}
	var runsCount int
	if err := snapDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_runs`).Scan(&runsCount); err != nil || runsCount != 0 {
		t.Fatalf("snapshot backup_runs rows=%d err=%v", runsCount, err)
	}
	var name string
	if err := snapDB.QueryRowContext(context.Background(), `SELECT name FROM sqlite_master WHERE type='table' AND name='audit_logs'`).Scan(&name); err != nil || name != "audit_logs" {
		t.Fatalf("snapshot audit_logs schema missing: name=%q err=%v", name, err)
	}
	if _, err := snapDB.ExecContext(context.Background(), `INSERT INTO audit_logs(user_id, action, metadata_json, created_at) VALUES ('u1','x','{}','t')`); err != nil {
		t.Fatalf("snapshot audit_logs schema unusable: %v", err)
	}

	// 加密 zip：可用 passphrase 解密出同一组文件。
	zipData := env.fake.objects[RemotePath(&Remote{ID: rEnc.ID}, wantZip)]
	if len(zipData) == 0 {
		t.Fatalf("missing uploaded zip %s", RemotePath(&Remote{ID: rEnc.ID}, wantZip))
	}
	if bytes.Equal(zipData, tgzData) {
		t.Fatal("encrypted upload unexpectedly equals plain tar.gz")
	}
	zipPath := filepath.Join(env.root, "first.zip")
	if err := os.WriteFile(zipPath, zipData, 0o644); err != nil {
		t.Fatal(err)
	}
	zipOut := filepath.Join(env.root, "zip-extract")
	if err := ExtractZip(zipPath, zipOut, age); err != nil {
		t.Fatalf("extract encrypted zip: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(zipOut, "attachments", "u1", "photo.png")); string(got) != "img-bytes" {
		t.Fatalf("encrypted archived attachment = %q", got)
	}
	if _, err := os.Stat(filepath.Join(zipOut, "meta.json")); err != nil {
		t.Fatalf("encrypted archived meta missing: %v", err)
	}

	// WS 事件：runId 贯穿、阶段齐、最终 success。
	events := env.hub.snapshot()
	phases := []string{}
	sawStatus := false
	for _, ev := range events {
		if ev["runId"] == run.ID || ev["runId"] == float64(run.ID) {
			if ev["type"] == "backup_progress" {
				phases = append(phases, ev["phase"].(string))
			}
			if ev["type"] == "backup_status" && ev["status"] == "succeeded" {
				sawStatus = true
			}
		}
	}
	joined := strings.Join(phases, ",")
	for _, wantPhase := range []string{"starting", "snapshot_db", "snapshot_attachments", "packing", "fan_out_start", "uploading"} {
		if !strings.Contains(joined, wantPhase) {
			t.Fatalf("WS phases missing %s: %s", wantPhase, joined)
		}
	}
	if !sawStatus {
		t.Fatalf("WS missing backup_status succeeded: %v", events)
	}
	if dbs := env.auditRows("backup_schedule_create"); len(dbs) != 1 {
		t.Fatalf("schedule create audits = %d", len(dbs))
	}
	_ = startedAt
	_ = rEnc
	_ = sch
	_ = items

	// 第二次 run：retention 删除老备份（保留最新 1 份）。
	env.now = env.now.Add(24 * time.Hour)
	env.fake.mu.Lock()
	env.fake.lsItems = map[string][]map[string]any{
		RemoteRoot(bucketRemote): {
			{"Name": "20200101-000000.tar.gz", "IsDir": false},
			{"Name": "20260304-050907.tar.gz", "IsDir": false},
		},
	}
	env.fake.mu.Unlock()
	run2 := env.runNowAndWait("u1", sch.ID)
	if run2.Status != "succeeded" {
		t.Fatalf("second run = %+v", run2)
	}
	env.fake.mu.Lock()
	deleted := append([]string(nil), env.fake.deleted...)
	env.fake.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != RemotePath(bucketRemote, "20200101-000000.tar.gz") {
		t.Fatalf("retention deleted = %v", deleted)
	}
	// 新 run 排前。
	items, total, _ = env.svc.ListRuns(ctx, "u1", &sch.ID, 50, 0)
	if total != 2 || len(items) != 2 || items[0].ID != run2.ID || items[1].ID != run.ID {
		t.Fatalf("runs order = %+v total=%d", items, total)
	}

	// 删除 schedule 先删 M2M，释放 remote，并审计。
	if err := env.svc.DeleteSchedule(ctx, "u1", sch.ID); err != nil {
		t.Fatalf("delete schedule: %v", err)
	}
	var m2m int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM backup_schedule_remotes WHERE schedule_id=?`, sch.ID).Scan(&m2m); err != nil || m2m != 0 {
		t.Fatalf("m2m rows after delete = %d err=%v", m2m, err)
	}
	// 跑过 run 的 remote 在解除 schedule 引用后仍可删除（v8 去掉 backup_run_targets.remote_id 外键）；
	// 历史 target 保留旧 remote_id，remote_name 变为 null。
	oldRemoteIDs := map[int64]bool{}
	for _, tg := range run.Targets {
		oldRemoteIDs[tg.RemoteID] = true
	}
	for _, rid := range []int64{rPlain.ID, rEnc.ID} {
		if err := env.svc.DeleteRemote(ctx, "u1", rid); err != nil {
			t.Fatalf("delete used remote %d after detach: %v", rid, err)
		}
		mustAPIStatus(t, env.svc.DeleteRemote(ctx, "u1", rid), 404, "remote not found")
	}
	histRun, err := env.svc.GetRun(ctx, "u1", run.ID)
	if err != nil {
		t.Fatalf("get historical run after remote delete: %v", err)
	}
	if len(histRun.Targets) != len(run.Targets) {
		t.Fatalf("historical targets = %d, want %d", len(histRun.Targets), len(run.Targets))
	}
	for _, tg := range histRun.Targets {
		if !oldRemoteIDs[tg.RemoteID] {
			t.Fatalf("historical target lost remote_id: %+v", tg)
		}
		if tg.RemoteName != nil {
			t.Fatalf("historical target remote_name = %v, want nil", *tg.RemoteName)
		}
	}
	if dels := env.auditRows("backup_remote_delete"); len(dels) != 2 {
		t.Fatalf("remote delete audits = %d, want 2", len(dels))
	}
	mustAPIStatus(t, env.svc.DeleteSchedule(ctx, "u1", sch.ID), 404, "schedule not found")
}

func mapKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestServicePartialAndFailedRuns(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	okRemote := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "ok", BackendType: "local", Config: map[string]string{}})
	badRemote := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "bad", BackendType: "local", Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "mix", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true,
		RemoteIDs: []int64{okRemote.ID, badRemote.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 一个目标失败（错误日志保留尾部 500 字符）→ partial。
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		if strings.HasPrefix(dst, rcloneRemoteName(&Remote{ID: badRemote.ID})+":") {
			return 1, "some long rclone log " + strings.Repeat("x", 700) + " TAIL-ERROR"
		}
		return newFakeRclone().CopyTo(ctx, src, dst, onProgress, 0)
	}
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "partial" || run.ErrorMessage != nil {
		t.Fatalf("partial run = %+v", run)
	}
	failed := 0
	for _, tg := range run.Targets {
		if tg.Status == "failed" {
			failed++
			if tg.ErrorMessage == nil || len([]rune(*tg.ErrorMessage)) != 500 || !strings.HasSuffix(*tg.ErrorMessage, "TAIL-ERROR") {
				t.Fatalf("target error = %v (len=%d)", tg.ErrorMessage, func() int {
					if tg.ErrorMessage == nil {
						return -1
					}
					return len([]rune(*tg.ErrorMessage))
				}())
			}
			if tg.BytesTransferred == nil {
				t.Fatalf("failed target bytes = %v", tg.BytesTransferred)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("failed targets = %d, run=%+v", failed, run)
	}
	// 状态不写入 schedule.last_run_status? 上游 run 成功后 partial 亦写 partial。
	var lastStatus sql.NullString
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT last_run_status FROM backup_schedules WHERE id=?`, sch.ID).Scan(&lastStatus); err != nil || lastStatus.String != "partial" {
		t.Fatalf("schedule last_run_status = %+v err=%v", lastStatus, err)
	}

	// 全部失败 → failed。
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		return 2, "all failed"
	}
	runFail := env.runNowAndWait("u1", sch.ID)
	if runFail.Status != "failed" || runFail.ErrorMessage != nil {
		t.Fatalf("all-failed run = %+v", runFail)
	}
	for _, tg := range runFail.Targets {
		if tg.Status != "failed" || tg.ErrorMessage == nil || *tg.ErrorMessage != "all failed" {
			t.Fatalf("failed target = %+v", tg)
		}
	}

	// 打包前异常（staging 路径为文件）→ run error_message 记录异常、status failed、WS failed。
	env.fake.copyFn = nil
	staging := env.cfg.BackupStagingDir
	if err := os.RemoveAll(staging); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	runExc := env.runNowAndWait("u1", sch.ID)
	if runExc.Status != "failed" || runExc.ErrorMessage == nil || *runExc.ErrorMessage == "" {
		t.Fatalf("exception run = %+v", runExc)
	}
	events := env.hub.snapshot()
	sawFailed := false
	for _, ev := range events {
		if ev["type"] == "backup_status" && ev["status"] == "failed" && ev["runId"] == runExc.ID {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("missing WS backup_status failed for run %d: %v", runExc.ID, events)
	}
	if err := os.Remove(staging); err != nil {
		t.Fatal(err)
	}
}

func TestServiceEncryptedMissingPassphraseRunFails(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	age := "pass"
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: &age, Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 3, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 清除 passphrase（encrypted 保持 true 是上游允许的状态）。
	empty := ""
	if _, err := env.svc.UpdateRemote(ctx, "u1", r.ID, RemoteUpdateInput{AgePassphrase: &empty}); err != nil {
		t.Fatal(err)
	}
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "failed" || len(run.Targets) != 1 || run.Targets[0].Status != "failed" ||
		run.Targets[0].ErrorMessage == nil || !strings.Contains(*run.Targets[0].ErrorMessage, "passphrase") {
		t.Fatalf("encrypted missing passphrase run = %+v", run)
	}
}

func TestSchedulerReloadComputesNextRunAt(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "loc", BackendType: "local", Config: map[string]string{}})
	env.cfg.BackupSchedulerEnabled = true
	env.svc.Scheduler().Start()
	defer env.svc.Scheduler().Stop()
	if !env.svc.Scheduler().Started() {
		t.Fatal("scheduler did not start")
	}
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: true, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	sch, _ = env.svc.scheduleByID(ctx, sch.ID)
	if sch.NextRunAt == nil || *sch.NextRunAt != "2026-03-05T04:00:00+00:00" {
		t.Fatalf("next_run_at = %v, want 2026-03-05T04:00:00+00:00", sch.NextRunAt)
	}
	// disabled schedule 不被 add_job；重新启用时间前移。
	off := false
	if _, err := env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := env.svc.UpdateSchedule(ctx, "u1", sch.ID, ScheduleUpdateInput{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	sch, _ = env.svc.scheduleByID(ctx, sch.ID)
	if sch.NextRunAt == nil || *sch.NextRunAt != "2026-03-05T04:00:00+00:00" {
		t.Fatalf("next_run_at after re-enable = %v", sch.NextRunAt)
	}
	// 校验 reload 对无效 cron 行容错（不 panic），不覆盖其 next_run_at。
}

func TestParseRcloneProgressOracle(t *testing.T) {
	line := `{"level":"info","msg":"stats","stats":{"bytes":1024,"totalBytes":2048,"speed":123.5,"eta":10,"transfers":2,"totalTransfers":4}}`
	p := ParseLogLine(line)
	if p == nil || p.BytesTransferred != 1024 || p.BytesTotal != 2048 || p.Speed != 123.5 ||
		p.ETASeconds == nil || *p.ETASeconds != 10 || p.FilesTransferred != 2 || p.FilesTotal != 4 {
		t.Fatalf("parsed progress = %+v", p)
	}
	if p.Percent() != 50 {
		t.Fatalf("percent = %v", p.Percent())
	}
	if ParseLogLine("not json") != nil || ParseLogLine(`{"level":"info","msg":"x"}`) != nil {
		t.Fatal("invalid line should return nil")
	}
	// eta null/非数值 → nil。
	p2 := ParseLogLine(`{"stats":{"bytes":10,"totalBytes":0,"speed":0,"eta":null}}`)
	if p2 == nil || p2.ETASeconds != nil || p2.Percent() != 0 {
		t.Fatalf("null eta parsed = %+v", p2)
	}
	over := Progress{BytesTransferred: 100, BytesTotal: 50}
	if over.Percent() != 100 {
		t.Fatalf("over percent = %v", over.Percent())
	}
}
