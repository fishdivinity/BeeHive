package mcp

import (
	"context"
	"testing"
)

// TestSearchSameSecondStableOrder 验证 MCP search 在同 happened_at 并列时按
// sync_id DESC 稳定输出（对齐上游 read_tools.search 的次级排序键，issue #135）。
func TestSearchSameSecondStableOrder(t *testing.T) {
	env := newProtocolEnv(t, nil)
	ctx := context.Background()
	sameTime := "2026-12-21 11:00:00.000000"
	seeds := []string{
		`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l1','u1','owner','2026-12-21 12:00:00.000000')`,
		`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, source_change_id)
			VALUES ('l1','tx-a','u1','expense',1.0,'` + sameTime + `','coffee a',1)`,
		`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, source_change_id)
			VALUES ('l1','tx-c','u1','expense',3.0,'` + sameTime + `','coffee c',2)`,
		`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, source_change_id)
			VALUES ('l1','tx-b','u1','expense',2.0,'` + sameTime + `','coffee b',3)`,
		// 更早的一条用于确认主排序仍是 happened_at DESC。
		`INSERT INTO read_tx_projection(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, source_change_id)
			VALUES ('l1','tx-z','u1','expense',9.0,'2026-12-21 10:59:59.000000','coffee older',4)`,
	}
	for _, stmt := range seeds {
		if _, err := env.st.DB().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	out, err := env.svc.toolSearch(ctx, &ToolCall{
		Auth:      &AuthContext{UserID: "u1"},
		Arguments: map[string]any{"q": "coffee"},
	})
	if err != nil {
		t.Fatalf("toolSearch: %v", err)
	}
	items, ok := out.([]any)
	if !ok {
		t.Fatalf("search result type = %T", out)
	}
	want := []string{"tx-c", "tx-b", "tx-a", "tx-z"}
	if len(items) != len(want) {
		t.Fatalf("search result count = %d want %d: %v", len(items), len(want), items)
	}
	for i, row := range items {
		m, ok := row.(map[string]any)
		if !ok {
			t.Fatalf("result[%d] type = %T", i, row)
		}
		if got := m["sync_id"]; got != want[i] {
			t.Fatalf("result[%d].sync_id = %v want %s (full=%v)", i, got, want[i], items)
		}
	}
}
