// Command beecount-cloud-migrate 把 BeeCount Cloud 服务（alembic head
// 0031_github_community）的 SQLite 库迁到 Go 的 schema，支持 --verify 独立校验、
// --resume 断点续跑与 --reverse-export 回滚导出。纯 Go 读取 SQLite 文件，不依赖
// Python 运行时，也不修改/移动源库与源附件目录。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/fishdivinity/beehive/internal/etl"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("beecount-cloud-migrate", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "正向迁移只接受 BeeCount Cloud %s（Alembic %s）的 SQLite 源库；PostgreSQL 源与其他版本会明确拒绝，不提供向下兼容或自动升级。\n",
			etl.BaselineCloudRelease, etl.ExpectedAlembicRevision)
		fs.PrintDefaults()
	}
	from := fs.String("from", "", "源库路径（迁移时为 BeeCount Cloud SQLite；--reverse-export 时为 Go SQLite）")
	to := fs.String("to", "", "目标库路径（迁移时为 Go 新库；--reverse-export 时为 BeeCount Cloud schema 新库）")
	verify := fs.Bool("verify", false, "迁移后在临时库上校验；目标已存在时只做只读校验（默认拒绝：需提供 --attachment-dir 与 --backup-dir，或用 --allow-unchecked-assets 放行）")
	backupOut := fs.String("backup-out", "", "迁移前源库一致性备份路径（默认 <to>.source-backup.db）")
	attachmentDir := fs.String("attachment-dir", "", "附件资产根（校验 storage_path/头像/自定义图标；--copy-assets 时为源目录）")
	backupDir := fs.String("backup-dir", "", "备份产物根（校验 backup_artifacts 文件；--copy-assets 时为源目录）")
	batchSize := fs.Int("batch-size", 2000, "每批行数（每批一个目标事务并记录断点）")
	resume := fs.Bool("resume", false, "从上次保留的 <to>.etl-tmp 继续（校验源指纹/工具版本/批大小）")
	sourceRunningOK := fs.Bool("source-running-ok", false, "显式允许源库存在未 checkpoint 的 WAL（默认拒绝）")
	copyAssets := fs.Bool("copy-assets", false, "复制 DB 引用的附件/备份/头像/自定义图标到目标资产根并改写绝对路径（源只读；已有目标校验时复用同一目标根）")
	targetAssetRoot := fs.String("target-asset-root", "", "配合 --copy-assets 的资产目标根（默认 <--to 所在目录>/assets；其下 attachments/ 与 backups/）")
	allowUncheckedAssets := fs.Bool("allow-unchecked-assets", false, "verify 允许在缺少 --attachment-dir/--backup-dir 时跳过相对资产检查（默认拒绝）")
	sample := fs.Int("sample", 0, "verify 每表只比对前 N 行（0=全量）")
	reportPath := fs.String("report", "", "把完整结果写为 JSON 报告")
	reverse := fs.Bool("reverse-export", false, "反向导出：Go 库 → 上游 Python schema（回滚用）")
	quiet := fs.Bool("quiet", false, "不输出进度日志")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if *reverse && *copyAssets {
		fmt.Fprintln(os.Stderr, "--copy-assets 仅用于正向迁移（--reverse-export 不复制资产）")
		return 2
	}
	logf := func(format string, a ...any) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, "[beecount-cloud-migrate] "+format+"\n", a...)
		}
	}
	ctx := context.Background()
	var (
		res *etl.Result
		err error
	)
	if *reverse {
		res, err = etl.RunReverse(ctx, etl.ReverseOptions{
			From: *from, To: *to, Verify: *verify, ReportPath: *reportPath,
			AttachmentDir: *attachmentDir, BackupDir: *backupDir, Logf: logf,
			Sample: *sample, AllowUncheckedAssets: *allowUncheckedAssets,
		})
		if res != nil && res.LossReport != nil && *to != "" {
			if werr := etl.WriteJSON(etl.LossReportPath(*to), res.LossReport); werr != nil {
				logf("写 loss report 失败：%v", werr)
				if err == nil {
					err = werr
				}
			}
		}
	} else {
		res, err = etl.Run(ctx, etl.Options{
			From: *from, To: *to, Verify: *verify, BackupOut: *backupOut,
			AttachmentDir: *attachmentDir, BackupDir: *backupDir, BatchSize: *batchSize,
			Resume: *resume, SourceRunningOK: *sourceRunningOK, CopyAssets: *copyAssets,
			TargetAssetRoot: *targetAssetRoot, AllowUncheckedAssets: *allowUncheckedAssets,
			Sample: *sample, ReportPath: *reportPath, Logf: logf,
		})
	}
	if *reportPath != "" && res != nil {
		if werr := etl.WriteJSON(*reportPath, res); werr != nil {
			fmt.Fprintf(os.Stderr, "write report: %v\n", werr)
			if err == nil {
				err = werr
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAILED: %v\n", err)
		return 1
	}
	if res != nil {
		fmt.Printf("OK mode=%s elapsed_ms=%d\n", res.Mode, res.ElapsedMs)
	}
	return 0
}
