package write

import (
	"database/sql"
	"testing"
)

func TestWriteCategoryMaterialIconDefaults(t *testing.T) {
	env := newTestEnv(t)
	createSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories", "POST", "")

	// 1) 新建不传 icon → 事件与投影都补默认 Material 图标。
	med, err := env.eng.CreateCategory(env.ctx, createSc, map[string]any{
		"name": "医疗", "kind": "expense", "level": 1,
	})
	if err != nil {
		t.Fatalf("create 医疗: %v", err)
	}
	medID := *med.EntityID
	row, ok := env.projectionRow("user_category_projection", "user_id", testUser1, medID)
	if !ok || row["icon"] != "medical_services" {
		t.Fatalf("material create projection = %v ok=%v", row["icon"], ok)
	}
	if last := env.lastChange(); last.Payload["icon"] != "medical_services" {
		t.Fatalf("material create wire icon = %v", last.Payload["icon"])
	}

	// 2) custom 空 icon 保持 NULL（不被 Material 默认值覆盖）。
	custom, err := env.eng.CreateCategory(env.ctx, createSc, map[string]any{
		"name": "自定义", "kind": "expense", "level": 1,
		"icon": nil, "icon_type": "custom", "icon_cloud_file_id": "file-1",
	})
	if err != nil {
		t.Fatalf("create custom: %v", err)
	}
	customID := *custom.EntityID
	row, _ = env.projectionRow("user_category_projection", "user_id", testUser1, customID)
	if row["icon"] != nil {
		t.Fatalf("custom create icon = %v want nil", row["icon"])
	}
	if last := env.lastChange(); last.Payload["icon"] != nil {
		t.Fatalf("custom create wire icon = %v want nil", last.Payload["icon"])
	}

	// 3) 显式图标后改名不被覆盖（partial update 保留既有 icon）。
	updSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+medID, "PATCH", "")
	if _, err := env.eng.UpdateCategory(env.ctx, updSc, medID, map[string]any{"icon": "local_hospital"}); err != nil {
		t.Fatalf("set explicit icon: %v", err)
	}
	if _, err := env.eng.UpdateCategory(env.ctx, updSc, medID, map[string]any{"name": "体检"}); err != nil {
		t.Fatalf("rename category: %v", err)
	}
	row, _ = env.projectionRow("user_category_projection", "user_id", testUser1, medID)
	if row["icon"] != "local_hospital" {
		t.Fatalf("explicit icon overwritten by rename: %v", row["icon"])
	}

	// 4) custom 切回 material 且不带 icon → 按当前名字补齐默认（未知名称 → circle）。
	customUpdSc := env.userScope(testLedger, "/api/v1/write/ledgers/L1/categories/"+customID, "PATCH", "")
	if _, err := env.eng.UpdateCategory(env.ctx, customUpdSc, customID, map[string]any{
		"icon_type": "material", "icon": nil,
	}); err != nil {
		t.Fatalf("custom to material: %v", err)
	}
	row, _ = env.projectionRow("user_category_projection", "user_id", testUser1, customID)
	if row["icon"] != "circle" {
		t.Fatalf("switch to material icon = %v want circle", row["icon"])
	}
	if last := env.lastChange(); last.Payload["icon"] != "circle" {
		t.Fatalf("switch to material wire icon = %v want circle", last.Payload["icon"])
	}
}

func TestProjectionRebuildMaterialIconDefaults(t *testing.T) {
	// snapshot rebuild（admin restore）直接经 write.UpsertProjectionRow 落投影：
	// 统一入口也必须补 Material 默认图标，并保持 custom 空 icon 不变。
	env := newTestEnv(t)
	if err := env.st.WithTx(env.ctx, func(tx *sql.Tx) error {
		if err := UpsertProjectionRow(env.ctx, tx, categoryProjectionSpec(), testUser1, testUser1, 1, "rebuild_mat",
			map[string]any{"syncId": "rebuild_mat", "name": "医院", "kind": "expense", "level": 1, "icon": nil}, env.now); err != nil {
			return err
		}
		return UpsertProjectionRow(env.ctx, tx, categoryProjectionSpec(), testUser1, testUser1, 2, "rebuild_custom",
			map[string]any{
				"syncId": "rebuild_custom", "name": "医院自定义", "kind": "expense", "level": 1,
				"iconType": "custom", "icon": nil,
			}, env.now)
	}); err != nil {
		t.Fatalf("rebuild upsert: %v", err)
	}
	row, ok := env.projectionRow("user_category_projection", "user_id", testUser1, "rebuild_mat")
	if !ok || row["icon"] != "medical_services" {
		t.Fatalf("rebuild material icon = %v ok=%v", row["icon"], ok)
	}
	row, _ = env.projectionRow("user_category_projection", "user_id", testUser1, "rebuild_custom")
	if row["icon"] != nil {
		t.Fatalf("rebuild custom icon = %v want nil", row["icon"])
	}
}
