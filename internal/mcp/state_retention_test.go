package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func stateRetentionInsertRecord(t *testing.T, env *testEnv, id, userID, kind, status, dataJSON string, updatedAt time.Time) {
	t.Helper()
	stamp := store.FormatTime(updatedAt)
	if _, err := env.st.DB().ExecContext(context.Background(),
		`INSERT INTO mcp_state_records(id, user_id, ledger_id, kind, revision, status, data_json,
			next_due_at, created_at, updated_at) VALUES (?, ?, 'l1', ?, 1, ?, ?, NULL, ?, ?)`,
		id, userID, kind, status, dataJSON, stamp, stamp); err != nil {
		t.Fatalf("insert state record %s: %v", id, err)
	}
}

func stateRetentionIDs(t *testing.T, env *testEnv, kind string) []string {
	t.Helper()
	rows, err := env.st.ReadDB().QueryContext(context.Background(), `SELECT id FROM mcp_state_records WHERE kind = ? ORDER BY id`, kind)
	if err != nil {
		t.Fatalf("list state ids: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan state id: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list state ids: %v", err)
	}
	return ids
}

func stateRetentionCount(t *testing.T, env *testEnv, kind, userID string) int {
	t.Helper()
	var n int
	if err := env.st.ReadDB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_state_records WHERE kind = ? AND user_id = ?`,
		kind, userID).Scan(&n); err != nil {
		t.Fatalf("count state records: %v", err)
	}
	return n
}

func stateRetentionExportRoot(t *testing.T, env *testEnv) string {
	t.Helper()
	root, err := exportStorageRoot(context.Background(), env.st.ReadDB())
	if err != nil {
		t.Fatalf("export storage root: %v", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir export root: %v", err)
	}
	return root
}

func stateRetentionRegisterHandlers(t *testing.T, env *testEnv) *testEnv {
	t.Helper()
	if err := env.svc.RegisterDefaultHandlers(); err != nil {
		t.Fatalf("RegisterDefaultHandlers: %v", err)
	}
	return env
}

func stateRetentionSeedMembership(t *testing.T, env *testEnv) {
	t.Helper()
	if _, err := env.st.DB().ExecContext(context.Background(),
		`INSERT OR IGNORE INTO ledger_members(ledger_id, user_id, role, joined_at)
			VALUES ('l1', 'u1', 'owner', '2026-12-21 12:00:00.000000')`); err != nil {
		t.Fatalf("seed ledger_members: %v", err)
	}
}

func stateRetentionWriteFile(t *testing.T, path, content string, modTime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
}

// TestWorkflowListReturnsBoundedSummaries 验证列表工具保留所有既有
// 响应字段，同时用有界摘要替换过大的 data payload。
func TestWorkflowListReturnsBoundedSummaries(t *testing.T) {
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, nil))
	stateRetentionSeedMembership(t, env)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	small := `{"question":"why this charge?","transaction_ids":["tx-1"]}`
	items := make([]any, 300)
	for i := range items {
		items[i] = map[string]any{"note": strings.Repeat("x", 200), "index": i}
	}
	largeRaw, err := json.Marshal(map[string]any{
		"base_revision": 7, "ready": false, "items": items,
		"errors": []any{map[string]any{"index": 3, "code": "SOURCE_CONFLICT"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	large := string(largeRaw)
	if len(large) <= workflowListFullDataBytes {
		t.Fatalf("fixture must exceed list full-data threshold: %d", len(large))
	}
	stateRetentionInsertRecord(t, env, "rev-small", "u1", "review_item", "open", small, now)
	stateRetentionInsertRecord(t, env, "plan-large", "u1", "import_plan", "needs_review", large, now)

	list := func(kind string, extra map[string]any) map[string]any {
		t.Helper()
		args := map[string]any{"ledger_id": "ext-l1", "kind": kind}
		for k, v := range extra {
			args[k] = v
		}
		out, callErr := env.svc.handlers["list_workflow_records"](context.Background(), &ToolCall{
			Auth: &AuthContext{UserID: "u1"}, Arguments: args,
		})
		if callErr != nil {
			t.Fatalf("list_workflow_records(%s): %v", kind, callErr)
		}
		m, ok := out.(map[string]any)
		if !ok {
			t.Fatalf("list_workflow_records(%s) = %T", kind, out)
		}
		return m
	}

	reviewOut := list("review_item", nil)
	if reviewOut["total"] != 1 {
		t.Fatalf("review total = %v", reviewOut["total"])
	}
	reviewItem := reviewOut["items"].([]any)[0].(map[string]any)
	if truncated, _ := reviewItem["data_truncated"].(bool); truncated {
		t.Fatalf("small record must not be truncated: %v", reviewItem)
	}
	reviewData := reviewItem["data"].(map[string]any)
	if reviewData["question"] != "why this charge?" || reviewItem["data_bytes"] == nil {
		t.Fatalf("small record data = %v", reviewItem)
	}

	planOut := list("import_plan", nil)
	planItem := planOut["items"].([]any)[0].(map[string]any)
	truncated, _ := planItem["data_truncated"].(bool)
	if !truncated {
		t.Fatalf("large record must be summarized: %v", planItem["data"])
	}
	if got := planItem["data_bytes"]; got != int64(len(large)) && got != len(large) {
		t.Fatalf("data_bytes = %v want %d", got, len(large))
	}
	summary, ok := planItem["data"].(map[string]any)
	if !ok {
		t.Fatalf("summary data type = %T", planItem["data"])
	}
	if _, full := summary["items"]; full {
		t.Fatal("summary must not include the full items array")
	}
	if n, ok := jsonInt(summary["item_count"]); !ok || n != int64(len(items)) {
		t.Fatalf("summary item_count = %v want %d", summary["item_count"], len(items))
	}
	encoded, err := json.Marshal(planItem)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 4096 {
		t.Fatalf("summarized list item grew to %d bytes", len(encoded))
	}

	// 小记录保留完整 data；分页元数据不变。
	for i := range 2 {
		stateRetentionInsertRecord(t, env, fmt.Sprintf("rev-extra-%d", i), "u1", "review_item", "open", small, now.Add(time.Duration(i+1)*time.Second))
	}
	page := list("review_item", map[string]any{"limit": 1, "offset": 1})
	if page["total"] != 3 || len(page["items"].([]any)) != 1 {
		t.Fatalf("paged list = total %v items %d", page["total"], len(page["items"].([]any)))
	}
}

// TestPruneMCPStateRetentionKeepsProtectedRecords 验证按 kind 的 TTL 清理会删除
// 过期的非规则状态、删除导出文件，并保留进行中的记录。
func TestPruneMCPStateRetentionKeepsProtectedRecords(t *testing.T) {
	env := newProtocolEnv(t, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root := stateRetentionExportRoot(t, env)
	exportMeta := func(size int) string {
		return fmt.Sprintf(`{"row_count":1,"dataset_revision":1,"file_bytes":%d}`, size)
	}
	stateRetentionInsertRecord(t, env, "exp-old", "u1", "export", "ready", exportMeta(10), now.Add(-48*time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, "exp-old.csv"), "\ufeffa,b\r\n1,2\r\n", time.Time{})
	stateRetentionInsertRecord(t, env, "exp-new", "u1", "export", "ready", exportMeta(10), now.Add(-time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, "exp-new.csv"), "\ufeffa,b\r\n3,4\r\n", time.Time{})
	stateRetentionInsertRecord(t, env, "plan-old", "u1", "import_plan", "ready", `{"ready":true}`, now.Add(-8*24*time.Hour))
	stateRetentionInsertRecord(t, env, "plan-new", "u1", "import_plan", "ready", `{"ready":true}`, now.Add(-time.Hour))
	stateRetentionInsertRecord(t, env, "plan-exec", "u1", "import_plan", "executing", `{"ready":true}`, now.Add(-30*24*time.Hour))
	stateRetentionInsertRecord(t, env, "prev-old", "u1", "classification_preview", "ready", `{"steps":[]}`, now.Add(-48*time.Hour))
	stateRetentionInsertRecord(t, env, "cp-old", "u1", "checkpoint", "confirmed", `{"at":"2026-01-01"}`, now.Add(-200*24*time.Hour))
	stateRetentionInsertRecord(t, env, "rev-old", "u1", "review_item", "open", `{"question":"old"}`, now.Add(-200*24*time.Hour))
	stateRetentionInsertRecord(t, env, "rule-recurring", "u1", "recurring_rule", "active", `{"rule":{}}`, now.Add(-400*24*time.Hour))
	stateRetentionInsertRecord(t, env, "rule-classify", "u1", "classification_rule", "active", `{"name":"rule"}`, now.Add(-400*24*time.Hour))
	stateRetentionInsertRecord(t, env, "unknown-old", "u1", "mystery_kind", "open", `{}`, now.Add(-400*24*time.Hour))

	res, err := pruneMCPState(context.Background(), env.st, now)
	if err != nil {
		t.Fatalf("pruneMCPState: %v", err)
	}
	if res.Records != 5 {
		t.Fatalf("pruned records = %d want 5 (%+v)", res.Records, res)
	}
	if res.Files != 1 {
		t.Fatalf("pruned export files = %d want 1", res.Files)
	}
	if _, statErr := os.Stat(filepath.Join(root, "exp-old.csv")); !os.IsNotExist(statErr) {
		t.Fatalf("expired export file still present: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "exp-new.csv")); statErr != nil {
		t.Fatalf("recent export file missing: %v", statErr)
	}
	wantRemaining := map[string]bool{
		"exp-new": true, "plan-new": true, "plan-exec": true,
		"rule-recurring": true, "rule-classify": true, "unknown-old": true,
	}
	for _, kind := range []string{"export", "import_plan", "classification_preview", "checkpoint", "review_item", "recurring_rule", "classification_rule", "mystery_kind"} {
		for _, id := range stateRetentionIDs(t, env, kind) {
			if !wantRemaining[id] {
				t.Fatalf("unexpected remaining record %q (%s)", id, kind)
			}
			delete(wantRemaining, id)
		}
	}
	if len(wantRemaining) != 0 {
		t.Fatalf("missing remaining records: %v", wantRemaining)
	}
}

// TestPruneMCPStateQuotasAndOrphanFiles 验证按用户的最旧优先行数配额以及
// 孤儿导出文件清理。
func TestPruneMCPStateQuotasAndOrphanFiles(t *testing.T) {
	env := newProtocolEnv(t, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root := stateRetentionExportRoot(t, env)
	exportPolicy := stateRetentionPolicies["export"]
	exportTotal := exportPolicy.MaxRows + 3
	for i := range exportTotal {
		id := fmt.Sprintf("exp-quota-%02d", i)
		stateRetentionInsertRecord(t, env, id, "u1", "export", "ready",
			`{"row_count":1,"dataset_revision":1,"file_bytes":7}`,
			now.Add(-time.Duration(i)*time.Minute))
		stateRetentionWriteFile(t, filepath.Join(root, id+".csv"), "\ufeffa\r\n", time.Time{})
	}
	planPolicy := stateRetentionPolicies["import_plan"]
	planTotal := planPolicy.MaxRows + 2
	for i := range planTotal {
		id := fmt.Sprintf("plan-quota-%03d", i)
		stateRetentionInsertRecord(t, env, id, "u2", "import_plan", "ready", `{"ready":true}`,
			now.Add(-time.Duration(i)*time.Minute))
	}
	// 孤儿文件：过期的 CSV、过期的临时暂存文件，以及必须保留到各自
	// TTL/暂存窗口结束的新文件。
	stateRetentionWriteFile(t, filepath.Join(root, "orphan-old.csv"), "old", now.Add(-48*time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, "orphan-new.csv"), "new", now.Add(-time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, ".stage-old.tmp"), "old", now.Add(-2*time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, ".stage-new.tmp"), "new", now.Add(-10*time.Minute))

	res, err := pruneMCPState(context.Background(), env.st, now)
	if err != nil {
		t.Fatalf("pruneMCPState: %v", err)
	}
	if got := stateRetentionCount(t, env, "export", "u1"); got != exportPolicy.MaxRows {
		t.Fatalf("export rows after quota = %d want %d", got, exportPolicy.MaxRows)
	}
	for i := range exportTotal {
		id := fmt.Sprintf("exp-quota-%02d", i)
		_, statErr := os.Stat(filepath.Join(root, id+".csv"))
		if i < exportPolicy.MaxRows {
			if statErr != nil {
				t.Fatalf("kept export %s missing file: %v", id, statErr)
			}
		} else if !os.IsNotExist(statErr) {
			t.Fatalf("evicted export %s still has file: %v", id, statErr)
		}
	}
	if got := stateRetentionCount(t, env, "import_plan", "u2"); got != planPolicy.MaxRows {
		t.Fatalf("import_plan rows after quota = %d want %d", got, planPolicy.MaxRows)
	}
	for i := range planTotal {
		id := fmt.Sprintf("plan-quota-%03d", i)
		var exists int
		if err := env.st.ReadDB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_state_records WHERE id = ?`, id).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if want := i < planPolicy.MaxRows; (exists == 1) != want {
			t.Fatalf("plan %s exists=%d want %v", id, exists, want)
		}
	}
	for _, name := range []string{"orphan-old.csv", ".stage-old.tmp"} {
		if _, statErr := os.Stat(filepath.Join(root, name)); !os.IsNotExist(statErr) {
			t.Fatalf("orphan %s not removed: %v", name, statErr)
		}
	}
	for _, name := range []string{"orphan-new.csv", ".stage-new.tmp"} {
		if _, statErr := os.Stat(filepath.Join(root, name)); statErr != nil {
			t.Fatalf("fresh file %s removed: %v", name, statErr)
		}
	}
	if res.Records != int64(exportTotal-exportPolicy.MaxRows+planTotal-planPolicy.MaxRows) {
		t.Fatalf("pruned records = %d", res.Records)
	}
	if res.Files != int64(exportTotal-exportPolicy.MaxRows)+2 {
		t.Fatalf("pruned files = %d want %d", res.Files, exportTotal-exportPolicy.MaxRows+2)
	}
}

// TestTrimStateKindTxBytesQuotaAndProtection 直接验证字节配额，并
// 确认进行中的行永远不会被选为淘汰对象。
func TestTrimStateKindTxBytesQuotaAndProtection(t *testing.T) {
	env := newProtocolEnv(t, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	record := `{"x":"` + strings.Repeat("a", 100) + `"}`
	size := int64(len(record))
	// 共五行：四条普通记录、一条受保护记录。预算为恰好两行
	// 再加少量余量，意味着最旧的三条普通记录必须被淘汰。
	stateRetentionInsertRecord(t, env, "chk-prot", "u1", "checkpoint", "executing", record, now.Add(-10*time.Minute))
	for i := range 4 {
		stateRetentionInsertRecord(t, env, fmt.Sprintf("chk-%d", i), "u1", "checkpoint", "confirmed", record, now.Add(-time.Duration(i+1)*time.Minute))
	}
	policy := stateRetentionPolicy{TTL: time.Hour, MaxRows: 10, MaxBytes: 2 * size}
	var trim stateTrimResult
	if err := env.st.WithTx(context.Background(), func(tx *sql.Tx) error {
		var trimErr error
		trim, trimErr = trimStateKindTx(context.Background(), tx, "u1", "checkpoint", policy, now, "", 0, 0, 0, 0, true)
		return trimErr
	}); err != nil {
		t.Fatalf("trimStateKindTx: %v", err)
	}
	if trim.deleted != 3 || trim.bytes != 3*size {
		t.Fatalf("trim result = %+v want deleted=3 bytes=%d", trim, 3*size)
	}
	ids := stateRetentionIDs(t, env, "checkpoint")
	if strings.Join(ids, ",") != "chk-0,chk-prot" {
		t.Fatalf("remaining checkpoint ids = %v want [chk-0 chk-prot]", ids)
	}

	// 严格投影因只剩受保护记录而无法满足预算时，必须失败，
	// 而不是淘汰这些受保护记录。
	var strictErr error
	if err := env.st.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, strictErr = trimStateKindTx(context.Background(), tx, "u1", "checkpoint",
			stateRetentionPolicy{TTL: time.Hour, MaxRows: 1, MaxBytes: 4 * size}, now, "", 0, 0, 1, size, true)
		return strictErr
	}); err == nil {
		t.Fatal("strict trim tx should fail and roll back")
	}
	if strictErr == nil || !strings.Contains(strictErr.Error(), "limit exceeded") {
		t.Fatalf("strict trim error = %v want limit exceeded", strictErr)
	}
	if got := stateRetentionCount(t, env, "checkpoint", "u1"); got != 2 {
		t.Fatalf("protected rows changed after failed trim: %d", got)
	}
}

// TestSaveRecordEnforcesKindQuotaAndRecordSize 验证写入时的配额淘汰会保留
// 最新的记录，并拒绝单条超大记录。
func TestSaveRecordEnforcesKindQuotaAndRecordSize(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	env := newProtocolEnv(t, func(opts *Options) {
		opts.Clock = func() time.Time { return now }
	})
	stateRetentionSeedMembership(t, env)
	ledger := &ledgerInfo{ID: "l1", UserID: "u1", ExternalID: "ext-l1", Currency: "CNY", Role: "owner"}
	policy := stateRetentionPolicies["classification_preview"]
	total := policy.MaxRows + 5
	for i := range total {
		if _, err := env.svc.saveRecord(context.Background(), "u1", ledger, saveRecordOptions{
			kind: "classification_preview", status: "ready",
			data: map[string]any{"i": i, "blob": strings.Repeat("p", 64)},
		}); err != nil {
			t.Fatalf("save preview %d: %v", i, err)
		}
	}
	if got := stateRetentionCount(t, env, "classification_preview", "u1"); got != policy.MaxRows {
		t.Fatalf("classification_preview rows = %d want %d", got, policy.MaxRows)
	}
	var newest int
	if err := env.st.ReadDB().QueryRowContext(context.Background(), `SELECT CAST(json_extract(data_json, '$.i') AS INTEGER)
		FROM mcp_state_records WHERE kind = 'classification_preview' ORDER BY rowid DESC LIMIT 1`).Scan(&newest); err != nil {
		t.Fatalf("read newest preview: %v", err)
	}
	if newest != total-1 {
		t.Fatalf("newest preview i = %d want %d", newest, total-1)
	}

	reviewPolicy := stateRetentionPolicies["review_item"]
	oversized := strings.Repeat("r", int(reviewPolicy.MaxRecordBytes)+128)
	_, err := env.svc.saveRecord(context.Background(), "u1", ledger, saveRecordOptions{
		kind: "review_item", status: "open", data: map[string]any{"question": oversized},
	})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized review_item error = %v want too large", err)
	}
	if got := stateRetentionCount(t, env, "review_item", "u1"); got != 0 {
		t.Fatalf("oversized review_item inserted rows = %d", got)
	}

	largeAllowed := strings.Repeat("q", 128<<10)
	if _, err := env.svc.saveRecord(context.Background(), "u1", ledger, saveRecordOptions{
		kind: "review_item", status: "open", data: map[string]any{"question": largeAllowed},
	}); err != nil {
		t.Fatalf("save large review_item: %v", err)
	}
	var auditMeta string
	if err := env.st.ReadDB().QueryRowContext(context.Background(), `SELECT metadata_json FROM audit_logs
		WHERE action = 'mcp_workflow_review_item' ORDER BY id DESC LIMIT 1`).Scan(&auditMeta); err != nil {
		t.Fatalf("read workflow audit: %v", err)
	}
	if len(auditMeta) > maxWorkflowAuditDataBytes+4096 || !strings.Contains(auditMeta, `"data_truncated"`) ||
		strings.Contains(auditMeta, largeAllowed) {
		t.Fatalf("workflow audit metadata grew to %d bytes", len(auditMeta))
	}
}
