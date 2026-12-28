package read_test

import (
	"database/sql"
	"testing"

	"github.com/fishdivinity/beehive/internal/read"
)

// 回归：App 4.1.1 曾把数值 kind 的分类推上云（#126 之后新 push 已拒绝非法
// kind，但历史同步数据仍可能留存）；Web 分类页按 kind 直接索引
// {expense,income,transfer} 分组，未知值会让整页渲染抛 TypeError。读接口必须把
// 非法 kind 归一为 expense，同时保留合法 kind 与原始名称。
func TestCategoryReadsNormalizeUnknownKind(t *testing.T) {
	env := newTestEnv(t)
	seedCoreData(env)
	// 直接落历史异常数据到读投影，不经过 /sync/push 校验（新 push 会拒绝非法 kind，
	// 但迁移前已入库的坏行仍存在，读接口必须容错）。
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(env.ctx, `
			INSERT INTO user_category_projection
				(user_id, sync_id, name, kind, level, sort_order, icon_type)
			VALUES
				('u1', 'cat-numeric-kind', '2026-10-31 15', '17', 1, 0, 'material'),
				('u1', 'cat-transfer', '转账', 'transfer', 1, 0, 'material')`)
		return err
	}); err != nil {
		t.Fatalf("seed historical category projection: %v", err)
	}

	workspace, err := env.svc.WorkspaceCategories(env.ctx, "u1", read.WorkspaceListFilter{})
	if err != nil {
		t.Fatalf("WorkspaceCategories: %v", err)
	}
	if len(workspace) != 5 {
		t.Fatalf("workspace categories len = %d, want 5: %+v", len(workspace), workspace)
	}
	byID := make(map[string]read.WorkspaceCategoryOut, len(workspace))
	for _, category := range workspace {
		if category.Kind != "expense" && category.Kind != "income" && category.Kind != "transfer" {
			t.Fatalf("workspace category %q kept invalid kind %q", category.ID, category.Kind)
		}
		byID[category.ID] = category
	}
	if got := byID["cat-numeric-kind"].Kind; got != "expense" {
		t.Fatalf("numeric-kind category kind = %q, want expense", got)
	}
	if got := byID["cat-numeric-kind"].Name; got != "2026-10-31 15" {
		t.Fatalf("numeric-kind category name = %q, want original name preserved", got)
	}
	if got := byID["cat-transfer"].Kind; got != "transfer" {
		t.Fatalf("transfer category kind = %q, want transfer", got)
	}
	if got := byID["cat-salary"].Kind; got != "income" {
		t.Fatalf("income category kind = %q, want income", got)
	}
	if got := byID["cat-food"].Kind; got != "expense" {
		t.Fatalf("expense category kind = %q, want expense", got)
	}

	ledger, err := env.svc.ListCategories(env.ctx, "u1", "lg1")
	if err != nil {
		t.Fatalf("ListCategories: %v", err)
	}
	if len(ledger) != 5 {
		t.Fatalf("ledger categories len = %d, want 5: %+v", len(ledger), ledger)
	}
	ledgerByID := make(map[string]read.ReadCategoryOut, len(ledger))
	for _, category := range ledger {
		if category.Kind != "expense" && category.Kind != "income" && category.Kind != "transfer" {
			t.Fatalf("ledger category %q kept invalid kind %q", category.ID, category.Kind)
		}
		ledgerByID[category.ID] = category
	}
	if got := ledgerByID["cat-numeric-kind"].Kind; got != "expense" {
		t.Fatalf("ledger numeric-kind category kind = %q, want expense", got)
	}
	if got := ledgerByID["cat-transfer"].Kind; got != "transfer" {
		t.Fatalf("ledger transfer category kind = %q, want transfer", got)
	}
}
