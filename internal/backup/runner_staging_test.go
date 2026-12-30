package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 直接调用构建函数中途失败时删除半成品输出。
func TestBuildersFailureRemovePartialOutput(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTarHook, oldZipHook := buildTargzBeforeFile, zipEntryBeforeRead
	t.Cleanup(func() { buildTargzBeforeFile, zipEntryBeforeRead = oldTarHook, oldZipHook })

	// BuildTargz：写完 a.txt 后在 b.txt 注入错误。
	outTar := filepath.Join(root, "out.tar.gz")
	buildTargzBeforeFile = func(path string) error {
		if filepath.Base(path) == "b.txt" {
			return errors.New("injected tar read failure")
		}
		return nil
	}
	if _, err := BuildTargz(src, outTar); err == nil || !strings.Contains(err.Error(), "injected tar read failure") {
		t.Fatalf("BuildTargz err = %v", err)
	}
	if _, err := os.Stat(outTar); !os.IsNotExist(err) {
		t.Fatalf("BuildTargz left partial output: %v", err)
	}
	buildTargzBeforeFile = nil

	// BuildEncryptedZip：写出首个 entry 后在 b.txt 注入错误，输出与 spool 均清理。
	outZip := filepath.Join(root, "out.zip")
	zipEntryBeforeRead = func(path string) error {
		if filepath.Base(path) == "b.txt" {
			return errors.New("injected zip read failure")
		}
		return nil
	}
	if _, err := BuildEncryptedZip(src, outZip, "pw"); err == nil || !strings.Contains(err.Error(), "injected zip read failure") {
		t.Fatalf("BuildEncryptedZip err = %v", err)
	}
	if _, err := os.Stat(outZip); !os.IsNotExist(err) {
		t.Fatalf("BuildEncryptedZip left partial output: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".zipentry-") {
			t.Fatalf("BuildEncryptedZip left spool file: %s", ent.Name())
		}
	}
	zipEntryBeforeRead = nil

	// 成功路径不受影响。
	if size, err := BuildTargz(src, outTar); err != nil || size <= 0 {
		t.Fatalf("BuildTargz success size=%d err=%v", size, err)
	}
	if size, err := BuildEncryptedZip(src, outZip, "pw"); err != nil || size <= 0 {
		t.Fatalf("BuildEncryptedZip success size=%d err=%v", size, err)
	}
}

func assertStagingEmpty(t *testing.T, stagingRoot string) {
	t.Helper()
	entries, err := os.ReadDir(stagingRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read staging: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("staging not empty after run: %v", names)
	}
}

// run 中 tar/zip 构建失败后 staging 无 work-*、无半成品，状态/错误正常。
func TestRunnerPackFailureCleansStaging(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	oldTarHook, oldZipHook := buildTargzBeforeFile, zipEntryBeforeRead
	t.Cleanup(func() { buildTargzBeforeFile, zipEntryBeforeRead = oldTarHook, oldZipHook })

	// 明文 tar 失败。
	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	plainSch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "plain", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	buildTargzBeforeFile = func(path string) error {
		if filepath.Base(path) == "meta.json" {
			return errors.New("injected tar failure")
		}
		return nil
	}
	runPlain := env.runNowAndWait("u1", plainSch.ID)
	if runPlain.Status != "failed" || runPlain.ErrorMessage == nil || !strings.Contains(*runPlain.ErrorMessage, "injected tar failure") {
		t.Fatalf("tar failed run = %+v", runPlain)
	}
	assertStagingEmpty(t, env.cfg.BackupStagingDir)
	buildTargzBeforeFile = nil

	// 加密 zip 失败：target failed + 错误文案，staging 无残留。
	age := "zip-pass"
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: &age, Config: map[string]string{}})
	encSch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "enc", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{rEnc.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	zipEntryBeforeRead = func(path string) error {
		if filepath.Base(path) == "meta.json" {
			return errors.New("injected zip failure")
		}
		return nil
	}
	runEnc := env.runNowAndWait("u1", encSch.ID)
	if runEnc.Status != "failed" || len(runEnc.Targets) != 1 || runEnc.Targets[0].Status != "failed" ||
		runEnc.Targets[0].ErrorMessage == nil || !strings.Contains(*runEnc.Targets[0].ErrorMessage, "injected zip failure") {
		t.Fatalf("zip failed run = %+v", runEnc)
	}
	assertStagingEmpty(t, env.cfg.BackupStagingDir)
	zipEntryBeforeRead = nil
}

type uploadRecord struct {
	Src  string
	Dst  string
	Data []byte
}

func verifyTargzBytes(t *testing.T, data []byte) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("uploaded tar.gz not valid gzip: %v", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("uploaded tar.gz corrupted: %v", err)
		}
		names[strings.TrimPrefix(hdr.Name, "./")] = true
		if _, err := io.Copy(io.Discard, tr); err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
	}
	if !names["db.sqlite3"] || !names["meta.json"] {
		t.Fatalf("uploaded tar.gz missing entries: %v", names)
	}
}

// 同秒并发 run 本地 staging 路径唯一、上传名/DB 名仍为契约名、上传字节完整、staging 清空。
func TestConcurrentSameSecondRunsIsolatedStaging(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	label := env.svc.Scheduler().TimestampLabel(env.now)
	age := "zip-pass"
	rPlain := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "loc", BackendType: "local", Config: map[string]string{}})
	rEnc := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "enc", BackendType: "local", Encrypted: true, AgePassphrase: &age, Config: map[string]string{}})
	plainSch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "plain", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	plainSch2, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "plain2", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{rPlain.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	encSch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "enc", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{rEnc.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var uploads []uploadRecord
	env.fake.mu.Lock()
	env.fake.copyFn = func(src, dst string, onProgress func(Progress)) (int, string) {
		data, err := os.ReadFile(src)
		if err != nil {
			return 1, "read src failed: " + err.Error()
		}
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		uploads = append(uploads, uploadRecord{Src: src, Dst: dst, Data: data})
		mu.Unlock()
		if onProgress != nil {
			onProgress(Progress{BytesTransferred: int64(len(data)), BytesTotal: int64(len(data)), Speed: 1})
		}
		return 0, "uploaded"
	}
	env.fake.mu.Unlock()
	takeUploads := func() []uploadRecord {
		mu.Lock()
		defer mu.Unlock()
		out := append([]uploadRecord(nil), uploads...)
		uploads = nil
		return out
	}

	// 1) 同一 schedule 两次 run-now（同一秒）。
	if _, err := env.svc.RunScheduleNow(ctx, "u1", plainSch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.RunScheduleNow(ctx, "u1", plainSch.ID); err != nil {
		t.Fatal(err)
	}
	env.svc.Wait()
	ups := takeUploads()
	if len(ups) != 2 {
		t.Fatalf("plain concurrent uploads = %d, want 2", len(ups))
	}
	seenSrc := map[string]bool{}
	for _, up := range ups {
		wantDst := RemotePath(&Remote{ID: rPlain.ID}, label+".tar.gz")
		if up.Dst != wantDst {
			t.Fatalf("upload dst = %q, want %q", up.Dst, wantDst)
		}
		if seenSrc[up.Src] {
			t.Fatalf("two concurrent runs shared staging src %s", up.Src)
		}
		seenSrc[up.Src] = true
		if !strings.Contains(filepath.Base(up.Src), "-") || filepath.Base(up.Src) == label+".tar.gz" {
			t.Fatalf("staging src not run-unique: %s", up.Src)
		}
		verifyTargzBytes(t, up.Data)
	}
	items, total, err := env.svc.ListRuns(ctx, "u1", &plainSch.ID, 50, 0)
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("plain runs total=%d items=%d err=%v", total, len(items), err)
	}
	for _, run := range items {
		if run.Status != "succeeded" || run.BytesTotal == nil || *run.BytesTotal <= 0 || len(run.Targets) != 1 || run.Targets[0].Status != "succeeded" {
			t.Fatalf("plain run = %+v", run)
		}
		matched := false
		for _, up := range ups {
			if strings.HasSuffix(up.Src, "-"+strconv.Itoa(int(run.ID))+".tar.gz") {
				matched = true
				if int64(len(up.Data)) != *run.BytesTotal {
					t.Fatalf("run %d bytes_total=%d, uploaded bytes=%d", run.ID, *run.BytesTotal, len(up.Data))
				}
				if run.Targets[0].BytesTransferred == nil || *run.Targets[0].BytesTransferred != *run.BytesTotal {
					t.Fatalf("run %d target bytes = %v, bytes_total=%d", run.ID, run.Targets[0].BytesTransferred, *run.BytesTotal)
				}
			}
		}
		if !matched {
			t.Fatalf("no uploaded payload matched run %d staging filename", run.ID)
		}
	}
	assertStagingEmpty(t, env.cfg.BackupStagingDir)

	// 2) 两个同 cron schedule 同秒并发。
	if _, err := env.svc.RunScheduleNow(ctx, "u1", plainSch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.RunScheduleNow(ctx, "u1", plainSch2.ID); err != nil {
		t.Fatal(err)
	}
	env.svc.Wait()
	ups2 := takeUploads()
	wantPlainDst := RemotePath(&Remote{ID: rPlain.ID}, label+".tar.gz")
	if len(ups2) != 2 || ups2[0].Dst != wantPlainDst || ups2[1].Dst != wantPlainDst || ups2[0].Src == ups2[1].Src {
		t.Fatalf("two schedules uploads = %+v", ups2)
	}
	for _, up := range ups2 {
		verifyTargzBytes(t, up.Data)
	}
	for _, schID := range []int64{plainSch.ID, plainSch2.ID} {
		_, n, err := env.svc.ListRuns(ctx, "u1", &schID, 50, 0)
		if err != nil || n < 1 {
			t.Fatalf("schedule %d runs total=%d err=%v", schID, n, err)
		}
	}
	assertStagingEmpty(t, env.cfg.BackupStagingDir)

	// 3) 同一加密 schedule 并发两次：各自上传完整可解密的 zip（上传名仍为 <label>.zip）。
	if _, err := env.svc.RunScheduleNow(ctx, "u1", encSch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.RunScheduleNow(ctx, "u1", encSch.ID); err != nil {
		t.Fatal(err)
	}
	env.svc.Wait()
	upsEnc := takeUploads()
	if len(upsEnc) != 2 {
		t.Fatalf("encrypted concurrent uploads = %d, want 2", len(upsEnc))
	}
	encSources := map[string]bool{}
	for i, up := range upsEnc {
		if up.Dst != RemotePath(&Remote{ID: rEnc.ID}, label+".zip") {
			t.Fatalf("encrypted upload dst = %q", up.Dst)
		}
		if encSources[up.Src] {
			t.Fatalf("encrypted runs shared staging src %s", up.Src)
		}
		encSources[up.Src] = true
		zipFile := filepath.Join(t.TempDir(), "upload-"+strconv.Itoa(i)+".zip")
		if err := os.WriteFile(zipFile, up.Data, 0o644); err != nil {
			t.Fatal(err)
		}
		outDir := filepath.Join(t.TempDir(), "out")
		if err := ExtractZip(zipFile, outDir, age); err != nil {
			t.Fatalf("uploaded encrypted zip corrupted: %v", err)
		}
		if _, err := os.Stat(filepath.Join(outDir, "meta.json")); err != nil {
			t.Fatalf("uploaded zip missing meta.json: %v", err)
		}
	}
	encRuns, encTotal, err := env.svc.ListRuns(ctx, "u1", &encSch.ID, 50, 0)
	if err != nil || encTotal != 2 {
		t.Fatalf("encrypted runs total=%d err=%v", encTotal, err)
	}
	for _, run := range encRuns {
		if run.Status != "succeeded" || run.BytesTotal == nil || *run.BytesTotal <= 0 || len(run.Targets) != 1 || run.Targets[0].Status != "succeeded" {
			t.Fatalf("encrypted run = %+v", run)
		}
		if run.Targets[0].BytesTransferred == nil || *run.Targets[0].BytesTransferred <= 0 {
			t.Fatalf("encrypted target bytes = %+v", run.Targets[0])
		}
	}
	assertStagingEmpty(t, env.cfg.BackupStagingDir)
}
