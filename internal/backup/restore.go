package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// RestoreStatus 是 `<restore_dir>/<run_id>/status.json` 的形状（也是 RestoreOut 响应）。
type RestoreStatus struct {
	RunID            int64   `json:"run_id"`
	Phase            string  `json:"phase"`
	StartedAt        string  `json:"started_at"`
	FinishedAt       *string `json:"finished_at"`
	BytesTotal       *int64  `json:"bytes_total"`
	BytesDownloaded  *int64  `json:"bytes_downloaded"`
	ErrorMessage     *string `json:"error_message"`
	ExtractedPath    *string `json:"extracted_path"`
	SourceRemoteID   *int64  `json:"source_remote_id"`
	SourceRemoteName *string `json:"source_remote_name"`
	BackupFilename   *string `json:"backup_filename"`
}

func (s *Service) restoreDir(runID int64) string {
	return filepath.Join(s.restoreRoot(), strconv.FormatInt(runID, 10))
}

func (s *Service) statusPath(runID int64) string {
	return filepath.Join(s.restoreDir(runID), "status.json")
}

func (s *Service) readRestoreStatus(runID int64) *RestoreStatus {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	raw, err := os.ReadFile(s.statusPath(runID))
	if err != nil {
		return nil
	}
	var st RestoreStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil
	}
	return &st
}

func (s *Service) writeRestoreStatus(runID int64, st *RestoreStatus) {
	dir := s.restoreDir(runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.logger.Error("restore status mkdir failed", "run_id", runID, "error", err)
		return
	}
	raw, err := pyjson.DumpsIndent(st, 2)
	if err != nil {
		s.logger.Error("restore status marshal failed", "run_id", runID, "error", err)
		return
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	tmp, err := os.CreateTemp(dir, ".status-*.tmp")
	if err != nil {
		s.logger.Error("restore status temp failed", "run_id", runID, "error", err)
		return
	}
	tmpName := tmp.Name()
	written := false
	defer func() {
		if !written {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		s.logger.Error("restore status write failed", "run_id", runID, "error", err)
		return
	}
	_ = tmp.Sync()
	if err := tmp.Close(); err != nil {
		s.logger.Error("restore status close failed", "run_id", runID, "error", err)
		return
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := renameWithRetry(tmpName, s.statusPath(runID)); err != nil {
		s.logger.Error("restore status write failed", "run_id", runID, "error", err)
		return
	}
	written = true
}

func (s *Service) restoreIsRunning(runID int64) bool {
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	return s.restoreIsRunningLocked(runID)
}

func (s *Service) restoreIsRunningLocked(runID int64) bool {
	if s.restoreInFlight[runID] {
		return true
	}
	st := s.readRestoreStatus(runID)
	if st == nil {
		return false
	}
	return st.Phase == "downloading" || st.Phase == "extracting"
}

// diskFreeAvailable 查目标路径所在卷的可用空间，不创建任何目录（审计失败必须无目录副作用）。
func diskFreeAvailable(path string) (bool, int64) {
	p := path
	for {
		if _, err := os.Stat(p); err == nil {
			return diskFreeBytes(p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return diskFreeBytes(p)
		}
		p = parent
	}
}

// ListRestores 扫描 restore 根目录下所有 status.json，按 started_at 降序。
func (s *Service) ListRestores(ctx context.Context) ([]RestoreStatus, error) {
	root := s.restoreRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []RestoreStatus{}, nil
		}
		return nil, s.internalErr("list restores", err)
	}
	out := make([]RestoreStatus, 0)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !isASCIIDigits(name) {
			continue
		}
		id, err := strconv.ParseInt(name, 10, 64)
		if err != nil {
			continue
		}
		if st := s.readRestoreStatus(id); st != nil {
			out = append(out, *st)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].StartedAt > out[j].StartedAt
	})
	return out, nil
}

func isASCIIDigits(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (s *Service) cleanupRestoreDir(runID int64) {
	_ = os.RemoveAll(s.restoreDir(runID))
}

// GetRestore 读单个 restore 状态。
func (s *Service) GetRestore(ctx context.Context, runID int64) (*RestoreStatus, error) {
	st := s.readRestoreStatus(runID)
	if st == nil {
		return nil, apiErr(http.StatusNotFound, "restore not found")
	}
	return st, nil
}

// DeleteRestore 清理 restore 目录（运行中 409）；不校验 run 归属也不要求存在（对齐上游）。
func (s *Service) DeleteRestore(ctx context.Context, userID string, runID int64) error {
	s.restoreMu.Lock()
	if s.restoreIsRunningLocked(runID) {
		s.restoreMu.Unlock()
		return apiErr(http.StatusConflict, "cannot delete a restore that is still running")
	}
	s.cleanupRestoreDir(runID)
	s.restoreMu.Unlock()
	now := s.Now()
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_restore_cleanup",
			map[string]any{"runId": runID}, now)
	})
	return s.internalErr("delete restore", err)
}

// PrepareRestore 校验 run 状态/磁盘/并发，启动后台下载解包并写审计；返回初始 downloading 视图。
func (s *Service) PrepareRestore(ctx context.Context, userID string, runID int64) (*RestoreStatus, error) {
	run, err := s.GetRun(ctx, userID, runID)
	if err != nil {
		return nil, err
	}
	if run.Status != "succeeded" && run.Status != "partial" {
		return nil, apiErr(http.StatusBadRequest, fmt.Sprintf("run status is %s, not eligible for restore", run.Status))
	}
	if run.BytesTotal != nil && *run.BytesTotal != 0 {
		need := *run.BytesTotal*2 + 64*1024*1024
		got, free := diskFreeAvailable(s.restoreRoot())
		if got && free < need {
			return nil, apiErr(http.StatusBadRequest, fmt.Sprintf("insufficient disk space: need ~%d bytes, free %d", *run.BytesTotal*2, free))
		}
	}
	s.restoreMu.Lock()
	if s.restoreIsRunningLocked(runID) {
		s.restoreMu.Unlock()
		return nil, apiErr(http.StatusConflict, "restore for this run is already in progress")
	}
	s.restoreInFlight[runID] = true
	s.restoreMu.Unlock()
	now := s.Now()
	startedAt := s.formatTime(now)
	err = s.st.WithTx(ctx, func(tx *sql.Tx) error {
		return store.InsertAuditLogTx(ctx, tx, &userID, nil, "backup_restore_prepare",
			map[string]any{"runId": runID}, now)
	})
	if err != nil {
		s.restoreMu.Lock()
		delete(s.restoreInFlight, runID)
		s.restoreMu.Unlock()
		return nil, s.internalErr("prepare restore audit", err)
	}
	// 同步写初始状态，避免后台启动竞态；之后后台 goroutine 更新。
	s.cleanupRestoreDir(runID)
	initial := &RestoreStatus{
		RunID: runID, Phase: "downloading", StartedAt: startedAt,
	}
	s.writeRestoreStatus(runID, initial)
	s.runWG.Go(func() {
		defer func() {
			s.restoreMu.Lock()
			delete(s.restoreInFlight, runID)
			s.restoreMu.Unlock()
		}()
		s.runPrepareRestore(context.Background(), userID, runID)
	})
	bytesDownloaded := int64(0)
	return &RestoreStatus{
		RunID: runID, Phase: "downloading", StartedAt: startedAt,
		BytesTotal: run.BytesTotal, BytesDownloaded: &bytesDownloaded,
		BackupFilename: run.BackupFilename,
	}, nil
}

type restoreTargetRow struct {
	remoteID int64
}

func (s *Service) runPrepareRestore(ctx context.Context, userID string, runID int64) {
	st := s.readRestoreStatus(runID)
	if st == nil {
		st = &RestoreStatus{RunID: runID, Phase: "downloading", StartedAt: s.formatTime(s.Now())}
		s.writeRestoreStatus(runID, st)
	}
	_ = userID
	push := func(event map[string]any) {
		payload := make(map[string]any, len(event)+1)
		payload["runId"] = runID
		maps.Copy(payload, event)
		s.push(userID, payload)
	}
	fail := func(err error) {
		if err == nil {
			err = errors.New("restore failed")
		}
		storedMessage := truncRunes(err.Error(), 500)
		eventMessage := truncRunes(err.Error(), 200)
		fin := s.formatTime(s.Now())
		st.Phase = "failed"
		st.ErrorMessage = &storedMessage
		st.FinishedAt = &fin
		s.writeRestoreStatus(runID, st)
		push(map[string]any{"type": "restore_progress", "phase": "failed", "errorMessage": eventMessage})
		s.logger.Error("restore prepare failed", "run_id", runID, "error", err)
	}

	// 重新读 run（含归属校验）
	var (
		ownerID           string
		runStatus         string
		backupFilenameRaw sql.NullString
	)
	err := s.st.ReadDB().QueryRowContext(ctx, `SELECT user_id, status, backup_filename FROM backup_runs WHERE id = ?`, runID).
		Scan(&ownerID, &runStatus, &backupFilenameRaw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ownerID != userID) {
		fail(fmt.Errorf("run %d not found", runID))
		return
	}
	if err != nil {
		fail(err)
		return
	}
	if runStatus != "succeeded" && runStatus != "partial" {
		fail(fmt.Errorf("run %d has status=%s, not eligible for restore", runID, runStatus))
		return
	}
	if !backupFilenameRaw.Valid || backupFilenameRaw.String == "" {
		fail(fmt.Errorf("run %d has no backup_filename", runID))
		return
	}
	// 找第一个 succeeded target。
	var target restoreTargetRow
	err = s.st.ReadDB().QueryRowContext(ctx, `SELECT remote_id FROM backup_run_targets
		WHERE run_id = ? AND status = 'succeeded' ORDER BY id ASC LIMIT 1`, runID).Scan(&target.remoteID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(errors.New("no succeeded target found for this run"))
		return
	}
	if err != nil {
		fail(err)
		return
	}
	remote, err := s.remoteByID(ctx, s.st.ReadDB(), target.remoteID)
	if err != nil {
		fail(err)
		return
	}
	if remote == nil {
		fail(fmt.Errorf("remote %d no longer exists", target.remoteID))
		return
	}
	rawFilename := strings.TrimSpace(backupFilenameRaw.String)
	baseLabel := rawFilename
	for _, suffix := range []string{".tar.gz.age", ".tar.gz", ".zip"} {
		if strings.HasSuffix(baseLabel, suffix) {
			baseLabel = baseLabel[:len(baseLabel)-len(suffix)]
			break
		}
	}
	candidates := make([]string, 0, 2)
	for _, candidate := range []string{rawFilename, baseLabel + ".tar.gz", baseLabel + ".zip"} {
		if candidate == "" {
			continue
		}
		seen := false
		for _, existing := range candidates {
			if existing == candidate {
				seen = true
				break
			}
		}
		if !seen {
			candidates = append(candidates, candidate)
		}
	}
	rid := remote.ID
	ridVal := rid
	rname := remote.Name
	st.SourceRemoteID = &ridVal
	st.SourceRemoteName = &rname
	st.BackupFilename = &rawFilename
	s.writeRestoreStatus(runID, st)
	push(map[string]any{"type": "restore_progress", "phase": "downloading"})

	rdir := s.restoreDir(runID)
	if err := os.MkdirAll(rdir, 0o755); err != nil {
		fail(err)
		return
	}
	// 进度回调：bytes（rclone 统计）— 对齐上游重写 status 与推送。
	onProgress := func(p Progress) {
		transferred := p.BytesTransferred
		st.BytesDownloaded = &transferred
		if p.BytesTotal > 0 {
			total := p.BytesTotal
			st.BytesTotal = &total
		}
		s.writeRestoreStatus(runID, st)
		push(map[string]any{
			"type": "restore_progress", "phase": "downloading",
			"bytesTransferred": p.BytesTransferred, "bytesTotal": p.BytesTotal, "speed": p.Speed,
		})
	}
	var (
		actualFilename string
		downloaded     string
		isEncrypted    bool
		lastLog        string
	)
	for i, candidate := range candidates {
		downloadedName := "raw.tar.gz"
		if strings.HasSuffix(candidate, ".zip") {
			downloadedName = "raw.zip"
		}
		target := filepath.Join(rdir, fmt.Sprintf("%d-%s", i, downloadedName))
		rc, logText := s.rclone.CopyTo(ctx, RemotePath(remote, candidate), target, onProgress, 0)
		if rc == 0 {
			actualFilename = candidate
			downloaded = target
			isEncrypted = strings.HasSuffix(candidate, ".zip")
			st.BackupFilename = &actualFilename
			s.writeRestoreStatus(runID, st)
			break
		}
		lastLog = logText
	}
	if actualFilename == "" {
		fail(fmt.Errorf("rclone copy failed: %s", lastRunes(lastLog, 500)))
		return
	}
	if stat, err := os.Stat(downloaded); err == nil {
		size := stat.Size()
		st.BytesDownloaded = &size
		if st.BytesTotal == nil {
			st.BytesTotal = &size
		}
	}
	st.Phase = "extracting"
	s.writeRestoreStatus(runID, st)
	push(map[string]any{"type": "restore_progress", "phase": "extracting"})

	extracted := filepath.Join(rdir, "extracted")
	if err := os.MkdirAll(extracted, 0o755); err != nil {
		fail(err)
		return
	}
	if isEncrypted {
		pass := GetAgePassphrase(remote)
		if pass == nil || strings.TrimSpace(*pass) == "" {
			fail(fmt.Errorf("remote %s: encrypted=True but passphrase not stored; download the .zip via rclone/browser and open with macOS Archive Utility / 7-Zip / Keka", remote.Name))
			return
		}
		if err := ExtractZip(downloaded, extracted, *pass); err != nil {
			fail(err)
			return
		}
	} else {
		if err := ExtractTarGz(downloaded, extracted); err != nil {
			fail(err)
			return
		}
	}
	st.ExtractedPath = &extracted
	st.Phase = "done"
	fin := s.formatTime(s.Now())
	st.FinishedAt = &fin
	s.writeRestoreStatus(runID, st)
	push(map[string]any{"type": "restore_progress", "phase": "done"})
	s.logger.Info("restore prepared", "run_id", runID, "extracted", extracted)
}
