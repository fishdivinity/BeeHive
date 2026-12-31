package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestGitHubCommunityUpgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "v13.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applyMigrationsUpTo(t, s, 13)

	if SchemaVersion() != 14 {
		t.Fatalf("SchemaVersion=%d want 14", SchemaVersion())
	}
	before := tableColumns(t, s, "user_profiles")
	if before.columns["github_community_json"] {
		t.Fatal("v13 user_profiles unexpectedly has github_community_json")
	}

	now := FormatTime(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash, created_at) VALUES ('u1', 'u1@example.com', 'hash', ?)`, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO user_profiles(user_id, display_name, ai_config_json, updated_at) VALUES ('u1', '老用户', '{"strategy":"cloud_first"}', ?)`, now); err != nil {
		t.Fatalf("insert v13 profile: %v", err)
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate v13 -> v14: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 14 {
		t.Fatalf("schema version = %d want 14", version)
	}

	var name, columnType string
	var notNull, pk int
	var dflt sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT name, type, "notnull", pk, dflt_value FROM pragma_table_info('user_profiles') WHERE name='github_community_json'`).Scan(&name, &columnType, &notNull, &pk, &dflt); err != nil {
		t.Fatalf("read github_community_json column: %v", err)
	}
	if columnType != "TEXT" || notNull != 0 || pk != 0 || dflt.Valid {
		t.Fatalf("github_community_json column = type=%q notnull=%d pk=%d default=%v, want nullable TEXT", columnType, notNull, pk, dflt)
	}

	var displayName, aiConfig string
	var githubCommunity sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT display_name, ai_config_json, github_community_json FROM user_profiles WHERE user_id='u1'`).Scan(&displayName, &aiConfig, &githubCommunity); err != nil {
		t.Fatal(err)
	}
	if displayName != "老用户" || aiConfig != `{"strategy":"cloud_first"}` || githubCommunity.Valid {
		t.Fatalf("existing row = %q %q %v, want preserved fields and NULL github_community_json", displayName, aiConfig, githubCommunity)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE user_profiles SET github_community_json=? WHERE user_id='u1'`, `{"version":1}`); err != nil {
		t.Fatalf("update github_community_json: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT github_community_json FROM user_profiles WHERE user_id='u1'`).Scan(&githubCommunity); err != nil || !githubCommunity.Valid || githubCommunity.String != `{"version":1}` {
		t.Fatalf("updated github_community_json = %v err=%v", githubCommunity, err)
	}
}
