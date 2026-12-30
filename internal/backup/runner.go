package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

// runBackupForSchedule 为某个 schedule 执行一次完整备份（对应上游 run_backup(user_id, schedule_id)）。
// 返回创建的 BackupRun.id；创建 run 之前的错误直接返回 error。
func (s *Service) runBackupForSchedule(ctx context.Context, userID string, scheduleID int64) (int64, error) {
	loc := s.sched.Location()
	var row *scheduleRow
	row, err := scanScheduleRow(s.st.ReadDB().QueryRowContext(ctx, `SELECT `+scheduleSelectCols+` FROM backup_schedules WHERE id = ?`, scheduleID))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("schedule %d not found", scheduleID)
	}
	if err != nil {
		return 0, err
	}
	if row.userID != userID {
		return 0, fmt.Errorf("schedule %d not found for user", scheduleID)
	}
	remoteIDs, err := s.scheduleRemoteIDs(ctx, s.st.DB(), scheduleID)
	if err != nil {
		return 0, err
	}
	if len(remoteIDs) == 0 {
		return 0, fmt.Errorf("schedule %d has no target remotes", scheduleID)
	}
	_ = loc
	return s.runWithRemotes(ctx, userID, row, remoteIDs, row.includeAttachments, &row.retentionDays)
}

// runWithRemotes 对齐上游 _run_with_remotes。
func (s *Service) runWithRemotes(ctx context.Context, userID string, schedule *scheduleRow, remoteIDs []int64,
	includeAttachments bool, retentionDays *int64,
) (int64, error) {
	logLines := make([]string, 0, 32)
	logMu := sync.Mutex{}
	logFn := func(msg string) {
		line := "[" + s.formatTime(s.Now()) + "] " + msg
		logMu.Lock()
		if len(logLines) < 5000 {
			logLines = append(logLines, line)
		}
		logMu.Unlock()
		s.logger.Info("backup: " + msg)
	}
	joinedLog := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return truncRunes(strings.Join(logLines, "\n"), 1024*1024)
	}

	now := s.Now()
	label := s.sched.TimestampLabel(now)

	// 取目标 remotes（按 id 顺序）。
	remotes := make([]*Remote, 0, len(remoteIDs))
	for _, id := range remoteIDs {
		r, err := s.remoteByID(ctx, s.st.DB(), id)
		if err != nil {
			return 0, err
		}
		if r != nil && r.UserID == userID {
			remotes = append(remotes, r)
		}
	}
	anyEncrypted := false
	anyPlain := false
	for _, r := range remotes {
		if r.Encrypted {
			anyEncrypted = true
		} else {
			anyPlain = true
		}
	}
	backupFilename := label + ".tar.gz"
	if anyEncrypted {
		backupFilename = label + ".zip"
	}

	var runID int64
	var scheduleIDPtr any
	if schedule != nil {
		scheduleIDPtr = schedule.id
	}
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO backup_runs
			(user_id, schedule_id, started_at, status, backup_filename) VALUES (?, ?, ?, 'running', ?)`,
			userID, scheduleIDPtr, storeFormatTime(s.Now()), backupFilename)
		if err != nil {
			return err
		}
		runID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		for _, r := range remotes {
			if _, err := tx.ExecContext(ctx, `INSERT INTO backup_run_targets(run_id, remote_id, status) VALUES (?, ?, 'pending')`,
				runID, r.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	push := func(event map[string]any) {
		payload := make(map[string]any, len(event)+1)
		payload["runId"] = runID
		maps.Copy(payload, event)
		s.push(userID, payload)
	}
	logFn(fmt.Sprintf("backup start, run=%d label=%s remotes=%s", runID, label, pyRemoteNames(remotes)))
	push(map[string]any{"type": "backup_progress", "phase": "starting", "label": label})

	stagingRoot := s.stagingRoot()
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return s.failRun(ctx, userID, schedule, runID, logFn, joinedLog, push, err)
	}
	workDir := filepath.Join(stagingRoot, fmt.Sprintf("work-%d", runID))
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return s.failRun(ctx, userID, schedule, runID, logFn, joinedLog, push, err)
	}
	// 本地 staging 名加 runID 避免同秒并发 run 共用路径；上传名仍为契约名 label.{tar.gz,zip}。
	tarPath := filepath.Join(stagingRoot, fmt.Sprintf("%s-%d.tar.gz", label, runID))
	var bytesTotal *int64
	encryptedZips := make([]string, 0)
	cleanupZips := make([]string, 0)

	defer func() {
		_ = os.RemoveAll(workDir)
		_ = os.Remove(tarPath)
		for _, zp := range cleanupZips {
			_ = os.Remove(zp)
		}
	}()

	func() {
		// 1. 用 SQLite VACUUM INTO 导出数据库快照
		push(map[string]any{"type": "backup_progress", "phase": "snapshot_db"})
		logFn("VACUUM INTO ...")
		if err := VacuumInto(ctx, s.st, filepath.Join(workDir, "db.sqlite3")); err != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, err)
			return
		}

		// 2. attachments（hardlink，失败回退 copytree）
		if includeAttachments {
			push(map[string]any{"type": "backup_progress", "phase": "snapshot_attachments"})
			attachSrc := s.attachmentRoot()
			attachDst := filepath.Join(workDir, "attachments")
			if st, err := os.Stat(attachSrc); err == nil && st.IsDir() {
				if n, herr := copyAttachmentTree(attachSrc, attachDst, true); herr != nil {
					logFn(fmt.Sprintf("hardlink failed (%v), fallback to copytree", herr))
					_ = os.RemoveAll(attachDst)
					if _, cerr := copyAttachmentTree(attachSrc, attachDst, false); cerr != nil {
						s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, cerr)
						return
					}
				} else {
					logFn(fmt.Sprintf("hard-linked %d attachments", n))
				}
			} else {
				logFn("attachments dir absent, skipping")
			}
		}

		// 3. .jwt_secret（backup_storage_dir 的父目录；读不到就跳过）
		rawBackupDir := s.cfg.BackupStorageDir
		if strings.TrimSpace(rawBackupDir) == "" {
			rawBackupDir = "./data/backups"
		}
		secretSrc := filepath.Join(filepath.Dir(rawBackupDir), ".jwt_secret")
		if st, err := os.Stat(secretSrc); err == nil && !st.IsDir() {
			if err := copyFileWithMeta(secretSrc, filepath.Join(workDir, ".jwt_secret")); err != nil {
				s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, err)
				return
			}
			logFn("included .jwt_secret")
		}

		// 4. meta.json（Python json.dumps(indent=2)，字段顺序固定）
		type metaDoc struct {
			SchemaVersion      int     `json:"schemaVersion"`
			AppVersion         string  `json:"appVersion"`
			CreatedAt          string  `json:"createdAt"`
			ScheduleID         *int64  `json:"scheduleId"`
			ScheduleName       *string `json:"scheduleName"`
			UserID             string  `json:"userId"`
			IncludeAttachments bool    `json:"includeAttachments"`
		}
		meta := metaDoc{
			SchemaVersion: 1, AppVersion: appVersion(), CreatedAt: s.formatTime(s.Now()),
			UserID: userID, IncludeAttachments: includeAttachments,
		}
		if schedule != nil {
			sid := schedule.id
			sname := schedule.name
			meta.ScheduleID = &sid
			meta.ScheduleName = &sname
		}
		metaRaw, merr := pyjson.DumpsIndent(meta, 2)
		if merr == nil {
			merr = os.WriteFile(filepath.Join(workDir, "meta.json"), metaRaw, 0o644)
		}
		if merr != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, merr)
			return
		}

		// 5. 打包
		push(map[string]any{"type": "backup_progress", "phase": "packing"})
		if anyPlain {
			size, perr := BuildTargz(workDir, tarPath)
			if perr != nil {
				s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, perr)
				return
			}
			bytesTotal = &size
			logFn(fmt.Sprintf("packed: %s (%d bytes)", tarPath, size))
		}

		// 6. fan-out push（先重写 rclone.conf 保证自愈）
		if rerr := s.rclone.RewriteFromDB(ctx, s.st, userID); rerr != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, rerr)
			return
		}
		push(map[string]any{"type": "backup_progress", "phase": "fan_out_start"})

		// 重新读 targets 的 id。
		type targetRow struct {
			id       int64
			remoteID int64
		}
		targetRows := make([]targetRow, 0, len(remotes))
		trows, terr := s.st.ReadDB().QueryContext(ctx, `SELECT id, remote_id FROM backup_run_targets WHERE run_id = ? ORDER BY id ASC`, runID)
		if terr == nil {
			for trows.Next() {
				var tr targetRow
				if terr = trows.Scan(&tr.id, &tr.remoteID); terr != nil {
					break
				}
				targetRows = append(targetRows, tr)
			}
			if terr == nil {
				terr = trows.Err()
			}
			_ = trows.Close()
		}
		if terr != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, terr)
			return
		}
		targetByRemote := map[int64]int64{}
		for _, tr := range targetRows {
			targetByRemote[tr.remoteID] = tr.id
		}
		var zipMu sync.Mutex
		var wg sync.WaitGroup
		for _, r := range remotes {
			tid := targetByRemote[r.ID]
			wg.Go(func() {
				s.pushOne(ctx, userID, runID, tid, r, label, workDir, tarPath, bytesTotal, stagingRoot, logFn, push, &encryptedZips, &cleanupZips, &zipMu)
			})
		}
		wg.Wait()

		// 7. 汇总 run 状态
		statuses := map[string]bool{}
		srows, serr := s.st.ReadDB().QueryContext(ctx, `SELECT status FROM backup_run_targets WHERE run_id = ?`, runID)
		if serr != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, serr)
			return
		}
		for srows.Next() {
			var st string
			if serr = srows.Scan(&st); serr != nil {
				break
			}
			statuses[st] = true
		}
		if serr == nil {
			serr = srows.Err()
		}
		_ = srows.Close()
		if serr != nil {
			s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, serr)
			return
		}
		runStatus := "failed"
		if len(statuses) == 1 && statuses["succeeded"] {
			runStatus = "succeeded"
		} else if statuses["succeeded"] {
			runStatus = "partial"
		}

		// 8. retention（schedule 模式且有成功 push）
		if retentionDays != nil && (runStatus == "succeeded" || runStatus == "partial") {
			for _, tr := range targetRows {
				// 该 target 必须 succeeded。
				var st string
				if err := s.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM backup_run_targets WHERE id = ?`, tr.id).Scan(&st); err != nil || st != "succeeded" {
					continue
				}
				var remote *Remote
				for _, r := range remotes {
					if r.ID == tr.remoteID {
						remote = r
						break
					}
				}
				if remote == nil {
					continue
				}
				items, lerr := s.rclone.LsJSON(ctx, RemoteRoot(remote), 1)
				if lerr != nil {
					logFn(fmt.Sprintf("retention list failed on %s: %v", remote.Name, lerr))
					continue
				}
				files := FilterBackupFiles(items, s.sched.Location())
				toDelete := ComputeRetentionDeletes(files, int(*retentionDays), s.Now(), 1, s.sched.Location())
				for _, f := range toDelete {
					if derr := s.rclone.DeleteFile(ctx, RemotePath(remote, f.Name)); derr != nil {
						logFn(fmt.Sprintf("retention delete failed %s: %v", RemotePath(remote, f.Name), derr))
					} else {
						logFn(fmt.Sprintf("retention deleted %s", RemotePath(remote, f.Name)))
					}
				}
			}
		}

		// bytes_total fallback：全加密场景取第一个 zip 体积。
		if bytesTotal == nil && len(encryptedZips) > 0 {
			if st, serr := os.Stat(encryptedZips[0]); serr == nil {
				size := st.Size()
				bytesTotal = &size
			}
		}
		finished := s.Now()
		finText := storeFormatTime(finished)
		if _, uerr := s.st.DB().ExecContext(ctx, `UPDATE backup_runs SET status = ?, bytes_total = ?, finished_at = ?, log_text = ?, error_message = NULL WHERE id = ?`,
			runStatus, nullableInt64(bytesTotal), finText, joinedLog(), runID); uerr != nil {
			s.logger.Error("backup update run failed", "run_id", runID, "error", uerr)
		}
		if schedule != nil {
			_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_schedules SET last_run_at = ?, last_run_status = ? WHERE id = ?`,
				finText, runStatus, schedule.id)
		}
		logFn(fmt.Sprintf("backup done, status=%s", runStatus))
		push(map[string]any{"type": "backup_status", "status": runStatus})
	}()
	return runID, nil
}

// copyAttachmentTree 把附件目录硬链接（hardlink=true）或复制到备份工作目录，
// 跳过根级的可再生缓存目录（缩略图在恢复后按需重建）。保留用户数据（头像）
// 与分类图标。
func copyAttachmentTree(src, dst string, hardlink bool) (int, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	n := 0
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if filepath.Dir(rel) == "." && attach.IsRegenerableCacheDir(d.Name()) {
				return filepath.SkipDir
			}
			if hardlink {
				return nil
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if hardlink {
			if _, err := os.Lstat(target); err == nil {
				return nil
			}
			if err := os.Link(path, target); err != nil {
				return err
			}
			n++
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			_ = in.Close()
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = in.Close()
			return err
		}
		if err := out.Close(); err != nil {
			_ = in.Close()
			return err
		}
		if err := in.Close(); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

func (s *Service) pushOne(ctx context.Context, userID string, runID, targetID int64, remote *Remote,
	label, workDir, tarPath string, bytesTotal *int64, stagingRoot string,
	logFn func(string), push func(map[string]any), encryptedZips *[]string, cleanupZips *[]string, zipMu *sync.Mutex,
) {
	startNow := s.Now()
	if _, err := s.st.DB().ExecContext(ctx, `UPDATE backup_run_targets SET status = 'running', started_at = ? WHERE id = ?`,
		storeFormatTime(startNow), targetID); err != nil {
		s.logger.Error("backup target start failed", "target_id", targetID, "error", err)
		return
	}
	lastBytes := int64(0)
	failTarget := func(err error) {
		finText := storeFormatTime(s.Now())
		msg := truncRunes(err.Error(), 500)
		_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_run_targets SET status = 'failed', finished_at = ?, error_message = ? WHERE id = ?`,
			finText, msg, targetID)
		logFn(fmt.Sprintf("push to %s failed: %s", remote.Name, msg))
	}
	uploadSrc := ""
	uploadName := ""
	var uploadSize int64
	if remote.Encrypted {
		pass := GetAgePassphrase(remote)
		if pass == nil || strings.TrimSpace(*pass) == "" {
			failTarget(fmt.Errorf("remote %s: encrypted=True but passphrase not set; configure passphrase before backup", remote.Name))
			return
		}
		zipPath := filepath.Join(stagingRoot, fmt.Sprintf("%s-%d.%d.zip", label, runID, remote.ID))
		zipMu.Lock()
		*cleanupZips = append(*cleanupZips, zipPath)
		zipMu.Unlock()
		logFn(fmt.Sprintf("build encrypted zip for %s -> %s", remote.Name, filepath.Base(zipPath)))
		size, err := BuildEncryptedZip(workDir, zipPath, *pass)
		if err != nil {
			failTarget(err)
			return
		}
		zipMu.Lock()
		*encryptedZips = append(*encryptedZips, zipPath)
		zipMu.Unlock()
		uploadSrc = zipPath
		uploadName = label + ".zip"
		uploadSize = size
	} else {
		if tarPath == "" {
			failTarget(errors.New("internal: tar.gz not built but unencrypted target reached"))
			return
		}
		if _, err := os.Stat(tarPath); err != nil {
			failTarget(errors.New("internal: tar.gz not built but unencrypted target reached"))
			return
		}
		uploadSrc = tarPath
		uploadName = label + ".tar.gz"
		if bytesTotal != nil {
			uploadSize = *bytesTotal
		}
	}
	onProgress := func(p Progress) {
		lastBytes = p.BytesTransferred
		push(map[string]any{
			"type": "backup_progress", "phase": "uploading",
			"remoteId": remote.ID, "remoteName": remote.Name,
			"bytesTransferred": p.BytesTransferred, "bytesTotal": uploadSize, "speed": p.Speed,
		})
	}
	rc, logText := s.rclone.CopyTo(ctx, uploadSrc, RemotePath(remote, uploadName), onProgress, 0)
	finText := storeFormatTime(s.Now())
	transferred := lastBytes
	if transferred == 0 {
		transferred = uploadSize
	}
	if rc == 0 {
		_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_run_targets SET status = 'succeeded', finished_at = ?, bytes_transferred = ?, error_message = NULL WHERE id = ?`,
			finText, transferred, targetID)
	} else {
		msg := lastRunes(logText, 500)
		_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_run_targets SET status = 'failed', finished_at = ?, bytes_transferred = ?, error_message = ? WHERE id = ?`,
			finText, transferred, msg, targetID)
	}
}

func (s *Service) failRun(ctx context.Context, userID string, schedule *scheduleRow, runID int64,
	logFn func(string), joinedLog func() string, push func(map[string]any), err error,
) (int64, error) {
	s.finishFailedRun(ctx, userID, schedule, runID, logFn, joinedLog, push, err)
	return runID, nil
}

func (s *Service) finishFailedRun(ctx context.Context, userID string, schedule *scheduleRow, runID int64,
	logFn func(string), joinedLog func() string, push func(map[string]any), err error,
) {
	finText := storeFormatTime(s.Now())
	msg := truncRunes(err.Error(), 500)
	_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_runs SET status = 'failed', finished_at = ?, error_message = ?, log_text = ? WHERE id = ?`,
		finText, msg, joinedLog(), runID)
	if schedule != nil {
		_, _ = s.st.DB().ExecContext(ctx, `UPDATE backup_schedules SET last_run_at = ?, last_run_status = 'failed' WHERE id = ?`,
			finText, schedule.id)
	}
	push(map[string]any{"type": "backup_status", "status": "failed", "error": truncRunes(err.Error(), 200)})
}

func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func appVersion() string {
	v := strings.TrimSpace(os.Getenv("APP_VERSION"))
	if v == "" {
		return "1.0.0"
	}
	return v
}

func pyRemoteNames(remotes []*Remote) string {
	parts := make([]string, len(remotes))
	for i, r := range remotes {
		parts[i] = "'" + r.Name + "'"
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func copyFileWithMeta(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return nil
}
