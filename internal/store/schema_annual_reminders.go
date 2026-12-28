package store

// annualRemindersMigration 对齐上游 0030_annual_reminders：每个用户一条年度回顾
// 提醒状态（是否静音、上次展示/查看/隐藏年份）。该表不在投影/同步合并里，
// 只由 Web 年度回顾提醒写入；删除用户时级联清理。
var annualRemindersMigration = migration{
	Version: 13,
	Name:    "annual_reminders",
	Stmts: []string{
		`CREATE TABLE annual_reminders (
			user_id     TEXT    NOT NULL PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
			muted       INTEGER NOT NULL DEFAULT 0,
			shown_year  INTEGER NOT NULL DEFAULT 0,
			shown_at    INTEGER NOT NULL DEFAULT 0,
			viewed_year INTEGER NOT NULL DEFAULT 0,
			hidden_year INTEGER NOT NULL DEFAULT 0
		)`,
	},
}
