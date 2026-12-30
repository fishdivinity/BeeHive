package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServicePrepareRestorePlainAndLifecycle(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	env.seedUser("u2", "u2@example.com")
	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: new("zip-secret"), Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: true, Enabled: true,
		RemoteIDs: []int64{rPlain.ID, rEnc.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "succeeded" {
		t.Fatalf("backup run = %+v", run)
	}

	// 准备 restore：立即返回 downloading 视图（bytes_downloaded=0，source 尚未选定）。
	initial, err := env.svc.PrepareRestore(ctx, "u1", run.ID)
	if err != nil {
		t.Fatalf("prepare restore: %v", err)
	}
	if initial.RunID != run.ID || initial.Phase != "downloading" || initial.FinishedAt != nil ||
		initial.BytesTotal == nil || *initial.BytesTotal != *run.BytesTotal ||
		initial.BytesDownloaded == nil || *initial.BytesDownloaded != 0 ||
		initial.BackupFilename == nil || *initial.BackupFilename != *run.BackupFilename ||
		initial.SourceRemoteID != nil || initial.SourceRemoteName != nil || initial.ErrorMessage != nil {
		t.Fatalf("initial restore = %+v", initial)
	}
	env.svc.Wait()
	st, err := env.svc.GetRestore(ctx, run.ID)
	if err != nil {
		t.Fatalf("get restore: %v", err)
	}
	if st.Phase != "done" || st.FinishedAt == nil || st.ErrorMessage != nil || st.ExtractedPath == nil ||
		st.SourceRemoteID == nil || *st.SourceRemoteID != rPlain.ID || st.SourceRemoteName == nil || *st.SourceRemoteName != "plain" ||
		st.BackupFilename == nil || !strings.HasSuffix(*st.BackupFilename, ".tar.gz") {
		t.Fatalf("restore status = %+v", st)
	}
	extracted := *st.ExtractedPath
	if _, err := os.Stat(filepath.Join(extracted, "db.sqlite3")); err != nil {
		t.Fatalf("extracted db missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extracted, "meta.json")); err != nil {
		t.Fatalf("extracted meta missing: %v", err)
	}
	if st.BytesDownloaded == nil || *st.BytesDownloaded <= 0 || st.BytesTotal == nil || *st.BytesTotal <= 0 {
		t.Fatalf("restore byte counts = %+v", st)
	}
	// WS restore_progress 阶段。
	phases := []string{}
	for _, ev := range env.hub.snapshot() {
		if ev["runId"] == run.ID && ev["type"] == "restore_progress" {
			phases = append(phases, ev["phase"].(string))
		}
	}
	joined := strings.Join(phases, ",")
	for _, want := range []string{"downloading", "extracting", "done"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("restore WS phases = %v missing %s", phases, want)
		}
	}
	// 审计。
	audits := env.auditRows("backup_restore_prepare")
	if len(audits) < 1 || audits[len(audits)-1]["metadata"].(map[string]any)["runId"] != float64(run.ID) {
		t.Fatalf("restore prepare audits = %#v", audits)
	}
	// 进行中时删除 restore → 409；再次 prepare → 409（对已完成 run 强制置 running 状态做确定性断言）。
	runningStatus := &RestoreStatus{RunID: run.ID, Phase: "extracting", StartedAt: env.svc.formatTime(env.now)}
	env.svc.writeRestoreStatus(run.ID, runningStatus)
	mustAPIStatus(t, env.svc.DeleteRestore(ctx, "u1", run.ID), 409, "cannot delete a restore that is still running")
	_, err = env.svc.PrepareRestore(ctx, "u1", run.ID)
	mustAPIStatus(t, err, 409, "restore for this run is already in progress")
	// 恢复为 done 状态，后面的列表/删除断言按完成态进行。
	env.svc.writeRestoreStatus(run.ID, st)

	// 列出恢复记录。
	items, err := env.svc.ListRestores(ctx)
	if err != nil || len(items) != 1 || items[0].RunID != run.ID || items[0].Phase != "done" {
		t.Fatalf("list restores = %+v err=%v", items, err)
	}

	// 删除完成态 restore：删目录 + 审计；随后 404。
	if err := env.svc.DeleteRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("delete restore: %v", err)
	}
	if _, err := os.Stat(env.svc.restoreDir(run.ID)); !os.IsNotExist(err) {
		t.Fatalf("restore dir still exists: %v", err)
	}
	_, err = env.svc.GetRestore(ctx, run.ID)
	mustAPIStatus(t, err, 404, "restore not found")
	cleanups := env.auditRows("backup_restore_cleanup")
	if len(cleanups) != 1 {
		t.Fatalf("cleanup audits = %d", len(cleanups))
	}
	// 删除不存在的 restore 也成功（仅审计，对齐上游）。
	if err := env.svc.DeleteRestore(ctx, "u2", 99999); err != nil {
		t.Fatalf("delete nonexistent restore: %v", err)
	}
	if len(env.auditRows("backup_restore_cleanup")) != 2 {
		t.Fatal("cleanup audit missing for nonexistent restore")
	}
}

func TestServiceRestoreEncryptedAndFailures(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	env.seedUser("u2", "u2@example.com")
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: new("zp@ss 中文"), Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "enc-s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: true, Enabled: true,
		RemoteIDs: []int64{rEnc.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "succeeded" {
		t.Fatalf("encrypted run = %+v", run)
	}
	if _, err := env.svc.PrepareRestore(ctx, "u2", run.ID); err == nil {
		t.Fatal("other user prepared restore")
	} else {
		mustAPIStatus(t, err, 404, "run not found")
	}
	if _, err := env.svc.PrepareRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("prepare encrypted restore: %v", err)
	}
	env.svc.Wait()
	st, err := env.svc.GetRestore(ctx, run.ID)
	if err != nil || st.Phase != "done" || st.SourceRemoteID == nil || *st.SourceRemoteID != rEnc.ID {
		t.Fatalf("encrypted restore status = %+v err=%v", st, err)
	}
	if st.ExtractedPath == nil {
		t.Fatal("encrypted restore extracted_path nil")
	}
	if _, err := os.Stat(filepath.Join(*st.ExtractedPath, "meta.json")); err != nil {
		t.Fatalf("encrypted extracted meta missing: %v", err)
	}

	// 不存在的 run → 404。
	_, err = env.svc.PrepareRestore(ctx, "u1", 99999)
	mustAPIStatus(t, err, 404, "run not found")

	// 写入 failed run → 400 run status is failed, not eligible for restore。
	failedAt := storeFormatTime(env.now)
	res, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_runs(user_id, started_at, status, backup_filename) VALUES (?, ?, 'failed', 'x.tar.gz')`, "u1", failedAt)
	if err != nil {
		t.Fatal(err)
	}
	failedRunID, _ := res.LastInsertId()
	_, err = env.svc.PrepareRestore(ctx, "u1", failedRunID)
	mustAPIStatus(t, err, 400, "run status is failed, not eligible for restore")

	// 无 succeeded target → 后台 failed 状态与错误。
	res, err = env.st.DB().ExecContext(context.Background(), `INSERT INTO backup_runs(user_id, started_at, status, backup_filename) VALUES (?, ?, 'succeeded', 'x.tar.gz')`, "u1", failedAt)
	if err != nil {
		t.Fatal(err)
	}
	noTargetRunID, _ := res.LastInsertId()
	if _, err := env.svc.PrepareRestore(ctx, "u1", noTargetRunID); err != nil {
		t.Fatalf("prepare no-target run: %v", err)
	}
	env.svc.Wait()
	st, err = env.svc.GetRestore(ctx, noTargetRunID)
	if err != nil || st.Phase != "failed" || st.ErrorMessage == nil || *st.ErrorMessage != "no succeeded target found for this run" || st.FinishedAt == nil {
		t.Fatalf("no-target restore status = %+v err=%v", st, err)
	}

	// 清空 passphrase 后 encrypted restore 失败（保留可诊断错误；最长 500 字符）。
	empty := ""
	if _, err := env.svc.UpdateRemote(ctx, "u1", rEnc.ID, RemoteUpdateInput{AgePassphrase: &empty}); err != nil {
		t.Fatal(err)
	}
	env.svc.cleanupRestoreDir(run.ID)
	if _, err := env.svc.PrepareRestore(ctx, "u1", run.ID); err != nil {
		t.Fatalf("prepare encrypted no-pass restore: %v", err)
	}
	env.svc.Wait()
	st, _ = env.svc.GetRestore(ctx, run.ID)
	if st == nil || st.Phase != "failed" || st.ErrorMessage == nil || !strings.Contains(*st.ErrorMessage, "passphrase not stored") {
		t.Fatalf("encrypted no-pass status = %+v", st)
	}

	// 损坏存档：明文 tar.gz 被替换成垃圾 → failed 状态与 WS failed 200 截断。
	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	sch2, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "p", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true,
		RemoteIDs: []int64{rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	run2 := env.runNowAndWait("u1", sch2.ID)
	// 找到上传的 tar.gz object key 并破坏其内容。
	env.fake.mu.Lock()
	badKey := ""
	for k := range env.fake.objects {
		if strings.HasPrefix(k, rcloneRemoteName(&Remote{ID: rPlain.ID})+":") && strings.HasSuffix(k, ".tar.gz") {
			badKey = k
		}
	}
	if badKey == "" {
		env.fake.mu.Unlock()
		t.Fatalf("plain tar object not found: %v", mapKeys(env.fake.objects))
	}
	env.fake.objects[badKey] = []byte("this is not a gzip tarball")
	env.fake.mu.Unlock()
	if _, err := env.svc.PrepareRestore(ctx, "u1", run2.ID); err != nil {
		t.Fatalf("prepare corrupt restore: %v", err)
	}
	env.svc.Wait()
	st, _ = env.svc.GetRestore(ctx, run2.ID)
	if st == nil || st.Phase != "failed" || st.ErrorMessage == nil || st.FinishedAt == nil || st.ExtractedPath != nil {
		t.Fatalf("corrupt restore status = %+v", st)
	}
	sawWSFailed := false
	for _, ev := range env.hub.snapshot() {
		if ev["type"] == "restore_progress" && ev["phase"] == "failed" && ev["runId"] == run2.ID {
			if msg, _ := ev["errorMessage"].(string); msg != "" && len([]rune(msg)) <= 200 {
				sawWSFailed = true
			}
		}
	}
	if !sawWSFailed {
		t.Fatalf("missing WS restore_progress failed: %v", env.hub.snapshot())
	}
}

func TestRestoreStatusDirectoryListingRules(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	root := env.svc.restoreRoot()
	for _, d := range []string{"5", "6", "7", "abc", "files"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeRaw := func(rel, content string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRaw("5/status.json", `{"run_id":5,"phase":"done","started_at":"2026-01-02T00:00:00+00:00"}`)
	writeRaw("6/status.json", `{"run_id":6,"phase":"failed","started_at":"2026-01-03T00:00:00+00:00","error_message":"x"}`)
	writeRaw("7/status.json", `not json`)
	writeRaw("abc/status.json", `{"run_id":1,"phase":"done","started_at":"2026-01-01T00:00:00+00:00"}`)
	writeRaw("loose.txt", `x`)
	items, err := env.svc.ListRestores(ctx)
	if err != nil {
		t.Fatalf("list restores: %v", err)
	}
	if len(items) != 2 || items[0].RunID != 6 || items[1].RunID != 5 {
		t.Fatalf("restores order/filter = %+v", items)
	}
	if _, err := env.svc.GetRestore(ctx, 7); err == nil {
		t.Fatal("invalid status json should 404")
	} else {
		mustAPIStatus(t, err, 404, "restore not found")
	}
	// 空/不存在的根目录返回空数组。
	env.cfg.RestoreDir = filepath.Join(env.root, "does-not-exist")
	items, err = env.svc.ListRestores(ctx)
	if err != nil || items == nil || len(items) != 0 {
		t.Fatalf("missing root list = %#v err=%v", items, err)
	}
	_ = time.Second
}

func TestRestoreUsesRunFilenameAfterRemoteEncryptionToggle(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")

	// 明文备份完成后把 remote 改成加密：旧 run 仍应按当时的 .tar.gz 恢复。
	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	schPlain, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "plain", CronExpr: "0 4 * * *", RetentionDays: 30, Enabled: true, RemoteIDs: []int64{rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	plainRun := env.runNowAndWait("u1", schPlain.ID)
	pass := "new-passphrase"
	encrypted := true
	if _, err := env.svc.UpdateRemote(ctx, "u1", rPlain.ID, RemoteUpdateInput{Encrypted: &encrypted, AgePassphrase: &pass}); err != nil {
		t.Fatalf("turn remote encrypted: %v", err)
	}
	if _, err := env.svc.PrepareRestore(ctx, "u1", plainRun.ID); err != nil {
		t.Fatalf("prepare plain restore after toggle: %v", err)
	}
	env.svc.Wait()
	st, err := env.svc.GetRestore(ctx, plainRun.ID)
	if err != nil || st.Phase != "done" || st.BackupFilename == nil || !strings.HasSuffix(*st.BackupFilename, ".tar.gz") {
		t.Fatalf("plain restore after encrypted toggle = %+v err=%v", st, err)
	}

	// 加密备份完成后关闭 remote 加密开关：旧 run 仍应按 .zip 下载并解密。
	oldPass := "old-passphrase"
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{
		Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: &oldPass, Config: map[string]string{},
	})
	schEnc, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "enc", CronExpr: "0 4 * * *", RetentionDays: 30, Enabled: true, RemoteIDs: []int64{rEnc.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	encRun := env.runNowAndWait("u1", schEnc.ID)
	disabled := false
	if _, err := env.svc.UpdateRemote(ctx, "u1", rEnc.ID, RemoteUpdateInput{Encrypted: &disabled}); err != nil {
		t.Fatalf("turn remote plain: %v", err)
	}
	if _, err := env.svc.PrepareRestore(ctx, "u1", encRun.ID); err != nil {
		t.Fatalf("prepare encrypted restore after toggle: %v", err)
	}
	env.svc.Wait()
	st, err = env.svc.GetRestore(ctx, encRun.ID)
	if err != nil || st.Phase != "done" || st.BackupFilename == nil || !strings.HasSuffix(*st.BackupFilename, ".zip") {
		t.Fatalf("encrypted restore after plain toggle = %+v err=%v", st, err)
	}
}
