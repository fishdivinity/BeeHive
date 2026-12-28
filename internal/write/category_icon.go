package write

import (
	"maps"
	"strings"
)

// flutterRenames 对齐上游 category_icon.FLUTTER_RENAMES。
// resolve_icon_by_name 直接返回 Material Symbols ligature 名；该表保留用于与
// Flutter 侧 Icons 名称对照，避免以后补映射时重新翻源码。
var flutterRenames = map[string]string{
	"boat":                "directions_boat",
	"compass":             "explore",
	"energy_savings_leaf": "eco",
	"euro":                "euro_symbol",
	"face_retouching":     "face",
	"money":               "attach_money",
	"oil_barrel":          "propane_tank",
	"part_time":           "schedule",
	"real_estate_agent":   "home_work",
	"yen":                 "currency_yen",
}

// ResolveIconByName 按分类名字模糊匹配推导 Material 图标（上游
// resolve_icon_by_name 的 1:1 移植）。顺序敏感：先匹配的关键词会抢先命中，
// 不要按"更合理"重排（例如"家庭"先于"家"、"房贷"先于"住房"、"退款"归 savings）。
// 空名字或无命中返回 circle（与 Flutter 默认分支一致）。
func ResolveIconByName(name string) string {
	if name == "" {
		return "circle"
	}
	n := name
	hasAny := func(kws ...string) bool {
		for _, kw := range kws {
			if strings.Contains(n, kw) {
				return true
			}
		}
		return false
	}

	if hasAny("餐", "饭", "吃", "外卖") {
		return "restaurant"
	}
	if strings.Contains(n, "打车") {
		return "local_taxi"
	}
	if strings.Contains(n, "地铁") {
		return "subway"
	}
	if strings.Contains(n, "公交") {
		return "directions_bus"
	}
	if hasAny("高铁", "火车") {
		return "train"
	}
	if strings.Contains(n, "飞机") {
		return "flight"
	}
	if hasAny("交通", "出行") {
		return "directions_transit"
	}
	if n == "车" || hasAny("车辆", "车贷", "购车", "爱车") {
		return "directions_car"
	}
	if hasAny("购物", "百货", "网购", "淘宝", "京东") {
		return "shopping_bag"
	}
	if hasAny("社交", "聚会", "朋友", "聚餐") {
		return "groups"
	}
	if strings.Contains(n, "服饰") || hasAny("衣", "鞋", "裤", "帽") {
		return "checkroom"
	}
	if hasAny("超市", "生鲜", "菜", "粮油", "蔬菜", "水果") {
		return "local_grocery_store"
	}
	if hasAny("娱乐", "游戏", "电影", "影院") {
		return "sports_esports"
	}
	if hasAny("家庭", "家人", "家属") {
		return "family_restroom"
	}
	if hasAny("居家", "家", "家居", "物业", "维修") {
		return "chair"
	}
	if hasAny("美妆", "化妆", "护肤", "美容") {
		return "brush"
	}
	if hasAny("通讯", "话费", "宽带", "流量") {
		return "network_cell"
	}
	if hasAny("订阅", "会员", "流媒体") {
		return "subscriptions"
	}
	if hasAny("礼物", "红包", "礼金", "请客", "人情") {
		return "card_giftcard"
	}
	if hasAny("水", "电", "煤", "燃气") {
		return "water_drop"
	}
	if hasAny("房贷", "按揭", "贷款", "信用卡") {
		return "account_balance"
	}
	if hasAny("住房", "房租", "房", "租") {
		return "home"
	}
	if hasAny("工资", "收入", "奖金", "报销", "兼职", "转账") {
		return "attach_money"
	}
	if hasAny("理财", "利息", "基金", "股票", "退款") {
		return "savings"
	}
	if hasAny("教育", "学习", "培训", "书") {
		return "menu_book"
	}
	if hasAny("医疗", "医院", "药", "体检") {
		return "medical_services"
	}
	if strings.Contains(n, "宠物") || strings.Contains(n, "猫") || strings.Contains(n, "狗") {
		return "pets"
	}
	if hasAny("运动", "健身", "球", "跑步") {
		return "fitness_center"
	}
	if hasAny("数码", "电子", "手机", "电脑") {
		return "devices_other"
	}
	if hasAny("旅行", "旅游", "出差", "机票") {
		return "card_travel"
	}
	if hasAny("酒店", "住宿", "民宿") {
		return "hotel"
	}
	if hasAny("烟", "酒", "茶") {
		return "local_bar"
	}
	if hasAny("母婴", "孩子", "奶粉") {
		return "child_friendly"
	}
	if strings.Contains(n, "停车") {
		return "local_parking"
	}
	if strings.Contains(n, "加油") {
		return "local_gas_station"
	}
	if hasAny("保养", "维修") {
		return "build"
	}
	if hasAny("汽车", "车辆") || n == "车" {
		return "directions_car"
	}
	if hasAny("过路费", "过桥费") {
		return "alt_route"
	}
	if hasAny("快递", "邮寄") {
		return "local_shipping"
	}
	if hasAny("税", "社保", "公积金", "罚款") {
		return "receipt_long"
	}
	if hasAny("捐赠", "公益") {
		return "volunteer_activism"
	}
	if hasAny("工作", "办公", "出差", "职场", "会议") {
		return "work"
	}
	return "circle"
}

// IsMaterialIconType 判断分类图标类型是否依赖 Material 图标名。
// iconType 缺失/nil/空串/空白/material（大小写不敏感）→ material；
// custom / community 等非 Material 类型不按名称强填 icon。
func IsMaterialIconType(iconType any) bool {
	if iconType == nil {
		return true
	}
	s, ok := iconType.(string)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "material":
		return true
	default:
		return false
	}
}

// EnsureMaterialCategoryIcon 确保 Material 模式分类带非空 icon；仍为空/空白时
// 按分类名补齐默认图标，避免 icon:null 继续写进事件流与投影表。
// custom / community 原样返回；已有非空 icon（含显式 'category'）保留。
func EnsureMaterialCategoryIcon(payload map[string]any) map[string]any {
	out, _ := EnsureMaterialCategoryIconState(payload)
	return out
}

// EnsureMaterialCategoryIconState 与 EnsureMaterialCategoryIcon 相同，同时返回
// 是否实际改写了 icon（供 push 决定是否把 icon 回写进 wire 事件，避免局部更新
// 凭空多出一个 icon 键）。
func EnsureMaterialCategoryIconState(payload map[string]any) (map[string]any, bool) {
	if payload == nil || !IsMaterialIconType(payload["iconType"]) {
		return payload, false
	}
	if icon, ok := payload["icon"].(string); ok && strings.TrimSpace(icon) != "" {
		return payload, false
	}
	name, _ := payload["name"].(string)
	out := make(map[string]any, len(payload)+1)
	maps.Copy(out, payload)
	out["icon"] = ResolveIconByName(name)
	return out, true
}
