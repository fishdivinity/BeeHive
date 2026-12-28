package routers

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// Golden：/sync/full 内嵌 content 对 attachments 三态的形状（投影 [] / 缺省 NULL /
// 非空，非空由 TestParitySyncFullContentHTTPOracle 覆盖）。
// Oracle 由 CPython 3.13.17 json.dumps(snapshot_builder 同形 snapshot, ensure_ascii=False)
// 独立生成（脚本仅临时运行，不依赖 Go 输出）；attachments 为空或缺省时上游省略该键
// （third_party/BeeCount-Cloud/src/snapshot_builder.py:126-130）。
func TestParitySyncFullEmptyAndAbsentAttachmentsHTTPOracle(t *testing.T) {
	const wantTemplate = `{"ledgerSyncId": "LEM", "ledgerName": "空附件账本", "currency": "CNY", "monthStartDay": 1, "count": 1, "items": [{"syncId": "tx-empty-1", "type": "expense", "amount": 12.0, "happenedAt": "2026-01-02T03:03:05+00:00", "excludeFromStats": false, "excludeFromBudget": false, "note": "无附件<&>", "createdByUserId": "USER"}], "accounts": [], "categories": [], "tags": [], "budgets": []}`
	for _, tc := range []struct {
		name          string
		attachments   string
		wantColumn    string
		wantColumnSet bool
	}{
		{name: "empty_list", attachments: `,"attachments":[]`, wantColumn: `[]`, wantColumnSet: true},
		{name: "absent", attachments: ``, wantColumn: ``, wantColumnSet: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newSharedTestEnv(t, nil)
			token, userID := env.register("parity-full-empty@example.com", "app")
			deviceID, _ := parityQueryRaw(t, env.store.DB(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, userID)
			if deviceID == "" {
				t.Fatal("missing device")
			}
			hdr := map[string]string{"X-Device-ID": deviceID}
			status, raw := parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/write/ledgers",
				`{"ledger_id":"LEM","ledger_name":"空附件账本","currency":"CNY","month_start_day":1}`, hdr)
			if status != http.StatusOK {
				t.Fatalf("create ledger = %d %s", status, raw)
			}
			pushBody := fmt.Sprintf(`{"device_id":%q,"return_results":true,"changes":[{"operation_id":"op-empty-1","ledger_id":"LEM","entity_type":"transaction","entity_sync_id":"tx-empty-1","action":"upsert","payload":{"syncId":"tx-empty-1","type":"expense","amount":12,"happenedAt":"2026-01-02T03:03:05+00:00","note":"无附件<&>"%s},"updated_at":"2026-01-02T03:04:04+00:00"}]}`, deviceID, tc.attachments)
			status, raw = parityPostRaw(t, env.app, token, http.MethodPost, "/api/v1/sync/push", pushBody, nil)
			if status != http.StatusOK {
				t.Fatalf("push = %d %s", status, raw)
			}
			gotProjection, gotProjectionValid := parityQueryRaw(t, env.store.DB(),
				`SELECT attachments_json FROM read_tx_projection WHERE sync_id='tx-empty-1'`)
			if gotProjectionValid != tc.wantColumnSet || gotProjection != tc.wantColumn {
				t.Fatalf("projection attachments_json = %q valid=%v want %q valid=%v",
					gotProjection, gotProjectionValid, tc.wantColumn, tc.wantColumnSet)
			}
			status, raw = parityPostRaw(t, env.app, token, http.MethodGet, "/api/v1/sync/full?ledger_id=LEM", "", nil)
			if status != http.StatusOK {
				t.Fatalf("sync/full = %d %s", status, raw)
			}
			doc := parityDecodeNumber(t, raw).(map[string]any)
			snap := doc["snapshot"].(map[string]any)
			payload := snap["payload"].(map[string]any)
			content, _ := payload["content"].(string)
			want := strings.ReplaceAll(wantTemplate, "USER", userID)
			if content != want {
				t.Fatalf("sync/full content mismatch\n got=%s\nwant=%s", content, want)
			}
			if strings.Contains(content, `"attachments"`) {
				t.Fatalf("empty/absent attachments must omit attachments key: %s", content)
			}
		})
	}
}
