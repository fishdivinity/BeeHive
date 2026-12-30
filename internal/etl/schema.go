package etl

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/fishdivinity/beehive/internal/store"
)

// 结构基线校验：正向对照 fresh store.Migrate 的 Go schema，反向对照
// reverse_schema.sql。两边不是同一套索引名/数量，因此不把上游索引清单套到
// 正向目标上，而是各自与自己的独立基线逐项比对。

type schemaSnapshot struct {
	Tables map[string]*tableSchema
}

type tableSchema struct {
	Name    string
	RawSQL  string
	NormSQL string
	Columns []columnSchema
	FKs     []fkSchema
	Checks  []string
	Indexes map[string]*indexSchema
}

type columnSchema struct {
	Name    string
	Type    string
	NotNull int
	Default string
	PK      int
	Hidden  int
}

type fkSchema struct {
	Table    string
	From     string
	To       string
	OnUpdate string
	OnDelete string
	Match    string
}

type indexSchema struct {
	Name    string
	Table   string
	Unique  bool
	Partial bool
	NormSQL string
	Columns []indexColumnSchema
}

type indexColumnSchema struct {
	Seqno int
	Cid   int
	Name  string
	Desc  int
	Coll  string
	Key   int
}

type schemaIssue struct {
	Name   string
	Detail string
}

func loadSchemaSnapshot(ctx context.Context, db *sql.DB) (*schemaSnapshot, error) {
	snap := &schemaSnapshot{Tables: map[string]*tableSchema{}}
	rows, err := db.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	type tblRow struct{ name, sql string }
	var tbls []tblRow
	for rows.Next() {
		var name string
		var ddl sql.NullString
		if err := rows.Scan(&name, &ddl); err != nil {
			_ = rows.Close()
			return nil, err
		}
		tbls = append(tbls, tblRow{name, ddl.String})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for _, t := range tbls {
		ts := &tableSchema{
			Name:    t.name,
			RawSQL:  t.sql,
			NormSQL: normalizeSQL(t.sql),
			Checks:  extractChecks(t.sql),
			Indexes: map[string]*indexSchema{},
		}
		// columns（table_xinfo 含 hidden/generated）。
		cr, err := db.QueryContext(ctx, `SELECT cid, name, type, "notnull", dflt_value, pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid`, t.name)
		if err != nil {
			return nil, fmt.Errorf("读取表 %s 列：%w", t.name, err)
		}
		for cr.Next() {
			var cid int
			var cs columnSchema
			var dflt sql.NullString
			if err := cr.Scan(&cid, &cs.Name, &cs.Type, &cs.NotNull, &dflt, &cs.PK, &cs.Hidden); err != nil {
				_ = cr.Close()
				return nil, err
			}
			cs.Type = normalizeType(cs.Type)
			if dflt.Valid {
				cs.Default = normalizeSQL(dflt.String)
			}
			ts.Columns = append(ts.Columns, cs)
		}
		if err := cr.Err(); err != nil {
			_ = cr.Close()
			return nil, err
		}
		_ = cr.Close()

		// 外键声明。
		fr, err := db.QueryContext(ctx, `SELECT "table", "from", "to", on_update, on_delete, match FROM pragma_foreign_key_list(?) ORDER BY id, seq`, t.name)
		if err != nil {
			return nil, fmt.Errorf("读取表 %s 外键：%w", t.name, err)
		}
		for fr.Next() {
			var fk fkSchema
			var to sql.NullString
			if err := fr.Scan(&fk.Table, &fk.From, &to, &fk.OnUpdate, &fk.OnDelete, &fk.Match); err != nil {
				_ = fr.Close()
				return nil, err
			}
			fk.To = to.String
			ts.FKs = append(ts.FKs, fk)
		}
		if err := fr.Err(); err != nil {
			_ = fr.Close()
			return nil, err
		}
		_ = fr.Close()
		sort.Slice(ts.FKs, func(i, j int) bool {
			return fkKey(ts.FKs[i]) < fkKey(ts.FKs[j])
		})

		// 显式索引（origin='c'，即 CREATE [UNIQUE] INDEX；表级约束自带的
		// autoindex 由 NormSQL 比对覆盖）。
		ir, err := db.QueryContext(ctx, `SELECT name, "unique", partial, origin FROM pragma_index_list(?) ORDER BY name`, t.name)
		if err != nil {
			return nil, fmt.Errorf("读取表 %s 索引：%w", t.name, err)
		}
		type idxRow struct {
			name            string
			unique, partial bool
			origin          string
		}
		var idxRows []idxRow
		for ir.Next() {
			var r idxRow
			if err := ir.Scan(&r.name, &r.unique, &r.partial, &r.origin); err != nil {
				_ = ir.Close()
				return nil, err
			}
			idxRows = append(idxRows, r)
		}
		if err := ir.Err(); err != nil {
			_ = ir.Close()
			return nil, err
		}
		_ = ir.Close()
		for _, r := range idxRows {
			if r.origin != "c" {
				continue
			}
			idx := &indexSchema{Name: r.name, Table: t.name, Unique: r.unique, Partial: r.partial}
			var ddl sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, r.name).Scan(&ddl); err == nil {
				idx.NormSQL = normalizeSQL(ddl.String)
			}
			xr, err := db.QueryContext(ctx, `SELECT seqno, cid, name, "desc", coll, "key" FROM pragma_index_xinfo(?) ORDER BY seqno`, r.name)
			if err != nil {
				return nil, fmt.Errorf("读取索引 %s 列：%w", r.name, err)
			}
			for xr.Next() {
				var ic indexColumnSchema
				var cname sql.NullString
				if err := xr.Scan(&ic.Seqno, &ic.Cid, &cname, &ic.Desc, &ic.Coll, &ic.Key); err != nil {
					_ = xr.Close()
					return nil, err
				}
				ic.Name = cname.String
				idx.Columns = append(idx.Columns, ic)
			}
			if err := xr.Err(); err != nil {
				_ = xr.Close()
				return nil, err
			}
			_ = xr.Close()
			ts.Indexes[idx.Name] = idx
		}
		snap.Tables[t.name] = ts
	}
	return snap, nil
}

func normalizeType(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), " "))
}

// normalizeSQL 把 SQL 切成 token 再统一以单空格连接：去引号标识符折小写、
// 字符串字面量保留原样、空白/注释折叠，避免纯排版差异误报。
func normalizeSQL(raw string) string {
	tokens := sqlTokens(raw)
	return strings.Join(tokens, " ")
}

func sqlTokens(raw string) []string {
	var out []string
	i, n := 0, len(raw)
	for i < n {
		c := raw[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			i++
			continue
		}
		// 注释。
		if c == '-' && i+1 < n && raw[i+1] == '-' {
			for i < n && raw[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && raw[i+1] == '*' {
			i += 2
			for i+1 < n && (raw[i] != '*' || raw[i+1] != '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		// 字符串字面量（单引号，'' 转义）。
		if c == '\'' {
			start := i
			i++
			for i < n {
				if raw[i] == '\'' {
					if i+1 < n && raw[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out = append(out, raw[start:i])
			continue
		}
		// 引号标识符："x" / `x` / [x]，去引号并折小写。
		if c == '"' || c == '`' || c == '[' {
			closer := c
			if c == '[' {
				closer = ']'
			}
			i++
			var b strings.Builder
			for i < n {
				if raw[i] == closer {
					if closer != ']' && i+1 < n && raw[i+1] == closer {
						b.WriteByte(closer)
						i += 2
						continue
					}
					i++
					break
				}
				b.WriteByte(raw[i])
				i++
			}
			out = append(out, strings.ToLower(b.String()))
			continue
		}
		// 单词/标识符/数字。
		if isWordByte(c) {
			start := i
			i++
			for i < n && isWordByte(raw[i]) {
				i++
			}
			out = append(out, strings.ToLower(raw[start:i]))
			continue
		}
		// 多字符操作符按连续操作符字符归一并折小写。
		if strings.ContainsRune("=<>!+-*/%|&", rune(c)) {
			start := i
			for i < n && strings.ContainsRune("=<>!+-*/%|&", rune(raw[i])) {
				i++
			}
			out = append(out, strings.ToLower(raw[start:i]))
			continue
		}
		out = append(out, string(c))
		i++
	}
	return out
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c >= 0x80
}

// extractChecks 从 CREATE TABLE SQL 中提取所有 CHECK(...) 表达式（忽略字符串
// 与注释里的关键字），并做同样的 token 归一化以便稳定比较。
func extractChecks(raw string) []string {
	var checks []string
	n := len(raw)
	i := 0
	for i < n {
		c := raw[i]
		if c == '\'' {
			i++
			for i < n {
				if raw[i] == '\'' {
					if i+1 < n && raw[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '"' || c == '`' || c == '[' {
			closer := c
			if c == '[' {
				closer = ']'
			}
			i++
			for i < n && raw[i] != closer {
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if c == '-' && i+1 < n && raw[i+1] == '-' {
			for i < n && raw[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && raw[i+1] == '*' {
			i += 2
			for i+1 < n && (raw[i] != '*' || raw[i+1] != '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		if isWordByte(c) {
			start := i
			i++
			for i < n && isWordByte(raw[i]) {
				i++
			}
			word := strings.ToLower(raw[start:i])
			if word != "check" {
				continue
			}
			j := i
			for j < n && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j >= n || raw[j] != '(' {
				continue
			}
			// 捕获配平的括号表达式（含引号内的括号忽略）。
			startExpr := j
			depth := 0
			k := j
			for k < n {
				ch := raw[k]
				if ch == '\'' {
					k++
					for k < n {
						if raw[k] == '\'' {
							if k+1 < n && raw[k+1] == '\'' {
								k += 2
								continue
							}
							k++
							break
						}
						k++
					}
					continue
				}
				if ch == '"' || ch == '`' || ch == '[' {
					closer := ch
					if ch == '[' {
						closer = ']'
					}
					k++
					for k < n && raw[k] != closer {
						k++
					}
					if k < n {
						k++
					}
					continue
				}
				if ch == '(' {
					depth++
				} else if ch == ')' {
					depth--
					if depth == 0 {
						k++
						break
					}
				}
				k++
			}
			checks = append(checks, normalizeSQL(raw[startExpr:k]))
			i = k
			continue
		}
		i++
	}
	sort.Strings(checks)
	return checks
}

func fkKey(f fkSchema) string {
	return strings.Join([]string{f.Table, f.From, f.To, f.OnUpdate, f.OnDelete, f.Match}, "|")
}

func fkDisplay(f fkSchema) string {
	return fmt.Sprintf("%s(%s)→%s(%s) on_update=%s on_delete=%s match=%s",
		f.From, f.From, f.Table, f.To, f.OnUpdate, f.OnDelete, f.Match)
}

func columnDisplay(c columnSchema) string {
	return fmt.Sprintf("name=%s type=%s notnull=%d default=%q pk=%d hidden=%d",
		c.Name, c.Type, c.NotNull, c.Default, c.PK, c.Hidden)
}

func indexDisplay(ix *indexSchema) string {
	cols := make([]string, 0, len(ix.Columns))
	for _, c := range ix.Columns {
		cols = append(cols, fmt.Sprintf("%s:%d(%d,%s)", c.Name, c.Cid, c.Desc, c.Coll))
	}
	return fmt.Sprintf("table=%s unique=%v partial=%v columns=[%s] sql=%s",
		ix.Table, ix.Unique, ix.Partial, strings.Join(cols, ","), ix.NormSQL)
}

func compareSchemas(expected, actual *schemaSnapshot) []schemaIssue {
	var issues []schemaIssue
	add := func(name, detail string) {
		issues = append(issues, schemaIssue{Name: name, Detail: detail})
	}
	var expNames, actNames []string
	for n := range expected.Tables {
		expNames = append(expNames, n)
	}
	for n := range actual.Tables {
		actNames = append(actNames, n)
	}
	sort.Strings(expNames)
	sort.Strings(actNames)
	for _, n := range expNames {
		if _, ok := actual.Tables[n]; !ok {
			add("schema.table."+n, "缺少表")
		}
	}
	for _, n := range actNames {
		if _, ok := expected.Tables[n]; !ok {
			add("schema.table."+n, "基线之外的多余表")
		}
	}
	for _, name := range expNames {
		exp := expected.Tables[name]
		act, ok := actual.Tables[name]
		if !ok {
			continue
		}
		// 列定义/顺序。
		if len(exp.Columns) != len(act.Columns) {
			add("schema.columns."+name, fmt.Sprintf("列数不一致：期望 %d，实际 %d", len(exp.Columns), len(act.Columns)))
		} else {
			for i := range exp.Columns {
				ec, ac := exp.Columns[i], act.Columns[i]
				if ec.Name != ac.Name {
					add("schema.columns."+name, fmt.Sprintf("第 %d 列名不一致：期望 %s，实际 %s", i, ec.Name, ac.Name))
					break
				}
				if ec.Type != ac.Type || ec.NotNull != ac.NotNull || ec.Default != ac.Default || ec.PK != ac.PK || ec.Hidden != ac.Hidden {
					add("schema.columns."+name, fmt.Sprintf("列 %s 定义不一致：期望 %s，实际 %s", ec.Name, columnDisplay(ec), columnDisplay(ac)))
					break
				}
			}
		}
		// 显式索引。
		var idxNames []string
		for n := range exp.Indexes {
			idxNames = append(idxNames, n)
		}
		sort.Strings(idxNames)
		for _, n := range idxNames {
			ei := exp.Indexes[n]
			ai, ok := act.Indexes[n]
			if !ok {
				add("schema.index."+n, fmt.Sprintf("缺少索引（表 %s）：%s", name, indexDisplay(ei)))
				continue
			}
			if ei.Unique != ai.Unique || ei.Partial != ai.Partial || ei.Table != ai.Table ||
				ei.NormSQL != ai.NormSQL || indexColsKey(ei.Columns) != indexColsKey(ai.Columns) {
				add("schema.index."+n, fmt.Sprintf("索引定义不一致：期望 %s，实际 %s", indexDisplay(ei), indexDisplay(ai)))
			}
		}
		var actIdxNames []string
		for n := range act.Indexes {
			actIdxNames = append(actIdxNames, n)
		}
		sort.Strings(actIdxNames)
		for _, n := range actIdxNames {
			if _, ok := exp.Indexes[n]; !ok {
				add("schema.index."+n, fmt.Sprintf("多余索引（表 %s）：%s", name, indexDisplay(act.Indexes[n])))
			}
		}
		// 外键声明。
		if fkListKey(exp.FKs) != fkListKey(act.FKs) {
			add("schema.foreign_keys."+name, fmt.Sprintf("外键声明不一致：期望 %s，实际 %s",
				fkListDisplay(exp.FKs), fkListDisplay(act.FKs)))
		}
		// CHECK 约束。
		if strings.Join(exp.Checks, "\x00") != strings.Join(act.Checks, "\x00") {
			add("schema.checks."+name, fmt.Sprintf("CHECK 约束不一致：期望 %v，实际 %v", exp.Checks, act.Checks))
		}
		// 其余表级约束（PK/UNIQUE/AUTOINCREMENT/ON CONFLICT 等）由规范化
		// CREATE TABLE 语句补充比对。
		if exp.NormSQL != act.NormSQL {
			add("schema.sql."+name, fmt.Sprintf("CREATE TABLE 语句与基线不一致：期望 %.300s，实际 %.300s", exp.NormSQL, act.NormSQL))
		}
	}
	sort.Slice(issues, func(i, j int) bool {
		if issues[i].Name == issues[j].Name {
			return issues[i].Detail < issues[j].Detail
		}
		return issues[i].Name < issues[j].Name
	})
	return issues
}

func indexColsKey(cols []indexColumnSchema) string {
	var b strings.Builder
	for _, c := range cols {
		fmt.Fprintf(&b, "%d|%d|%s|%d|%s|%d;", c.Seqno, c.Cid, c.Name, c.Desc, c.Coll, c.Key)
	}
	return b.String()
}

func fkListKey(fks []fkSchema) string {
	parts := make([]string, len(fks))
	for i, f := range fks {
		parts[i] = fkKey(f)
	}
	return strings.Join(parts, "\x00")
}

func fkListDisplay(fks []fkSchema) string {
	if len(fks) == 0 {
		return "[]"
	}
	parts := make([]string, len(fks))
	for i, f := range fks {
		parts[i] = fkDisplay(f)
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

func schemaCounts(s *schemaSnapshot) (tables, indexes, fks, checks int) {
	for _, t := range s.Tables {
		tables++
		indexes += len(t.Indexes)
		fks += len(t.FKs)
		checks += len(t.Checks)
	}
	return
}

// applySchemaComparison 把结构差异写成失败检查项；无差异时写一条摘要。
func applySchemaComparison(rep *VerifyReport, expected, actual *schemaSnapshot, direction string) {
	issues := compareSchemas(expected, actual)
	if len(issues) == 0 {
		t, i, f, c := schemaCounts(expected)
		rep.check("schema."+direction, true, fmt.Sprintf("tables=%d indexes=%d foreign_keys=%d checks=%d 与基线一致", t, i, f, c))
		return
	}
	for _, is := range issues {
		rep.check(is.Name, false, is.Detail)
	}
}

var (
	goSchemaOnce     sync.Once
	goSchemaCache    *schemaSnapshot
	goSchemaCacheErr error
)

// goSchemaBaseline 每次进程通过 fresh store.Migrate 构建一次不可变基线。
func goSchemaBaseline(ctx context.Context) (*schemaSnapshot, error) {
	goSchemaOnce.Do(func() {
		// 内存库执行 fresh store.Migrate：不依赖临时目录/文件系统，且与目标库隔离。
		st, err := store.Open(ctx, ":memory:")
		if err != nil {
			goSchemaCacheErr = err
			return
		}
		if err := st.Migrate(ctx); err != nil {
			_ = st.Close()
			goSchemaCacheErr = err
			return
		}
		snap, err := loadSchemaSnapshot(ctx, st.DB())
		if closeErr := st.Close(); err == nil {
			err = closeErr
		}
		goSchemaCache, goSchemaCacheErr = snap, err
	})
	return goSchemaCache, goSchemaCacheErr
}

var (
	reverseSchemaOnce     sync.Once
	reverseSchemaCache    *schemaSnapshot
	reverseSchemaCacheErr error
)

// reverseSchemaBaseline 用内嵌 reverse_schema.sql 在临时库上执行后取结构基线。
func reverseSchemaBaseline(ctx context.Context) (*schemaSnapshot, error) {
	reverseSchemaOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			reverseSchemaCacheErr = err
			return
		}
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(1)
		if err := db.PingContext(ctx); err != nil {
			reverseSchemaCacheErr = err
			return
		}
		if err := execScript(ctx, db, reverseSchemaSQL); err != nil {
			reverseSchemaCacheErr = err
			return
		}
		snap, err := loadSchemaSnapshot(ctx, db)
		reverseSchemaCache, reverseSchemaCacheErr = snap, err
	})
	return reverseSchemaCache, reverseSchemaCacheErr
}
