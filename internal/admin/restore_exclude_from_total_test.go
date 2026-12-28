package admin

import (
	"context"
	"database/sql"
	"testing"
)

func TestRestoreLegacySnapshotExcludeFromTotal(t *testing.T) {
	env := newAdminEnv(t)
	ctx := context.Background()
	if _, err := env.st.DB().ExecContext(ctx, `INSERT INTO users (id,email,password_hash,is_admin,is_enabled,created_at)
		VALUES ('u-restore','restore@example.com','x',0,1,'2026-01-01 00:00:00.000000')`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := env.st.DB().ExecContext(ctx, `INSERT INTO ledgers (id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-restore','u-restore','lg-restore','Book','CNY',1,'2026-01-01 00:00:00.000000')`); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	if _, err := env.st.DB().ExecContext(ctx, `INSERT INTO user_account_projection
		(user_id,sync_id,name,account_type,currency,initial_balance,source_change_id,hidden,exclude_from_total) VALUES
		('u-restore','acc-keep-true','Old','deposit','CNY',1000.0,1,0,1),
		('u-restore','acc-explicit-false','Reset','cash','CNY',500.0,2,0,1)`); err != nil {
		t.Fatalf("seed accounts: %v", err)
	}

	snapshot := map[string]any{
		"items": []any{},
		"accounts": []any{
			// Pre-0029 backup: no exclude key at all -> keep the existing true.
			map[string]any{
				"syncId": "acc-keep-true", "name": "Resurrected", "type": "deposit",
				"currency": "CNY", "initialBalance": 1000.0,
			},
			map[string]any{
				"syncId": "acc-explicit-false", "name": "Reset", "type": "cash",
				"currency": "CNY", "initialBalance": 500.0, "excludeFromTotal": false,
			},
			// Brand-new legacy snapshot account without the key -> default false.
			map[string]any{
				"syncId": "acc-new-legacy", "name": "New", "type": "cash",
				"currency": "CNY", "initialBalance": 200.0,
			},
			// snake_case compatibility key -> true.
			map[string]any{
				"syncId": "acc-snake-true", "name": "Snake", "type": "cash",
				"currency": "CNY", "initialBalance": 300.0, "exclude_from_total": true,
			},
		},
		"categories": []any{},
		"tags":       []any{},
		"budgets":    []any{},
	}
	if err := env.st.WithTx(ctx, func(tx *sql.Tx) error {
		return rebuildProjectionFromSnapshot(ctx, tx, "l-restore", "u-restore", snapshot, 123, env.now)
	}); err != nil {
		t.Fatalf("rebuild projection: %v", err)
	}

	want := map[string]struct {
		exclude int
		name    string
	}{
		"acc-keep-true":      {1, "Resurrected"},
		"acc-explicit-false": {0, "Reset"},
		"acc-new-legacy":     {0, "New"},
		"acc-snake-true":     {1, "Snake"},
	}
	for syncID, tc := range want {
		var (
			exclude int
			name    string
		)
		if err := env.st.DB().QueryRowContext(ctx,
			`SELECT exclude_from_total, name FROM user_account_projection WHERE user_id = 'u-restore' AND sync_id = ?`,
			syncID).Scan(&exclude, &name); err != nil {
			t.Fatalf("query %s: %v", syncID, err)
		}
		if exclude != tc.exclude || name != tc.name {
			t.Fatalf("%s = exclude:%d name:%q, want exclude:%d name:%q", syncID, exclude, name, tc.exclude, tc.name)
		}
	}
}
