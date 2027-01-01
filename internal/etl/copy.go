package etl

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/fishdivinity/beehive/internal/store"
)

const (
	// BaselineCloudRelease 是当前迁移基准的 BeeCount-Cloud 正式版。
	BaselineCloudRelease = "1.13.1"
	// ExpectedAlembicRevision 是 BaselineCloudRelease 对应的上游 Alembic head。
	ExpectedAlembicRevision = "0031_github_community"
)

// ToolVersion 写入 etl_run，用于断点续跑时拒绝不同版本的检查点。
const ToolVersion = "beehive-etl-v1"

// Options 是 beecount-cloud-migrate 的输入参数。
type Options struct {
	From                 string
	To                   string
	Verify               bool
	BackupOut            string
	AttachmentDir        string
	BackupDir            string
	BatchSize            int
	Resume               bool
	SourceRunningOK      bool
	CopyAssets           bool
	TargetAssetRoot      string
	AllowUncheckedAssets bool
	Sample               int
	ReportPath           string
	Logf                 func(format string, args ...any)

	// afterBatch 仅测试注入：在一批事务提交后调用，可返回错误模拟半批崩溃。
	afterBatch func(table string, rowsDone int64) error
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// TableResult 是单表迁移/校验摘要。
type TableResult struct {
	Source     string `json:"source"`
	Target     string `json:"target"`
	Rows       int64  `json:"rows"`
	Checksum   string `json:"checksum,omitempty"`
	Done       bool   `json:"done"`
	Skipped    bool   `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// Result 是一次 Run 的完整报告（也写 --report JSON）。
type Result struct {
	OK                bool             `json:"ok"`
	Mode              string           `json:"mode"`
	Source            string           `json:"source"`
	Target            string           `json:"target"`
	BackupPath        string           `json:"backup_path,omitempty"`
	BackupSHA256      string           `json:"backup_sha256,omitempty"`
	SourceFingerprint string           `json:"source_fingerprint,omitempty"`
	Resumed           bool             `json:"resumed,omitempty"`
	ResumedTables     int              `json:"resumed_tables,omitempty"`
	Tables            []TableResult    `json:"tables,omitempty"`
	Verify            *VerifyReport    `json:"verify,omitempty"`
	LossReport        *LossReport      `json:"loss_report,omitempty"`
	Assets            *AssetCopyReport `json:"assets,omitempty"`
	Error             string           `json:"error,omitempty"`
	StartedAt         string           `json:"started_at"`
	FinishedAt        string           `json:"finished_at,omitempty"`
	ElapsedMs         int64            `json:"elapsed_ms,omitempty"`
}

// OpenReadOnly 以只读方式打开 SQLite 文件（不建 WAL、不改源库）。
func OpenReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("打开只读库 %s：%w", path, err)
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "query_only(ON)")
	dsn := "file:" + filepath.ToSlash(abs) + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接只读库 %s：%w", path, err)
	}
	return db, nil
}

func querySingleString(ctx context.Context, db *sql.DB, query string, args ...any) (string, error) {
	var s sql.NullString
	err := db.QueryRowContext(ctx, query, args...).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.String, nil
}

func tableExists(ctx context.Context, db reverseQueryer, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
	return n > 0, err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSize(path string) (int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// sourcePreflight 校验源库是停服的 alembic head 库。
func sourcePreflight(ctx context.Context, opts Options) (*sql.DB, string, error) {
	src, err := OpenReadOnly(opts.From)
	if err != nil {
		return nil, "", err
	}
	closeWithErr := func(e error) (*sql.DB, string, error) {
		_ = src.Close()
		return nil, "", e
	}
	// WAL 有未 checkpoint 的数据意味着源服务可能仍在写；除非显式允许。
	if !opts.SourceRunningOK {
		walPath := opts.From + "-wal"
		if st, err := os.Stat(walPath); err == nil && st.Size() > 0 {
			return closeWithErr(fmt.Errorf("源库存在非空 WAL（%s，%d 字节）：请先停止上游服务并 checkpoint，或显式传 --source-running-ok 允许一致性快照", walPath, st.Size()))
		}
	}
	var integrity string
	if err := src.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return closeWithErr(fmt.Errorf("PRAGMA integrity_check：%w", err))
	}
	if !strings.EqualFold(strings.TrimSpace(integrity), "ok") {
		return closeWithErr(fmt.Errorf("源库 integrity_check 失败：%s", integrity))
	}
	ok, err := tableExists(ctx, src, "alembic_version")
	if err != nil {
		return closeWithErr(err)
	}
	if !ok {
		return closeWithErr(fmt.Errorf("源库缺少 alembic_version 表：不是上游 SQLite 库"))
	}
	rev, err := querySingleString(ctx, src, `SELECT version_num FROM alembic_version LIMIT 1`)
	if err != nil {
		return closeWithErr(fmt.Errorf("读 alembic_version：%w", err))
	}
	if rev != ExpectedAlembicRevision {
		return closeWithErr(fmt.Errorf(
			"源库 alembic 版本为 %q，仅支持 BeeCount Cloud %s 的 %q；不支持更低版本或未记录版本直接迁移，也不自动猜测或升级。请先用官方 BeeCount Cloud 升级到该版本并停服后再迁移",
			rev, BaselineCloudRelease, ExpectedAlembicRevision))
	}
	// 39 张上游表必须齐全（ws_relay_frames 允许存在但数据不迁）。
	for _, spec := range Tables {
		exists, err := tableExists(ctx, src, spec.Source)
		if err != nil {
			return closeWithErr(err)
		}
		if !exists {
			return closeWithErr(fmt.Errorf("源库缺少上游表 %s", spec.Source))
		}
	}
	abs, _ := filepath.Abs(opts.From)
	size, err := fileSize(abs)
	if err != nil {
		return closeWithErr(err)
	}
	fp, err := fileSHA256(abs)
	if err != nil {
		return closeWithErr(err)
	}
	// WAL 也纳入指纹；即使被 --source-running-ok 放行，WAL 变化后也不能续跑。
	if walHash, err := fileSHA256(abs + "-wal"); err == nil {
		fp = fp + ":wal:" + walHash
	}
	return src, fmt.Sprintf("sha256:%s:size:%d", fp, size), nil
}

func dirSize(path string) (int64, error) {
	var total int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

type diskNeed struct {
	Dir    string `json:"dir"`
	Volume string `json:"volume"`
	Bytes  int64  `json:"bytes"`
}

var (
	diskFreeFn      = diskFreeBytes
	diskVolumeKeyFn = diskVolumeKey
)

func diskVolumeKey(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	vol := filepath.VolumeName(dir)
	if vol == "" {
		vol = string(filepath.Separator)
	}
	return strings.ToLower(vol)
}

// planDiskNeeds 按卷汇总磁盘需求：目标库临时库/索引余量、备份输出副本（默认
// 与目标同目录但可能同/异卷）、--copy-assets 目标资产复制量。同卷相加、异卷分开。
func planDiskNeeds(absTo, backupOut string, opts Options, srcSize int64) ([]diskNeed, error) {
	targetDir := filepath.Dir(absTo)
	backupPath := backupOut
	if strings.TrimSpace(backupPath) == "" {
		backupPath = absTo + ".source-backup.db"
	} else if abs, err := filepath.Abs(backupPath); err == nil {
		backupPath = abs
	}
	backupDir := filepath.Dir(backupPath)
	type entry struct {
		dir   string
		bytes int64
	}
	entries := []entry{
		{targetDir, srcSize + srcSize/4 + 8<<20},
		{backupDir, srcSize + 1<<20},
	}
	if opts.CopyAssets {
		layout, err := resolveAssetCopyLayout(absTo, opts)
		if err != nil {
			return nil, err
		}
		var assetBytes int64
		for _, d := range []string{layout.SourceAttachmentDir, layout.SourceBackupDir} {
			if d == "" {
				continue
			}
			sz, err := dirSize(d)
			if err != nil {
				return nil, fmt.Errorf("估算源资产目录大小 %s：%w", d, err)
			}
			assetBytes += sz
		}
		if assetBytes > 0 {
			entries = append(entries, entry{layout.TargetRoot, assetBytes})
		}
	}
	byVol := map[string]*diskNeed{}
	var order []string
	for _, e := range entries {
		vol := diskVolumeKeyFn(e.dir)
		n, ok := byVol[vol]
		if !ok {
			n = &diskNeed{Dir: e.dir, Volume: vol}
			byVol[vol] = n
			order = append(order, vol)
		}
		n.Bytes += e.bytes
	}
	sort.Strings(order)
	out := make([]diskNeed, 0, len(order))
	for _, vol := range order {
		out = append(out, *byVol[vol])
	}
	return out, nil
}

func checkDiskNeeds(needs []diskNeed) error {
	for _, n := range needs {
		if n.Dir != "" {
			if err := os.MkdirAll(n.Dir, 0o770); err != nil {
				return fmt.Errorf("创建目标目录 %s：%w", n.Dir, err)
			}
		}
		free, err := diskFreeFn(n.Dir)
		if err != nil {
			continue // 平台拿不到时由写入错误返回
		}
		if n.Bytes > 0 && uint64(n.Bytes) > free {
			return fmt.Errorf("磁盘空间不足（卷 %s，目录 %s）：需要约 %d 字节，可用 %d 字节", n.Volume, n.Dir, n.Bytes, free)
		}
	}
	return nil
}

// backupSource 用 VACUUM INTO 生成一致性源备份并返回路径/sha256。
func backupSource(ctx context.Context, src *sql.DB, opts Options) (string, string, error) {
	outPath := opts.BackupOut
	if outPath == "" {
		outPath = opts.To + ".source-backup.db"
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return "", "", err
	}
	absFrom, _ := filepath.Abs(opts.From)
	if absOut == absFrom {
		return "", "", fmt.Errorf("--backup-out 不能指向源库本身")
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o770); err != nil {
		return "", "", err
	}
	_ = os.Remove(absOut)
	_ = os.Remove(absOut + "-wal")
	_ = os.Remove(absOut + "-shm")
	safe := strings.ReplaceAll(absOut, "'", "''")
	if _, err := src.ExecContext(ctx, "VACUUM INTO '"+safe+"'"); err != nil {
		// SQLite 的 VACUUM INTO 在只读连接上会报 "attempt to write a readonly
		// database"：它需要源连接的写事务来读一致快照。退回专用 rw 连接只做
		// VACUUM INTO，不执行其它语句；源库内容不变。
		absFrom, aerr := filepath.Abs(opts.From)
		if aerr != nil {
			return "", "", aerr
		}
		roErr := err
		bq := url.Values{}
		bq.Set("mode", "rw")
		bq.Add("_pragma", "busy_timeout(5000)")
		backupDB, oerr := sql.Open("sqlite", "file:"+filepath.ToSlash(absFrom)+"?"+bq.Encode())
		if oerr != nil {
			return "", "", fmt.Errorf("VACUUM INTO 源库备份失败：%w（打开备份连接：%w）", roErr, oerr)
		}
		_, err = backupDB.ExecContext(ctx, "VACUUM INTO '"+safe+"'")
		_ = backupDB.Close()
		if err != nil {
			return "", "", fmt.Errorf("VACUUM INTO 源库备份失败：%w（只读连接错误：%w）", err, roErr)
		}
	}
	sum, err := fileSHA256(absOut)
	if err != nil {
		return "", "", err
	}
	return absOut, sum, nil
}

// Run 按 Options 执行迁移（或对已存在目标只读校验）。
func Run(ctx context.Context, opts Options) (*Result, error) {
	start := time.Now()
	res := &Result{StartedAt: store.FormatTime(start)}
	setErr := func(err error) (*Result, error) {
		res.OK = false
		res.Error = err.Error()
		res.FinishedAt = store.FormatTime(time.Now())
		res.ElapsedMs = time.Since(start).Milliseconds()
		return res, err
	}
	if opts.From == "" || opts.To == "" {
		return setErr(errors.New("--from 与 --to 必填"))
	}
	if err := rejectPostgreSQLSource(opts.From); err != nil {
		return setErr(err)
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 2000
	}
	if opts.Sample < 0 {
		return setErr(errors.New("--sample 不能为负"))
	}
	absFrom, _ := filepath.Abs(opts.From)
	absTo, _ := filepath.Abs(opts.To)
	res.Source, res.Target = absFrom, absTo
	if absFrom == absTo {
		return setErr(errors.New("--from 与 --to 不能是同一个文件"))
	}

	// 目标已存在且要求校验：只读校验模式（不迁移）。
	if _, statErr := os.Stat(absTo); statErr == nil {
		if opts.Verify && !opts.Resume {
			res.Mode = "verify"
			verifyAttachmentDir, verifyBackupDir := opts.AttachmentDir, opts.BackupDir
			var verifyMaps []AssetRootMap
			if opts.CopyAssets {
				layout, lerr := resolveAssetCopyLayout(absTo, opts)
				if lerr != nil {
					return setErr(lerr)
				}
				verifyAttachmentDir, verifyBackupDir = layout.TargetAttachmentDir, layout.TargetBackupDir
				verifyMaps = layoutRootMaps(layout)
			}
			rep, err := Verify(ctx, absFrom, absTo, VerifyOptions{
				AttachmentDir: verifyAttachmentDir, BackupDir: verifyBackupDir,
				Sample: opts.Sample, AllowUncheckedAssets: opts.AllowUncheckedAssets,
				AssetRootMaps: verifyMaps, Logf: opts.Logf,
			})
			if rep != nil {
				res.Verify = rep
				res.OK = rep.OK && err == nil
			}
			res.FinishedAt = store.FormatTime(time.Now())
			res.ElapsedMs = time.Since(start).Milliseconds()
			if err != nil {
				res.Error = err.Error()
				return res, err
			}
			if !rep.OK {
				err := errors.New("verify 失败：目标库与源库不一致")
				res.Error = err.Error()
				return res, err
			}
			return res, nil
		}
		return setErr(fmt.Errorf("目标已存在：%s（校验已有目标请加 --verify；续跑请用 --resume）", absTo))
	}

	src, fp, err := sourcePreflight(ctx, opts)
	if err != nil {
		return setErr(err)
	}
	defer func() { _ = src.Close() }()
	res.SourceFingerprint = fp

	// 目标资产布局（--copy-assets 时先验证，避免复制开始后才冲突）。
	var assetLayout assetCopyLayout
	if opts.CopyAssets {
		var lerr error
		assetLayout, lerr = resolveAssetCopyLayout(absTo, opts)
		if lerr != nil {
			return setErr(lerr)
		}
	}

	// 磁盘估算：按卷汇总目标库、备份副本、资产复制目标的需求（同卷相加/异卷分别）。
	srcSize, _ := fileSize(absFrom)
	needs, err := planDiskNeeds(absTo, opts.BackupOut, opts, srcSize)
	if err != nil {
		return setErr(fmt.Errorf("估算磁盘空间：%w", err))
	}
	if err := checkDiskNeeds(needs); err != nil {
		return setErr(err)
	}

	backupPath, backupSum, err := backupSource(ctx, src, opts)
	if err != nil {
		return setErr(err)
	}
	res.BackupPath, res.BackupSHA256 = backupPath, backupSum
	opts.logf("源库备份完成：%s sha256=%s", backupPath, backupSum)
	// 后续复制与校验都读 VACUUM INTO 的同一快照。源服务可能在预检后继续写入；
	// 逐表/逐批读活库会混入不同提交时点，而长时间持有读事务会固定 WAL、阻碍 checkpoint。
	if err := src.Close(); err != nil {
		return setErr(fmt.Errorf("关闭源库连接：%w", err))
	}
	snapshotSrc, err := OpenReadOnly(backupPath)
	if err != nil {
		return setErr(fmt.Errorf("打开源库快照：%w", err))
	}
	defer func() { _ = snapshotSrc.Close() }()

	tmpPath := absTo + ".etl-tmp"
	resumed := false
	if opts.Resume {
		if _, err := os.Stat(tmpPath); err != nil {
			return setErr(fmt.Errorf("--resume 需要上次保留的临时库 %s：%w", tmpPath, err))
		}
		resumed = true
	} else {
		_ = os.Remove(tmpPath)
		_ = os.Remove(tmpPath + "-wal")
		_ = os.Remove(tmpPath + "-shm")
	}

	dst, err := store.Open(ctx, tmpPath)
	if err != nil {
		return setErr(fmt.Errorf("打开目标临时库：%w", err))
	}
	dstOpen := true
	defer func() {
		if dstOpen {
			_ = dst.Close()
		}
	}()
	if err := dst.Migrate(ctx); err != nil {
		return setErr(fmt.Errorf("目标库迁移到 v%d 失败：%w", store.SchemaVersion(), err))
	}
	if err := setupRunState(ctx, dst, absFrom, absTo, fp, srcSize, opts, resumed); err != nil {
		return setErr(err)
	}
	res.Resumed = resumed

	// 复制表。
	tables := make([]TableResult, 0, len(CopyOrder))
	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		tr, err := copyTable(ctx, snapshotSrc, dst, spec, opts, resumed)
		if err != nil {
			return setErr(fmt.Errorf("复制表 %s 失败：%w", name, err))
		}
		tables = append(tables, tr)
		if tr.Done && !tr.Skipped && tr.Rows > 0 {
			opts.logf("表 %s → %s：%d 行", spec.Source, spec.Target, tr.Rows)
		}
	}
	for _, spec := range Tables {
		if spec.Skip {
			tables = append(tables, TableResult{Source: spec.Source, Skipped: true, SkipReason: spec.SkipReason})
		}
	}
	res.Tables = tables

	// --copy-assets：复制/校验资产、改写目标库中的绝对路径（源资产只读）。
	if opts.CopyAssets {
		assetRep, aerr := copyRunAssets(ctx, dst.DB(), opts, assetLayout)
		res.Assets = assetRep
		if aerr != nil {
			return setErr(fmt.Errorf("--copy-assets 复制资产失败：%w", aerr))
		}
	}

	// 派生状态：seq_counter 抬到 MAX(seq)，entity 按最新事件重建。
	if err := finalizeDerived(ctx, dst, opts); err != nil {
		return setErr(err)
	}

	// 需要校验时在临时库上跑，通过后才 rename。
	if opts.Verify {
		verifyAttachmentDir, verifyBackupDir := opts.AttachmentDir, opts.BackupDir
		var verifyMaps []AssetRootMap
		if opts.CopyAssets {
			verifyAttachmentDir, verifyBackupDir = assetLayout.TargetAttachmentDir, assetLayout.TargetBackupDir
			verifyMaps = layoutRootMaps(assetLayout)
		}
		rep, verr := Verify(ctx, backupPath, tmpPath, VerifyOptions{
			AttachmentDir: verifyAttachmentDir, BackupDir: verifyBackupDir,
			Sample: opts.Sample, AllowUncheckedAssets: opts.AllowUncheckedAssets,
			AssetRootMaps: verifyMaps, Logf: opts.Logf,
		})
		res.Verify = rep
		if verr != nil || rep == nil || !rep.OK {
			if verr == nil {
				verr = errors.New("verify 失败：迁移结果与源库不一致，临时库已保留供排查/续跑")
			}
			_ = dst.Close()
			dstOpen = false
			return setErr(verr)
		}
	}

	now := time.Now()
	if _, err := dst.DB().ExecContext(ctx,
		`UPDATE etl_run SET finished_at = ?, status = 'done' WHERE id = 1`, store.FormatTime(now)); err != nil {
		return setErr(fmt.Errorf("更新 etl_run 完成状态：%w", err))
	}
	_, _ = dst.DB().ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := dst.Close(); err != nil {
		dstOpen = false
		return setErr(fmt.Errorf("关闭临时库：%w", err))
	}
	dstOpen = false
	_ = os.Remove(tmpPath + "-wal")
	_ = os.Remove(tmpPath + "-shm")
	if err := os.Rename(tmpPath, absTo); err != nil {
		return setErr(fmt.Errorf("原子替换目标库 %s：%w", absTo, err))
	}
	res.Mode = "migrate"
	res.OK = true
	res.FinishedAt = store.FormatTime(time.Now())
	res.ElapsedMs = time.Since(start).Milliseconds()
	opts.logf("迁移完成：%s（%d ms）", absTo, res.ElapsedMs)
	return res, nil
}

// setupRunState 初始化或校验 etl_run（断点续跑绑定源指纹/工具版本/批大小）。
func setupRunState(ctx context.Context, dst *store.Store, absFrom, absTo, fp string, srcSize int64, opts Options, resumed bool) error {
	if resumed {
		var gotFP, gotVersion string
		var gotBatch int64
		err := dst.DB().QueryRowContext(ctx, `SELECT source_fingerprint, tool_version, batch_size FROM etl_run WHERE id = 1`).
			Scan(&gotFP, &gotVersion, &gotBatch)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("--resume 的临时库没有 etl_run 状态，拒绝续跑")
		}
		if err != nil {
			return fmt.Errorf("读 etl_run：%w", err)
		}
		if gotFP != fp {
			return fmt.Errorf("--resume 源指纹不匹配（上次 %s，本次 %s）：源库已变化，拒绝续跑", gotFP, fp)
		}
		if gotVersion != ToolVersion {
			return fmt.Errorf("--resume 工具版本不匹配（上次 %s，本次 %s）", gotVersion, ToolVersion)
		}
		if gotBatch != int64(opts.BatchSize) {
			return fmt.Errorf("--resume batch-size 不匹配（上次 %d，本次 %d）", gotBatch, opts.BatchSize)
		}
		return nil
	}
	_, err := dst.DB().ExecContext(ctx, `INSERT INTO etl_run(id, source_fingerprint, source_path, source_size,
		tool_version, batch_size, started_at, status) VALUES (1, ?, ?, ?, ?, ?, ?, 'running')`,
		fp, absFrom, srcSize, ToolVersion, opts.BatchSize, store.FormatTime(time.Now()))
	if err != nil {
		return fmt.Errorf("初始化 etl_run：%w", err)
	}
	return nil
}

func encodeKey(values []any) (string, error) {
	enc := make([]any, len(values))
	for i, v := range values {
		switch x := v.(type) {
		case nil:
			enc[i] = nil
		case int64:
			enc[i] = json.Number(fmt.Sprintf("%d", x))
		case int:
			enc[i] = json.Number(fmt.Sprintf("%d", x))
		case float64:
			enc[i] = json.Number(fmt.Sprintf("%v", x))
		case string:
			enc[i] = x
		case []byte:
			enc[i] = string(x)
		case time.Time:
			enc[i] = store.FormatTime(x)
		default:
			return "", fmt.Errorf("主键值类型 %T 无法编码", v)
		}
	}
	raw, err := json.Marshal(enc)
	return string(raw), err
}

func decodeKey(raw string) ([]any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var items []any
	if err := dec.Decode(&items); err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i, v := range items {
		switch x := v.(type) {
		case json.Number:
			n, err := x.Int64()
			if err != nil {
				f, ferr := x.Float64()
				if ferr != nil {
					return nil, fmt.Errorf("主键数字 %q：%w", x, err)
				}
				out[i] = f
			} else {
				out[i] = n
			}
		case string:
			out[i] = x
		case nil:
			out[i] = nil
		default:
			out[i] = x
		}
	}
	return out, nil
}

// copyTable 流式按主键分页复制一张表；每批在目标单事务里 upsert + 更新进度。
func copyTable(ctx context.Context, src *sql.DB, dst *store.Store, spec *TableSpec, opts Options, resumed bool) (TableResult, error) {
	tr := TableResult{Source: spec.Source, Target: spec.Target}
	var lastKey string
	var rowsDone int64
	var checksum string
	if resumed {
		var lk, cs sql.NullString
		var done int
		err := dst.DB().QueryRowContext(ctx, `SELECT last_key, rows_done, checksum, done FROM etl_progress WHERE table_name = ?`, spec.Source).
			Scan(&lk, &rowsDone, &cs, &done)
		if err == nil {
			if done != 0 {
				tr.Rows, tr.Checksum, tr.Done = rowsDone, cs.String, true
				return tr, nil
			}
			lastKey = lk.String
			checksum = cs.String
		} else if !errors.Is(err, sql.ErrNoRows) {
			return tr, fmt.Errorf("读 etl_progress：%w", err)
		}
	}

	srcPK := spec.sourcePK()
	srcCols := spec.SourceCols()
	tgtCols := spec.TargetCols()
	quotedSrcCols := make([]string, len(srcCols))
	for i, c := range srcCols {
		quotedSrcCols[i] = quoteIdent(c)
	}
	quotedPK := make([]string, len(srcPK))
	for i, c := range srcPK {
		quotedPK[i] = quoteIdent(c)
	}
	srcIndex := map[string]int{}
	for i, c := range srcCols {
		srcIndex[c] = i
	}
	tgtIndex := map[string]int{}
	for i, c := range tgtCols {
		tgtIndex[c] = i
	}

	upsertSQL, err := buildUpsertSQL(spec, tgtCols)
	if err != nil {
		return tr, err
	}

	var lastArgs []any
	if lastKey != "" {
		lastArgs, err = decodeKey(lastKey)
		if err != nil {
			return tr, fmt.Errorf("解析续跑主键 %q：%w", lastKey, err)
		}
		if len(lastArgs) != len(srcPK) {
			return tr, fmt.Errorf("续跑主键列数不匹配：%q", lastKey)
		}
	}

	finished := false
	for {
		query := `SELECT ` + strings.Join(quotedSrcCols, ", ") + ` FROM ` + quoteIdent(spec.Source)
		args := make([]any, 0, len(lastArgs)+1)
		if len(lastArgs) > 0 {
			ph := make([]string, len(lastArgs))
			for i := range lastArgs {
				ph[i] = "?"
			}
			if len(lastArgs) == 1 {
				query += ` WHERE ` + quotedPK[0] + ` > ?`
			} else {
				query += ` WHERE (` + strings.Join(quotedPK, ", ") + `) > (` + strings.Join(ph, ", ") + `)`
			}
			args = append(args, lastArgs...)
		}
		query += ` ORDER BY ` + strings.Join(quotedPK, ", ") + ` LIMIT ?`
		args = append(args, opts.BatchSize)

		rows, err := src.QueryContext(ctx, query, args...)
		if err != nil {
			return tr, fmt.Errorf("读取源表：%w", err)
		}
		type srcRow struct {
			values []any
			pkKey  []any
		}
		batch := make([]srcRow, 0, opts.BatchSize)
		for rows.Next() {
			raw := make([]any, len(srcCols))
			ptrs := make([]any, len(srcCols))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return tr, fmt.Errorf("扫描源表：%w", err)
			}
			pk := make([]any, len(srcPK))
			for i, c := range srcPK {
				idx, ok := srcIndex[c]
				if !ok {
					_ = rows.Close()
					return tr, fmt.Errorf("源分页键 %s 不在 SELECT 列里", c)
				}
				pk[i] = raw[idx]
			}
			batch = append(batch, srcRow{values: raw, pkKey: pk})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return tr, err
		}
		_ = rows.Close()
		if len(batch) == 0 {
			break
		}

		// 构造目标行。
		targetRows := make([][]any, 0, len(batch))
		rowHashes := make([]string, 0, len(batch))
		for _, r := range batch {
			bySource := make(map[string]any, len(srcCols))
			for i, c := range srcCols {
				bySource[c] = r.values[i]
			}
			target := make([]any, len(tgtCols))
			canon := make(map[string]string, len(tgtCols))
			for _, p := range spec.Pairs {
				val, err := transformValue(p.Kind, bySource[p.Source], spec.Source+"."+p.Source)
				if err != nil {
					return tr, err
				}
				target[tgtIndex[p.Target]] = val
				cv, err := canonicalValue(p.Kind, val)
				if err != nil {
					return tr, err
				}
				canon[p.Target] = cv
			}
			if spec.Derive != nil {
				derived, err := spec.Derive(bySource)
				if err != nil {
					return tr, fmt.Errorf("派生 %s：%w", spec.Source, err)
				}
				for _, c := range spec.Derived {
					val, ok := derived[c]
					if !ok {
						return tr, fmt.Errorf("派生列 %s 缺失", c)
					}
					kind := KText
					if c == "created_at" {
						kind = KTime
					}
					norm, err := transformValue(kind, val, spec.Target+"."+c)
					if err != nil {
						return tr, err
					}
					target[tgtIndex[c]] = norm
					cv, err := canonicalValue(kind, norm)
					if err != nil {
						return tr, err
					}
					canon[c] = cv
				}
			}
			targetRows = append(targetRows, target)
			rowHashes = append(rowHashes, rowDigest(tgtCols, canon))
		}

		lastPK := batch[len(batch)-1].pkKey
		lastKey, err = encodeKey(lastPK)
		if err != nil {
			return tr, err
		}
		rowsDone += int64(len(batch))
		checksum = chainDigest(checksum, rowHashes)
		done := len(batch) < opts.BatchSize

		err = dst.WithTx(ctx, func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, upsertSQL)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for _, row := range targetRows {
				if _, err := stmt.ExecContext(ctx, row...); err != nil {
					return fmt.Errorf("写入 %s：%w", spec.Target, err)
				}
			}
			doneInt := 0
			if done {
				doneInt = 1
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO etl_progress(table_name, last_key, rows_done, checksum, done, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(table_name) DO UPDATE SET
					last_key = excluded.last_key,
					rows_done = excluded.rows_done,
					checksum = excluded.checksum,
					done = excluded.done,
					updated_at = excluded.updated_at`,
				spec.Source, lastKey, rowsDone, checksum, doneInt, store.FormatTime(time.Now()))
			return err
		})
		if err != nil {
			return tr, err
		}
		if opts.afterBatch != nil {
			if herr := opts.afterBatch(spec.Source, rowsDone); herr != nil {
				return tr, fmt.Errorf("注入中断（%s rows_done=%d）：%w", spec.Source, rowsDone, herr)
			}
		}
		lastArgs = lastPK
		if done {
			finished = true
			break
		}
	}
	if !finished {
		// 行数恰为 batch-size 整数倍（或空表）时，下一轮查出 0 行退出；
		// 必须补写 done=1，保留已累计的 rows_done/checksum/last_key。
		if err := dst.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO etl_progress(table_name, last_key, rows_done, checksum, done, updated_at)
				VALUES (?, ?, ?, ?, 1, ?)
				ON CONFLICT(table_name) DO UPDATE SET
					done = 1,
					updated_at = excluded.updated_at`,
				spec.Source, lastKey, rowsDone, checksum, store.FormatTime(time.Now()))
			return err
		}); err != nil {
			return tr, fmt.Errorf("标记表 %s 完成：%w", spec.Source, err)
		}
	}
	tr.Rows, tr.Checksum, tr.Done = rowsDone, checksum, true
	return tr, nil
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func buildUpsertSQL(spec *TableSpec, cols []string) (string, error) {
	qcols := make([]string, len(cols))
	ph := make([]string, len(cols))
	for i, c := range cols {
		qcols[i] = quoteIdent(c)
		ph[i] = "?"
	}
	pkSet := map[string]bool{}
	for _, c := range spec.TargetPK {
		pkSet[c] = true
	}
	var updates []string
	for _, c := range cols {
		if pkSet[c] {
			continue
		}
		updates = append(updates, quoteIdent(c)+" = excluded."+quoteIdent(c))
	}
	conflict := "(" + quoteList(spec.TargetPK) + ")"
	if len(updates) == 0 {
		return `INSERT INTO ` + quoteIdent(spec.Target) + ` (` + strings.Join(qcols, ", ") + `) VALUES (` +
			strings.Join(ph, ", ") + `) ON CONFLICT ` + conflict + ` DO NOTHING`, nil
	}
	return `INSERT INTO ` + quoteIdent(spec.Target) + ` (` + strings.Join(qcols, ", ") + `) VALUES (` +
		strings.Join(ph, ", ") + `) ON CONFLICT ` + conflict + ` DO UPDATE SET ` + strings.Join(updates, ", "), nil
}

func quoteList(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = quoteIdent(c)
	}
	return strings.Join(q, ", ")
}

// finalizeDerived 幂等地重建 seq_counter 与 entity。
func finalizeDerived(ctx context.Context, dst *store.Store, opts Options) error {
	db := dst.DB()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO seq_counter(name, value)
		SELECT 'change_log', COALESCE(MAX(seq), 0) FROM change_log WHERE 1
		ON CONFLICT(name) DO UPDATE SET value = MAX(seq_counter.value, excluded.value)`); err != nil {
		return fmt.Errorf("更新 seq_counter：%w", err)
	}
	if err := dst.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM entity`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO entity(scope_key, entity_type, sync_id, payload, deleted,
				source_seq, updated_at, updated_by_device_id)
			SELECT c.scope_key, c.entity_type, c.entity_sync_id, c.payload,
				CASE WHEN c.action = 'delete' THEN 1 ELSE 0 END,
				c.seq, c.updated_at, c.updated_by_device_id
			FROM change_log c
			JOIN (
				SELECT scope_key, entity_type, entity_sync_id, MAX(seq) AS max_seq
				FROM change_log GROUP BY scope_key, entity_type, entity_sync_id
			) m ON m.scope_key = c.scope_key AND m.entity_type = c.entity_type
				AND m.entity_sync_id = c.entity_sync_id AND m.max_seq = c.seq`)
		if err != nil {
			return fmt.Errorf("重建 entity：%w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	_, _ = db.ExecContext(ctx, `ANALYZE`)
	return nil
}
