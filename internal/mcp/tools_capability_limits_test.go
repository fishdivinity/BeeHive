package mcp

import (
	"context"
	"testing"

	"github.com/fishdivinity/beehive/internal/config"
)

func capabilitySeedMemberProfile(t *testing.T, env *testEnv) {
	t.Helper()
	seeds := []string{
		`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l1', 'u1', 'owner', '2026-12-21 12:00:00.000000')`,
		`INSERT INTO user_profiles(user_id, display_name, avatar_file_id, avatar_version, primary_currency, updated_at)
			VALUES ('u1', 'Owner', 'avatar-file-1', 3, 'CNY', '2026-12-21 12:00:00.000000')`,
	}
	for _, stmt := range seeds {
		if _, err := env.st.DB().ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func capabilityAvatarURL(t *testing.T, env *testEnv) string {
	t.Helper()
	out, err := env.svc.handlers["list_ledger_members"](context.Background(), &ToolCall{
		Name: "list_ledger_members", Auth: &AuthContext{UserID: "u1"},
		Arguments: map[string]any{"ledger_id": "ext-l1"},
	})
	if err != nil {
		t.Fatalf("list_ledger_members: %v", err)
	}
	members, ok := out.([]any)
	if !ok || len(members) != 1 {
		t.Fatalf("list_ledger_members = %T %v", out, out)
	}
	member, ok := members[0].(map[string]any)
	if !ok {
		t.Fatalf("member = %T", members[0])
	}
	url, _ := member["avatar_url"].(string)
	if member["avatar_version"] != int64(3) && member["avatar_version"] != 3 {
		t.Fatalf("avatar_version = %v", member["avatar_version"])
	}
	return url
}

// TestListLedgerMembersAvatarUsesConfiguredPrefix verifies the member avatar URL
// follows API_PREFIX and falls back to /api/v1 when no config is injected.
func TestListLedgerMembersAvatarUsesConfiguredPrefix(t *testing.T) {
	custom := stateRetentionRegisterHandlers(t, newProtocolEnv(t, func(opts *Options) {
		opts.Config = &config.Config{APIPrefix: "/custom"}
	}))
	capabilitySeedMemberProfile(t, custom)
	if got, want := capabilityAvatarURL(t, custom), "/custom/profile/avatar/u1?v=3"; got != want {
		t.Fatalf("avatar_url with custom prefix = %q want %q", got, want)
	}

	fallback := stateRetentionRegisterHandlers(t, newProtocolEnv(t, nil))
	capabilitySeedMemberProfile(t, fallback)
	if got, want := capabilityAvatarURL(t, fallback), "/api/v1/profile/avatar/u1?v=3"; got != want {
		t.Fatalf("avatar_url without config = %q want %q", got, want)
	}
}
