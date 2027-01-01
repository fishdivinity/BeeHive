package etl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/backup"
	"github.com/fishdivinity/beehive/internal/store"
)

func execDBArgs(t *testing.T, dbPath, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func hashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		out[filepath.ToSlash(rel)] = mustSHA(t, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func queryDBString(t *testing.T, dbPath, query string, args ...any) string {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var s sql.NullString
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&s); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return s.String
}

func prepareCopySource(t *testing.T, absolute bool) (root, srcDB, srcAssets, srcBackups string) {
	t.Helper()
	root = t.TempDir()
	srcAssets = filepath.Join(root, "assets")
	srcBackups = filepath.Join(root, "backups")
	copyDir(t, filepath.Join(testdataDir(t), "assets"), srcAssets)
	copyDir(t, filepath.Join(testdataDir(t), "backups"), srcBackups)
	srcDB = filepath.Join(root, "python.db")
	copyFile(t, fixturePath(t), srcDB)
	if absolute {
		execDBArgs(t, srcDB, `UPDATE attachment_files SET storage_path = ? WHERE id='att-1'`,
			filepath.Join(srcAssets, "ledger-a", "att-1.png"))
		execDBArgs(t, srcDB, `UPDATE attachment_files SET storage_path = ? WHERE id='att-2'`,
			filepath.Join(srcAssets, "icons", "cat-1.png"))
		execDBArgs(t, srcDB, `UPDATE backup_artifacts SET storage_path = ? WHERE id='art-1'`,
			filepath.Join(srcBackups, "backup-assets", "b.zip"))
		execDBArgs(t, srcDB, `UPDATE user_category_projection SET custom_icon_path = ? WHERE user_id='u1' AND sync_id='cat-custom'`,
			filepath.Join(srcAssets, "icons", "cat-custom.png"))
	}
	return root, srcDB, srcAssets, srcBackups
}

// ---- 半批崩溃续跑、真实 WAL、备份排除 ----

func TestCopyTableBatchExactMultipleMarksDone(t *testing.T) {
	ctx := context.Background()
	assetsDir, backupsDir := fixtureAssets(t)
	for _, batch := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("batch_%d", batch), func(t *testing.T) {
			src := copyFixture(t)
			to := filepath.Join(t.TempDir(), fmt.Sprintf("go-%d.db", batch))
			res, err := Run(ctx, Options{
				From: src, To: to, BatchSize: batch, Verify: true,
				AttachmentDir: assetsDir, BackupDir: backupsDir,
				BackupOut: filepath.Join(t.TempDir(), "backup.db"),
			})
			if err != nil || res == nil || !res.OK {
				t.Fatalf("batch %d migrate: err=%v res=%+v", batch, err, res)
			}
			dst, err := store.Open(ctx, to)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dst.Close() }()
			rows, err := dst.DB().QueryContext(ctx, `SELECT table_name, done, rows_done FROM etl_progress`)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			seen := map[string]bool{}
			for rows.Next() {
				var name string
				var done int
				var rowsDone int64
				if err := rows.Scan(&name, &done, &rowsDone); err != nil {
					t.Fatal(err)
				}
				seen[name] = true
				if done != 1 {
					t.Fatalf("batch %d table %s done=%d rows_done=%d, want done=1", batch, name, done, rowsDone)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(seen) != len(CopyOrder) {
				t.Fatalf("batch %d etl_progress rows=%d want %d", batch, len(seen), len(CopyOrder))
			}
			// 整倍数边界表必须已落 done=1。
			for table, wantRows := range map[string]int64{
				"sync_changes": 8, "users": 3, "user_profiles": 2, "devices": 3,
			} {
				if !seen[table] {
					t.Fatalf("batch %d missing progress for %s", batch, table)
				}
				var got int64
				if err := dst.DB().QueryRowContext(ctx, `SELECT rows_done FROM etl_progress WHERE table_name=?`, table).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != wantRows {
					t.Fatalf("batch %d %s rows_done=%d want %d", batch, table, got, wantRows)
				}
			}
		})
	}
}

func TestHalfBatchCrashResume(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := copyFixture(t)
	to := filepath.Join(root, "go.db")
	backupOut := filepath.Join(root, "backup.db")
	assetsDir, backupsDir := fixtureAssets(t)
	injected := errors.New("injected half-batch crash")
	hook := func(table string, rowsDone int64) error {
		if table == "sync_changes" && rowsDone == 2 {
			return injected
		}
		return nil
	}
	baseOpts := Options{
		From: src, To: to, BatchSize: 2, BackupOut: backupOut,
		AttachmentDir: assetsDir, BackupDir: backupsDir,
	}
	opts := baseOpts
	opts.Verify = true
	opts.afterBatch = hook
	res, err := Run(ctx, opts)
	if err == nil || res == nil || res.OK {
		t.Fatalf("injected crash should fail: err=%v res=%+v", err, res)
	}
	if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
		t.Fatalf("target must not be published after half-batch crash")
	}
	tmpPath := to + ".etl-tmp"
	if _, statErr := os.Stat(tmpPath); statErr != nil {
		t.Fatalf("temp db should be retained: %v", statErr)
	}
	// 进度检查：sync_changes 停在 done=0 + last_key；先前表 done=1。
	tdb, err := OpenReadOnly(tmpPath)
	if err != nil {
		t.Fatal(err)
	}
	var done int
	var rowsDone int64
	var lastKey, checksum sql.NullString
	if err := tdb.QueryRowContext(context.Background(), `SELECT done, rows_done, last_key, checksum FROM etl_progress WHERE table_name='sync_changes'`).
		Scan(&done, &rowsDone, &lastKey, &checksum); err != nil {
		_ = tdb.Close()
		t.Fatalf("read sync_changes progress: %v", err)
	}
	if done != 0 || rowsDone != 2 || !lastKey.Valid || lastKey.String == "" || !checksum.Valid || checksum.String == "" {
		_ = tdb.Close()
		t.Fatalf("unexpected partial progress done=%d rows=%d last_key=%v checksum=%v", done, rowsDone, lastKey, checksum)
	}
	var usersDone, invitesDone int
	if err := tdb.QueryRowContext(context.Background(), `SELECT done FROM etl_progress WHERE table_name='users'`).Scan(&usersDone); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	if err := tdb.QueryRowContext(context.Background(), `SELECT done FROM etl_progress WHERE table_name='ledger_invites'`).Scan(&invitesDone); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	if usersDone != 1 || invitesDone != 1 {
		_ = tdb.Close()
		t.Fatalf("completed earlier tables should be done=1: users=%d ledger_invites=%d", usersDone, invitesDone)
	}
	var runStatus string
	if err := tdb.QueryRowContext(context.Background(), `SELECT status FROM etl_run WHERE id=1`).Scan(&runStatus); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	_ = tdb.Close()
	if runStatus != "running" {
		t.Fatalf("etl_run status=%q want running", runStatus)
	}

	// 错误 batch-size 拒绝续跑（不改临时库）。
	badBatch := baseOpts
	badBatch.Resume = true
	badBatch.BatchSize = 3
	if _, err := Run(ctx, badBatch); err == nil || !strings.Contains(err.Error(), "batch-size") {
		t.Fatalf("resume with wrong batch-size should fail: %v", err)
	}
	// 错误工具版本拒绝续跑。
	execDBArgs(t, tmpPath, `UPDATE etl_run SET tool_version='old-tool' WHERE id=1`)
	if _, err := Run(ctx, badBatchResume2(baseOpts)); err == nil || !strings.Contains(err.Error(), "工具版本") {
		t.Fatalf("resume with wrong tool version should fail: %v", err)
	}
	execDBArgs(t, tmpPath, `UPDATE etl_run SET tool_version=? WHERE id=1`, ToolVersion)

	// 正确续跑：不重复、不丢行，verify 通过并原子发布。
	resume := baseOpts
	resume.Resume = true
	resume.Verify = true
	res, err = Run(ctx, resume)
	if err != nil || res == nil || !res.OK || !res.Resumed || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("resume failed: err=%v res=%+v", err, res)
	}
	if _, statErr := os.Stat(tmpPath); !os.IsNotExist(statErr) {
		t.Fatalf("temp db should be renamed away after resume")
	}
	final, err := store.Open(ctx, to)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = final.Close() }()
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM users`:      3,
		`SELECT COUNT(*) FROM change_log`: 8,
		`SELECT COUNT(*) FROM entity`:     8,
	} {
		var n int
		if err := final.DB().QueryRowContext(context.Background(), q).Scan(&n); err != nil || n != want {
			t.Fatalf("%s=%d want %d err=%v", q, n, want, err)
		}
	}
	var notDone int
	if err := final.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM etl_progress WHERE done != 1`).Scan(&notDone); err != nil || notDone != 0 {
		t.Fatalf("etl_progress not all done: %d err=%v", notDone, err)
	}
}

func badBatchResume2(base Options) Options {
	o := base
	o.Resume = true
	o.BatchSize = 2
	return o
}

func TestRealWALSourcePositive(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "wal-src.db")
	copyFile(t, fixturePath(t), src)
	dsn := "file:" + filepath.ToSlash(src) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()
	var mode string
	if err := db.QueryRowContext(context.Background(), `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("set WAL mode: mode=%q err=%v", mode, err)
	}
	if _, err := db.ExecContext(context.Background(), `PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO audit_logs(id,user_id,ledger_id,action,metadata_json,created_at)
		VALUES (99,'u1','l1','wal_probe','{"wal":true}','2026-02-02 00:00:00.000000')`); err != nil {
		t.Fatal(err)
	}
	walPath := src + "-wal"
	st, err := os.Stat(walPath)
	if err != nil || st.Size() == 0 {
		t.Fatalf("real WAL file not created/non-empty: %v", err)
	}
	mainBefore := mustSHA(t, src)
	walBefore := mustSHA(t, walPath)
	assetsDir, backupsDir := fixtureAssets(t)

	// 默认（无 --source-running-ok）仍拒绝非空 WAL。
	if _, err := Run(ctx, Options{
		From: src, To: filepath.Join(root, "reject.db"),
		BackupOut:     filepath.Join(root, "reject-backup.db"),
		AttachmentDir: assetsDir, BackupDir: backupsDir,
	}); err == nil || !strings.Contains(err.Error(), "WAL") {
		t.Fatalf("non-empty WAL without --source-running-ok should be rejected: %v", err)
	}
	// 显式允许：迁移成功、WAL 中提交行进入目标与备份，源主库/WAL 字节未被改写。
	to := filepath.Join(root, "go.db")
	backupOut := filepath.Join(root, "src-backup.db")
	res, err := Run(ctx, Options{
		From: src, To: to, Verify: true, SourceRunningOK: true,
		AttachmentDir: assetsDir, BackupDir: backupsDir, BackupOut: backupOut,
	})
	if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("WAL migration with --source-running-ok failed: err=%v res=%+v", err, res)
	}
	if after := mustSHA(t, src); after != mainBefore {
		t.Fatalf("source main db hash changed: %s -> %s", mainBefore, after)
	}
	if after := mustSHA(t, walPath); after != walBefore {
		t.Fatalf("source WAL hash changed: %s -> %s", walBefore, after)
	}
	for _, p := range []string{to, backupOut} {
		odb, err := OpenReadOnly(p)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := odb.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_logs WHERE id=99 AND metadata_json='{"wal":true}'`).Scan(&n); err != nil || n != 1 {
			_ = odb.Close()
			t.Fatalf("WAL committed row missing in %s: n=%d err=%v", p, n, err)
		}
		_ = odb.Close()
	}
}

func TestRunCopiesAndVerifiesFromBackupSnapshot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "wal-src.db")
	copyFile(t, fixturePath(t), src)
	dsn := "file:" + filepath.ToSlash(src) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, `PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_logs(id,user_id,ledger_id,action,metadata_json,created_at)
		VALUES (99,'u1','l1','before_snapshot','{}','2026-02-02 00:00:00.000000')`); err != nil {
		t.Fatal(err)
	}
	assetsDir, backupsDir := fixtureAssets(t)
	to := filepath.Join(root, "go.db")
	backupOut := filepath.Join(root, "src-snapshot.db")
	injected := false
	var injectErr error
	res, err := Run(ctx, Options{
		From: src, To: to, Verify: true, SourceRunningOK: true, BackupOut: backupOut,
		AttachmentDir: assetsDir, BackupDir: backupsDir,
		Logf: func(format string, args ...any) {
			if injected || !strings.HasPrefix(fmt.Sprintf(format, args...), "源库备份完成：") {
				return
			}
			injected = true
			writer, oerr := sql.Open("sqlite", "file:"+filepath.ToSlash(src)+"?_pragma=busy_timeout(5000)")
			if oerr != nil {
				injectErr = oerr
				return
			}
			defer func() { _ = writer.Close() }()
			_, injectErr = writer.ExecContext(ctx, `INSERT INTO audit_logs(id,user_id,ledger_id,action,metadata_json,created_at)
				VALUES (100,'u1','l1','after_snapshot','{}','2026-02-02 00:00:01.000000')`)
		},
	})
	if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
		t.Fatalf("snapshot migration failed: err=%v res=%+v", err, res)
	}
	if !injected || injectErr != nil {
		t.Fatalf("注入快照后的源库写入失败: injected=%v err=%v", injected, injectErr)
	}
	for _, path := range []string{to, backupOut} {
		odb, err := OpenReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		var before, after int
		if err := odb.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id=99`).Scan(&before); err != nil {
			_ = odb.Close()
			t.Fatal(err)
		}
		if err := odb.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id=100`).Scan(&after); err != nil {
			_ = odb.Close()
			t.Fatal(err)
		}
		_ = odb.Close()
		if before != 1 || after != 0 {
			t.Fatalf("%s 应等于备份快照而非快照后的活库: before=%d after=%d", path, before, after)
		}
	}
	var liveAfter int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id=100`).Scan(&liveAfter); err != nil || liveAfter != 1 {
		t.Fatalf("源库应保留快照后的写入: count=%d err=%v", liveAfter, err)
	}
}

func TestBackupExclusionETLTables(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "beehive.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := store.FormatTime(time.Now())
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at) VALUES ('u1','u1@example.com','x',0,1,?)`, []any{now}},
		{`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at) VALUES ('l1','u1','ext','Book','CNY',1,?)`, []any{now}},
		{`INSERT INTO etl_run(id,source_fingerprint,source_path,source_size,tool_version,batch_size,started_at,status) VALUES (1,'fp','/src',123,'v',100,?,'done')`, []any{now}},
		{`INSERT INTO etl_progress(table_name,last_key,rows_done,checksum,done,updated_at) VALUES ('users','k',3,'cs',1,?)`, []any{now}},
		{`INSERT INTO transaction_move_receipts(user_id,operation_id,request_hash,result_json) VALUES ('u1','op1','h','{}')`, nil},
		{`INSERT INTO transaction_move_retirements(ledger_id,sync_id) VALUES ('l1','tx-old')`, nil},
		{`INSERT INTO user_notification_reads(user_id,notification_id) VALUES ('u1','n-1')`, nil},
	} {
		if _, err := st.DB().ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}
	snap := filepath.Join(dir, "snap.db")
	if err := backup.VacuumInto(ctx, st, snap); err != nil {
		t.Fatalf("VacuumInto: %v", err)
	}
	sdb, err := OpenReadOnly(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sdb.Close() }()
	for _, table := range []string{"etl_run", "etl_progress"} {
		var exists, n int
		if err := sdb.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&exists); err != nil || exists != 1 {
			t.Fatalf("backup snapshot missing schema for %s: exists=%d err=%v", table, exists, err)
		}
		if err := sdb.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&n); err != nil || n != 0 {
			t.Fatalf("backup snapshot should clear %s rows: n=%d err=%v", table, n, err)
		}
	}
	for _, table := range []string{"transaction_move_receipts", "transaction_move_retirements", "user_notification_reads"} {
		var n int
		if err := sdb.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&n); err != nil || n != 1 {
			t.Fatalf("backup snapshot must retain state table %s rows: n=%d err=%v", table, n, err)
		}
	}
	for _, table := range []string{"users", "ledgers"} {
		var n int
		if err := sdb.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&n); err != nil || n != 1 {
			t.Fatalf("backup snapshot must retain business table %s rows: n=%d err=%v", table, n, err)
		}
	}
}

// ---- 磁盘估算 ----

func TestDiskEstimationPlanAndCheck(t *testing.T) {
	root := t.TempDir()
	srcAssets := filepath.Join(root, "src-assets")
	srcBackups := filepath.Join(root, "src-backups")
	if err := os.MkdirAll(srcAssets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcBackups, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcAssets, "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcBackups, "b.bin"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(root, "go.db")
	srcSize := int64(1000)
	dbNeed := srcSize + srcSize/4 + 8<<20
	backupNeed := srcSize + 1<<20
	opts := Options{
		AttachmentDir: srcAssets, BackupDir: srcBackups,
		CopyAssets: true, TargetAssetRoot: filepath.Join(root, "target-assets"),
	}
	// 默认 backup-out 与目标同目录/同卷：需求相加。
	needs, err := planDiskNeeds(to, "", opts, srcSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(needs) != 1 {
		t.Fatalf("same-volume needs=%+v want 1 entry", needs)
	}
	if want := dbNeed + backupNeed + 300; needs[0].Bytes != want {
		t.Fatalf("same-volume need=%d want %d (%+v)", needs[0].Bytes, want, needs[0])
	}
	// 不同卷：目标库/备份/资产目标分别计。
	oldVol := diskVolumeKeyFn
	defer func() { diskVolumeKeyFn = oldVol }()
	diskVolumeKeyFn = func(dir string) string {
		s := filepath.ToSlash(dir)
		switch {
		case strings.Contains(s, "/backup-vol"):
			return "b:"
		case strings.Contains(s, "/asset-vol"):
			return "c:"
		default:
			return "a:"
		}
	}
	opts2 := opts
	opts2.TargetAssetRoot = filepath.Join(root, "asset-vol", "target")
	needs, err = planDiskNeeds(to, filepath.Join(root, "backup-vol", "backup.db"), opts2, srcSize)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, n := range needs {
		got[n.Volume] += n.Bytes
	}
	if len(needs) != 3 || got["a:"] != dbNeed || got["b:"] != backupNeed || got["c:"] != 300 {
		t.Fatalf("cross-volume needs=%+v want a=%d b=%d c=300", needs, dbNeed, backupNeed)
	}
	// 注入 disk-free：阈值检查与错误文案。
	oldFree := diskFreeFn
	defer func() { diskFreeFn = oldFree }()
	diskFreeFn = func(string) (uint64, error) { return 100, nil }
	if err := checkDiskNeeds([]diskNeed{{Dir: filepath.Join(root, "need-over"), Volume: "a:", Bytes: 101}}); err == nil || !strings.Contains(err.Error(), "需要约 101") {
		t.Fatalf("disk need over free should fail: %v", err)
	}
	if err := checkDiskNeeds([]diskNeed{{Dir: filepath.Join(root, "need-fit"), Volume: "a:", Bytes: 100}}); err != nil {
		t.Fatalf("disk need equal free should pass: %v", err)
	}
}

// ---- --copy-assets 行为 ----

func TestCopyAssetsCopiesRewritesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []struct {
		name     string
		absolute bool
	}{{"relative", false}, {"absolute", true}} {
		t.Run(mode.name, func(t *testing.T) {
			root, srcDB, srcAssets, srcBackups := prepareCopySource(t, mode.absolute)
			// 未引用源文件：不复制、记入 unmigrated。
			if err := os.WriteFile(filepath.Join(srcAssets, "icons", "orphan-source.bin"), []byte("orphan-src"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcBackups, "backup-assets", "orphan-backup.bin"), []byte("orphan-bkp"), 0o644); err != nil {
				t.Fatal(err)
			}
			before := hashTree(t, root)
			work := t.TempDir()
			to := filepath.Join(work, "go.db")
			targetRoot := filepath.Join(work, "target-assets")
			backupOut := filepath.Join(work, "src-backup.db")
			opts := Options{
				From: srcDB, To: to, Verify: true, CopyAssets: true,
				AttachmentDir: srcAssets, BackupDir: srcBackups,
				TargetAssetRoot: targetRoot, BackupOut: backupOut,
			}
			res, err := Run(ctx, opts)
			if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
				t.Fatalf("copy-assets migrate failed: err=%v res=%+v", err, res)
			}
			if res.Assets == nil || !res.Assets.Enabled {
				t.Fatalf("assets report missing: %+v", res.Assets)
			}
			if res.Assets.TargetAttachmentDir != filepath.Join(targetRoot, "attachments") ||
				res.Assets.TargetBackupDir != filepath.Join(targetRoot, "backups") {
				t.Fatalf("target layout mismatch: %+v", res.Assets)
			}
			if res.Assets.FilesCopied != 5 || res.Assets.FilesReused != 0 || res.Assets.BytesCopied <= 0 {
				t.Fatalf("copied stats unexpected: %+v", res.Assets)
			}
			// 目标文件存在且 sha 一致。
			expectedTargets := map[string]string{
				filepath.Join(targetRoot, "attachments", "ledger-a", "att-1.png"):                  filepath.Join(srcAssets, "ledger-a", "att-1.png"),
				filepath.Join(targetRoot, "attachments", "icons", "cat-1.png"):                     filepath.Join(srcAssets, "icons", "cat-1.png"),
				filepath.Join(targetRoot, "attachments", "icons", "cat-custom.png"):                filepath.Join(srcAssets, "icons", "cat-custom.png"),
				filepath.Join(targetRoot, "attachments", "profile-avatars", "u1", "avatar-u1.png"): filepath.Join(srcAssets, "profile-avatars", "u1", "avatar-u1.png"),
				filepath.Join(targetRoot, "backups", "backup-assets", "b.zip"):                     filepath.Join(srcBackups, "backup-assets", "b.zip"),
			}
			for dst, src := range expectedTargets {
				if mustSHA(t, dst) != mustSHA(t, src) {
					t.Fatalf("target asset %s sha mismatch with source %s", dst, src)
				}
			}
			for _, rel := range []string{
				filepath.Join("attachments", "icons", "orphan-source.bin"),
				filepath.Join("backups", "backup-assets", "orphan-backup.bin"),
			} {
				if _, err := os.Stat(filepath.Join(targetRoot, rel)); !os.IsNotExist(err) {
					t.Fatalf("unreferenced file %s must not be copied", rel)
				}
			}
			unm := map[string]string{}
			for _, u := range res.Assets.Unmigrated {
				unm[u.Kind+":"+u.Path] = u.Reason
			}
			if !strings.Contains(unm["attachments:icons/orphan-source.bin"], "未被 DB 引用") ||
				!strings.Contains(unm["backups:backup-assets/orphan-backup.bin"], "未被 DB 引用") {
				t.Fatalf("unmigrated report missing orphans: %+v", res.Assets.Unmigrated)
			}
			// 源目录/源库只读不变。
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("source tree changed by --copy-assets")
			}
			// DB 路径：相对保持不变；绝对改写为目标根并记录。
			att1 := queryDBString(t, to, `SELECT storage_path FROM attachment_files WHERE id='att-1'`)
			att2 := queryDBString(t, to, `SELECT storage_path FROM attachment_files WHERE id='att-2'`)
			backupPath := queryDBString(t, to, `SELECT storage_path FROM backup_artifacts WHERE id='art-1'`)
			customIcon := queryDBString(t, to, `SELECT custom_icon_path FROM user_category_projection WHERE sync_id='cat-custom'`)
			if !mode.absolute {
				if att1 != "ledger-a/att-1.png" || att2 != "icons/cat-1.png" ||
					backupPath != "backup-assets/b.zip" || customIcon != "icons/cat-custom.png" {
					t.Fatalf("relative paths should stay unchanged: %q %q %q %q", att1, att2, backupPath, customIcon)
				}
				if len(res.Assets.Rewrites) != 0 {
					t.Fatalf("relative mode should not rewrite DB paths: %+v", res.Assets.Rewrites)
				}
			} else {
				wantAtt1 := filepath.Join(targetRoot, "attachments", "ledger-a", "att-1.png")
				wantAtt2 := filepath.Join(targetRoot, "attachments", "icons", "cat-1.png")
				wantBackup := filepath.Join(targetRoot, "backups", "backup-assets", "b.zip")
				wantCustom := filepath.Join(targetRoot, "attachments", "icons", "cat-custom.png")
				if att1 != wantAtt1 || att2 != wantAtt2 || backupPath != wantBackup || customIcon != wantCustom {
					t.Fatalf("absolute paths not rewritten to target root: att1=%q att2=%q backup=%q custom=%q",
						att1, att2, backupPath, customIcon)
				}
				if len(res.Assets.Rewrites) != 4 {
					t.Fatalf("rewrites=%+v want 4", res.Assets.Rewrites)
				}
				for _, rw := range res.Assets.Rewrites {
					if rw.Old == rw.New || rw.Old == "" || rw.New == "" {
						t.Fatalf("bad rewrite record: %+v", rw)
					}
				}
			}

			// 已有目标只读 verify（--copy-assets 时自动使用目标根）。
			vres, err := Run(ctx, Options{
				From: srcDB, To: to, Verify: true, CopyAssets: true,
				AttachmentDir: srcAssets, BackupDir: srcBackups, TargetAssetRoot: targetRoot,
			})
			if err != nil || vres == nil || !vres.OK || vres.Mode != "verify" || vres.Verify == nil || !vres.Verify.OK {
				t.Fatalf("verify-only with copy-assets target roots: err=%v res=%+v", err, vres)
			}
			// 重复运行（目标库删除但资产目标已存在）：幂等复用，不覆盖冲突。
			if err := os.Remove(to); err != nil {
				t.Fatal(err)
			}
			res2, err := Run(ctx, opts)
			if err != nil || res2 == nil || !res2.OK || res2.Assets == nil {
				t.Fatalf("idempotent rerun failed: err=%v res=%+v", err, res2)
			}
			if res2.Assets.FilesCopied != 0 || res2.Assets.FilesReused != 5 {
				t.Fatalf("idempotent rerun stats: %+v", res2.Assets)
			}
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("source tree changed by repeated --copy-assets")
			}
		})
	}
}

func TestCopyAssetsFailuresAndSourceSafety(t *testing.T) {
	ctx := context.Background()
	makeOpts := func(srcDB, srcAssets, srcBackups, to, targetRoot, backupOut string) Options {
		return Options{
			From: srcDB, To: to, Verify: true, CopyAssets: true,
			AttachmentDir: srcAssets, BackupDir: srcBackups,
			TargetAssetRoot: targetRoot, BackupOut: backupOut,
		}
	}
	t.Run("missing_source_then_resume_retry", func(t *testing.T) {
		root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
		work := t.TempDir()
		to := filepath.Join(work, "go.db")
		targetRoot := filepath.Join(work, "target-assets")
		backupOut := filepath.Join(work, "src-backup.db")
		opts := makeOpts(srcDB, srcAssets, srcBackups, to, targetRoot, backupOut)
		customPath := filepath.Join(srcAssets, "icons", "cat-custom.png")
		content := mustRead(t, customPath)
		if err := os.Remove(customPath); err != nil {
			t.Fatal(err)
		}
		before := hashTree(t, root)
		res, err := Run(ctx, opts)
		if err == nil || res == nil || res.OK {
			t.Fatalf("missing source asset should fail: err=%v res=%+v", err, res)
		}
		if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
			t.Fatalf("target db must not be published after asset failure")
		}
		if _, statErr := os.Stat(to + ".etl-tmp"); statErr != nil {
			t.Fatalf("temp db should be retained for resume: %v", statErr)
		}
		if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
			t.Fatalf("source changed on failed copy")
		}
		// 修复源文件后 --resume 续跑（表已复制完，资产复制重入）。
		if err := os.WriteFile(customPath, content, 0o644); err != nil {
			t.Fatal(err)
		}
		opts.Resume = true
		res, err = Run(ctx, opts)
		if err != nil || res == nil || !res.OK || !res.Resumed || res.Verify == nil || !res.Verify.OK {
			t.Fatalf("resume after asset failure failed: err=%v res=%+v", err, res)
		}
		if _, err := os.Stat(filepath.Join(targetRoot, "attachments", "icons", "cat-custom.png")); err != nil {
			t.Fatalf("recovered asset missing: %v", err)
		}
	})
	t.Run("target_conflict_rejected", func(t *testing.T) {
		root, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
		work := t.TempDir()
		to := filepath.Join(work, "go.db")
		targetRoot := filepath.Join(work, "target-assets")
		backupOut := filepath.Join(work, "src-backup.db")
		conflictPath := filepath.Join(targetRoot, "attachments", "icons", "cat-1.png")
		if err := os.MkdirAll(filepath.Dir(conflictPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(conflictPath, []byte("conflict"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := hashTree(t, root)
		res, err := Run(ctx, makeOpts(srcDB, srcAssets, srcBackups, to, targetRoot, backupOut))
		if err == nil || res == nil || res.OK {
			t.Fatalf("target conflict should fail: err=%v res=%+v", err, res)
		}
		if !strings.Contains(err.Error(), "内容不同") && !strings.Contains(err.Error(), "拒绝覆盖") {
			t.Fatalf("error should explain conflict: %v", err)
		}
		if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
			t.Fatalf("target db must not be published")
		}
		if got := string(mustRead(t, conflictPath)); got != "conflict" {
			t.Fatalf("conflicting target file overwritten: %q", got)
		}
		if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
			t.Fatalf("source changed on conflict")
		}
	})
	t.Run("source_sha_mismatch", func(t *testing.T) {
		_, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
		work := t.TempDir()
		to := filepath.Join(work, "go.db")
		// 与 DB size 相同但内容不同，覆盖 sha256 校验分支。
		if err := os.WriteFile(filepath.Join(srcAssets, "ledger-a", "att-1.png"), []byte("0123456789abcdef"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Run(ctx, makeOpts(srcDB, srcAssets, srcBackups, to,
			filepath.Join(work, "target-assets"), filepath.Join(work, "src-backup.db")))
		if err == nil || res == nil || res.OK || !strings.Contains(err.Error(), "sha256") {
			t.Fatalf("sha mismatch should fail with sha256 error: err=%v res=%+v", err, res)
		}
		if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
			t.Fatalf("target db must not be published")
		}
	})
	t.Run("missing_source_dir", func(t *testing.T) {
		_, srcDB, _, srcBackups := prepareCopySource(t, false)
		work := t.TempDir()
		to := filepath.Join(work, "go.db")
		res, err := Run(ctx, makeOpts(srcDB, "", srcBackups, to,
			filepath.Join(work, "target-assets"), filepath.Join(work, "src-backup.db")))
		if err == nil || res == nil || res.OK || !strings.Contains(err.Error(), "源资产目录") {
			t.Fatalf("missing source dir should fail: err=%v res=%+v", err, res)
		}
		if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
			t.Fatalf("target db must not be published")
		}
	})
	t.Run("target_root_overlaps_source", func(t *testing.T) {
		_, srcDB, srcAssets, srcBackups := prepareCopySource(t, false)
		work := t.TempDir()
		to := filepath.Join(work, "go.db")
		res, err := Run(ctx, makeOpts(srcDB, srcAssets, srcBackups, to,
			filepath.Join(srcAssets, "copy-root"), filepath.Join(work, "src-backup.db")))
		if err == nil || res == nil || res.OK || !strings.Contains(err.Error(), "重叠") {
			t.Fatalf("overlapping target root should fail: err=%v res=%+v", err, res)
		}
		if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
			t.Fatalf("target db must not be published")
		}
	})
}

func TestNoCopyAssetsInPlaceMode(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		absolute bool
	}{{"relative", false}, {"absolute", true}} {
		t.Run(tc.name, func(t *testing.T) {
			root, srcDB, srcAssets, srcBackups := prepareCopySource(t, tc.absolute)
			before := hashTree(t, root)
			work := t.TempDir()
			to := filepath.Join(work, "go.db")
			backupOut := filepath.Join(work, "src-backup.db")
			res, err := Run(ctx, Options{
				From: srcDB, To: to, Verify: true,
				AttachmentDir: srcAssets, BackupDir: srcBackups, BackupOut: backupOut,
			})
			if err != nil || res == nil || !res.OK || res.Verify == nil || !res.Verify.OK {
				t.Fatalf("in-place migrate failed: err=%v res=%+v", err, res)
			}
			if res.Assets != nil {
				t.Fatalf("no --copy-assets should not produce asset copy report: %+v", res.Assets)
			}
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("in-place migrate modified source assets/db")
			}
			if _, err := os.Stat(filepath.Join(work, "assets")); !os.IsNotExist(err) {
				t.Fatalf("no implicit assets dir should be created without --copy-assets")
			}
			att1 := queryDBString(t, to, `SELECT storage_path FROM attachment_files WHERE id='att-1'`)
			want := "ledger-a/att-1.png"
			if tc.absolute {
				want = filepath.Join(srcAssets, "ledger-a", "att-1.png")
			}
			if att1 != want {
				t.Fatalf("storage_path changed in-place: got %q want %q", att1, want)
			}
			rep, err := Verify(ctx, srcDB, to, VerifyOptions{AttachmentDir: srcAssets, BackupDir: srcBackups})
			if err != nil || rep == nil || !rep.OK {
				t.Fatalf("verify with source roots failed: err=%v errors=%v", err, rep.Errors)
			}
			rep, err = Verify(ctx, srcDB, to, VerifyOptions{})
			if err != nil || rep == nil || rep.OK {
				t.Fatalf("verify without dirs should fail closed: err=%v rep=%+v", err, rep)
			}
		})
	}
}

func TestCopyRunAssetsIdempotentOnRewrittenDB(t *testing.T) {
	ctx := context.Background()
	root, srcDB, srcAssets, srcBackups := prepareCopySource(t, true)
	work := t.TempDir()
	goDB := filepath.Join(work, "go.db")
	targetRoot := filepath.Join(work, "out-assets")
	if res, err := Run(ctx, Options{
		From: srcDB, To: goDB, BackupOut: filepath.Join(work, "bak.db"),
		AttachmentDir: srcAssets, BackupDir: srcBackups,
	}); err != nil || !res.OK {
		t.Fatalf("prepare absolute go db: %v %+v", err, res)
	}
	before := hashTree(t, root)
	layout, err := resolveAssetCopyLayout(goDB, Options{
		CopyAssets: true, TargetAssetRoot: targetRoot,
		AttachmentDir: srcAssets, BackupDir: srcBackups,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, goDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rep1, err := copyRunAssets(ctx, st.DB(), Options{}, layout)
	if err != nil || rep1 == nil || rep1.FilesCopied != 5 || len(rep1.Rewrites) != 4 {
		t.Fatalf("first copyRunAssets: err=%v rep=%+v", err, rep1)
	}
	// 模拟失败后续跑：DB 里的绝对路径已改写到目标根，再次调用应识别已改写路径并复用文件。
	rep2, err := copyRunAssets(ctx, st.DB(), Options{}, layout)
	if err != nil || rep2 == nil || rep2.FilesCopied != 0 || rep2.FilesReused != 5 || len(rep2.Rewrites) != 0 {
		t.Fatalf("second copyRunAssets on rewritten db: err=%v rep=%+v", err, rep2)
	}
	got := queryDBString(t, goDB, `SELECT storage_path FROM attachment_files WHERE id='att-1'`)
	if want := filepath.Join(targetRoot, "attachments", "ledger-a", "att-1.png"); got != want {
		t.Fatalf("rewritten path changed on retry: got %q want %q", got, want)
	}
	if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("source tree changed by copyRunAssets retry")
	}
}
