package etl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/security"
	"github.com/fishdivinity/beehive/internal/store"
)

// CheckResult 是单条不变量的结论。
type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// TableVerify 是一张表逐行比对的结果。
type TableVerify struct {
	Source     string   `json:"source"`
	Target     string   `json:"target"`
	SourceRows int64    `json:"source_rows"`
	TargetRows int64    `json:"target_rows"`
	Mismatches int      `json:"mismatches"`
	OK         bool     `json:"ok"`
	Sampled    bool     `json:"sampled,omitempty"`
	Notes      []string `json:"notes,omitempty"`
}

// VerifyReport 是 --verify 的 JSON 输出。
type VerifyReport struct {
	OK          bool          `json:"ok"`
	Direction   string        `json:"direction"`
	GeneratedAt string        `json:"generated_at,omitempty"`
	Checks      []CheckResult `json:"checks"`
	Tables      []TableVerify `json:"tables"`
	Errors      []string      `json:"errors,omitempty"`
	Notes       []string      `json:"notes,omitempty"`
}

// VerifyOptions 控制校验范围。
type VerifyOptions struct {
	AttachmentDir        string
	BackupDir            string
	Sample               int // >0 时每表只比对前 N 行；0 为全量
	AllowUncheckedAssets bool
	// AssetRootMaps 只用于 --copy-assets：源库保留旧绝对路径，目标库已改写到
	// 新根；比较路径列时把目标根前缀映射回源根后比较（不改变对外报告）。
	AssetRootMaps []AssetRootMap
	Logf          func(format string, args ...any)
}

// AssetRootMap 是 --copy-assets 的源/目标资产根映射。
type AssetRootMap struct {
	SourceRoot string
	TargetRoot string
}

func mapTargetPathForCompare(table, col, raw string, maps []AssetRootMap) string {
	switch table + ":" + col {
	case "attachment_files:storage_path", "backup_artifacts:storage_path", "user_category_projection:custom_icon_path":
	default:
		return raw
	}
	if raw == "" || !filepath.IsAbs(raw) {
		return raw
	}
	for _, m := range maps {
		if m.SourceRoot == "" || m.TargetRoot == "" {
			continue
		}
		if rel, ok := relWithinRoot(m.TargetRoot, raw); ok {
			return filepath.Join(m.SourceRoot, rel)
		}
	}
	return raw
}

func (r *VerifyReport) check(name string, ok bool, detail string) {
	r.Checks = append(r.Checks, CheckResult{Name: name, OK: ok, Detail: detail})
	if !ok {
		r.OK = false
		r.Errors = append(r.Errors, name+": "+detail)
	}
}

// Verify 对迁移后的 Go 目标库做独立只读校验。
func Verify(ctx context.Context, fromPython, toGo string, opts VerifyOptions) (*VerifyReport, error) {
	rep := &VerifyReport{OK: true, Direction: "python->go", GeneratedAt: store.FormatTime(time.Now())}
	src, err := OpenReadOnly(fromPython)
	if err != nil {
		return rep, err
	}
	defer func() { _ = src.Close() }()
	dst, err := OpenReadOnly(toGo)
	if err != nil {
		return rep, err
	}
	defer func() { _ = dst.Close() }()

	// 1) 结构。
	rev, err := querySingleString(ctx, src, `SELECT version_num FROM alembic_version LIMIT 1`)
	if err != nil {
		return rep, fmt.Errorf("读源 alembic_version：%w", err)
	}
	rep.check("source.alembic_version", rev == ExpectedAlembicRevision,
		fmt.Sprintf("alembic_version=%q（期望 %q）", rev, ExpectedAlembicRevision))

	targetVersion, err := schemaVersionReadOnly(ctx, dst)
	if err != nil {
		return rep, fmt.Errorf("读目标 schema_migrations：%w", err)
	}
	rep.check("target.schema_version", targetVersion == store.SchemaVersion(),
		fmt.Sprintf("schema_migrations 最大版本=%d（期望 %d）", targetVersion, store.SchemaVersion()))

	// 结构基线：fresh store.Migrate 得到的 Go schema（不套上游索引名）。
	expectedSchema, err := goSchemaBaseline(ctx)
	if err != nil {
		return rep, fmt.Errorf("构建 Go schema 基线：%w", err)
	}
	actualSchema, err := loadSchemaSnapshot(ctx, dst)
	if err != nil {
		return rep, fmt.Errorf("读取目标结构：%w", err)
	}
	applySchemaComparison(rep, expectedSchema, actualSchema, "forward")

	for _, spec := range Tables {
		if spec.Skip {
			continue
		}
		exists, err := tableExists(ctx, dst, spec.Target)
		if err != nil {
			return rep, err
		}
		if !exists {
			rep.check("target.table."+spec.Target, false, "目标表缺失")
			continue
		}
		missingCols, err := missingColumns(ctx, dst, spec.Target, spec.TargetCols())
		if err != nil {
			return rep, err
		}
		if len(missingCols) > 0 {
			rep.check("target.columns."+spec.Target, false, "缺列："+strings.Join(missingCols, ","))
			continue
		}
		srcExists, err := tableExists(ctx, src, spec.Source)
		if err != nil {
			return rep, err
		}
		missingSrc, err := missingColumns(ctx, src, spec.Source, spec.SourceCols())
		if err != nil {
			return rep, err
		}
		if !exists || !srcExists || len(missingSrc) > 0 {
			rep.check("source.columns."+spec.Source, srcExists && len(missingSrc) == 0,
				fmt.Sprintf("存在=%v 缺列=%v", srcExists, missingSrc))
		}
	}
	for _, t := range []string{"entity", "seq_counter", "schema_migrations", "etl_run", "etl_progress"} {
		exists, err := tableExists(ctx, dst, t)
		if err != nil {
			return rep, err
		}
		if !exists {
			rep.check("target.table."+t, false, "Go 必需表缺失")
		}
	}

	// 2) 逐表逐行比对。
	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		tv, err := compareTable(ctx, src, dst, spec, opts.Sample, opts.AssetRootMaps)
		if err != nil {
			return rep, fmt.Errorf("校验表 %s：%w", name, err)
		}
		rep.Tables = append(rep.Tables, tv)
		ok := tv.OK && tv.SourceRows == tv.TargetRows
		detail := fmt.Sprintf("source=%d target=%d mismatches=%d", tv.SourceRows, tv.TargetRows, tv.Mismatches)
		if tv.Sampled {
			detail += fmt.Sprintf("（抽样前 %d 行）", opts.Sample)
		}
		if len(tv.Notes) > 0 {
			detail += "; " + strings.Join(tv.Notes, "; ")
		}
		rep.check("table."+spec.Source, ok, detail)
	}
	for _, spec := range Tables {
		if spec.Skip {
			rep.Notes = append(rep.Notes, fmt.Sprintf("跳过表 %s：%s", spec.Source, spec.SkipReason))
		}
	}

	// 3) 事件流不变量。
	verifyEventInvariants(ctx, src, dst, rep)

	// 4) 业务视图计数/金额汇总。
	verifyBusinessViews(ctx, src, dst, rep)

	// 5) 外键。
	verifyForeignKeys(ctx, src, dst, rep)

	// 5b) JSON 列（KJSON / JSON 语义 TEXT / backup_snapshots.snapshot_json）。
	var jsonSpecs []jsonColumnSpec
	for _, name := range CopyOrder {
		spec, _ := SpecByName(name)
		for _, p := range spec.Pairs {
			if p.Kind.validatesJSON() {
				jsonSpecs = append(jsonSpecs, jsonColumnSpec{
					Table: spec.Target, Column: p.Target, AllowEmpty: p.Kind == KJSONText,
				})
			}
		}
	}
	checkJSONValidity(ctx, dst, jsonSpecs, rep)

	// 6) 文件清单（附件/备份产物）。
	verifyAssets(ctx, dst, opts, rep)

	// 7) 认证字段离线可验证部分。
	verifyAuthCompat(ctx, dst, rep)

	return rep, nil
}

var passwordHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func schemaVersionReadOnly(ctx context.Context, db *sql.DB) (int, error) {
	exists, err := tableExists(ctx, db, "schema_migrations")
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, errors.New("目标库缺少 schema_migrations 表")
	}
	var v sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}

func missingColumns(ctx context.Context, db *sql.DB, table string, want []string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var missing []string
	for _, c := range want {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	return missing, nil
}

func pkKinds(spec *TableSpec) []FieldKind {
	kinds := make([]FieldKind, len(spec.TargetPK))
	for i, t := range spec.TargetPK {
		kinds[i] = KText
		for _, p := range spec.Pairs {
			if p.Target == t {
				kinds[i] = p.Kind
			}
		}
	}
	return kinds
}

// comparePK 按主键类型比较两个主键元组。
func comparePK(a, b []any, kinds []FieldKind) (int, error) {
	for i := range kinds {
		var less, greater bool
		switch kinds[i] {
		case KInt, KBool:
			ai, err := asInt64(a[i], "pk")
			if err != nil {
				return 0, err
			}
			bi, err := asInt64(b[i], "pk")
			if err != nil {
				return 0, err
			}
			if ai == nil || bi == nil {
				if ai == nil && bi == nil {
					continue
				}
				if ai == nil {
					return -1, nil
				}
				return 1, nil
			}
			less, greater = ai.(int64) < bi.(int64), ai.(int64) > bi.(int64)
		case KFloat:
			af, _ := asFloat64(a[i], "pk")
			bf, _ := asFloat64(b[i], "pk")
			if af == nil || bf == nil {
				continue
			}
			less, greater = af.(float64) < bf.(float64), af.(float64) > bf.(float64)
		case KText, KTime, KJSON, KJSONText, KJSONRaw:
			as, bs := asStringValue(a[i]), asStringValue(b[i])
			less, greater = as < bs, as > bs
		default:
			as, bs := asStringValue(a[i]), asStringValue(b[i])
			less, greater = as < bs, as > bs
		}
		if less {
			return -1, nil
		}
		if greater {
			return 1, nil
		}
	}
	return 0, nil
}

func keyDisplay(values []any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprintf("%v", v)
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// compareTable 同时流式读取源表与目标表，按键合并比对；sample>0 时每侧只读前 N 行。
func compareTable(ctx context.Context, src, dst *sql.DB, spec *TableSpec, sample int, pathMaps []AssetRootMap) (TableVerify, error) {
	tv := TableVerify{Source: spec.Source, Target: spec.Target, OK: true}
	if sample > 0 {
		tv.Sampled = true
	}
	// 总行数（抽样时也报告全量计数）。
	if err := src.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(spec.Source)).Scan(&tv.SourceRows); err != nil {
		return tv, err
	}
	if err := dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(spec.Target)).Scan(&tv.TargetRows); err != nil {
		return tv, err
	}

	srcCols := spec.SourceCols()
	srcPK := spec.sourcePK()
	tgtCols := spec.TargetCols()
	tgtPK := spec.TargetPK
	kinds := pkKinds(spec)

	q := func(table string, cols, pk []string) string {
		s := `SELECT ` + quoteList(cols) + ` FROM ` + quoteIdent(table) + ` ORDER BY ` + quoteList(pk)
		if sample > 0 {
			s += ` LIMIT ` + strconv.Itoa(sample)
		}
		return s
	}
	srcRows, err := src.QueryContext(ctx, q(spec.Source, srcCols, srcPK))
	if err != nil {
		return tv, err
	}
	defer func() { _ = srcRows.Close() }()
	tgtRows, err := dst.QueryContext(ctx, q(spec.Target, tgtCols, tgtPK))
	if err != nil {
		return tv, err
	}
	defer func() { _ = tgtRows.Close() }()

	readRow := func(rows *sql.Rows, cols []string) (map[string]any, error) {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			m[c] = raw[i]
		}
		return m, nil
	}

	var srcRow, tgtRow map[string]any
	var srcErr, tgtErr error
	advanceSrc := func() error {
		if srcRows.Next() {
			srcRow, srcErr = readRow(srcRows, srcCols)
			return srcErr
		}
		srcRow = nil
		return srcRows.Err()
	}
	advanceTgt := func() error {
		if tgtRows.Next() {
			tgtRow, tgtErr = readRow(tgtRows, tgtCols)
			return tgtErr
		}
		tgtRow = nil
		return tgtRows.Err()
	}
	if err := advanceSrc(); err != nil {
		return tv, err
	}
	if err := advanceTgt(); err != nil {
		return tv, err
	}

	// 源行的主键值按 TargetPK 顺序取。
	srcPKValues := func(m map[string]any) []any {
		out := make([]any, len(spec.TargetPK))
		pairByTarget := map[string]ColPair{}
		for _, p := range spec.Pairs {
			pairByTarget[p.Target] = p
		}
		for i, tgt := range spec.TargetPK {
			p := pairByTarget[tgt]
			out[i] = m[p.Source]
		}
		return out
	}
	tgtPKValues := func(m map[string]any) []any {
		out := make([]any, len(spec.TargetPK))
		for i, tgt := range spec.TargetPK {
			out[i] = m[tgt]
		}
		return out
	}

	mismatch := func(format string, args ...any) {
		tv.Mismatches++
		tv.OK = false
		if len(tv.Notes) < 20 {
			tv.Notes = append(tv.Notes, fmt.Sprintf(format, args...))
		}
	}

	for srcRow != nil || tgtRow != nil {
		switch {
		case srcRow == nil:
			mismatch("目标多出主键 %s", keyDisplay(tgtPKValues(tgtRow)))
			if err := advanceTgt(); err != nil {
				return tv, err
			}
		case tgtRow == nil:
			mismatch("目标缺少主键 %s", keyDisplay(srcPKValues(srcRow)))
			if err := advanceSrc(); err != nil {
				return tv, err
			}
		default:
			cmp, err := comparePK(srcPKValues(srcRow), tgtPKValues(tgtRow), kinds)
			if err != nil {
				return tv, err
			}
			if cmp < 0 {
				mismatch("目标缺少主键 %s", keyDisplay(srcPKValues(srcRow)))
				if err := advanceSrc(); err != nil {
					return tv, err
				}
				continue
			}
			if cmp > 0 {
				mismatch("目标多出主键 %s", keyDisplay(tgtPKValues(tgtRow)))
				if err := advanceTgt(); err != nil {
					return tv, err
				}
				continue
			}
			// 主键相同：逐列比较。
			for _, p := range spec.Pairs {
				sv, err := canonicalValue(p.Kind, srcRow[p.Source])
				if err != nil {
					mismatch("主键 %s 列 %s 源值非法：%v", keyDisplay(tgtPKValues(tgtRow)), p.Source, err)
					continue
				}
				targetRaw := tgtRow[p.Target]
				if len(pathMaps) > 0 {
					if s, ok := targetRaw.(string); ok {
						if mapped := mapTargetPathForCompare(spec.Target, p.Target, s, pathMaps); mapped != s {
							targetRaw = mapped
						}
					}
				}
				tv2, err := canonicalValue(p.Kind, targetRaw)
				if err != nil {
					mismatch("主键 %s 列 %s 目标值非法：%v", keyDisplay(tgtPKValues(tgtRow)), p.Target, err)
					continue
				}
				if sv != tv2 {
					mismatch("主键 %s 列 %s 不一致：source=%s target=%s", keyDisplay(tgtPKValues(tgtRow)), p.Target, sv, tv2)
				}
			}
			if spec.Derive != nil {
				derived, err := spec.Derive(srcRow)
				if err != nil {
					return tv, fmt.Errorf("%s 派生：%w", spec.Source, err)
				}
				for _, c := range spec.Derived {
					kind := KText
					if c == "created_at" {
						kind = KTime
					}
					sv, err := canonicalValue(kind, derived[c])
					if err != nil {
						mismatch("主键 %s 派生列 %s 非法：%v", keyDisplay(tgtPKValues(tgtRow)), c, err)
						continue
					}
					tvv, err := canonicalValue(kind, tgtRow[c])
					if err != nil {
						mismatch("主键 %s 派生列 %s 目标值非法：%v", keyDisplay(tgtPKValues(tgtRow)), c, err)
						continue
					}
					if sv != tvv {
						mismatch("主键 %s 派生列 %s 不一致：expected=%s target=%s", keyDisplay(tgtPKValues(tgtRow)), c, sv, tvv)
					}
				}
			}
			if err := advanceSrc(); err != nil {
				return tv, err
			}
			if err := advanceTgt(); err != nil {
				return tv, err
			}
		}
	}
	if !tv.Sampled && tv.SourceRows != tv.TargetRows {
		tv.OK = false
		if len(tv.Notes) < 20 {
			tv.Notes = append(tv.Notes, fmt.Sprintf("行数不一致：source=%d target=%d", tv.SourceRows, tv.TargetRows))
		}
	}
	return tv, nil
}

func queryGroupCounts(ctx context.Context, db *sql.DB, query string) (map[string]int64, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func equalCountMaps(a, b map[string]int64) (bool, string) {
	if len(a) != len(b) {
		return false, fmt.Sprintf("分组数 source=%d target=%d", len(a), len(b))
	}
	var diffs []string
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if a[k] != b[k] {
			diffs = append(diffs, fmt.Sprintf("%s: source=%d target=%d", k, a[k], b[k]))
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: 仅目标有 %d", k, v))
		}
	}
	if len(diffs) > 0 {
		return false, strings.Join(diffs, "; ")
	}
	return true, fmt.Sprintf("%d 组一致", len(a))
}

func verifyEventInvariants(ctx context.Context, src, dst *sql.DB, rep *VerifyReport) {
	// 序号集合/计数：按 scope/type/action 分组。
	srcCounts, err1 := queryGroupCounts(ctx, src, `SELECT scope || '|' || entity_type || '|' || action, COUNT(*) FROM sync_changes GROUP BY 1`)
	dstCounts, err2 := queryGroupCounts(ctx, dst, `SELECT scope || '|' || entity_type || '|' || action, COUNT(*) FROM change_log GROUP BY 1`)
	if err1 != nil || err2 != nil {
		rep.check("events.scope_type_action_counts", false, fmt.Sprintf("查询失败：%v / %v", err1, err2))
	} else {
		ok, detail := equalCountMaps(srcCounts, dstCounts)
		rep.check("events.scope_type_action_counts", ok, detail)
	}

	// change_id 集合 == seq 集合（经逐表比对保证，另显式核对 min/max/count）。
	var srcMin, srcMax, dstMin, dstMax sql.NullInt64
	_ = src.QueryRowContext(ctx, `SELECT MIN(change_id), MAX(change_id) FROM sync_changes`).Scan(&srcMin, &srcMax)
	_ = dst.QueryRowContext(ctx, `SELECT MIN(seq), MAX(seq) FROM change_log`).Scan(&dstMin, &dstMax)
	ok := srcMin.Int64 == dstMin.Int64 && srcMax.Int64 == dstMax.Int64 && srcMin.Valid == dstMin.Valid && srcMax.Valid == dstMax.Valid
	rep.check("events.seq_range", ok, fmt.Sprintf("source=[%v,%v] target=[%v,%v]", srcMin.Int64, srcMax.Int64, dstMin.Int64, dstMax.Int64))

	// seq_counter 抬高。
	var counter sql.NullInt64
	if err := dst.QueryRowContext(ctx, `SELECT value FROM seq_counter WHERE name='change_log'`).Scan(&counter); err != nil {
		rep.check("events.seq_counter", false, "seq_counter(change_log) 缺失："+err.Error())
	} else {
		rep.check("events.seq_counter", counter.Int64 >= dstMax.Int64,
			fmt.Sprintf("value=%d max(seq)=%d", counter.Int64, dstMax.Int64))
	}

	// 每用户 latest_cursor（ledger scope 经 ledger_members 可见账本 + user scope）。
	cursorSQL := func(changeTable, idCol string) string {
		return `SELECT uid, MAX("cursor") FROM (
			SELECT lm.user_id AS uid, MAX(c.` + idCol + `) AS "cursor"
			FROM ledger_members lm JOIN ` + changeTable + ` c ON c.ledger_id = lm.ledger_id AND c.scope = 'ledger'
			GROUP BY lm.user_id
			UNION ALL
			SELECT c.user_id AS uid, MAX(c.` + idCol + `) AS "cursor"
			FROM ` + changeTable + ` c WHERE c.scope = 'user' GROUP BY c.user_id
		) GROUP BY uid`
	}
	srcCursors, e1 := queryGroupCounts(ctx, src, `SELECT CAST(uid AS TEXT) || '=' || CAST("cursor" AS TEXT), 1 FROM (`+cursorSQL("sync_changes", "change_id")+`)`)
	dstCursors, e2 := queryGroupCounts(ctx, dst, `SELECT CAST(uid AS TEXT) || '=' || CAST("cursor" AS TEXT), 1 FROM (`+cursorSQL("change_log", "seq")+`)`)
	if e1 != nil || e2 != nil {
		rep.check("events.latest_cursor_by_user", false, fmt.Sprintf("查询失败：%v / %v", e1, e2))
	} else {
		ok, detail := equalCountMaps(srcCursors, dstCursors)
		rep.check("events.latest_cursor_by_user", ok, detail)
	}

	// entity 必须等于 change_log 每个实体最新一条事件（Go 的 entity 是 change_log 的派生镜像）。
	var groups, entities, mismatched int64
	_ = dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM change_log GROUP BY scope_key, entity_type, entity_sync_id)`).Scan(&groups)
	_ = dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM entity`).Scan(&entities)
	err := dst.QueryRowContext(ctx, `
		WITH latest AS (
			SELECT c.*, ROW_NUMBER() OVER (PARTITION BY scope_key, entity_type, entity_sync_id ORDER BY seq DESC) AS rn
			FROM change_log c
		)
		SELECT COUNT(*) FROM latest l
		LEFT JOIN entity e ON e.scope_key = l.scope_key AND e.entity_type = l.entity_type AND e.sync_id = l.entity_sync_id
		WHERE l.rn = 1 AND (
			e.sync_id IS NULL OR e.payload != l.payload OR e.source_seq != l.seq OR e.updated_at != l.updated_at
			OR e.deleted != CASE WHEN l.action = 'delete' THEN 1 ELSE 0 END
			OR e.updated_by_device_id IS NOT l.updated_by_device_id
		)`).Scan(&mismatched)
	if err != nil {
		rep.check("events.entity_latest_state", false, "entity 对账查询失败："+err.Error())
	} else {
		rep.check("events.entity_latest_state", mismatched == 0 && groups == entities,
			fmt.Sprintf("groups=%d entity_rows=%d mismatched=%d", groups, entities, mismatched))
	}
}

type statRow struct {
	Key             string
	Count           int64
	AmountSum       string
	NativeAmountSum string
}

func queryTxStats(ctx context.Context, db *sql.DB) ([]statRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ledger_id, COALESCE(currency_code, ''), COUNT(*),
			COALESCE(SUM(amount), 0), COALESCE(SUM(COALESCE(native_amount, amount)), 0)
		FROM read_tx_projection GROUP BY 1, 2 ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []statRow
	for rows.Next() {
		var ledger, cur string
		var n int64
		var amountSum, nativeAmountSum float64
		if err := rows.Scan(&ledger, &cur, &n, &amountSum, &nativeAmountSum); err != nil {
			return nil, err
		}
		out = append(out, statRow{
			Key: ledger + "|" + cur, Count: n,
			AmountSum: strconv.FormatFloat(amountSum, 'g', -1, 64), NativeAmountSum: strconv.FormatFloat(nativeAmountSum, 'g', -1, 64),
		})
	}
	return out, rows.Err()
}

func verifyBusinessViews(ctx context.Context, src, dst *sql.DB, rep *VerifyReport) {
	sourceStats, sourceErr := queryTxStats(ctx, src)
	targetStats, targetErr := queryTxStats(ctx, dst)
	if sourceErr != nil || targetErr != nil {
		rep.check("business.tx_totals_by_ledger_currency", false, fmt.Sprintf("查询失败：%v / %v", sourceErr, targetErr))
	} else if len(sourceStats) != len(targetStats) {
		rep.check("business.tx_totals_by_ledger_currency", false, fmt.Sprintf("分组数 source=%d target=%d", len(sourceStats), len(targetStats)))
	} else {
		ok := true
		var diffs []string
		for i := range sourceStats {
			if sourceStats[i] != targetStats[i] {
				ok = false
				if len(diffs) < 10 {
					diffs = append(diffs, fmt.Sprintf("%s source=%+v target=%+v", sourceStats[i].Key, sourceStats[i], targetStats[i]))
				}
			}
		}
		detail := fmt.Sprintf("%d 个账本/币种分组金额与笔数一致", len(sourceStats))
		if !ok {
			detail = strings.Join(diffs, "; ")
		}
		rep.check("business.tx_totals_by_ledger_currency", ok, detail)
	}

	countTables := []struct{ src, dst string }{
		{"user_account_projection", "user_account_projection"},
		{"user_category_projection", "user_category_projection"},
		{"user_tag_projection", "user_tag_projection"},
		{"read_budget_projection", "read_budget_projection"},
		{"attachment_files", "attachment_files"},
		{"mcp_write_operations", "mcp_write_operations"},
		{"mcp_state_records", "mcp_state_records"},
		{"mcp_source_references", "mcp_source_references"},
		{"mcp_call_logs", "mcp_call_logs"},
		{"sync_operation_receipts", "sync_operation_receipts"},
		{"transaction_move_receipts", "transaction_move_receipts"},
		{"transaction_move_retirements", "transaction_move_retirements"},
		{"user_notification_reads", "user_notification_reads"},
		{"audit_logs", "audit_logs"},
		{"sync_push_idempotency", "sync_push_idempotency"},
	}
	for _, t := range countTables {
		var sourceCount, targetCount sql.NullInt64
		_ = src.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(t.src)).Scan(&sourceCount)
		_ = dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(t.dst)).Scan(&targetCount)
		rep.check("business.count."+t.dst, sourceCount.Valid && targetCount.Valid && sourceCount.Int64 == targetCount.Int64,
			fmt.Sprintf("source=%d target=%d", sourceCount.Int64, targetCount.Int64))
	}

	// 附件引用计数（attachments_json 非空）。
	refSQL := `SELECT COUNT(*) FROM read_tx_projection WHERE attachments_json IS NOT NULL AND TRIM(attachments_json) NOT IN ('', '[]', 'null')`
	var sourceRefCount, targetRefCount int64
	_ = src.QueryRowContext(ctx, refSQL).Scan(&sourceRefCount)
	_ = dst.QueryRowContext(ctx, refSQL).Scan(&targetRefCount)
	rep.check("business.attachment_references", sourceRefCount == targetRefCount, fmt.Sprintf("source=%d target=%d", sourceRefCount, targetRefCount))
}

func verifyForeignKeys(ctx context.Context, src, dst *sql.DB, rep *VerifyReport) {
	for _, side := range []struct {
		name string
		db   *sql.DB
	}{{"source", src}, {"target", dst}} {
		rows, err := side.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			rep.check("foreign_keys."+side.name, false, "PRAGMA foreign_key_check： "+err.Error())
			continue
		}
		violations := 0
		var sample string
		for rows.Next() {
			var table, parent string
			var rowid sql.NullInt64
			var fkid sql.NullInt64
			if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
				violations++
				break
			}
			if violations == 0 {
				sample = fmt.Sprintf("%s rowid=%v → %s fk=%v", table, rowid.Int64, parent, fkid.Int64)
			}
			violations++
		}
		_ = rows.Close()
		rep.check("foreign_keys."+side.name, violations == 0,
			fmt.Sprintf("violations=%d %s", violations, sample))
	}
}

type jsonColumnSpec struct {
	Table, Column string
	AllowEmpty    bool
}

func checkJSONValidity(ctx context.Context, db *sql.DB, specs []jsonColumnSpec, rep *VerifyReport) {
	for _, s := range specs {
		col := quoteIdent(s.Column)
		cond := "NOT json_valid(" + col + ")"
		if s.AllowEmpty {
			cond = "TRIM(CAST(" + col + " AS TEXT)) <> '' AND NOT json_valid(" + col + ")"
		}
		var n int64
		q := `SELECT COUNT(*) FROM ` + quoteIdent(s.Table) + ` WHERE ` + col + ` IS NOT NULL AND (` + cond + `)`
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			rep.check("json.valid."+s.Table+"."+s.Column, false, "查询失败："+err.Error())
			continue
		}
		rep.check("json.valid."+s.Table+"."+s.Column, n == 0, fmt.Sprintf("invalid=%d", n))
	}
}

// verifyAssetRoot 是 verify 侧的资产根：根路径解析为真实路径后以 os.Root 限定
// 根内读取，且逐级 Lstat 拒绝任意中间/末级 symlink（Content 匹配也不放行）。
type verifyAssetRoot struct {
	originalAbs string
	canonical   string
	root        *os.Root
	available   bool
}

func openVerifyAssetRoot(base string) *verifyAssetRoot {
	if strings.TrimSpace(base) == "" {
		return nil
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		abs = filepath.Clean(base)
	}
	vr := &verifyAssetRoot{originalAbs: filepath.Clean(abs), canonical: filepath.Clean(abs)}
	if canon, cerr := canonicalizePath(base); cerr == nil {
		vr.canonical = canon
	}
	if st, serr := os.Lstat(vr.canonical); serr == nil && st.Mode()&os.ModeSymlink == 0 && st.IsDir() {
		if root, oerr := os.OpenRoot(vr.canonical); oerr == nil {
			vr.root = root
			vr.available = true
		}
	}
	return vr
}

func (vr *verifyAssetRoot) close() {
	if vr != nil && vr.root != nil {
		_ = vr.root.Close()
	}
}

// resolve 解析 DB 路径：相对路径需 --attachment-dir/--backup-dir 根；绝对路径
// 若提供了根则必须位于根内（原路径或真实路径前缀），否则 bad_path。返回根内
// 相对路径与规范路径，供 os.Root 句柄逐级 Lstat/读取。
func (vr *verifyAssetRoot) resolve(storagePath string) (resolved, rel string, useRoot, canCheck bool, bad string) {
	p := strings.TrimSpace(storagePath)
	if p == "" {
		return "", "", false, false, ""
	}
	if strings.ContainsRune(p, 0) {
		return p, "", false, true, "路径含 NUL"
	}
	if vr == nil {
		if filepath.IsAbs(p) {
			return filepath.Clean(p), "", false, true, ""
		}
		clean := filepath.Clean(p)
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
			return clean, "", false, true, "相对路径越界"
		}
		return clean, "", false, false, ""
	}
	if filepath.IsAbs(p) {
		cleanAbs := filepath.Clean(p)
		var candidate string
		ok := false
		if r, found := relWithinRoot(vr.originalAbs, cleanAbs); found {
			candidate, ok = r, true
		} else if r, found := relWithinRoot(vr.canonical, cleanAbs); found {
			candidate, ok = r, true
		}
		if !ok {
			return cleanAbs, "", false, true, "绝对路径不在资产根内"
		}
		cleanRel, err := validateAssetRelPath(candidate)
		if err != nil {
			return cleanAbs, "", false, true, "非法资产路径：" + err.Error()
		}
		return filepath.Join(vr.canonical, cleanRel), cleanRel, true, true, ""
	}
	cleanRel, err := validateAssetRelPath(p)
	if err != nil {
		return filepath.Join(vr.canonical, filepath.Clean(p)), "", false, true, "相对路径越界/非法：" + err.Error()
	}
	return filepath.Join(vr.canonical, cleanRel), cleanRel, true, true, ""
}

type assetInspectStatus int

const (
	assetInspectOK assetInspectStatus = iota
	assetInspectMissing
	assetInspectSymlink
	assetInspectBad
	assetInspectDir
	assetInspectNonRegular
)

func (vr *verifyAssetRoot) inspect(resolved, rel string, useRoot bool) (os.FileInfo, assetInspectStatus, string) {
	var info os.FileInfo
	var err error
	if useRoot {
		if vr == nil || vr.root == nil {
			return nil, assetInspectMissing, ""
		}
		info, err = checkRootPathNoSymlink(vr.root, filepath.ToSlash(rel))
	} else {
		info, err = checkAbsPathNoSymlink(resolved)
	}
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, assetInspectMissing, ""
		case errors.Is(err, errAssetSymlink):
			return info, assetInspectSymlink, err.Error()
		case errors.Is(err, errAssetBadComponent):
			return info, assetInspectBad, err.Error()
		default:
			return nil, assetInspectMissing, err.Error()
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return info, assetInspectSymlink, ""
	}
	if info.IsDir() {
		return info, assetInspectDir, ""
	}
	if !info.Mode().IsRegular() {
		return info, assetInspectNonRegular, ""
	}
	return info, assetInspectOK, ""
}

func (vr *verifyAssetRoot) sha256(resolved, rel string, useRoot bool) (string, error) {
	if useRoot {
		if vr == nil || vr.root == nil {
			return "", fs.ErrNotExist
		}
		return fileSHA256FromRoot(vr.root, filepath.ToSlash(rel))
	}
	return fileSHA256(resolved)
}

func safePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\:`) || strings.ContainsRune(s, 0) {
		return false
	}
	return true
}

func verifyAssets(ctx context.Context, dst *sql.DB, opts VerifyOptions, rep *VerifyReport) {
	attachRoot := openVerifyAssetRoot(opts.AttachmentDir)
	defer attachRoot.close()
	backupRoot := openVerifyAssetRoot(opts.BackupDir)
	defer backupRoot.close()
	attachBase, backupBase := "", ""
	if attachRoot != nil {
		attachBase = attachRoot.canonical
	}
	if backupRoot != nil {
		backupBase = backupRoot.canonical
	}
	attachRefs := map[string]bool{}
	backupRefs := map[string]bool{}
	uncheckedHint := "相对路径缺少对应根目录（fail-closed；仅做 DB 校验请显式传 --allow-unchecked-assets）"

	checkAssetRows := func(checkName, table, pathCol, shaCol string, sizeCol string, vr *verifyAssetRoot, refs map[string]bool) {
		rows, err := dst.QueryContext(ctx, `SELECT `+quoteIdent(pathCol)+`, `+quoteIdent(shaCol)+`, `+quoteIdent(sizeCol)+` FROM `+quoteIdent(table))
		if err != nil {
			rep.check(checkName, false, "查询失败："+err.Error())
			return
		}
		defer func() { _ = rows.Close() }()
		checked, missing, badSHA, badSize, symlinks, unchecked, badPath := 0, 0, 0, 0, 0, 0, 0
		var samples []string
		addSample := func(s string) {
			if len(samples) < 5 {
				samples = append(samples, s)
			}
		}
		for rows.Next() {
			var path, sha string
			var size int64
			var pathNull, shaNull sql.NullString
			var sizeNull sql.NullInt64
			if err := rows.Scan(&pathNull, &shaNull, &sizeNull); err != nil {
				rep.check(checkName, false, "扫描失败："+err.Error())
				return
			}
			path, sha, size = pathNull.String, shaNull.String, sizeNull.Int64
			resolved, rel, useRoot, canCheck, bad := vr.resolve(path)
			if bad != "" {
				badPath++
				addSample("非法路径（" + bad + "）：" + path)
				continue
			}
			if resolved != "" && canCheck {
				refs[filepath.Clean(resolved)] = true
			}
			if !canCheck {
				unchecked++
				continue
			}
			info, status, detail := vr.inspect(resolved, rel, useRoot)
			switch status {
			case assetInspectMissing:
				missing++
				addSample("缺失：" + resolved)
				continue
			case assetInspectSymlink:
				symlinks++
				addSample("symlink：" + resolved + "（" + detail + "）")
				continue
			case assetInspectBad:
				badPath++
				addSample("非法路径组件：" + resolved + "（" + detail + "）")
				continue
			case assetInspectDir:
				badSize++
				addSample("路径是目录：" + resolved)
				continue
			case assetInspectNonRegular:
				badSize++
				addSample("路径不是普通文件：" + resolved)
				continue
			case assetInspectOK:
			}
			checked++
			if info.Size() != size {
				badSize++
				addSample(fmt.Sprintf("大小不符：%s（库 %d，盘 %d）", resolved, size, info.Size()))
			}
			got, err := vr.sha256(resolved, rel, useRoot)
			if err != nil || got != sha {
				badSHA++
				addSample(fmt.Sprintf("sha256 不符：%s", resolved))
			}
		}
		if err := rows.Err(); err != nil {
			rep.check(checkName, false, err.Error())
			return
		}
		ok := missing == 0 && badSHA == 0 && badSize == 0 && symlinks == 0 && badPath == 0 &&
			(unchecked == 0 || opts.AllowUncheckedAssets)
		detail := fmt.Sprintf("checked=%d missing=%d bad_sha=%d bad_size=%d symlink=%d bad_path=%d unchecked=%d",
			checked, missing, badSHA, badSize, symlinks, badPath, unchecked)
		if len(samples) > 0 {
			detail += "；" + strings.Join(samples, "；")
		}
		if unchecked > 0 && !opts.AllowUncheckedAssets {
			detail += "；" + uncheckedHint
		}
		rep.check(checkName, ok, detail)
		if unchecked > 0 && opts.AllowUncheckedAssets {
			rep.Notes = append(rep.Notes, fmt.Sprintf("%s：显式 --allow-unchecked-assets，%d 个相对资产未检查", checkName, unchecked))
		}
	}
	checkAssetRows("assets.attachments", "attachment_files", "storage_path", "sha256", "size_bytes", attachRoot, attachRefs)
	checkAssetRows("assets.backup_artifacts", "backup_artifacts", "storage_path", "checksum_sha256", "size_bytes", backupRoot, backupRefs)

	// 头像：<attachment-dir>/profile-avatars/<user_id>/<avatar_file_id>。
	verifyProfileAvatars(ctx, dst, attachRoot, opts.AllowUncheckedAssets, attachRefs, rep)
	// 分类自定义图标 + icon_cloud_file_id 引用。
	verifyCategoryIcons(ctx, dst, attachRoot, opts.AllowUncheckedAssets, attachRefs, rep)

	// 备份快照 JSON 列合法性（restore 依赖）。
	var badSnapshots int64
	if err := dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_snapshots WHERE NOT json_valid(snapshot_json)`).Scan(&badSnapshots); err == nil {
		rep.check("assets.backup_snapshots_json_valid", badSnapshots == 0, fmt.Sprintf("invalid=%d", badSnapshots))
	}

	scanOrphans := func(checkName, baseDir string, refs map[string]bool, excludeAvatars bool) {
		if baseDir == "" {
			return
		}
		st, err := os.Stat(baseDir)
		if err != nil || !st.IsDir() {
			return
		}
		orphans := 0
		var orphanSamples []string
		avatarDir := filepath.Join(baseDir, "profile-avatars")
		_ = filepath.Walk(baseDir, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				if excludeAvatars && filepath.Clean(p) == filepath.Clean(avatarDir) {
					return filepath.SkipDir
				}
				return nil
			}
			clean := filepath.Clean(p)
			if !refs[clean] {
				orphans++
				if len(orphanSamples) < 5 {
					orphanSamples = append(orphanSamples, clean)
				}
			}
			return nil
		})
		detail := fmt.Sprintf("orphans=%d", orphans)
		if orphans > 0 {
			detail += "；" + strings.Join(orphanSamples, "；")
		}
		rep.check(checkName, true, detail)
		if orphans > 0 {
			rep.Notes = append(rep.Notes, checkName+" 发现孤儿文件（仅报告，不删除）："+strings.Join(orphanSamples, "；"))
		}
	}
	scanOrphans("assets.attachments.orphans", attachBase, attachRefs, true)
	scanOrphans("assets.backup_artifacts.orphans", backupBase, backupRefs, false)

	if opts.AttachmentDir == "" || opts.BackupDir == "" {
		if opts.AllowUncheckedAssets {
			rep.Notes = append(rep.Notes, "未提供 --attachment-dir/--backup-dir：显式 --allow-unchecked-assets，相对/头像/图标资产未检查")
		} else {
			rep.Notes = append(rep.Notes, "未提供 --attachment-dir/--backup-dir：相对/头像/图标资产 fail-closed 计入 unchecked 并失败")
		}
	}
}

func verifyProfileAvatars(ctx context.Context, dst *sql.DB, attachRoot *verifyAssetRoot, allowUnchecked bool, refs map[string]bool, rep *VerifyReport) {
	const checkName = "assets.profile_avatars"
	rows, err := dst.QueryContext(ctx, `SELECT user_id, avatar_file_id FROM user_profiles
		WHERE avatar_file_id IS NOT NULL AND TRIM(avatar_file_id) <> ''`)
	if err != nil {
		rep.check(checkName, false, "查询失败："+err.Error())
		return
	}
	defer func() { _ = rows.Close() }()
	rowsTotal, checked, missing, symlinks, badPath, nonRegular, unchecked := 0, 0, 0, 0, 0, 0, 0
	var samples []string
	addSample := func(s string) {
		if len(samples) < 5 {
			samples = append(samples, s)
		}
	}
	for rows.Next() {
		var userID, avatarID string
		if err := rows.Scan(&userID, &avatarID); err != nil {
			rep.check(checkName, false, "扫描失败："+err.Error())
			return
		}
		rowsTotal++
		if !safePathSegment(userID) || !safePathSegment(avatarID) {
			badPath++
			addSample(fmt.Sprintf("非法头像路径 user_id=%q avatar_file_id=%q", userID, avatarID))
			continue
		}
		rel := filepath.Join("profile-avatars", userID, avatarID)
		resolved, relCanon, useRoot, canCheck, bad := attachRoot.resolve(rel)
		if bad != "" {
			badPath++
			addSample(fmt.Sprintf("非法头像路径（%s）：%q", bad, rel))
			continue
		}
		if !canCheck {
			unchecked++
			continue
		}
		refs[filepath.Clean(resolved)] = true
		info, status, detail := attachRoot.inspect(resolved, relCanon, useRoot)
		switch status {
		case assetInspectMissing:
			missing++
			addSample("缺失：" + resolved)
			continue
		case assetInspectSymlink:
			symlinks++
			addSample("symlink：" + resolved + "（" + detail + "）")
			continue
		case assetInspectBad:
			badPath++
			addSample("非法路径组件：" + resolved + "（" + detail + "）")
			continue
		case assetInspectDir, assetInspectNonRegular:
			nonRegular++
			addSample("非普通文件：" + resolved)
			continue
		case assetInspectOK:
		}
		checked++
		if len(samples) < 5 {
			// 报告实际大小供运维排查（DB 无头像 sha/size 元数据）。
			samples = append(samples, fmt.Sprintf("%s(%dB)", resolved, info.Size()))
		}
	}
	if err := rows.Err(); err != nil {
		rep.check(checkName, false, err.Error())
		return
	}
	ok := missing == 0 && symlinks == 0 && badPath == 0 && nonRegular == 0 && (unchecked == 0 || allowUnchecked)
	detail := fmt.Sprintf("rows=%d checked=%d missing=%d symlink=%d bad_path=%d non_regular=%d unchecked=%d",
		rowsTotal, checked, missing, symlinks, badPath, nonRegular, unchecked)
	if len(samples) > 0 {
		detail += "；" + strings.Join(samples, "；")
	}
	if unchecked > 0 && !allowUnchecked {
		detail += "；相对头像缺少 --attachment-dir（fail-closed；仅做 DB 校验请显式传 --allow-unchecked-assets）"
	}
	rep.check(checkName, ok, detail)
	if unchecked > 0 && allowUnchecked {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%s：显式 --allow-unchecked-assets，%d 个头像未检查", checkName, unchecked))
	}
}

func verifyCategoryIcons(ctx context.Context, dst *sql.DB, attachRoot *verifyAssetRoot, allowUnchecked bool, refs map[string]bool, rep *VerifyReport) {
	const customCheck = "assets.category_custom_icons"
	rows, err := dst.QueryContext(ctx, `SELECT user_id, sync_id, custom_icon_path FROM user_category_projection
		WHERE custom_icon_path IS NOT NULL AND TRIM(custom_icon_path) <> ''`)
	if err != nil {
		rep.check(customCheck, false, "查询失败："+err.Error())
	} else {
		rowsTotal, checked, missing, symlinks, badPath, nonRegular, unchecked := 0, 0, 0, 0, 0, 0, 0
		var samples []string
		addSample := func(s string) {
			if len(samples) < 5 {
				samples = append(samples, s)
			}
		}
		for rows.Next() {
			var userID, syncID, raw string
			if err := rows.Scan(&userID, &syncID, &raw); err != nil {
				rep.check(customCheck, false, "扫描失败："+err.Error())
				_ = rows.Close()
				return
			}
			rowsTotal++
			resolved, rel, useRoot, canCheck, bad := attachRoot.resolve(raw)
			if bad != "" {
				badPath++
				addSample("非法自定义图标路径（" + bad + "）：" + raw)
				continue
			}
			if resolved != "" && canCheck {
				refs[filepath.Clean(resolved)] = true
			}
			if !canCheck {
				unchecked++
				continue
			}
			_, status, detail := attachRoot.inspect(resolved, rel, useRoot)
			switch status {
			case assetInspectMissing:
				missing++
				addSample("缺失：" + resolved)
				continue
			case assetInspectSymlink:
				symlinks++
				addSample("symlink：" + resolved + "（" + detail + "）")
				continue
			case assetInspectBad:
				badPath++
				addSample("非法路径组件：" + resolved + "（" + detail + "）")
				continue
			case assetInspectDir, assetInspectNonRegular:
				nonRegular++
				addSample("非普通文件：" + resolved)
				continue
			case assetInspectOK:
			}
			checked++
		}
		if err := rows.Err(); err != nil {
			rep.check(customCheck, false, err.Error())
			_ = rows.Close()
		} else {
			_ = rows.Close()
			ok := missing == 0 && symlinks == 0 && badPath == 0 && nonRegular == 0 && (unchecked == 0 || allowUnchecked)
			detail := fmt.Sprintf("rows=%d checked=%d missing=%d symlink=%d bad_path=%d non_regular=%d unchecked=%d",
				rowsTotal, checked, missing, symlinks, badPath, nonRegular, unchecked)
			if len(samples) > 0 {
				detail += "；" + strings.Join(samples, "；")
			}
			if unchecked > 0 && !allowUnchecked {
				detail += "；相对自定义图标缺少 --attachment-dir（fail-closed；仅做 DB 校验请显式传 --allow-unchecked-assets）"
			}
			rep.check(customCheck, ok, detail)
			if unchecked > 0 && allowUnchecked {
				rep.Notes = append(rep.Notes, fmt.Sprintf("%s：显式 --allow-unchecked-assets，%d 个自定义图标未检查", customCheck, unchecked))
			}
		}
	}

	const cloudCheck = "assets.category_icon_cloud_refs"
	var missingRefs int64
	q := `SELECT COUNT(*) FROM user_category_projection c
		WHERE c.icon_cloud_file_id IS NOT NULL AND TRIM(c.icon_cloud_file_id) <> ''
		  AND NOT EXISTS (SELECT 1 FROM attachment_files a WHERE a.id = c.icon_cloud_file_id)`
	if err := dst.QueryRowContext(ctx, q).Scan(&missingRefs); err != nil {
		rep.check(cloudCheck, false, "查询失败："+err.Error())
		return
	}
	detail := fmt.Sprintf("missing_refs=%d", missingRefs)
	if missingRefs > 0 {
		sr, serr := dst.QueryContext(ctx, `SELECT DISTINCT c.icon_cloud_file_id FROM user_category_projection c
			WHERE c.icon_cloud_file_id IS NOT NULL AND TRIM(c.icon_cloud_file_id) <> ''
			  AND NOT EXISTS (SELECT 1 FROM attachment_files a WHERE a.id = c.icon_cloud_file_id)
			ORDER BY 1 LIMIT 5`)
		if serr == nil {
			var ids []string
			for sr.Next() {
				var id string
				if sr.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			_ = sr.Close()
			if len(ids) > 0 {
				detail += "；" + strings.Join(ids, "，")
			}
		}
	}
	rep.check(cloudCheck, missingRefs == 0, detail)
}

func verifyAuthCompat(ctx context.Context, dst *sql.DB, rep *VerifyReport) {
	// 1 个用户的 passlib pbkdf2_sha256 哈希交给 Go auth 校验函数解析；
	// 空密码必然返回 false，但格式非法会返回 error。
	var email, hash string
	err := dst.QueryRowContext(ctx, `SELECT email, password_hash FROM users ORDER BY id LIMIT 1`).Scan(&email, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		rep.check("auth.password_hash_compatible", true, "无用户行，跳过")
	} else if err != nil {
		rep.check("auth.password_hash_compatible", false, "读 users："+err.Error())
	} else {
		ok, verifyErr := security.VerifyPassword("", hash)
		rep.check("auth.password_hash_compatible", verifyErr == nil && !ok,
			fmt.Sprintf("user=%s passlib pbkdf2_sha256 解析 err=%v", email, verifyErr))
	}

	// PAT / refresh token 哈希格式与时间列可解析。
	badPAT := 0
	rows, err := dst.QueryContext(ctx, `SELECT token_hash, expires_at, created_at FROM personal_access_tokens`)
	if err == nil {
		for rows.Next() {
			var th string
			var exp, created sql.NullString
			if err := rows.Scan(&th, &exp, &created); err != nil {
				badPAT++
				continue
			}
			if !passwordHashPattern.MatchString(th) {
				badPAT++
			}
			for _, ts := range []sql.NullString{exp, created} {
				if ts.Valid {
					if _, err := parseAnyTime(ts.String); err != nil {
						badPAT++
					}
				}
			}
		}
		_ = rows.Close()
		rep.check("auth.pat_hashes_and_expiry", badPAT == 0, fmt.Sprintf("invalid=%d", badPAT))
	}
	badRefresh := 0
	rows, err = dst.QueryContext(ctx, `SELECT token_hash, expires_at, created_at FROM refresh_tokens`)
	if err == nil {
		for rows.Next() {
			var th string
			var exp, created sql.NullString
			if err := rows.Scan(&th, &exp, &created); err != nil {
				badRefresh++
				continue
			}
			if !passwordHashPattern.MatchString(th) {
				badRefresh++
			}
			for _, ts := range []sql.NullString{exp, created} {
				if ts.Valid {
					if _, err := parseAnyTime(ts.String); err != nil {
						badRefresh++
					}
				}
			}
		}
		_ = rows.Close()
		rep.check("auth.refresh_token_hashes_and_expiry", badRefresh == 0, fmt.Sprintf("invalid=%d", badRefresh))
	}
	var totpCount int64
	_ = dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE totp_secret_encrypted IS NOT NULL AND totp_secret_encrypted != ''`).Scan(&totpCount)
	if totpCount > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%d 个用户有 TOTP 加密 secret：已逐列对拍保留，离线校验不持 JWT_SECRET 无法解密验证", totpCount))
	}
}
