package store

// githubCommunityMigration 对齐上游 0031_github_community：user_profiles 增加
// GitHub 社区档案与展示偏好的 JSON 文本列，可空；无值和显式清空都存 NULL。
var githubCommunityMigration = migration{
	Version: 14,
	Name:    "github_community",
	Stmts: []string{
		`ALTER TABLE user_profiles ADD COLUMN github_community_json TEXT`,
	},
}
