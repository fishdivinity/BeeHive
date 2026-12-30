package etl

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

//go:embed reverse_schema.sql
var reverseSchemaSQL string

// reverseQueryer 让源库读取既可直接走 *sql.DB，也可在同一只读事务上执行，
// 保证反向导出与校验看到同一份 WAL 快照。
type reverseQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ReverseOptions 是反向导出（Go → 上游 Python schema）参数。
type ReverseOptions struct {
	From                 string
	To                   string
	Verify               bool
	ReportPath           string
	AttachmentDir        string
	BackupDir            string
	Sample               int
	AllowUncheckedAssets bool
	Logf                 func(format string, args ...any)
}

func (o *ReverseOptions) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

// LossItem 是反向导出无法由上游 schema 承载的数据项。
type LossItem struct {
	Kind   string `json:"kind"` // 取值：table | column
	Table  string `json:"table"`
	Column string `json:"column,omitempty"`
	Rows   int64  `json:"rows"`
	Reason string `json:"reason"`
}

// LossReport 是 Go→Python 反向导出的损失清单（不静默丢数据）。
type LossReport struct {
	GeneratedAt string     `json:"generated_at"`
	Items       []LossItem `json:"items"`
	Notes       []string   `json:"notes,omitempty"`
}

// splitSQLStatements 按语句结尾分号拆分 DDL（DDL 内无带分号的字符串字面量）。
func splitSQLStatements(script string) []string {
	var out []string
	for chunk := range strings.SplitSeq(script, ";\n") {
		s := strings.TrimSpace(chunk)
		if s == "" {
			continue
		}
		s = strings.TrimSuffix(s, ";")
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func execScript(ctx context.Context, db *sql.DB, script string) error {
	return execStatements(ctx, db, splitSQLStatements(script))
}

func execStatements(ctx context.Context, db *sql.DB, stmts []string) error {
	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			preview := stmt
			if len(preview) > 120 {
				preview = preview[:120]
			}
			return fmt.Errorf("执行 schema 语句失败（%.120s）：%w", preview, err)
		}
	}
	return nil
}

// splitReverseSchema 把内嵌 schema 分为表 DDL 与索引 DDL：先建表复制数据，
// 再建 93 条显式索引，避免反向大批量插入时逐行维护所有索引。
func splitReverseSchema(script string) (tables, indexes []string) {
	for _, stmt := range splitSQLStatements(script) {
		up := strings.ToUpper(strings.TrimSpace(stmt))
		if strings.HasPrefix(up, "CREATE INDEX") || strings.HasPrefix(up, "CREATE UNIQUE INDEX") {
			indexes = append(indexes, stmt)
		} else {
			tables = append(tables, stmt)
		}
	}
	return tables, indexes
}

// RunReverse 执行 Go→Python 反向导出；目标已存在且 --verify 时只做反向校验。
func RunReverse(ctx context.Context, opts ReverseOptions) (*Result, error) {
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
	absFrom, _ := filepath.Abs(opts.From)
	absTo, _ := filepath.Abs(opts.To)
	res.Source, res.Target = absFrom, absTo
	if absFrom == absTo {
		return setErr(errors.New("--from 与 --to 不能是同一个文件"))
	}
	goDB, err := OpenReadOnly(absFrom)
	if err != nil {
		return setErr(err)
	}
	defer func() { _ = goDB.Close() }()
	version, err := schemaVersionReadOnly(ctx, goDB)
	if err != nil {
		return setErr(fmt.Errorf("--reverse-export 的 --from 必须是 Go 库：%w", err))
	}
	if version != store.SchemaVersion() {
		return setErr(fmt.Errorf("--from Go 库 schema 版本=%d，本工具支持 %d", version, store.SchemaVersion()))
	}
	// 所有源表读取共享同一只读事务，避免逐表 autocommit 跨不同提交时点。
	srcTx, err := goDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return setErr(fmt.Errorf("开启源库只读快照：%w", err))
	}
	defer func() { _ = srcTx.Rollback() }()

	if _, statErr := os.Stat(absTo); statErr == nil {
		if opts.Verify {
			rep, err := verifyReverse(ctx, srcTx, absTo, opts)
			res.Mode = "reverse-verify"
			res.Verify = rep
			res.FinishedAt = store.FormatTime(time.Now())
			res.ElapsedMs = time.Since(start).Milliseconds()
			if err != nil {
				res.Error = err.Error()
				return res, err
			}
			if rep != nil && rep.OK {
				res.OK = true
				return res, nil
			}
			err = errors.New("反向导出校验失败")
			res.Error = err.Error()
			return res, err
		}
		return setErr(fmt.Errorf("反向导出目标已存在：%s", absTo))
	}

	tmpPath := absTo + ".etl-tmp"
	_ = os.Remove(tmpPath)
	_ = os.Remove(tmpPath + "-wal")
	_ = os.Remove(tmpPath + "-shm")
	if err := os.MkdirAll(filepath.Dir(absTo), 0o770); err != nil {
		return setErr(err)
	}
	pyDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(tmpPath))
	if err != nil {
		return setErr(err)
	}
	defer func() { _ = pyDB.Close() }()
	tableStmts, indexStmts := splitReverseSchema(reverseSchemaSQL)
	if err := execStatements(ctx, pyDB, tableStmts); err != nil {
		return setErr(err)
	}
	if _, err := pyDB.ExecContext(ctx, `INSERT INTO alembic_version(version_num) VALUES (?)`, ExpectedAlembicRevision); err != nil {
		return setErr(fmt.Errorf("写 alembic_version：%w", err))
	}

	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		n, err := copyReverseTable(ctx, srcTx, pyDB, spec, 2000)
		if err != nil {
			return setErr(fmt.Errorf("反向导出表 %s 失败：%w", spec.Target, err))
		}
		res.Tables = append(res.Tables, TableResult{Source: spec.Target, Target: spec.Source, Rows: n, Done: true})
		if n > 0 {
			opts.logf("反向 %s → %s：%d 行", spec.Target, spec.Source, n)
		}
	}
	// ws_relay_frames 在上游 schema 中存在但不承载数据。
	for _, spec := range Tables {
		if spec.Skip {
			res.Tables = append(res.Tables, TableResult{Source: spec.Target, Target: spec.Source, Skipped: true, SkipReason: spec.SkipReason})
		}
	}
	if err := execStatements(ctx, pyDB, indexStmts); err != nil {
		return setErr(fmt.Errorf("创建反向索引：%w", err))
	}
	loss, err := buildLossReport(ctx, srcTx, absTo)
	if err != nil {
		return setErr(err)
	}
	res.LossReport = loss

	if opts.Verify {
		rep, err := verifyReverse(ctx, srcTx, tmpPath, opts)
		res.Verify = rep
		if err != nil || rep == nil || !rep.OK {
			if err == nil {
				err = errors.New("反向导出校验失败，临时库保留")
			}
			return setErr(err)
		}
	}
	_ = pyDB.Close()
	if err := os.Rename(tmpPath, absTo); err != nil {
		return setErr(fmt.Errorf("替换反向导出目标：%w", err))
	}
	res.Mode = "reverse-export"
	res.OK = true
	res.FinishedAt = store.FormatTime(time.Now())
	res.ElapsedMs = time.Since(start).Milliseconds()
	opts.logf("反向导出完成：%s（%d ms）", absTo, res.ElapsedMs)
	return res, nil
}

// copyReverseTable 把 Go 表按 Pairs.Target → Pairs.Source 写回上游 schema。
func copyReverseTable(ctx context.Context, goDB reverseQueryer, pyDB *sql.DB, spec *TableSpec, batchSize int) (int64, error) {
	goCols := make([]string, len(spec.Pairs))
	pyCols := make([]string, len(spec.Pairs))
	for i, p := range spec.Pairs {
		goCols[i] = p.Target
		pyCols[i] = p.Source
	}
	// Go 的 sync_cursors 无自增 id；上游 id 由 SQLite 自动分配。
	rows, err := goDB.QueryContext(ctx, `SELECT `+quoteList(goCols)+` FROM `+quoteIdent(spec.Target)+` ORDER BY `+quoteList(spec.TargetPK))
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	ph := make([]string, len(pyCols))
	for i := range ph {
		ph[i] = "?"
	}
	insertSQL := `INSERT INTO ` + quoteIdent(spec.Source) + ` (` + quoteList(pyCols) + `) VALUES (` + strings.Join(ph, ", ") + `)`
	stmt, err := pyDB.PrepareContext(ctx, insertSQL)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stmt.Close() }()
	var n int64
	raw := make([]any, len(goCols))
	ptrs := make([]any, len(goCols))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	tx, err := pyDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	commit := false
	defer func() {
		if !commit {
			_ = tx.Rollback()
		}
	}()
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		vals := make([]any, len(spec.Pairs))
		for i, p := range spec.Pairs {
			v, err := transformValue(p.Kind, raw[i], spec.Target+"."+p.Target)
			if err != nil {
				return n, err
			}
			vals[i] = v
		}
		if _, err := tx.StmtContext(ctx, stmt).ExecContext(ctx, vals...); err != nil {
			return n, fmt.Errorf("写入 %s：%w", spec.Source, err)
		}
		n++
		if n%int64(batchSize) == 0 {
			if err := tx.Commit(); err != nil {
				return n, err
			}
			tx, err = pyDB.BeginTx(ctx, nil)
			if err != nil {
				return n, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	commit = true
	return n, nil
}

func tableRowCount(ctx context.Context, db reverseQueryer, table string) (int64, error) {
	exists, err := tableExists(ctx, db, table)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func buildLossReport(ctx context.Context, goDB reverseQueryer, target string) (*LossReport, error) {
	rep := &LossReport{GeneratedAt: store.FormatTime(time.Now())}
	reasons := map[string]string{
		"entity":            "Go 派生的实体最新状态镜像，可由 sync_changes 最新事件重建；上游无此表",
		"seq_counter":       "Go 变更序号计数器，可由 MAX(sync_changes.change_id) 重建；上游用自增主键",
		"schema_migrations": "Go 迁移历史，上游由 alembic_version 表达",
		"etl_run":           "ETL 运行状态（Go 运维表），不属于业务数据",
		"etl_progress":      "ETL 断点进度（Go 运维表），不属于业务数据",
	}
	for _, table := range GoOnlyTables {
		n, err := tableRowCount(ctx, goDB, table)
		if err != nil {
			return nil, err
		}
		rep.Items = append(rep.Items, LossItem{Kind: "table", Table: table, Rows: n, Reason: reasons[table]})
	}
	for _, d := range DroppedColumns {
		n, err := tableRowCount(ctx, goDB, d.Table)
		if err != nil {
			return nil, err
		}
		rep.Items = append(rep.Items, LossItem{Kind: "column", Table: d.Table, Column: d.Column, Rows: n, Reason: d.Reason})
	}
	// 任何 manifest 之外的 Go 表都要显式列出，不静默丢弃。
	rows, err := goDB.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, spec := range Tables {
		if spec.Target != "" {
			known[spec.Target] = true
		}
	}
	for _, t := range GoOnlyTables {
		known[t] = true
	}
	var unknown []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	_ = rows.Close()
	sort.Strings(unknown)
	for _, name := range unknown {
		n, _ := tableRowCount(ctx, goDB, name)
		rep.Items = append(rep.Items, LossItem{Kind: "table", Table: name, Rows: n, Reason: "不在反向映射清单中的 Go 表"})
	}
	rep.Notes = append(rep.Notes,
		"entity/seq_counter 是可重建的派生/运维状态；alembic_version 写入 "+ExpectedAlembicRevision+"。",
		"sync_cursors.id 自增值不保留（Go 表无该列，上游按唯一键访问，id 仅作代理主键）。",
		"ws_relay_frames 为空表（临时中继帧不迁移）。",
		"附件/备份文件不搬运，storage_path 原样写回，文件清单校验请使用 --verify。",
	)
	_ = target
	return rep, nil
}

// verifyReverse 比较 Go 源库与反向导出的 Python schema 库（Pairs.Target ↔ Pairs.Source）。
func verifyReverse(ctx context.Context, goDB reverseQueryer, pyPath string, opts ReverseOptions) (*VerifyReport, error) {
	rep := &VerifyReport{OK: true, Direction: "go->python", GeneratedAt: store.FormatTime(time.Now())}
	pyDB, err := OpenReadOnly(pyPath)
	if err != nil {
		return rep, err
	}
	defer func() { _ = pyDB.Close() }()
	rev, err := querySingleString(ctx, pyDB, `SELECT version_num FROM alembic_version LIMIT 1`)
	if err != nil {
		return rep, fmt.Errorf("读反向目标 alembic_version：%w", err)
	}
	rep.check("target.alembic_version", rev == ExpectedAlembicRevision, fmt.Sprintf("alembic_version=%q", rev))
	// 结构基线：reverse_schema.sql（全部表/列/索引/UNIQUE/FK/CHECK）。
	expectedSchema, err := reverseSchemaBaseline(ctx)
	if err != nil {
		return rep, fmt.Errorf("构建反向 schema 基线：%w", err)
	}
	actualSchema, err := loadSchemaSnapshot(ctx, pyDB)
	if err != nil {
		return rep, fmt.Errorf("读取反向目标结构：%w", err)
	}
	applySchemaComparison(rep, expectedSchema, actualSchema, "reverse")
	for _, spec := range Tables {
		exists, err := tableExists(ctx, pyDB, spec.Source)
		if err != nil {
			return rep, err
		}
		if !exists {
			rep.check("target.table."+spec.Source, false, "反向目标缺表")
		}
	}
	var jsonSpecs []jsonColumnSpec
	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		for _, p := range spec.Pairs {
			if p.Kind.validatesJSON() {
				jsonSpecs = append(jsonSpecs, jsonColumnSpec{
					Table: spec.Source, Column: p.Source, AllowEmpty: p.Kind == KJSONText,
				})
			}
		}
	}
	checkJSONValidity(ctx, pyDB, jsonSpecs, rep)
	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		tv, err := compareReverseTable(ctx, goDB, pyDB, spec, opts.Sample)
		if err != nil {
			return rep, fmt.Errorf("反向校验表 %s：%w", name, err)
		}
		rep.Tables = append(rep.Tables, tv)
		rep.check("table."+spec.Source, tv.OK && tv.SourceRows == tv.TargetRows,
			fmt.Sprintf("go=%d python=%d mismatches=%d", tv.SourceRows, tv.TargetRows, tv.Mismatches))
	}
	// 反向目标不得残留数据在 ws_relay_frames。
	var n int64
	_ = pyDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ws_relay_frames`).Scan(&n)
	rep.check("table.ws_relay_frames_empty", n == 0, fmt.Sprintf("rows=%d", n))

	// 反向目标自身外键一致。
	rows, err := pyDB.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err == nil {
		v := 0
		for rows.Next() {
			v++
		}
		_ = rows.Close()
		rep.check("foreign_keys.python_target", v == 0, fmt.Sprintf("violations=%d", v))
	}
	verifyAssets(ctx, pyDB, VerifyOptions{
		AttachmentDir:        opts.AttachmentDir,
		BackupDir:            opts.BackupDir,
		Sample:               opts.Sample,
		AllowUncheckedAssets: opts.AllowUncheckedAssets,
		Logf:                 opts.Logf,
	}, rep)
	return rep, nil
}

func compareReverseTable(ctx context.Context, goDB reverseQueryer, pyDB *sql.DB, spec *TableSpec, sample int) (TableVerify, error) {
	tv := TableVerify{Source: spec.Target, Target: spec.Source, OK: true}
	if sample > 0 {
		tv.Sampled = true
	}
	if err := goDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(spec.Target)).Scan(&tv.SourceRows); err != nil {
		return tv, err
	}
	if err := pyDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(spec.Source)).Scan(&tv.TargetRows); err != nil {
		return tv, err
	}
	goCols := make([]string, len(spec.Pairs))
	pyCols := make([]string, len(spec.Pairs))
	for i, p := range spec.Pairs {
		goCols[i] = p.Target
		pyCols[i] = p.Source
	}
	goPK := spec.TargetPK
	pyPK := make([]string, len(spec.Pairs))
	_ = pyPK
	// 反向目标分页键：按 Pairs 中 TargetPK 对应的源列顺序。
	pyPK = pyPK[:0]
	targetToSource := map[string]string{}
	for _, p := range spec.Pairs {
		targetToSource[p.Target] = p.Source
	}
	for _, t := range goPK {
		pyPK = append(pyPK, targetToSource[t])
	}
	limitClause := ""
	if sample > 0 {
		limitClause = ` LIMIT ` + fmt.Sprintf("%d", sample)
	}
	goRows, err := goDB.QueryContext(ctx, `SELECT `+quoteList(goCols)+` FROM `+quoteIdent(spec.Target)+` ORDER BY `+quoteList(goPK)+limitClause)
	if err != nil {
		return tv, err
	}
	defer func() { _ = goRows.Close() }()
	pyRows, err := pyDB.QueryContext(ctx, `SELECT `+quoteList(pyCols)+` FROM `+quoteIdent(spec.Source)+` ORDER BY `+quoteList(pyPK)+limitClause)
	if err != nil {
		return tv, err
	}
	defer func() { _ = pyRows.Close() }()
	read := func(rows *sql.Rows, n int) ([]any, error) {
		raw := make([]any, n)
		ptrs := make([]any, n)
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		return raw, nil
	}
	var gr, pr []any
	advG := func() error {
		if goRows.Next() {
			var err error
			gr, err = read(goRows, len(goCols))
			return err
		}
		gr = nil
		return goRows.Err()
	}
	advP := func() error {
		if pyRows.Next() {
			var err error
			pr, err = read(pyRows, len(pyCols))
			return err
		}
		pr = nil
		return pyRows.Err()
	}
	if err := advG(); err != nil {
		return tv, err
	}
	if err := advP(); err != nil {
		return tv, err
	}
	kinds := pkKinds(spec)
	note := func(format string, args ...any) {
		tv.Mismatches++
		tv.OK = false
		if len(tv.Notes) < 20 {
			tv.Notes = append(tv.Notes, fmt.Sprintf(format, args...))
		}
	}
	for gr != nil || pr != nil {
		switch {
		case gr == nil:
			note("python 多出一行")
			if err := advP(); err != nil {
				return tv, err
			}
		case pr == nil:
			note("python 缺少一行")
			if err := advG(); err != nil {
				return tv, err
			}
		default:
			// 两边的列顺序一致（goCols[i] 对应 pyCols[i]），主键列位置由 TargetPK 决定。
			gpk := make([]any, len(goPK))
			ppk := make([]any, len(goPK))
			for i, tname := range goPK {
				for j, p := range spec.Pairs {
					if p.Target == tname {
						gpk[i] = gr[j]
						ppk[i] = pr[j]
					}
				}
			}
			cmp, err := comparePK(gpk, ppk, kinds)
			if err != nil {
				return tv, err
			}
			if cmp < 0 {
				note("python 缺少主键 %s", keyDisplay(gpk))
				if err := advG(); err != nil {
					return tv, err
				}
				continue
			}
			if cmp > 0 {
				note("python 多出主键 %s", keyDisplay(ppk))
				if err := advP(); err != nil {
					return tv, err
				}
				continue
			}
			for j, p := range spec.Pairs {
				gv, err := canonicalValue(p.Kind, gr[j])
				if err != nil {
					note("主键 %s 列 %s Go 值非法：%v", keyDisplay(gpk), p.Target, err)
					continue
				}
				pv, err := canonicalValue(p.Kind, pr[j])
				if err != nil {
					note("主键 %s 列 %s Python 目标值非法：%v", keyDisplay(gpk), p.Source, err)
					continue
				}
				if gv != pv {
					note("主键 %s 列 %s 不一致：go=%s python=%s", keyDisplay(gpk), p.Source, gv, pv)
				}
			}
			if err := advG(); err != nil {
				return tv, err
			}
			if err := advP(); err != nil {
				return tv, err
			}
		}
	}
	if !tv.Sampled && tv.SourceRows != tv.TargetRows {
		tv.OK = false
		note("行数不一致：go=%d python=%d", tv.SourceRows, tv.TargetRows)
	}
	return tv, nil
}

// WriteJSON 把任意报告写成带缩进的 JSON 文件。
func WriteJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			return err
		}
	}
	return os.WriteFile(path, raw, 0o644)
}

// LossReportPath 返回反向导出的默认 loss report 路径。
func LossReportPath(target string) string { return target + ".loss.json" }
