package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func filesTestInsertTx(t *testing.T, env *testEnv, syncID, happenedAt, note, attachmentsJSON string, amount float64) {
	t.Helper()
	var attachments any
	if attachmentsJSON != "" {
		attachments = attachmentsJSON
	}
	if _, err := env.st.DB().ExecContext(context.Background(), `INSERT INTO read_tx_projection(
		ledger_id, sync_id, user_id, tx_type, amount, happened_at, note, category_name,
		account_name, attachments_json, tx_index, source_change_id, currency_code)
		VALUES ('l1', ?, 'u1', 'expense', ?, ?, ?, 'Cat', 'Wallet', ?, 0, 1, 'CNY')`,
		syncID, amount, happenedAt, note, attachments); err != nil {
		t.Fatalf("insert projection %s: %v", syncID, err)
	}
}

func TestExportStoredOutsideDBAndReadable(t *testing.T) {
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, nil))
	stateRetentionSeedMembership(t, env)
	ctx := context.Background()
	filesTestInsertTx(t, env, "tx-b", "2026-01-02 00:00:00.000000", "-formula note", "", 12.5)
	filesTestInsertTx(t, env, "tx-a", "2026-01-01 00:00:00.000000", "first note", "", 3)
	filesTestInsertTx(t, env, "tx-c", "2026-01-03 00:00:00.000000", "third note", "", 7.25)

	out, err := env.svc.handlers["export_transactions"](ctx, &ToolCall{
		Name: "export_transactions", Auth: &AuthContext{UserID: "u1"},
		Arguments: map[string]any{"ledger_id": "ext-l1"},
	})
	if err != nil {
		t.Fatalf("export_transactions: %v", err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("export result = %T", out)
	}
	exportID, _ := m["export_id"].(string)
	if exportID == "" || m["row_count"] != 3 {
		t.Fatalf("export result = %v", m)
	}
	if m["resource_uri"] != "beecount://exports/"+exportID {
		t.Fatalf("resource_uri = %v", m["resource_uri"])
	}
	if _, ok := m["revision"]; !ok {
		t.Fatalf("export result missing revision: %v", m)
	}
	sha, _ := m["sha256"].(string)
	if len(sha) != 64 {
		t.Fatalf("sha256 = %q", sha)
	}

	var dataJSON string
	if err := env.st.ReadDB().QueryRow(`SELECT data_json FROM mcp_state_records WHERE id = ? AND kind = 'export'`, exportID).
		Scan(&dataJSON); err != nil {
		t.Fatalf("read export record: %v", err)
	}
	if len(dataJSON) > 2048 {
		t.Fatalf("export metadata in DB grew to %d bytes", len(dataJSON))
	}
	if strings.Contains(dataJSON, "sync_id,tx_type") || !strings.Contains(dataJSON, `"file_bytes"`) {
		t.Fatalf("export DB payload = %s", dataJSON)
	}
	root, err := exportStorageRoot(ctx, env.st.ReadDB())
	if err != nil {
		t.Fatalf("export root: %v", err)
	}
	filePath, err := exportFilePath(root, exportID)
	if err != nil {
		t.Fatalf("export file path: %v", err)
	}
	info, err := os.Stat(filePath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("export file missing/empty: %v", err)
	}

	csvText, err := env.svc.ReadExport(ctx, &AuthContext{UserID: "u1"}, exportID)
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if !strings.HasPrefix(csvText, "\ufeffsync_id,tx_type,amount,happened_at,note,") {
		t.Fatalf("CSV header/BOM = %q", csvText[:min(len(csvText), 80)])
	}
	if !strings.Contains(csvText, "first note") || !strings.Contains(csvText, "'-formula note") || !strings.Contains(csvText, "third note") {
		t.Fatalf("CSV rows = %q", csvText)
	}
	sum := sha256.Sum256([]byte(csvText))
	if got := hex.EncodeToString(sum[:]); got != sha {
		t.Fatalf("sha256(text) = %s want %s", got, sha)
	}
	if int(osStatSize(t, filePath)) != len(csvText) {
		t.Fatalf("file size = %d want %d", osStatSize(t, filePath), len(csvText))
	}
}

func osStatSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}

func TestExportQuotaEvictsOldestAndExpiresReads(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, func(opts *Options) {
		opts.Clock = func() time.Time { return now }
	}))
	stateRetentionSeedMembership(t, env)
	ctx := context.Background()
	filesTestInsertTx(t, env, "tx-one", "2026-01-01 00:00:00.000000", "note", "", 1)
	policy := stateRetentionPolicies["export"]
	var ids []string
	for i := 0; i <= policy.MaxRows; i++ {
		out, err := env.svc.handlers["export_transactions"](ctx, &ToolCall{
			Name: "export_transactions", Auth: &AuthContext{UserID: "u1"},
			Arguments: map[string]any{"ledger_id": "ext-l1"},
		})
		if err != nil {
			t.Fatalf("export %d: %v", i, err)
		}
		ids = append(ids, out.(map[string]any)["export_id"].(string))
		now = now.Add(time.Minute)
	}
	if got := stateRetentionCount(t, env, "export", "u1"); got != policy.MaxRows {
		t.Fatalf("export rows = %d want %d", got, policy.MaxRows)
	}
	root, err := exportStorageRoot(ctx, env.st.ReadDB())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.ReadExport(ctx, &AuthContext{UserID: "u1"}, ids[0]); err == nil {
		t.Fatalf("evicted export %s is still readable", ids[0])
	}
	if _, statErr := os.Stat(filepath.Join(root, ids[0]+".csv")); !os.IsNotExist(statErr) {
		t.Fatalf("evicted export file still exists: %v", statErr)
	}
	if _, err := env.svc.ReadExport(ctx, &AuthContext{UserID: "u1"}, ids[len(ids)-1]); err != nil {
		t.Fatalf("newest export unreadable: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	csvFiles := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".csv") {
			csvFiles++
		}
	}
	if csvFiles != policy.MaxRows {
		t.Fatalf("export CSV files = %d want %d", csvFiles, policy.MaxRows)
	}

	// A record whose TTL elapsed is rejected on read even before the scheduler runs.
	oldID := "expired-export"
	stateRetentionInsertRecord(t, env, oldID, "u1", "export", "ready",
		`{"row_count":1,"dataset_revision":1,"file_bytes":8}`, now.Add(-48*time.Hour))
	if err := os.WriteFile(filepath.Join(root, oldID+".csv"), []byte("\ufeffa,b\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.ReadExport(ctx, &AuthContext{UserID: "u1"}, oldID); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired export read error = %v", err)
	}

	// Legacy records that still carry inline CSV remain readable until pruned.
	legacyID := "legacy-export"
	stateRetentionInsertRecord(t, env, legacyID, "u1", "export", "ready", `{"csv":"a,b\n1,2\n"}`, now)
	legacy, err := env.svc.ReadExport(ctx, &AuthContext{UserID: "u1"}, legacyID)
	if err != nil || legacy != "a,b\n1,2\n" {
		t.Fatalf("legacy export = %q err=%v", legacy, err)
	}
}

func TestListAttachmentsSQLPaginationAndMemory(t *testing.T) {
	env := stateRetentionRegisterHandlers(t, newProtocolEnv(t, nil))
	stateRetentionSeedMembership(t, env)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Distinct attachments spanning several pages.
	for i := range 120 {
		happened := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05.000000")
		att := fmt.Sprintf(`[{"cloudFileId":"file-%03d","fileName":"f-%03d.txt","originalName":"orig-%03d.txt"}]`, i, i, i)
		filesTestInsertTx(t, env, fmt.Sprintf("tx-%03d", i), happened, fmt.Sprintf("note %d", i), att, float64(i+1))
	}
	// One cloud attachment linked to three transactions: one group, three transactions.
	for _, offset := range []int{1, 3, 2} {
		happened := base.Add(time.Duration(offset) * time.Hour).Format("2006-01-02 15:04:05.000000")
		filesTestInsertTx(t, env, fmt.Sprintf("tx-shared-%d", offset), happened, "shared note",
			`[{"cloudFileId":"shared-file","fileName":"shared.txt","originalName":"shared-orig.txt"}]`, 5)
	}
	// Filler transactions without attachments make full-table loading obvious.
	for i := range 1500 {
		happened := base.Add(-time.Duration(i+1) * time.Second).Format("2006-01-02 15:04:05.000000")
		filesTestInsertTx(t, env, fmt.Sprintf("tx-filler-%04d", i), happened, "filler", "", 1)
	}

	call := func(args map[string]any) map[string]any {
		t.Helper()
		baseArgs := map[string]any{"ledger_id": "ext-l1"}
		for k, v := range args {
			baseArgs[k] = v
		}
		out, err := env.svc.handlers["list_attachments"](ctx, &ToolCall{
			Name: "list_attachments", Auth: &AuthContext{UserID: "u1"}, Arguments: baseArgs,
		})
		if err != nil {
			t.Fatalf("list_attachments: %v", err)
		}
		m, ok := out.(map[string]any)
		if !ok {
			t.Fatalf("list_attachments = %T", out)
		}
		return m
	}

	page := call(map[string]any{"limit": 10, "offset": 5})
	if page["total"] != 121 || page["transaction_total"] != 123 {
		t.Fatalf("totals = total %v transaction_total %v", page["total"], page["transaction_total"])
	}
	pageItems := page["items"].([]any)
	if len(pageItems) != 10 {
		t.Fatalf("page items = %d", len(pageItems))
	}
	gotKeys := make([]string, len(pageItems))
	for i, raw := range pageItems {
		gotKeys[i] = raw.(map[string]any)["key"].(string)
	}
	wantKeys := make([]string, 10)
	for i := range wantKeys {
		wantKeys[i] = fmt.Sprintf("file-%03d", 115-i)
	}
	if strings.Join(gotKeys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("page keys = %v want %v", gotKeys, wantKeys)
	}
	if page["limit"] != 10 || page["offset"] != 5 {
		t.Fatalf("page limit/offset = %v/%v", page["limit"], page["offset"])
	}

	first := call(map[string]any{"limit": 1})
	firstItem := first["items"].([]any)[0].(map[string]any)
	if firstItem["key"] != "shared-file" || firstItem["happened_at"] != "2026-01-01T03:00:00+00:00" {
		t.Fatalf("shared group = %v", firstItem)
	}
	sharedTxs := firstItem["transactions"].([]any)
	if len(sharedTxs) != 3 {
		t.Fatalf("shared group transactions = %d", len(sharedTxs))
	}
	order := []string{"tx-shared-3", "tx-shared-2", "tx-shared-1"}
	for i, want := range order {
		if sharedTxs[i].(map[string]any)["id"] != want {
			t.Fatalf("shared tx order[%d] = %v want %s", i, sharedTxs[i].(map[string]any)["id"], want)
		}
	}
	if att := firstItem["attachment"].(map[string]any); att["fileName"] != "shared.txt" {
		t.Fatalf("shared attachment = %v", att)
	}

	byOriginal := call(map[string]any{"q": "orig-042.txt"})
	if byOriginal["total"] != 1 || byOriginal["transaction_total"] != 1 {
		t.Fatalf("q=orig total = %v/%v", byOriginal["total"], byOriginal["transaction_total"])
	}
	if byOriginal["items"].([]any)[0].(map[string]any)["key"] != "file-042" {
		t.Fatalf("q=orig item = %v", byOriginal["items"])
	}
	byNote := call(map[string]any{"q": "SHARED NOTE"})
	if byNote["total"] != 1 || byNote["transaction_total"] != 3 {
		t.Fatalf("q=shared note totals = %v/%v", byNote["total"], byNote["transaction_total"])
	}
	if len(byNote["items"].([]any)[0].(map[string]any)["transactions"].([]any)) != 3 {
		t.Fatalf("q=shared note group lost transactions: %v", byNote["items"])
	}
	byAmount := call(map[string]any{"q": "120.0"})
	if byAmount["total"] != 1 || byAmount["items"].([]any)[0].(map[string]any)["key"] != "file-119" {
		t.Fatalf("q=amount result = %v", byAmount["items"])
	}

	// Allocation regression: the response page is bounded, so per-call allocations
	// must stay independent of the ~1500 attachment-less transactions.
	const maxAllocs = 20000
	var callErr error
	allocs := testing.AllocsPerRun(1, func() {
		out, err := env.svc.handlers["list_attachments"](ctx, &ToolCall{
			Name: "list_attachments", Auth: &AuthContext{UserID: "u1"},
			Arguments: map[string]any{"ledger_id": "ext-l1", "limit": 10, "offset": 5},
		})
		callErr = err
		_ = out
	})
	if callErr != nil {
		t.Fatalf("list_attachments alloc run: %v", callErr)
	}
	if allocs > maxAllocs {
		t.Fatalf("list_attachments allocations = %.0f, want <= %d (bounded page)", allocs, maxAllocs)
	}
	t.Logf("list_attachments allocs per call = %.0f", allocs)
}
