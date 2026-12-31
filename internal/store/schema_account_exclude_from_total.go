package store

// accountExcludeFromTotalMigration 对齐上游 0029_account_exclude_from_total：账户投影保存
// “不计入总资产”开关。迁移新增列时既有行默认 0（false），与上游 server_default
// 一致；该开关与 hidden 相互独立。
var accountExcludeFromTotalMigration = migration{
	Version: 12,
	Name:    "account_exclude_from_total",
	Stmts: []string{
		`ALTER TABLE user_account_projection ADD COLUMN exclude_from_total INTEGER NOT NULL DEFAULT 0`,
	},
}
