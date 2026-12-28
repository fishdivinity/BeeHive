package write

import "testing"

func TestResolveIconByNameParity(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"", "circle"},
		{"未知分类", "circle"},
		{"餐厅", "restaurant"},
		{"外卖", "restaurant"},
		{"打车", "local_taxi"},
		{"地铁", "subway"},
		{"公交车", "directions_bus"},
		{"高铁", "train"},
		{"飞机", "flight"},
		{"交通", "directions_transit"},
		{"车", "directions_car"},
		{"车辆", "directions_car"},
		{"购物", "shopping_bag"},
		{"聚会", "groups"},
		{"服饰", "checkroom"},
		{"超市", "local_grocery_store"},
		{"电影", "sports_esports"},
		// 顺序敏感：家庭先于家；家拦截居家/家居/物业/维修；保养才落到 build。
		{"家庭", "family_restroom"},
		{"家人", "family_restroom"},
		{"家", "chair"},
		{"居家", "chair"},
		{"维修", "chair"},
		{"保养", "build"},
		{"美妆", "brush"},
		{"话费", "network_cell"},
		{"会员", "subscriptions"},
		{"红包", "card_giftcard"},
		{"水电", "water_drop"},
		// 房贷先于住房；住房命中 home。
		{"房贷", "account_balance"},
		{"住房", "home"},
		{"工资", "attach_money"},
		// 退款按 Flutter 既有顺序落入 savings。
		{"退款", "savings"},
		{"教育", "menu_book"},
		{"医疗", "medical_services"},
		{"宠物", "pets"},
		{"健身", "fitness_center"},
		{"手机", "devices_other"},
		{"旅行", "card_travel"},
		{"酒店", "hotel"},
		{"烟酒", "local_bar"},
		{"母婴", "child_friendly"},
		{"停车", "local_parking"},
		{"加油", "local_gas_station"},
		{"汽车", "directions_car"},
		{"过路费", "alt_route"},
		{"快递", "local_shipping"},
		{"个税", "receipt_long"},
		{"捐赠", "volunteer_activism"},
		{"工作", "work"},
	}
	for _, tc := range cases {
		if got := ResolveIconByName(tc.name); got != tc.want {
			t.Errorf("ResolveIconByName(%q) = %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestIsMaterialIconType(t *testing.T) {
	// nil 表示"未设置 iconType"，按 Material 处理。
	if !IsMaterialIconType(nil) || !IsMaterialIconType("") || !IsMaterialIconType("   ") ||
		!IsMaterialIconType("material") || !IsMaterialIconType(" MATERIAL ") {
		t.Fatal("nil/blank/material iconType must be Material")
	}
	for _, v := range []any{"custom", "community", " image ", true, 1, []any{}} {
		if IsMaterialIconType(v) {
			t.Fatalf("iconType %#v must not be Material", v)
		}
	}
}

func TestEnsureMaterialCategoryIcon(t *testing.T) {
	// material + 空/缺 icon → 按名补默认图标，且不修改入参。
	input := map[string]any{"name": "医疗", "icon": nil, "iconType": "material"}
	out, changed := EnsureMaterialCategoryIconState(input)
	if !changed || out["icon"] != "medical_services" {
		t.Fatalf("material fill = %v changed=%v", out["icon"], changed)
	}
	if input["icon"] != nil {
		t.Fatal("Ensure must not mutate input map")
	}

	blank := map[string]any{"name": "未知分类", "icon": "   "}
	if out := EnsureMaterialCategoryIcon(blank); out["icon"] != "circle" {
		t.Fatalf("blank icon default = %v want circle", out["icon"])
	}
	missing := map[string]any{"name": "餐饮"}
	if out := EnsureMaterialCategoryIcon(missing); out["icon"] != "restaurant" {
		t.Fatalf("missing icon default = %v want restaurant", out["icon"])
	}
	nonString := map[string]any{"name": "医院", "icon": 3}
	if out := EnsureMaterialCategoryIcon(nonString); out["icon"] != "medical_services" {
		t.Fatalf("non-string icon default = %v", out["icon"])
	}
	for _, icon := range []string{"local_hospital", "category"} {
		explicit := map[string]any{"name": "医疗", "icon": icon, "iconType": "material"}
		out, changed := EnsureMaterialCategoryIconState(explicit)
		if changed || out["icon"] != icon {
			t.Fatalf("explicit icon %q overwritten: %v changed=%v", icon, out["icon"], changed)
		}
	}
	for _, iconType := range []string{"custom", "community"} {
		nonMaterial := map[string]any{"name": "医疗", "icon": nil, "iconType": iconType}
		out, changed := EnsureMaterialCategoryIconState(nonMaterial)
		if changed || out["icon"] != nil {
			t.Fatalf("%s icon must stay nil: %v changed=%v", iconType, out["icon"], changed)
		}
	}
}
