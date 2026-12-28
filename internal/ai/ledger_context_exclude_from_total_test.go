package ai

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLoadLedgerContextFiltersExcludedAccountsForSharedEditor(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	mustExec(t, st, `INSERT INTO users (id, email, password_hash, created_at) VALUES
		('u-owner','owner@test.com','x','2026-01-01 00:00:00.000000'),
		('u-editor','editor@test.com','x','2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO ledgers (id, user_id, external_id, name, currency, month_start_day, created_at) VALUES
		('l-ai','u-owner','ai-shared','Shared','CNY',1,'2026-01-01 00:00:00.000000'),
		('l-editor','u-editor','ai-own','Own','CNY',1,'2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO ledger_members (ledger_id, user_id, role, joined_at) VALUES
		('l-ai','u-owner','owner','2026-01-01 00:00:00.000000'),
		('l-ai','u-editor','editor','2026-01-01 00:00:00.000000'),
		('l-editor','u-editor','owner','2026-01-01 00:00:00.000000')`)
	mustExec(t, st, `INSERT INTO user_account_projection (user_id, sync_id, name, currency, hidden, exclude_from_total) VALUES
		('u-owner','a-normal','Normal','CNY',0,0),
		('u-owner','a-hidden','Hidden','CNY',1,0),
		('u-owner','a-private','Private','CNY',0,1),
		('u-editor','a-own','Own','CNY',0,0),
		('u-editor','a-own-private','OwnPrivate','CNY',0,1)`)
	svc := New(Options{Store: st, Clock: func() time.Time { return time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC) }})

	names := func(id *string, userID string) string {
		t.Helper()
		got, err := svc.LoadLedgerContext(ctx, id, userID)
		if err != nil {
			t.Fatalf("load context %s/%v: %v", userID, id, err)
		}
		out := make([]string, 0, len(got.Accounts))
		for _, account := range got.Accounts {
			out = append(out, account.Name)
		}
		return strings.Join(out, ",")
	}

	shared := "ai-shared"
	if got := names(&shared, "u-editor"); got != "Normal" {
		t.Fatalf("shared editor accounts = %q, want Normal only (hidden and excluded filtered)", got)
	}
	if got := names(&shared, "u-owner"); got != "Normal,Private" {
		t.Fatalf("shared owner accounts = %q, want Normal,Private (owner still sees excluded)", got)
	}
	if got := names(nil, "u-owner"); got != "Normal,Private" {
		t.Fatalf("owner personal accounts = %q, want Normal,Private", got)
	}
	if got := names(nil, "u-editor"); got != "Own,OwnPrivate" {
		t.Fatalf("editor personal accounts = %q, want Own,OwnPrivate (own excluded account stays visible)", got)
	}
}
