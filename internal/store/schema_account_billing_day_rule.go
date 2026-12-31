package store

// accountBillingDayRuleMigration 对齐上游 0028_account_billing_day_rule：账户投影保存信用卡
// 账单日当天消费的归属偏好（next_cycle / current_cycle，未设置为 NULL）。
// 迁移新增列时既有行默认 NULL，Web 端按默认 next_cycle 展示。
var accountBillingDayRuleMigration = migration{
	Version: 11,
	Name:    "account_billing_day_rule",
	Stmts: []string{
		`ALTER TABLE user_account_projection ADD COLUMN billing_day_rule TEXT`,
	},
}
