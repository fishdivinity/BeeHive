package store

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/contract"
)

// projectionEnvelope 是投影表里不由 merge 映射表决定的系统列。
//
// 它们承担作用域与诊断职责：ledger_id / user_id 定位这一行属于谁，
// source_change_id 记录这一行是哪次 materialize 写的。
// 主键的第二列 sync_id 不在这里——它由映射表的 syncId 行决定。
var projectionEnvelope = map[string][]string{
	"user_account_projection":       {"user_id", "source_change_id"},
	"user_category_projection":      {"user_id", "source_change_id"},
	"user_tag_projection":           {"user_id", "source_change_id"},
	"user_exchange_rate_projection": {"user_id", "source_change_id"},
	// pending_attachment_gc_json / attachment_gc_after 是附件延迟 GC 的
	// 系统列，不是同步 merge 字段。
	"read_tx_projection":     {"ledger_id", "user_id", "source_change_id", "pending_attachment_gc_json", "attachment_gc_after"},
	"read_budget_projection": {"ledger_id", "user_id", "source_change_id"},
}

// projectionPK 按同步通道给出主键：实体身份永远是 (作用域键, sync_id)，
// 作用域键由 scope 决定，不是手抄的期望值。
func projectionPK(scope string) []string {
	if scope == "ledger" {
		return []string{"ledger_id", "sync_id"}
	}
	return []string{"user_id", "sync_id"}
}

// TestProjectionColumnsMatchMergeSpecs 保证「建表语句与映射表逐列一致」。
//
// 投影表的列只能来自两处：contract.MergeSpecs 的 merge 映射，以及上面的系统列。
// 任何一侧单独改都会在这里失败——投影列很容易漏掉（少一列就静默丢字段）。
func TestProjectionColumnsMatchMergeSpecs(t *testing.T) {
	s := openTestStore(t)

	seen := map[string]bool{}
	for _, spec := range contract.MergeSpecs {
		if seen[spec.Table] {
			t.Fatalf("投影表 %s 被多个 merge 实体使用", spec.Table)
		}
		seen[spec.Table] = true

		want := map[string]bool{}
		for _, column := range projectionEnvelope[spec.Table] {
			want[column] = true
		}
		for _, field := range spec.Fields {
			if want[field.Column] {
				t.Fatalf("%s.%s 被声明了两次（系统列或另一字段）", spec.Table, field.Column)
			}
			want[field.Column] = true
		}

		got := tableColumns(t, s, spec.Table)
		if diff := setDiff(want, got.columns); len(diff) > 0 {
			t.Fatalf("%s 缺少 merge 映射要求（或系统）的列：%v", spec.Table, diff)
		}
		if diff := setDiff(got.columns, want); len(diff) > 0 {
			t.Fatalf("%s 有多余的列（不在任何 merge 映射里）：%v", spec.Table, diff)
		}

		wantPK := projectionPK(spec.Scope)
		if strings.Join(got.primary, ",") != strings.Join(wantPK, ",") {
			t.Fatalf("%s 的主键为 %v，期望 %v", spec.Table, got.primary, wantPK)
		}

		// 时间与 JSON 列必须是 TEXT：SQLite 动态类型不会当场报错，
		// 写错只会在 ORDER BY 与范围查询上出错，那时已经很难定位。
		for _, field := range spec.Fields {
			if field.Transform == "" {
				continue
			}
			if typ := got.kind[field.Column]; typ != "TEXT" {
				t.Fatalf("%s.%s 的转换是 %s，列类型应为 TEXT，实际 %q",
					spec.Table, field.Column, field.Transform, typ)
			}
		}
	}

	for table := range projectionEnvelope {
		if !seen[table] {
			t.Fatalf("投影表 %s 存在，但没有任何 merge 实体声明它", table)
		}
	}

	// 反方向也要守：库里多出一张 *_projection 而映射表里没有，说明有人绕过契约加了列。
	for _, table := range projectionTables(t, s) {
		if !seen[table] {
			t.Fatalf("投影表 %s 不在任何 merge 映射里：先更新 contract spec 的 merge 映射，再建表", table)
		}
	}
}

// projectionInfo 是一张表的列定义：列名集合、按主键序号排好的主键列、列名到类型。
type projectionInfo struct {
	columns map[string]bool
	primary []string
	kind    map[string]string
}

// tableColumns 读 PRAGMA table_info，取列名、主键顺序与声明类型。
func tableColumns(t *testing.T, s *Store, table string) projectionInfo {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT name, type, pk FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("读 %s 的列定义：%v", table, err)
	}
	defer func() { _ = rows.Close() }()

	out := projectionInfo{columns: map[string]bool{}, kind: map[string]string{}}
	type pkColumn struct {
		order int
		name  string
	}
	var pks []pkColumn
	for rows.Next() {
		var (
			name, typ string
			order     int
		)
		if err := rows.Scan(&name, &typ, &order); err != nil {
			t.Fatalf("读 %s 的列定义：%v", table, err)
		}
		out.columns[name] = true
		out.kind[name] = typ
		if order > 0 {
			pks = append(pks, pkColumn{order: order, name: name})
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("读 %s 的列定义：%v", table, err)
	}
	if len(out.columns) == 0 {
		t.Fatalf("投影表 %s 不存在或没有任何列", table)
	}
	sort.Slice(pks, func(i, j int) bool { return pks[i].order < pks[j].order })
	for _, pk := range pks {
		out.primary = append(out.primary, pk.name)
	}
	return out
}

// projectionTables 列出库里所有 *_projection 表。
func projectionTables(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT name FROM sqlite_master WHERE type='table' AND name GLOB '*_projection' ORDER BY name`)
	if err != nil {
		t.Fatalf("列举投影表：%v", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("列举投影表：%v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("列举投影表：%v", err)
	}
	return names
}

// setDiff 返回 left 里有、right 里没有的名字，排序后便于比对输出。
func setDiff(left, right map[string]bool) []string {
	var out []string
	for name := range left {
		if !right[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
