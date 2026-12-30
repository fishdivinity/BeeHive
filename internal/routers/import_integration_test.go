package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

type importTestEnv struct {
	t     *testing.T
	app   *fiber.App
	auth  *Auth
	store *store.Store
	hub   *WSHub
	write *Write
	cfg   *config.Config
	now   time.Time
}

func newImportTestEnv(t *testing.T, mutate func(*config.Config)) *importTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := writeTestConfig(t)
	cfg.RAGIndexCacheDir = filepath.Join(root, "rag-cache")
	cfg.AttachmentStorageDir = filepath.Join(root, "attachments")
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if mutate != nil {
		mutate(cfg)
	}
	st, err := store.Open(context.Background(), filepath.Join(root, "import.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	env := &importTestEnv{t: t, store: st, cfg: cfg, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	nowFn := func() time.Time { return env.now }
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: nowFn, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	hub := NewWSHub(nil)
	writeSvc, err := NewWrite(authSvc, hub)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	app, _, err := Build(Options{
		Config: cfg,
		Auth:   authSvc,
		Write:  writeSvc,
		WSHub:  hub,
		Probes: Probes{Config: cfg, VersionPolicy: policy},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	env.app = app
	env.auth = authSvc
	env.hub = hub
	env.write = writeSvc
	return env
}

func (e *importTestEnv) register(email, clientType string) (string, string) {
	e.t.Helper()
	token, _ := syncRegister(e.t, e.app, email, clientType)
	u, err := e.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", email, err)
	}
	return token, u.ID
}

func (e *importTestEnv) createLedger(token, externalID, name, currency string) {
	e.t.Helper()
	status, body, raw := authRequest(e.t, e.app, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": externalID, "ledger_name": name, "currency": currency,
	}, bearer(token))
	if status != http.StatusOK {
		e.t.Fatalf("create ledger %s: %d %s", externalID, status, raw)
	}
	_ = body
}

type importHTTPResponse struct {
	status int
	body   []byte
	header http.Header
}

func appRequest(t *testing.T, app *fiber.App, method, path, token string, body []byte, contentType string, extra map[string]string) importHTTPResponse {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, defaultAppTestConfig)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return importHTTPResponse{status: resp.StatusCode, body: raw, header: resp.Header.Clone()}
}

// multipartPayload 构造可控的 multipart（含任意文件名与 Content-Type）。
func multipartPayload(t *testing.T, fields map[string]string, fileField, filename, contentType string, fileData []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if fileField != "" {
		var part io.Writer
		var err error
		if contentType != "" {
			header := make(map[string][]string)
			header["Content-Disposition"] = []string{`form-data; name="` + fileField + `"; filename="` + filename + `"`}
			header["Content-Type"] = []string{contentType}
			part, err = w.CreatePart(header)
		} else {
			part, err = w.CreateFormFile(fileField, filename)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(fileData); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), w.FormDataContentType()
}

func doUpload(t *testing.T, app *fiber.App, token string, fields map[string]string, filename string, data []byte) importHTTPResponse {
	t.Helper()
	body, mpType := multipartPayload(t, fields, "file", filename, "text/csv", data)
	return appRequest(t, app, http.MethodPost, "/api/v1/import/upload", token, body, mpType, nil)
}

func parseJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("json decode %s: %v", string(raw), err)
	}
	return out
}

func errorEnvelope(t *testing.T, body map[string]any) (code, message string) {
	t.Helper()
	e, _ := body["error"].(map[string]any)
	code, _ = e["code"].(string)
	message, _ = e["message"].(string)
	return code, message
}

type sseFrame struct {
	Event string
	Data  map[string]any
	Raw   string
}

func parseSSE(t *testing.T, raw []byte) []sseFrame {
	t.Helper()
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	chunks := strings.Split(text, "\n\n")
	out := make([]sseFrame, 0, len(chunks))
	for _, chunk := range chunks {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		var frame sseFrame
		for line := range strings.SplitSeq(chunk, "\n") {
			if after, ok := strings.CutPrefix(line, "event: "); ok {
				frame.Event = after
			} else if after, ok := strings.CutPrefix(line, "data: "); ok {
				rawData := after
				frame.Raw = rawData
				_ = json.Unmarshal([]byte(rawData), &frame.Data)
			} else if after, ok := strings.CutPrefix(line, "data:"); ok {
				frame.Raw = after
				_ = json.Unmarshal([]byte(frame.Raw), &frame.Data)
			}
		}
		out = append(out, frame)
	}
	return out
}

func TestImportUploadPreviewExecuteLifecycle(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, userID := env.register("import-owner@example.com", "web")
	env.createLedger(token, "IMP1", "Import One", "CNY")

	csv := "类型,金额,时间,分类,子分类,账户,转出账户,转入账户,备注,标签,附件\n" +
		"支出,12.50,2026-01-02 08:00:00,餐饮,午餐,现金,,,午饭,工作日,\n" +
		"支出,3.00,2026-01-02 09:00:00,餐饮,午餐,现金,,,咖啡,,\n" +
		"收入,100.00,2026-01-03 09:30:00,工资,,银行卡,,,一月工资,,\n" +
		"转账,30.00,2026-01-04 10:00:00,,,,现金,银行卡,转账备注,,\n"
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "IMP1", "tz_offset_minutes": "480"}, "sample.csv", []byte(csv))
	if up.status != http.StatusOK {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	summary := parseJSONMap(t, up.body)
	importToken, _ := summary["import_token"].(string)
	if !strings.HasPrefix(importToken, "imp_") || len(importToken) != 28 {
		t.Fatalf("import_token = %q", importToken)
	}
	if summary["source_format"] != "beecount" || summary["dedup_strategy"] != "skip_duplicates" ||
		summary["target_ledger_id"] != "IMP1" {
		t.Fatalf("summary header = %v", summary)
	}
	if auto, _ := summary["auto_tag_names"].([]any); len(auto) != 0 {
		t.Fatalf("auto_tag_names = %v", auto)
	}
	expires, _ := summary["expires_at"].(string)
	if !strings.HasSuffix(expires, "Z") {
		t.Fatalf("expires_at = %q", expires)
	}
	suggested, _ := summary["suggested_mapping"].(map[string]any)
	if suggested["tz_offset_minutes"].(float64) != 480 {
		t.Fatalf("suggested tz = %v", suggested["tz_offset_minutes"])
	}
	current, _ := summary["current_mapping"].(map[string]any)
	if current["amount"] != "金额" || current["tx_type"] != "类型" {
		t.Fatalf("current_mapping = %v", current)
	}
	stats, _ := summary["stats"].(map[string]any)
	if stats["total_rows"].(float64) != 4 || stats["skipped_dedup"].(float64) != 0 {
		t.Fatalf("stats = %v", stats)
	}
	byType, _ := stats["by_type"].(map[string]any)
	if byType["expense_count"].(float64) != 2 || byType["expense_total"] != "15.50" ||
		byType["income_count"].(float64) != 1 || byType["income_total"] != "100.00" ||
		byType["transfer_count"].(float64) != 1 {
		t.Fatalf("by_type = %v", byType)
	}
	sampleTxs, _ := summary["sample_transactions"].([]any)
	if len(sampleTxs) != 4 {
		t.Fatalf("sample_transactions len = %d", len(sampleTxs))
	}
	firstTx := sampleTxs[0].(map[string]any)
	if firstTx["amount"] != "12.50" || firstTx["happened_at"] != "2026-01-02T00:00:00+00:00" {
		t.Fatalf("first sample tx = %v", firstTx)
	}

	// preview：更换映射（仅改备注映射会保持必填字段完整）、auto tags、dedup。
	prevBody, _ := json.Marshal(map[string]any{
		"mapping": map[string]any{
			"tx_type": "类型", "amount": "金额", "happened_at": "时间", "category_name": "分类",
			"subcategory_name": "子分类", "account_name": "账户", "from_account_name": "转出账户",
			"to_account_name": "转入账户", "note": "备注", "tags": []string{"标签"},
			"tz_offset_minutes": 480,
		},
		"target_ledger_id": "IMP1",
		"dedup_strategy":   "insert_all",
		"auto_tag_names":   []string{"导入"},
		"ignored_extra":    true,
	})
	prev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+importToken+"/preview", token, prevBody, "application/json", nil)
	if prev.status != http.StatusOK {
		t.Fatalf("preview = %d %s", prev.status, prev.body)
	}
	prevSummary := parseJSONMap(t, prev.body)
	if prevSummary["dedup_strategy"] != "insert_all" {
		t.Fatalf("preview dedup = %v", prevSummary["dedup_strategy"])
	}
	if auto, _ := prevSummary["auto_tag_names"].([]any); len(auto) != 1 || auto[0] != "导入" {
		t.Fatalf("preview auto tags = %v", auto)
	}
	prevStats := prevSummary["stats"].(map[string]any)
	prevTags := prevStats["tags"].(map[string]any)
	newTagNames, _ := prevTags["new_names"].([]any)
	if len(newTagNames) != 2 || newTagNames[0] != "导入" || newTagNames[1] != "工作日" {
		t.Fatalf("preview stats tags new_names = %v", newTagNames)
	}
	// expires_at 每次预览重新按 now+30min 展示。
	wantExpires := env.now.Add(30 * time.Minute).UTC().Format("2006-01-02T15:04:05Z")
	if prevSummary["expires_at"] != wantExpires {
		t.Fatalf("preview expires_at = %v want %s", prevSummary["expires_at"], wantExpires)
	}

	// WS 观察者（owner）：读取一帧 sync_change。
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
	wsClient := &wsConn{conn: serverConn, userID: userID}
	env.hub.mu.Lock()
	env.hub.conns[userID] = map[*wsConn]struct{}{wsClient: {}}
	env.hub.mu.Unlock()
	wsCh := make(chan []byte, 1)
	go func() {
		op, _, payload, err := readWSFrame(clientConn)
		if err == nil && op == wsOpText {
			wsCh <- payload
		}
	}()

	exec := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+importToken+"/execute", token, nil, "", nil)
	if exec.status != http.StatusOK {
		t.Fatalf("execute = %d %s", exec.status, exec.body)
	}
	if ct := exec.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("execute content-type = %q", ct)
	}
	frames := parseSSE(t, exec.body)
	var events []string
	for _, f := range frames {
		events = append(events, f.Event)
	}
	if len(frames) < 7 {
		t.Fatalf("execute frames = %v raw=%s", events, exec.body)
	}
	// 阶段：accounts(1/1), categories(1/2,2/2), tags(1/2,2/2), transactions(4/4), complete。
	type stageKey struct {
		stage   string
		done    int
		total   int
		skipped int
		hasSkip bool
	}
	var stages []stageKey
	var complete map[string]any
	for _, f := range frames {
		switch f.Event {
		case "stage":
			stage, _ := f.Data["stage"].(string)
			sk := stageKey{stage: stage, done: int(f.Data["done"].(float64)), total: int(f.Data["total"].(float64))}
			if v, ok := f.Data["skipped"]; ok {
				sk.skipped = int(v.(float64))
				sk.hasSkip = true
			}
			stages = append(stages, sk)
		case "complete":
			complete = f.Data
		}
	}
	if len(stages) != 8 {
		t.Fatalf("stages = %+v", stages)
	}
	wantStages := []stageKey{
		{"accounts", 1, 2, 0, false},
		{"accounts", 2, 2, 0, false},
		{"categories", 1, 3, 0, false},
		{"categories", 2, 3, 0, false},
		{"categories", 3, 3, 0, false},
		{"tags", 1, 2, 0, false},
		{"tags", 2, 2, 0, false},
		{"transactions", 4, 4, 0, true},
	}
	for i, want := range wantStages {
		if stages[i] != want {
			t.Fatalf("stage[%d] = %+v want %+v", i, stages[i], want)
		}
	}
	if complete == nil || complete["created_tx_count"].(float64) != 4 ||
		complete["skipped_count"].(float64) != 0 || complete["new_change_id"].(float64) <= 0 {
		t.Fatalf("complete = %v", complete)
	}

	select {
	case payload := <-wsCh:
		var msg map[string]any
		if err := json.Unmarshal(payload, &msg); err != nil {
			t.Fatalf("ws payload: %v %s", err, payload)
		}
		if msg["type"] != "sync_change" || msg["ledgerId"] != "IMP1" {
			t.Fatalf("ws msg = %v", msg)
		}
		if ts, _ := msg["serverTimestamp"].(string); !strings.Contains(ts, "T") || !strings.HasSuffix(ts, "+00:00") {
			t.Fatalf("ws timestamp = %v", msg["serverTimestamp"])
		}
		if _, ok := msg["serverCursor"]; ok {
			t.Fatalf("import ws should not include serverCursor: %v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing WS broadcast after import commit")
	}
	env.hub.remove(wsClient)

	// token 已消费：再次 execute / preview → 410 IMPORT_TOKEN_EXPIRED。
	for _, path := range []string{"/api/v1/import/" + importToken + "/execute", "/api/v1/import/" + importToken + "/preview"} {
		again := appRequest(t, env.app, http.MethodPost, path, token, []byte("{}"), "application/json", nil)
		if again.status != http.StatusGone {
			t.Fatalf("second %s = %d %s", path, again.status, again.body)
		}
		body := parseJSONMap(t, again.body)
		code, _ := errorEnvelope(t, body)
		if body["error_code"] != "IMPORT_TOKEN_EXPIRED" || code != "INTERNAL_ERROR" {
			t.Fatalf("410 envelope = %v", body)
		}
	}

	// 数据库投影与审计。
	var ledgerInternalID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'IMP1'`).Scan(&ledgerInternalID); err != nil {
		t.Fatalf("ledger id: %v", err)
	}
	var txCount int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, ledgerInternalID).Scan(&txCount); err != nil || txCount != 4 {
		t.Fatalf("projection tx count = %d err=%v", txCount, err)
	}
	var accountCount, categoryCount, tagCount int
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM user_account_projection WHERE user_id = ?`, userID).Scan(&accountCount)
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ?`, userID).Scan(&categoryCount)
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM user_tag_projection WHERE user_id = ?`, userID).Scan(&tagCount)
	if accountCount != 2 || categoryCount != 3 || tagCount != 2 {
		t.Fatalf("projections accounts=%d categories=%d tags=%d", accountCount, categoryCount, tagCount)
	}
	var (
		auditUser, auditLedger sql.NullString
		auditRaw               string
	)
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT user_id, ledger_id, metadata_json FROM audit_logs WHERE action = 'web_import_csv' ORDER BY id DESC LIMIT 1`).
		Scan(&auditUser, &auditLedger, &auditRaw); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if auditUser.String != userID || auditLedger.String != ledgerInternalID {
		t.Fatalf("audit ids user=%q ledger=%q", auditUser.String, auditLedger.String)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(auditRaw), &meta); err != nil {
		t.Fatalf("audit json: %v", err)
	}
	if meta["ledgerId"] != "IMP1" || meta["createdTxCount"].(float64) != 4 || meta["skippedCount"].(float64) != 0 ||
		meta["newCategoriesCount"].(float64) != 3 || meta["newTagsCount"].(float64) != 2 ||
		meta["dedupStrategy"] != "insert_all" {
		t.Fatalf("audit meta = %v", meta)
	}
	newAccounts := meta["newAccounts"].([]any)
	if len(newAccounts) != 2 || newAccounts[0] != "现金" || newAccounts[1] != "银行卡" {
		t.Fatalf("audit newAccounts = %v", newAccounts)
	}
	autoMeta := meta["autoTagNames"].([]any)
	if len(autoMeta) != 1 || autoMeta[0] != "导入" {
		t.Fatalf("audit autoTagNames = %v", autoMeta)
	}
	if meta["newChangeId"].(float64) != complete["new_change_id"].(float64) {
		t.Fatalf("audit newChangeId = %v complete = %v", meta["newChangeId"], complete["new_change_id"])
	}

	// 导出 CSV（zh-CN）并回导到第二个账本：字段/金额/时间/分类/账户/标签/转账无损。
	exp := appRequest(t, env.app, http.MethodGet, "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=IMP1", token, nil, "", nil)
	if exp.status != http.StatusOK || !bytes.Contains(exp.body, []byte("Type,Category,Subcategory,Amount")) {
		t.Fatalf("export csv = %d %s", exp.status, exp.body)
	}
	env.createLedger(token, "IMP2", "Import Two", "CNY")
	body2, mp2 := multipartPayload(t, map[string]string{"target_ledger_id": "IMP2"}, "file", "export.csv", "text/csv", exp.body)
	up2 := appRequest(t, env.app, http.MethodPost, "/api/v1/import/upload", token, body2, mp2, nil)
	if up2.status != http.StatusOK {
		t.Fatalf("reimport upload = %d %s", up2.status, up2.body)
	}
	sum2 := parseJSONMap(t, up2.body)
	token2 := sum2["import_token"].(string)
	mapping2 := sum2["suggested_mapping"].(map[string]any)
	// 导出含币种列；BeeCount 建议映射不含币种，preview 用完整映射补上。
	mapping2["currency"] = "Currency"
	prev2Body, _ := json.Marshal(map[string]any{"mapping": mapping2})
	prev2 := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+token2+"/preview", token, prev2Body, "application/json", nil)
	if prev2.status != http.StatusOK {
		t.Fatalf("reimport preview = %d %s", prev2.status, prev2.body)
	}
	exec2 := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+token2+"/execute", token, nil, "", nil)
	if exec2.status != http.StatusOK {
		t.Fatalf("reimport execute = %d %s", exec2.status, exec2.body)
	}
	frames2 := parseSSE(t, exec2.body)
	var complete2 map[string]any
	for _, f := range frames2 {
		if f.Event == "complete" {
			complete2 = f.Data
		}
	}
	if complete2 == nil || complete2["created_tx_count"].(float64) != 4 || complete2["skipped_count"].(float64) != 0 {
		t.Fatalf("reimport complete = %v raw=%s", complete2, exec2.body)
	}
	var ledger2ID string
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'IMP2'`).Scan(&ledger2ID)
	rows, err := env.store.DB().QueryContext(context.Background(), `SELECT tx_type, amount, happened_at, note, category_name, category_kind,
		account_name, from_account_name, to_account_name, tags_csv FROM read_tx_projection WHERE ledger_id = ? ORDER BY tx_type, amount`, ledger2ID)
	if err != nil {
		t.Fatalf("query IMP2: %v", err)
	}
	defer func() { _ = rows.Close() }()
	type impTx struct {
		txType, happenedAt                         string
		amount                                     float64
		note, cat, catKind, acc, from, to, tagsCSV sql.NullString
	}
	var got []impTx
	for rows.Next() {
		var r impTx
		if err := rows.Scan(&r.txType, &r.amount, &r.happenedAt, &r.note, &r.cat, &r.catKind, &r.acc, &r.from, &r.to, &r.tagsCSV); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 4 {
		t.Fatalf("IMP2 rows = %+v", got)
	}
	// 转账保留 from/to，其他账本字段一致。
	var transfer *impTx
	for i := range got {
		if got[i].txType == "transfer" {
			transfer = &got[i]
		}
	}
	if transfer == nil || transfer.from.String != "现金" || transfer.to.String != "银行卡" || transfer.amount != 30 {
		t.Fatalf("transfer row = %+v", transfer)
	}
	// 分类名/标签保留。
	foundLunch := false
	for _, r := range got {
		if r.txType == "expense" && r.amount == 12.5 {
			if r.cat.String != "午餐" || r.catKind.String != "expense" || r.acc.String != "现金" ||
				r.happenedAt != "2026-01-02 00:00:00.000000" || r.note.String != "午饭" ||
				r.tagsCSV.String != "工作日,导入" {
				t.Fatalf("roundtrip expense row = %+v", r)
			}
			foundLunch = true
		}
	}
	if !foundLunch {
		t.Fatalf("roundtrip missing lunch row: %+v", got)
	}
}

func TestImportTokenLifecycleErrorsAndValidation(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, userID := env.register("import-life@example.com", "web")
	env.createLedger(token, "LIFE", "Lifecycle", "CNY")
	_, otherID := env.register("import-other@example.com", "web")
	_ = otherID
	otherToken, _ := env.register("import-other2@example.com", "web")

	// 未认证 401。
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/import/upload"},
		{http.MethodPost, "/api/v1/import/imp_x/preview"},
		{http.MethodPost, "/api/v1/import/imp_x/execute"},
		{http.MethodDelete, "/api/v1/import/imp_x"},
	} {
		resp := appRequest(t, env.app, tc.method, tc.path, "", nil, "", nil)
		if resp.status != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d %s", tc.method, tc.path, resp.status, resp.body)
		}
	}
	// 仅 web_read / PAT → 403。
	readOnly, err := env.auth.tokens.CreateAccessToken(userID, []string{"web_read"}, "web", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	resp := appRequest(t, env.app, http.MethodDelete, "/api/v1/import/imp_x", readOnly, nil, "", nil)
	if resp.status != http.StatusForbidden {
		t.Fatalf("web_read delete = %d %s", resp.status, resp.body)
	}
	patStatus, patBody, _ := authRequest(t, env.app, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "import-pat", "scopes": []string{"mcp:read"}}, bearer(token))
	if patStatus != http.StatusCreated {
		t.Fatalf("create pat = %d %v", patStatus, patBody)
	}
	patToken, _ := patBody["token"].(string)
	resp = appRequest(t, env.app, http.MethodPost, "/api/v1/import/upload", patToken, nil, "", nil)
	if resp.status != http.StatusForbidden {
		t.Fatalf("pat upload = %d %s", resp.status, resp.body)
	}

	// 校验/multipart 错误。
	badResp := doUpload(t, env.app, token, map[string]string{"tz_offset_minutes": "abc"}, "a.csv", []byte("a,b\n1,2\n"))
	if badResp.status != http.StatusUnprocessableEntity {
		t.Fatalf("bad tz upload = %d %s", badResp.status, badResp.body)
	}
	body := parseJSONMap(t, badResp.body)
	if code, _ := errorEnvelope(t, body); code != "VALIDATION_ERROR" || body["validation"] == nil {
		t.Fatalf("bad tz envelope = %v", body)
	}
	// 缺 file 字段 422。
	noFileBody, noFileType := multipartPayload(t, map[string]string{"target_ledger_id": "LIFE"}, "", "", "", nil)
	noFile := appRequest(t, env.app, http.MethodPost, "/api/v1/import/upload", token, noFileBody, noFileType, nil)
	if noFile.status != http.StatusUnprocessableEntity {
		t.Fatalf("missing file = %d %s", noFile.status, noFile.body)
	}
	// 空文件 400 IMPORT_EMPTY_FILE（error.code=BAD_REQUEST）。
	empty := doUpload(t, env.app, token, nil, "empty.csv", []byte{})
	if empty.status != http.StatusBadRequest {
		t.Fatalf("empty upload = %d %s", empty.status, empty.body)
	}
	emptyJSON := parseJSONMap(t, empty.body)
	if emptyJSON["error_code"] != "IMPORT_EMPTY_FILE" {
		t.Fatalf("empty envelope = %v", emptyJSON)
	}
	if code, _ := errorEnvelope(t, emptyJSON); code != "BAD_REQUEST" {
		t.Fatalf("empty error.code = %q", code)
	}
	// >10MiB → 413 IMPORT_FILE_TOO_LARGE + limit_bytes，error.code 落 INTERNAL_ERROR。
	tooLarge := doUpload(t, env.app, token, nil, "big.csv", bytes.Repeat([]byte("a"), 10*1024*1024+1))
	if tooLarge.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large = %d", tooLarge.status)
	}
	tlJSON := parseJSONMap(t, tooLarge.body)
	if tlJSON["error_code"] != "IMPORT_FILE_TOO_LARGE" || tlJSON["limit_bytes"].(float64) != 10485760 {
		t.Fatalf("too large envelope = %v", tlJSON)
	}
	if code, _ := errorEnvelope(t, tlJSON); code != "INTERNAL_ERROR" {
		t.Fatalf("413 error.code = %q", code)
	}
	// 无数据行 400 IMPORT_NO_ROWS。
	noRows := doUpload(t, env.app, token, nil, "norows.csv", []byte("类型,金额\n"))
	if noRows.status != http.StatusBadRequest {
		t.Fatalf("no rows = %d %s", noRows.status, noRows.body)
	}
	if parseJSONMap(t, noRows.body)["error_code"] != "IMPORT_NO_ROWS" {
		t.Fatalf("no rows envelope = %s", noRows.body)
	}
	// 坏编码 400 IMPORT_DECODE_FAILED。
	badEnc := doUpload(t, env.app, token, nil, "bad.csv", []byte{0xff, 0xff, 0xff})
	if badEnc.status != http.StatusBadRequest || parseJSONMap(t, badEnc.body)["error_code"] != "IMPORT_DECODE_FAILED" {
		t.Fatalf("bad enc = %d %s", badEnc.status, badEnc.body)
	}
	// 坏 xlsx → 500（上游未捕获异常）。
	badX := doUpload(t, env.app, token, nil, "bad.xlsx", []byte("PK\x03\x04garbage"))
	if badX.status != http.StatusInternalServerError {
		t.Fatalf("bad xlsx = %d %s", badX.status, badX.body)
	}
	// 目标账本不存在 → 404 IMPORT_LEDGER_NOT_FOUND。
	noLedger := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "NOPE"}, "a.csv", []byte("类型,金额,时间,分类\n支出,1,2026-01-01,餐饮\n"))
	if noLedger.status != http.StatusNotFound || parseJSONMap(t, noLedger.body)["error_code"] != "IMPORT_LEDGER_NOT_FOUND" {
		t.Fatalf("no ledger = %d %s", noLedger.status, noLedger.body)
	}

	// 正常 upload，测取消/他人不可取消/单活跃/过期。
	csv := []byte("类型,金额,时间,分类,备注\n支出,35.00,2024-05-01 12:30,餐饮,星巴克\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "LIFE"}, "a.csv", csv)
	if up.status != http.StatusOK {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	sum := parseJSONMap(t, up.body)
	firstToken := sum["import_token"].(string)
	// 他人 DELETE 不能删（cancelled=false），本人仍可用。
	otherDel := appRequest(t, env.app, http.MethodDelete, "/api/v1/import/"+firstToken, otherToken, nil, "", nil)
	if otherDel.status != http.StatusOK || parseJSONMap(t, otherDel.body)["cancelled"] != false {
		t.Fatalf("other cancel = %d %s", otherDel.status, otherDel.body)
	}
	// 他人 preview → 410。
	otherPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+firstToken+"/preview", otherToken, []byte("{}"), "application/json", nil)
	if otherPrev.status != http.StatusGone {
		t.Fatalf("other preview = %d %s", otherPrev.status, otherPrev.body)
	}
	// 本人取消 → true；再取消 → false。
	del := appRequest(t, env.app, http.MethodDelete, "/api/v1/import/"+firstToken, token, nil, "", nil)
	if del.status != http.StatusOK || parseJSONMap(t, del.body)["cancelled"] != true {
		t.Fatalf("cancel = %d %s", del.status, del.body)
	}
	delAgain := appRequest(t, env.app, http.MethodDelete, "/api/v1/import/"+firstToken, token, nil, "", nil)
	if parseJSONMap(t, delAgain.body)["cancelled"] != false {
		t.Fatalf("cancel again = %d %s", delAgain.status, delAgain.body)
	}

	// 第二次 upload 驱逐第一次 token。
	upA := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "LIFE"}, "a.csv", csv)
	upB := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "LIFE"}, "b.csv", csv)
	if upA.status != 200 || upB.status != 200 {
		t.Fatalf("second upload = %d/%d", upA.status, upB.status)
	}
	tokA := parseJSONMap(t, upA.body)["import_token"].(string)
	tokB := parseJSONMap(t, upB.body)["import_token"].(string)
	if tokA == tokB {
		t.Fatal("tokens should differ")
	}
	oldPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokA+"/preview", token, []byte("{}"), "application/json", nil)
	if oldPrev.status != http.StatusGone {
		t.Fatalf("evicted preview = %d %s", oldPrev.status, oldPrev.body)
	}

	// preview 校验负例：dedup 非法 / auto_tag_names 非数组 / mapping 非对象 / target 非字符串。
	for name, payload := range map[string]string{
		"bad dedup":       `{"dedup_strategy":"nope"}`,
		"bad auto tags":   `{"auto_tag_names":"x"}`,
		"bad mapping":     `{"mapping":[]}`,
		"bad target type": `{"target_ledger_id":123}`,
		"bad tag element": `{"auto_tag_names":[1]}`,
	} {
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(payload), "application/json", nil)
		if resp.status != http.StatusUnprocessableEntity {
			t.Fatalf("%s preview = %d %s", name, resp.status, resp.body)
		}
	}
	// preview 空 target_ledger_id 覆盖成 "" → execute 400 IMPORT_NO_TARGET_LEDGER。
	emptyTarget := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(`{"target_ledger_id":""}`), "application/json", nil)
	if emptyTarget.status != http.StatusOK {
		t.Fatalf("empty target preview = %d %s", emptyTarget.status, emptyTarget.body)
	}
	if parseJSONMap(t, emptyTarget.body)["target_ledger_id"] != "" {
		t.Fatalf("empty target summary = %s", emptyTarget.body)
	}
	execNoTarget := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/execute", token, nil, "", nil)
	if execNoTarget.status != http.StatusBadRequest || parseJSONMap(t, execNoTarget.body)["error_code"] != "IMPORT_NO_TARGET_LEDGER" {
		t.Fatalf("no target execute = %d %s", execNoTarget.status, execNoTarget.body)
	}
	// target_ledger_id null 保留旧值（先设回 LIFE）。
	resetPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(`{"target_ledger_id":"LIFE"}`), "application/json", nil)
	if resetPrev.status != 200 {
		t.Fatalf("reset target = %d %s", resetPrev.status, resetPrev.body)
	}
	nullPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(`{"target_ledger_id":null,"auto_tag_names":[]}`), "application/json", nil)
	if nullPrev.status != 200 || parseJSONMap(t, nullPrev.body)["target_ledger_id"] != "LIFE" {
		t.Fatalf("null target = %d %s", nullPrev.status, nullPrev.body)
	}

	// 预检错误：mapping amount 指向不存在列 → 200 SSE 单条 error 带 total_errors，不消费 token。
	badMapBody := `{"mapping":{"tx_type":"类型","amount":"不存在","happened_at":"时间","category_name":"分类"}}`
	badMapPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(badMapBody), "application/json", nil)
	if badMapPrev.status != 200 {
		t.Fatalf("bad mapping preview = %d %s", badMapPrev.status, badMapPrev.body)
	}
	preflight := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/execute", token, nil, "", nil)
	if preflight.status != 200 || !strings.HasPrefix(preflight.header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("preflight = %d %s", preflight.status, preflight.body)
	}
	pfFrames := parseSSE(t, preflight.body)
	if len(pfFrames) != 1 || pfFrames[0].Event != "error" || pfFrames[0].Data["total_errors"] == nil ||
		pfFrames[0].Data["row_number"].(float64) < 1 || pfFrames[0].Data["code"] != "PARSE_MISSING_REQUIRED" &&
		pfFrames[0].Data["code"] != "PARSE_MAPPING_INCOMPLETE" && pfFrames[0].Data["code"] != "PARSE_INVALID_FIELD" {
		t.Fatalf("preflight frames = %+v raw=%s", pfFrames, preflight.body)
	}
	// token 未被消费：preview 仍可用（改回合法 mapping 后 execute 成功）。
	goodMapBody := `{"mapping":{"tx_type":"类型","amount":"金额","happened_at":"时间","category_name":"分类","note":"备注"}}`
	goodPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/preview", token, []byte(goodMapBody), "application/json", nil)
	if goodPrev.status != 200 {
		t.Fatalf("good mapping preview = %d %s", goodPrev.status, goodPrev.body)
	}
	execGood := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokB+"/execute", token, nil, "", nil)
	if execGood.status != 200 || !strings.Contains(string(execGood.body), "event: complete") {
		t.Fatalf("exec after preflight = %d %s", execGood.status, execGood.body)
	}

	// 过期：upload 后推进 31 分钟 → 410。
	upExp := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "LIFE"}, "exp.csv", csv)
	tokExp := parseJSONMap(t, upExp.body)["import_token"].(string)
	env.now = env.now.Add(31 * time.Minute)
	expPrev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tokExp+"/preview", token, []byte("{}"), "application/json", nil)
	if expPrev.status != http.StatusGone || parseJSONMap(t, expPrev.body)["error_code"] != "IMPORT_TOKEN_EXPIRED" {
		t.Fatalf("expired preview = %d %s", expPrev.status, expPrev.body)
	}
	_ = userID
}

func TestImportXLSXAndGBKUpload(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-files@example.com", "web")
	env.createLedger(token, "FILES", "Files", "CNY")

	xlsxRaw, err := os.ReadFile(filepath.Join("..", "importdata", "testdata", "sample.xlsx"))
	if err != nil {
		t.Fatal(err)
	}
	upX := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "FILES"}, "sample.xlsx", xlsxRaw)
	if upX.status != 200 {
		t.Fatalf("xlsx upload = %d %s", upX.status, upX.body)
	}
	xsum := parseJSONMap(t, upX.body)
	if xsum["source_format"] != "generic" || xsum["stats"].(map[string]any)["total_rows"].(float64) != 2 {
		t.Fatalf("xlsx summary = %v", xsum)
	}
	xTok := xsum["import_token"].(string)
	xExec := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+xTok+"/execute", token, nil, "", nil)
	if xExec.status != 200 || !strings.Contains(string(xExec.body), `"created_tx_count": 2`) {
		t.Fatalf("xlsx execute = %d %s", xExec.status, xExec.body)
	}

	gbkRaw, err := os.ReadFile(filepath.Join("..", "importdata", "testdata", "gbk.csv"))
	if err != nil {
		t.Fatal(err)
	}
	upG := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "FILES"}, "gbk.csv", gbkRaw)
	if upG.status != 200 {
		t.Fatalf("gbk upload = %d %s", upG.status, upG.body)
	}
	gsum := parseJSONMap(t, upG.body)
	if gsum["stats"].(map[string]any)["total_rows"].(float64) != 2 {
		t.Fatalf("gbk summary = %v", gsum)
	}
	rows, _ := gsum["sample_rows"].([]any)
	firstRow := rows[0].(map[string]any)
	if firstRow["分类"] != "餐饮" || firstRow["备注"] != "星巴克" {
		t.Fatalf("gbk sample row = %v", firstRow)
	}
}

type sharedImportEnv struct {
	env         *importTestEnv
	ownerToken  string
	ownerID     string
	memberToken string
	memberID    string
	ledgerID    string
}

func newSharedImportEnv(t *testing.T, role string) *sharedImportEnv {
	t.Helper()
	env := newImportTestEnv(t, nil)
	ownerToken, ownerID := env.register("shared-owner@example.com", "web")
	memberToken, memberID := env.register("shared-member@example.com", "web")
	env.createLedger(ownerToken, "SHAREDIMP", "Shared", "CNY")
	var ledgerID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'SHAREDIMP'`).Scan(&ledgerID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO ledger_members (ledger_id, user_id, role, joined_at) VALUES (?, ?, ?, '2026-01-01 00:00:00.000000')`,
		ledgerID, memberID, role); err != nil {
		t.Fatalf("insert %s member: %v", role, err)
	}
	return &sharedImportEnv{
		env: env, ownerToken: ownerToken, ownerID: ownerID,
		memberToken: memberToken, memberID: memberID, ledgerID: ledgerID,
	}
}

func seedAccountProjection(t *testing.T, env *importTestEnv, userID, syncID, name string) {
	t.Helper()
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO user_account_projection (user_id, sync_id, name, currency, initial_balance, hidden)
		VALUES (?, ?, ?, 'CNY', 0, 0)`, userID, syncID, name); err != nil {
		t.Fatalf("seed account %q: %v", name, err)
	}
}

func seedCategoryProjection(t *testing.T, env *importTestEnv, userID, syncID, name, kind string, level int, parentName, parentSyncID any) {
	t.Helper()
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO user_category_projection (user_id, sync_id, name, kind, level, parent_name, parent_sync_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, userID, syncID, name, kind, level, parentName, parentSyncID); err != nil {
		t.Fatalf("seed category %q: %v", name, err)
	}
}

func seedTagProjection(t *testing.T, env *importTestEnv, userID, syncID, name string) {
	t.Helper()
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO user_tag_projection (user_id, sync_id, name)
		VALUES (?, ?, ?)`, userID, syncID, name); err != nil {
		t.Fatalf("seed tag %q: %v", name, err)
	}
}

func dbCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func statsEntityNames(t *testing.T, summary map[string]any, entity, key string) []string {
	t.Helper()
	stats, _ := summary["stats"].(map[string]any)
	ent, _ := stats[entity].(map[string]any)
	raw, _ := ent[key].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func mustExecuteImport(t *testing.T, app *fiber.App, token, importToken string) []sseFrame {
	t.Helper()
	resp := appRequest(t, app, http.MethodPost, "/api/v1/import/"+importToken+"/execute", token, nil, "", nil)
	if resp.status != http.StatusOK {
		t.Fatalf("execute = %d %s", resp.status, resp.body)
	}
	return parseSSE(t, resp.body)
}

func assertRuntimeErrorFrame(t *testing.T, frame sseFrame, code, field, messageContains string) {
	t.Helper()
	if frame.Event != "error" {
		t.Fatalf("frame event = %q want error: %+v", frame.Event, frame.Data)
	}
	data := frame.Data
	rowNumber, _ := data["row_number"].(float64)
	if data["code"] != code || data["field_name"] != field || rowNumber != 0 || data["raw_line"] != "" {
		t.Fatalf("error frame = %+v want code=%s field=%s row=0 raw_line=\"\"", data, code, field)
	}
	if _, has := data["total_errors"]; has {
		t.Fatalf("runtime error should not carry total_errors: %+v", data)
	}
	if msg, _ := data["message"].(string); !strings.Contains(msg, messageContains) {
		t.Fatalf("error message = %q want contains %q", msg, messageContains)
	}
}

type importSideEffectCounts struct {
	tx, changes, audits, attachments, accounts, categories, tags, stateRecords int
}

func snapshotImportSideEffects(t *testing.T, env *importTestEnv, ledgerID string) importSideEffectCounts {
	t.Helper()
	db := env.store.DB()
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
			t.Fatalf("side-effect count %q: %v", query, err)
		}
		return n
	}
	return importSideEffectCounts{
		tx:           count(`SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, ledgerID),
		changes:      count(`SELECT COUNT(*) FROM change_log WHERE ledger_id = ?`, ledgerID),
		audits:       count(`SELECT COUNT(*) FROM audit_logs WHERE ledger_id = ?`, ledgerID),
		attachments:  count(`SELECT COUNT(*) FROM attachment_files`),
		accounts:     count(`SELECT COUNT(*) FROM user_account_projection`),
		categories:   count(`SELECT COUNT(*) FROM user_category_projection`),
		tags:         count(`SELECT COUNT(*) FROM user_tag_projection`),
		stateRecords: count(`SELECT COUNT(*) FROM mcp_state_records`),
	}
}

func requireImportLedgerNotFound(t *testing.T, resp importHTTPResponse, label string) {
	t.Helper()
	if resp.status != http.StatusNotFound {
		t.Fatalf("%s = %d %s, want 404 IMPORT_LEDGER_NOT_FOUND", label, resp.status, resp.body)
	}
	body := parseJSONMap(t, resp.body)
	if body["error_code"] != "IMPORT_LEDGER_NOT_FOUND" {
		t.Fatalf("%s error_code = %v want IMPORT_LEDGER_NOT_FOUND (%s)", label, body["error_code"], resp.body)
	}
	if _, ok := body["import_token"]; ok {
		t.Fatalf("%s must not return import_token: %s", label, resp.body)
	}
}

// assertSharedViewerImportRejected 覆盖共享账本 viewer 严格只读：
// 导入 upload/preview/execute 均返回 404 IMPORT_LEDGER_NOT_FOUND 且无计划/数据/文件副作用；
// 同一用户的个人账本 owner 仍可正常导入；非成员同样不泄露。
func assertSharedViewerImportRejected(t *testing.T) {
	t.Helper()
	se := newSharedImportEnv(t, "viewer")
	env := se.env
	csv := []byte("类型,金额,时间,分类,账户,备注\n支出,10.00,2026-01-02 08:00:00,餐饮,现金,viewer-denied\n")
	before := snapshotImportSideEffects(t, env, se.ledgerID)

	// 1) 上传到共享账本：拒绝且不创建 token、不写任何表/附件文件。
	up := doUpload(t, env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "viewer.csv", csv)
	requireImportLedgerNotFound(t, up, "viewer upload shared")
	after := snapshotImportSideEffects(t, env, se.ledgerID)
	if before != after {
		t.Fatalf("viewer upload shared side effects changed: before=%+v after=%+v", before, after)
	}
	var viewerAttachments int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE user_id = ?`, se.memberID).Scan(&viewerAttachments); err != nil || viewerAttachments != 0 {
		t.Fatalf("viewer attachment rows = %d err=%v want 0", viewerAttachments, err)
	}

	// 2) viewer 的个人账本仍是 owner：可正常上传/预览/执行；预览时把目标改到共享账本被拒且 token 不变。
	env.createLedger(se.memberToken, "VPERS", "Viewer Personal", "CNY")
	var personalLedgerID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'VPERS'`).Scan(&personalLedgerID); err != nil {
		t.Fatalf("query personal ledger: %v", err)
	}
	personalBefore := snapshotImportSideEffects(t, env, se.ledgerID)
	personalUp := doUpload(t, env.app, se.memberToken, map[string]string{"target_ledger_id": "VPERS"}, "personal.csv", csv)
	if personalUp.status != http.StatusOK {
		t.Fatalf("viewer personal upload = %d %s", personalUp.status, personalUp.body)
	}
	personalTok := parseJSONMap(t, personalUp.body)["import_token"].(string)
	override := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+personalTok+"/preview", se.memberToken,
		[]byte(`{"target_ledger_id":"SHAREDIMP"}`), "application/json", nil)
	requireImportLedgerNotFound(t, override, "viewer preview override to shared")
	personalAfter := snapshotImportSideEffects(t, env, se.ledgerID)
	if personalBefore != personalAfter {
		t.Fatalf("viewer preview override shared side effects changed: before=%+v after=%+v", personalBefore, personalAfter)
	}
	// token 仍指向个人账本：不带 override 的 preview 成功且目标未被改成共享账本。
	still := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+personalTok+"/preview", se.memberToken,
		[]byte("{}"), "application/json", nil)
	if still.status != http.StatusOK {
		t.Fatalf("viewer personal preview after rejected override = %d %s", still.status, still.body)
	}
	if got := parseJSONMap(t, still.body)["target_ledger_id"]; got != "VPERS" {
		t.Fatalf("preview target after rejected override = %v want VPERS", got)
	}
	frames := mustExecuteImport(t, env.app, se.memberToken, personalTok)
	completed := false
	for _, f := range frames {
		if f.Event == "error" {
			t.Fatalf("viewer personal execute error frame = %+v", f.Data)
		}
		if f.Event == "complete" && f.Data["created_tx_count"] == float64(1) {
			completed = true
		}
	}
	if !completed {
		t.Fatalf("viewer personal execute frames = %+v want complete created_tx_count=1", frames)
	}
	if n := dbCount(t, env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, personalLedgerID); n != 1 {
		t.Fatalf("personal ledger tx rows = %d want 1", n)
	}
	if n := dbCount(t, env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, se.ledgerID); n != 0 {
		t.Fatalf("shared ledger tx rows after viewer personal import = %d want 0", n)
	}

	// 3) 非成员上传到共享账本：同为 404 IMPORT_LEDGER_NOT_FOUND，不泄露存在性。
	outsiderTok, _ := env.register("shared-import-outsider@example.com", "web")
	outsiderBefore := snapshotImportSideEffects(t, env, se.ledgerID)
	outsiderUp := doUpload(t, env.app, outsiderTok, map[string]string{"target_ledger_id": "SHAREDIMP"}, "outsider.csv", csv)
	requireImportLedgerNotFound(t, outsiderUp, "outsider upload shared")
	if outsiderAfter := snapshotImportSideEffects(t, env, se.ledgerID); outsiderBefore != outsiderAfter {
		t.Fatalf("outsider upload shared side effects changed: before=%+v after=%+v", outsiderBefore, outsiderAfter)
	}

	// 4) 已持有共享账本 token 的成员被降为 viewer：preview/execute 均拒绝且无副作用、token 保留。
	se2 := newSharedImportEnv(t, "editor")
	env2 := se2.env
	csv2 := []byte("类型,金额,时间,分类,账户,备注\n支出,20.00,2026-01-02 09:00:00,餐饮,现金,demoted\n")
	editorUp := doUpload(t, env2.app, se2.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "demote.csv", csv2)
	if editorUp.status != http.StatusOK {
		t.Fatalf("editor upload before demotion = %d %s", editorUp.status, editorUp.body)
	}
	demotedTok := parseJSONMap(t, editorUp.body)["import_token"].(string)
	if _, err := env2.store.DB().ExecContext(context.Background(), `UPDATE ledger_members SET role = 'viewer' WHERE ledger_id = ? AND user_id = ?`, se2.ledgerID, se2.memberID); err != nil {
		t.Fatalf("demote editor to viewer: %v", err)
	}
	rejectBefore := snapshotImportSideEffects(t, env2, se2.ledgerID)
	previewReject := appRequest(t, env2.app, http.MethodPost, "/api/v1/import/"+demotedTok+"/preview", se2.memberToken,
		[]byte("{}"), "application/json", nil)
	requireImportLedgerNotFound(t, previewReject, "demoted viewer preview shared")
	executeReject := appRequest(t, env2.app, http.MethodPost, "/api/v1/import/"+demotedTok+"/execute", se2.memberToken,
		nil, "", nil)
	requireImportLedgerNotFound(t, executeReject, "demoted viewer execute shared")
	if rejectAfter := snapshotImportSideEffects(t, env2, se2.ledgerID); rejectBefore != rejectAfter {
		t.Fatalf("demoted viewer preview/execute side effects changed: before=%+v after=%+v", rejectBefore, rejectAfter)
	}
	// token 未被消费：恢复 editor 后仍可 preview（未生成计划且可继续）。
	if _, err := env2.store.DB().ExecContext(context.Background(), `UPDATE ledger_members SET role = 'editor' WHERE ledger_id = ? AND user_id = ?`, se2.ledgerID, se2.memberID); err != nil {
		t.Fatalf("restore editor: %v", err)
	}
	restored := appRequest(t, env2.app, http.MethodPost, "/api/v1/import/"+demotedTok+"/preview", se2.memberToken,
		[]byte("{}"), "application/json", nil)
	if restored.status != http.StatusOK {
		t.Fatalf("restored editor preview = %d %s want 200 (token preserved)", restored.status, restored.body)
	}
}

// assertSharedMemberOwnEntitiesImportSucceeds 覆盖共享账本导入的核心语义：
// 重名校验/父分类解析按 owner 快照，导入者自有同名 user-global 实体不影响成功；
// 事件/投影/审计仍按导入者，owner 投影不新增这些行。
func assertSharedMemberOwnEntitiesImportSucceeds(t *testing.T, role string) {
	t.Helper()
	se := newSharedImportEnv(t, role)
	seedAccountProjection(t, se.env, se.memberID, "acc_member_cash", "现金")
	seedCategoryProjection(t, se.env, se.memberID, "cat_member_food", "餐饮", "expense", 1, nil, nil)
	seedTagProjection(t, se.env, se.memberID, "tag_member_lunch", "午饭")
	csv := []byte("类型,金额,时间,分类,账户,备注,标签\n支出,10.00,2026-01-02 08:00:00,餐饮,现金,星巴克,午饭\n")
	up := doUpload(t, se.env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "s.csv", csv)
	if up.status != http.StatusOK {
		t.Fatalf("shared upload = %d %s", up.status, up.body)
	}
	sum := parseJSONMap(t, up.body)
	// upload 统计按 owner 快照（无这些名字）：全部是 new。
	for entity, want := range map[string]string{"accounts": "现金", "categories": "餐饮", "tags": "午饭"} {
		if got := statsEntityNames(t, sum, entity, "new_names"); len(got) != 1 || got[0] != want {
			t.Fatalf("%s new_names = %v want [%s]", entity, got, want)
		}
		if got := statsEntityNames(t, sum, entity, "matched_names"); len(got) != 0 {
			t.Fatalf("%s matched_names = %v want [] (owner snapshot)", entity, got)
		}
	}
	tok := sum["import_token"].(string)
	frames := mustExecuteImport(t, se.env.app, se.memberToken, tok)
	var complete map[string]any
	for _, f := range frames {
		if f.Event == "error" {
			t.Fatalf("%s import should succeed, got error frame %+v", role, f.Data)
		}
		if f.Event == "complete" {
			complete = f.Data
		}
	}
	if complete == nil || complete["created_tx_count"].(float64) != 1 || complete["skipped_count"].(float64) != 0 {
		t.Fatalf("complete = %v raw frames=%+v", complete, frames)
	}
	// 交易落库在共享账本（ledger 作用域）。
	if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection
		WHERE ledger_id = ? AND amount = 10 AND account_name = '现金' AND category_name = '餐饮' AND tags_csv = '午饭'`,
		se.ledgerID); n != 1 {
		t.Fatalf("ledger tx rows = %d want 1", n)
	}
	// 审计按导入者，newAccounts 含现金。
	var auditUser, auditMeta string
	if err := se.env.store.DB().QueryRowContext(context.Background(), `SELECT user_id, metadata_json FROM audit_logs
		WHERE action = 'web_import_csv' AND ledger_id = ?`, se.ledgerID).Scan(&auditUser, &auditMeta); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if auditUser != se.memberID {
		t.Fatalf("audit user = %q want importer %q", auditUser, se.memberID)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(auditMeta), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["createdTxCount"].(float64) != 1 || meta["newCategoriesCount"].(float64) != 1 || meta["newTagsCount"].(float64) != 1 {
		t.Fatalf("audit meta = %v", meta)
	}
	if accs, _ := meta["newAccounts"].([]any); len(accs) != 1 || accs[0] != "现金" {
		t.Fatalf("audit newAccounts = %v", meta["newAccounts"])
	}
	// 导入者投影新增同名但新 syncId 的账户/分类/标签，与原有自己的同名行并存。
	for _, tc := range []struct{ table, oldID, name, prefix string }{
		{"user_account_projection", "acc_member_cash", "现金", "acc_"},
		{"user_category_projection", "cat_member_food", "餐饮", "cat_"},
		{"user_tag_projection", "tag_member_lunch", "午饭", "tag_"},
	} {
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+tc.table+` WHERE user_id = ? AND name = ?`, se.memberID, tc.name); n != 2 {
			t.Fatalf("%s importer rows for %s = %d want 2 (own + imported)", tc.table, tc.name, n)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+tc.table+`
			WHERE user_id = ? AND name = ? AND sync_id <> ? AND sync_id LIKE ?`,
			se.memberID, tc.name, tc.oldID, tc.prefix+"%"); n != 1 {
			t.Fatalf("%s importer new-syncId rows for %s = %d want 1", tc.table, tc.name, n)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+tc.table+` WHERE user_id = ?`, se.ownerID); n != 0 {
			t.Fatalf("%s owner rows = %d want 0", tc.table, n)
		}
	}
	// 事件按导入者 user 作用域写入；owner 没有这些 user-global 事件。
	if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM change_log
		WHERE scope = 'user' AND scope_key = ? AND user_id = ? AND entity_type IN ('account','category','tag')`,
		se.memberID, se.memberID); n != 3 {
		t.Fatalf("importer user-global entity events = %d want 3", n)
	}
	if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM change_log
		WHERE user_id = ? AND entity_type IN ('account','category','tag')`, se.ownerID); n != 0 {
		t.Fatalf("owner user-global entity events = %d want 0", n)
	}
	// token 已消费。
	again := appRequest(t, se.env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", se.memberToken,
		[]byte("{}"), "application/json", nil)
	if again.status != http.StatusGone || parseJSONMap(t, again.body)["error_code"] != "IMPORT_TOKEN_EXPIRED" {
		t.Fatalf("token should be consumed: %d %s", again.status, again.body)
	}
}

func TestImportSharedLedgerEditorAndRollback(t *testing.T) {
	t.Run("editor_own_entities_import_succeeds", func(t *testing.T) {
		assertSharedMemberOwnEntitiesImportSucceeds(t, "editor")
	})

	t.Run("owner_import_succeeds", func(t *testing.T) {
		se := newSharedImportEnv(t, "editor")
		csv := []byte("类型,金额,时间,分类,账户,备注\n支出,18.00,2026-01-02 08:00:00,餐饮,现金,owner-import\n")
		up := doUpload(t, se.env.app, se.ownerToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "owner.csv", csv)
		if up.status != http.StatusOK {
			t.Fatalf("shared owner upload = %d %s", up.status, up.body)
		}
		tok := parseJSONMap(t, up.body)["import_token"].(string)
		frames := mustExecuteImport(t, se.env.app, se.ownerToken, tok)
		completed := false
		for _, f := range frames {
			if f.Event == "error" {
				t.Fatalf("shared owner import error frame = %+v", f.Data)
			}
			if f.Event == "complete" && f.Data["created_tx_count"] == float64(1) {
				completed = true
			}
		}
		if !completed {
			t.Fatalf("shared owner execute frames = %+v want complete created_tx_count=1", frames)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ? AND amount = 18 AND note = 'owner-import'`, se.ledgerID); n != 1 {
			t.Fatalf("shared owner tx rows = %d want 1", n)
		}
	})

	t.Run("viewer_import_rejected", func(t *testing.T) {
		assertSharedViewerImportRejected(t)
	})

	t.Run("owner_equivalent_names_fail_and_rollback", func(t *testing.T) {
		type statWant struct{ newName, matchedName string }
		cases := []struct {
			name      string
			csv       string
			wantCode  string
			wantField string
			wantMsg   string
			wantStats map[string]statWant
		}{
			{
				name:      "account_lowercase",
				csv:       "类型,金额,时间,分类,账户,标签\n支出,10.00,2026-01-02 08:00:00,Food,cash,Tag\n",
				wantCode:  "WRITE_ACCOUNT_FAILED",
				wantField: "account_name",
				wantMsg:   "create account 'cash' failed: write validation failed: duplicated account name",
				wantStats: map[string]statWant{
					"accounts":   {newName: "cash"},
					"categories": {matchedName: "Food"},
					"tags":       {matchedName: "Tag"},
				},
			},
			{
				name:      "account_whitespace_variant",
				csv:       "类型,金额,时间,分类,账户,标签\n支出,10.00,2026-01-02 08:00:00,Food, cash ,Tag\n",
				wantCode:  "WRITE_ACCOUNT_FAILED",
				wantField: "account_name",
				wantMsg:   "create account 'cash' failed: write validation failed: duplicated account name",
				wantStats: map[string]statWant{
					"accounts":   {newName: "cash"},
					"categories": {matchedName: "Food"},
					"tags":       {matchedName: "Tag"},
				},
			},
			{
				name:      "category_lowercase",
				csv:       "类型,金额,时间,分类,账户,标签\n支出,10.00,2026-01-02 08:00:00,food,Cash,Tag\n",
				wantCode:  "WRITE_CATEGORY_FAILED",
				wantField: "category_name",
				wantMsg:   "create category 'food'/'expense' failed: write validation failed: duplicated category",
				wantStats: map[string]statWant{
					"accounts":   {matchedName: "Cash"},
					"categories": {newName: "food"},
					"tags":       {matchedName: "Tag"},
				},
			},
			{
				name:      "tag_lowercase",
				csv:       "类型,金额,时间,分类,账户,标签\n支出,10.00,2026-01-02 08:00:00,Food,Cash,tag\n",
				wantCode:  "WRITE_TAG_FAILED",
				wantField: "tag",
				wantMsg:   "create tag 'tag' failed: write validation failed: duplicated tag",
				wantStats: map[string]statWant{
					"accounts":   {matchedName: "Cash"},
					"categories": {matchedName: "Food"},
					"tags":       {newName: "tag"},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				se := newSharedImportEnv(t, "editor")
				seedAccountProjection(t, se.env, se.ownerID, "acc_owner_cash", "Cash")
				seedCategoryProjection(t, se.env, se.ownerID, "cat_owner_food", "Food", "expense", 1, nil, nil)
				seedTagProjection(t, se.env, se.ownerID, "tag_owner_tag", "Tag")
				up := doUpload(t, se.env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "s.csv", []byte(tc.csv))
				if up.status != http.StatusOK {
					t.Fatalf("upload = %d %s", up.status, up.body)
				}
				sum := parseJSONMap(t, up.body)
				// upload 的 existing 集合精确匹配：大小写/空白等价名仍视为 new。
				for _, entity := range []string{"accounts", "categories", "tags"} {
					want := tc.wantStats[entity]
					gotNew := statsEntityNames(t, sum, entity, "new_names")
					gotMatched := statsEntityNames(t, sum, entity, "matched_names")
					if want.newName != "" {
						if len(gotNew) != 1 || gotNew[0] != want.newName {
							t.Fatalf("%s new_names = %v want [%s]", entity, gotNew, want.newName)
						}
					} else if len(gotNew) != 0 {
						t.Fatalf("%s new_names = %v want []", entity, gotNew)
					}
					if want.matchedName != "" {
						if len(gotMatched) != 1 || gotMatched[0] != want.matchedName {
							t.Fatalf("%s matched_names = %v want [%s]", entity, gotMatched, want.matchedName)
						}
					} else if len(gotMatched) != 0 {
						t.Fatalf("%s matched_names = %v want []", entity, gotMatched)
					}
				}
				tok := sum["import_token"].(string)
				frames := mustExecuteImport(t, se.env.app, se.memberToken, tok)
				if len(frames) != 1 {
					t.Fatalf("frames = %+v want single error frame", frames)
				}
				assertRuntimeErrorFrame(t, frames[0], tc.wantCode, tc.wantField, tc.wantMsg)
				// 整体回滚：无交易、无审计、无新实体。
				if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, se.ledgerID); n != 0 {
					t.Fatalf("tx rows = %d want 0", n)
				}
				if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM audit_logs WHERE action = 'web_import_csv' AND ledger_id = ?`, se.ledgerID); n != 0 {
					t.Fatalf("audit rows = %d want 0", n)
				}
				for _, table := range []string{"user_account_projection", "user_category_projection", "user_tag_projection"} {
					if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+table+` WHERE user_id = ?`, se.ownerID); n != 1 {
						t.Fatalf("%s owner rows = %d want 1 (seed only)", table, n)
					}
					if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+table+` WHERE user_id = ?`, se.memberID); n != 0 {
						t.Fatalf("%s editor rows = %d want 0 (rolled back)", table, n)
					}
				}
				// token 保留可 preview。
				still := appRequest(t, se.env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", se.memberToken,
					[]byte("{}"), "application/json", nil)
				if still.status != http.StatusOK {
					t.Fatalf("token should survive runtime failure: %d %s", still.status, still.body)
				}
			})
		}
	})

	t.Run("editor_in_file_equivalent_duplicate_fails", func(t *testing.T) {
		cases := []struct {
			name      string
			csv       string
			wantCode  string
			wantField string
			wantMsg   string
		}{
			{
				name:      "account",
				csv:       "类型,金额,时间,分类,账户\n支出,1.00,2026-01-02 08:00:00,餐饮,Cash\n支出,2.00,2026-01-02 09:00:00,餐饮,cash\n",
				wantCode:  "WRITE_ACCOUNT_FAILED",
				wantField: "account_name",
				wantMsg:   "create account 'cash' failed: write validation failed: duplicated account name",
			},
			{
				name:      "category",
				csv:       "类型,金额,时间,分类,账户\n支出,1.00,2026-01-02 08:00:00,Food,Cash\n支出,2.00,2026-01-02 09:00:00,food,Cash\n",
				wantCode:  "WRITE_CATEGORY_FAILED",
				wantField: "category_name",
				wantMsg:   "create category 'food'/'expense' failed: write validation failed: duplicated category",
			},
			{
				name:      "tag",
				csv:       "类型,金额,时间,分类,账户,标签\n支出,1.00,2026-01-02 08:00:00,Food,Cash,Tag\n支出,2.00,2026-01-02 09:00:00,Food,Cash,tag\n",
				wantCode:  "WRITE_TAG_FAILED",
				wantField: "tag",
				wantMsg:   "create tag 'tag' failed: write validation failed: duplicated tag",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				se := newSharedImportEnv(t, "editor")
				up := doUpload(t, se.env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "s.csv", []byte(tc.csv))
				if up.status != http.StatusOK {
					t.Fatalf("upload = %d %s", up.status, up.body)
				}
				tok := parseJSONMap(t, up.body)["import_token"].(string)
				frames := mustExecuteImport(t, se.env.app, se.memberToken, tok)
				// 第一个实体已建成功并发了 stage；第二个等价名触发失败（验证 owner 内存快照追加）。
				if len(frames) < 2 {
					t.Fatalf("frames = %+v want stage(s) then error", frames)
				}
				for _, f := range frames[:len(frames)-1] {
					if f.Event != "stage" {
						t.Fatalf("unexpected frame before error: %+v", f)
					}
				}
				assertRuntimeErrorFrame(t, frames[len(frames)-1], tc.wantCode, tc.wantField, tc.wantMsg)
				// 回滚：先建成功的实体也不落库；无交易/审计。
				if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, se.ledgerID); n != 0 {
					t.Fatalf("tx rows = %d want 0", n)
				}
				if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM audit_logs WHERE action = 'web_import_csv' AND ledger_id = ?`, se.ledgerID); n != 0 {
					t.Fatalf("audit rows = %d want 0", n)
				}
				for _, table := range []string{"user_account_projection", "user_category_projection", "user_tag_projection"} {
					for _, uid := range []string{se.ownerID, se.memberID} {
						if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM `+table+` WHERE user_id = ?`, uid); n != 0 {
							t.Fatalf("%s rows for %s = %d want 0 (rolled back)", table, uid, n)
						}
					}
				}
				// token 保留。
				still := appRequest(t, se.env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", se.memberToken,
					[]byte("{}"), "application/json", nil)
				if still.status != http.StatusOK {
					t.Fatalf("token should survive runtime failure: %d %s", still.status, still.body)
				}
			})
		}
	})

	t.Run("owner_parent_category_resolves_for_child", func(t *testing.T) {
		se := newSharedImportEnv(t, "editor")
		seedCategoryProjection(t, se.env, se.ownerID, "cat_owner_food", "Food", "expense", 1, nil, nil)
		csv := []byte("类型,金额,时间,分类,子分类,账户\n支出,5.00,2026-01-02 08:00:00,Food,Lunch,现金\n")
		up := doUpload(t, se.env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "s.csv", csv)
		if up.status != http.StatusOK {
			t.Fatalf("upload = %d %s", up.status, up.body)
		}
		tok := parseJSONMap(t, up.body)["import_token"].(string)
		frames := mustExecuteImport(t, se.env.app, se.memberToken, tok)
		for _, f := range frames {
			if f.Event == "error" {
				t.Fatalf("owner parent should resolve, got error frame %+v", f.Data)
			}
		}
		var parentSync, parentName string
		var level int
		if err := se.env.store.DB().QueryRowContext(context.Background(), `SELECT parent_sync_id, parent_name, level FROM user_category_projection
			WHERE user_id = ? AND name = 'Lunch'`, se.memberID).Scan(&parentSync, &parentName, &level); err != nil {
			t.Fatalf("child category projection: %v", err)
		}
		if parentSync != "cat_owner_food" || parentName != "Food" || level != 2 {
			t.Fatalf("child category parent = %q/%q level=%d want cat_owner_food/Food/2", parentSync, parentName, level)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ?`, se.ownerID); n != 1 {
			t.Fatalf("owner category rows = %d want 1 (seed parent only)", n)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM read_tx_projection
			WHERE ledger_id = ? AND category_name = 'Lunch' AND category_kind = 'expense' AND account_name = '现金'`, se.ledgerID); n != 1 {
			t.Fatalf("child category tx rows = %d want 1", n)
		}
	})

	t.Run("importer_own_parent_not_used_for_child", func(t *testing.T) {
		se := newSharedImportEnv(t, "editor")
		seedCategoryProjection(t, se.env, se.memberID, "cat_member_self", "自选", "expense", 1, nil, nil)
		csv := []byte("类型,金额,时间,分类,子分类,账户\n支出,5.00,2026-01-02 08:00:00,自选,子类,现金\n")
		up := doUpload(t, se.env.app, se.memberToken, map[string]string{"target_ledger_id": "SHAREDIMP"}, "s.csv", csv)
		if up.status != http.StatusOK {
			t.Fatalf("upload = %d %s", up.status, up.body)
		}
		tok := parseJSONMap(t, up.body)["import_token"].(string)
		frames := mustExecuteImport(t, se.env.app, se.memberToken, tok)
		for _, f := range frames {
			if f.Event == "error" {
				t.Fatalf("import with importer-own parent name should succeed, got error frame %+v", f.Data)
			}
		}
		var newParentID string
		if err := se.env.store.DB().QueryRowContext(context.Background(), `SELECT sync_id FROM user_category_projection
			WHERE user_id = ? AND name = '自选' AND sync_id <> 'cat_member_self'`, se.memberID).Scan(&newParentID); err != nil {
			t.Fatalf("new parent category: %v", err)
		}
		var childParentID string
		var childLevel int
		if err := se.env.store.DB().QueryRowContext(context.Background(), `SELECT parent_sync_id, level FROM user_category_projection
			WHERE user_id = ? AND name = '子类'`, se.memberID).Scan(&childParentID, &childLevel); err != nil {
			t.Fatalf("child category: %v", err)
		}
		if childParentID == "cat_member_self" || childParentID != newParentID || childLevel != 2 {
			t.Fatalf("child parent = %q want new parent %q (not importer's own cat_member_self), level=%d",
				childParentID, newParentID, childLevel)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ? AND name = '自选'`, se.memberID); n != 2 {
			t.Fatalf("importer 自选 rows = %d want 2 (own + imported)", n)
		}
		if n := dbCount(t, se.env.store.DB(), `SELECT COUNT(*) FROM user_category_projection WHERE user_id = ?`, se.ownerID); n != 0 {
			t.Fatalf("owner category rows = %d want 0", n)
		}
	})
}

func TestImportConcurrentExecuteSameToken(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-race@example.com", "web")
	env.createLedger(token, "RACE", "Race", "CNY")
	csv := []byte("类型,金额,时间,分类,账户\n支出,1.00,2026-01-02 08:00:00,餐饮,现金\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "RACE"}, "r.csv", csv)
	if up.status != 200 {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	tok := parseJSONMap(t, up.body)["import_token"].(string)
	type result struct {
		status int
		body   []byte
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/import/"+tok+"/execute", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := env.app.Test(req, defaultAppTestConfig)
			if err != nil {
				results <- result{status: 0, body: []byte(err.Error())}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			results <- result{status: resp.StatusCode, body: raw}
		})
	}
	wg.Wait()
	close(results)
	okCount, goneCount := 0, 0
	for res := range results {
		switch res.status {
		case http.StatusOK:
			if bytes.Contains(res.body, []byte("event: complete")) {
				okCount++
			}
		case http.StatusGone:
			goneCount++
		default:
			t.Fatalf("unexpected concurrent status = %d %s", res.status, res.body)
		}
	}
	if okCount != 1 || goneCount != 1 {
		t.Fatalf("concurrent execute results ok=%d gone=%d", okCount, goneCount)
	}
	var ledgerID string
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'RACE'`).Scan(&ledgerID)
	var count int
	_ = env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, ledgerID).Scan(&count)
	if count != 1 {
		t.Fatalf("concurrent execute tx count = %d, want 1", count)
	}
}

// 科学计数法金额经 upload→preview→execute 后按 Python Decimal 语义
// 落库与统计。sample/stats 期望与本机 Python 3.13.17 oracle 实跑一致：
// str(Decimal("1.50E+03")) == "1.50E+3"、str(Decimal("12e2")) == "1.2E+3"；
// Decimal("0") + 1.5E+3 + 1.2E+3 == 2700，支出合计为 "-2700"。
func TestImportScientificAmountsExecuteAndPersist(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-sci@example.com", "web")
	env.createLedger(token, "SCI", "Scientific", "CNY")
	csv := []byte("类型,金额,时间,分类,账户\n" +
		"支出,1.50E+03,2026-01-02 08:00:00,餐饮,现金\n" +
		"支出,12e2,2026-01-02 09:00:00,餐饮,现金\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "SCI"}, "sci.csv", csv)
	if up.status != http.StatusOK {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	assertScientificSummary := func(stage string, summary map[string]any) {
		t.Helper()
		samples, _ := summary["sample_transactions"].([]any)
		if len(samples) != 2 {
			t.Fatalf("%s sample_transactions = %v", stage, summary["sample_transactions"])
		}
		if got := samples[0].(map[string]any)["amount"]; got != "1.50E+3" {
			t.Fatalf("%s sample[0].amount = %v want 1.50E+3", stage, got)
		}
		if got := samples[1].(map[string]any)["amount"]; got != "1.2E+3" {
			t.Fatalf("%s sample[1].amount = %v want 1.2E+3", stage, got)
		}
		stats, _ := summary["stats"].(map[string]any)
		byType, _ := stats["by_type"].(map[string]any)
		if byType["expense_count"].(float64) != 2 || byType["expense_total"] != "2700" {
			t.Fatalf("%s by_type = %v want expense_count=2 expense_total=2700", stage, byType)
		}
		if stats["total_signed_amount"] != "-2700" {
			t.Fatalf("%s total_signed_amount = %v want -2700", stage, stats["total_signed_amount"])
		}
	}
	assertScientificSummary("upload", parseJSONMap(t, up.body))
	tok := parseJSONMap(t, up.body)["import_token"].(string)
	prev := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte("{}"), "application/json", nil)
	if prev.status != http.StatusOK {
		t.Fatalf("preview = %d %s", prev.status, prev.body)
	}
	assertScientificSummary("preview", parseJSONMap(t, prev.body))

	frames := mustExecuteImport(t, env.app, token, tok)
	complete := false
	for _, f := range frames {
		if f.Event == "error" {
			t.Fatalf("scientific import should succeed, got error frame %+v", f.Data)
		}
		if f.Event == "complete" {
			complete = true
			if f.Data["created_tx_count"].(float64) != 2 {
				t.Fatalf("complete = %+v want created_tx_count=2", f.Data)
			}
		}
	}
	if !complete {
		t.Fatalf("missing complete frame: %+v", frames)
	}

	var ledgerID string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id = 'SCI'`).Scan(&ledgerID); err != nil {
		t.Fatal(err)
	}
	rows, err := env.store.DB().QueryContext(context.Background(), `SELECT amount FROM read_tx_projection WHERE ledger_id = ? ORDER BY amount`, ledgerID)
	if err != nil {
		t.Fatal(err)
	}
	var amounts []float64
	for rows.Next() {
		var amount float64
		if err := rows.Scan(&amount); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		amounts = append(amounts, amount)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatal(err)
	}
	_ = rows.Close()
	if len(amounts) != 2 || amounts[0] != 1200 || amounts[1] != 1500 {
		t.Fatalf("read_tx_projection amounts = %v want [1200 1500]", amounts)
	}

	// 读回 API 与导出 CSV 均为 1500/1200。
	readResp := appRequest(t, env.app, http.MethodGet, "/api/v1/read/ledgers/SCI/transactions", token, nil, "", nil)
	if readResp.status != http.StatusOK {
		t.Fatalf("read transactions = %d %s", readResp.status, readResp.body)
	}
	var readTxs []map[string]any
	if err := json.Unmarshal(readResp.body, &readTxs); err != nil {
		t.Fatalf("read transactions json: %v %s", err, readResp.body)
	}
	var readAmounts []float64
	for _, item := range readTxs {
		readAmounts = append(readAmounts, item["amount"].(float64))
	}
	if len(readAmounts) != 2 || !((readAmounts[0] == 1500 && readAmounts[1] == 1200) || (readAmounts[0] == 1200 && readAmounts[1] == 1500)) {
		t.Fatalf("read transactions amounts = %v want 1500 and 1200", readAmounts)
	}
	exp := appRequest(t, env.app, http.MethodGet, "/api/v1/read/workspace/transactions.csv?lang=en&ledger_id=SCI", token, nil, "", nil)
	if exp.status != http.StatusOK {
		t.Fatalf("export csv = %d %s", exp.status, exp.body)
	}
	exportText := string(exp.body)
	if !strings.Contains(exportText, ",1500.00,") || !strings.Contains(exportText, ",1200.00,") {
		t.Fatalf("export csv should contain 1500.00 and 1200.00: %s", exportText)
	}

	var auditMeta string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT metadata_json FROM audit_logs
		WHERE action = 'web_import_csv' AND ledger_id = ?`, ledgerID).Scan(&auditMeta); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if meta := parseJSONMap(t, []byte(auditMeta)); meta["createdTxCount"].(float64) != 2 {
		t.Fatalf("audit createdTxCount = %v want 2", meta["createdTxCount"])
	}
}

// preview 先校验 body 再查 token，交叉覆盖 422/410 优先级与 token 内容不变。
func TestImportPreviewValidationPrecedesTokenLookup(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-validation@example.com", "web")
	env.createLedger(token, "VALIDX", "Valid", "CNY")
	csv := []byte("类型,金额,时间,分类\n支出,10.00,2026-01-02 08:00:00,餐饮\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "VALIDX"}, "import-validation.csv", csv)
	if up.status != http.StatusOK {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	tok := parseJSONMap(t, up.body)["import_token"].(string)
	unknown := "imp_000000000000000000000000"

	assert422 := func(name string, resp importHTTPResponse) {
		t.Helper()
		if resp.status != http.StatusUnprocessableEntity {
			t.Fatalf("%s status = %d want 422: %s", name, resp.status, resp.body)
		}
		body := parseJSONMap(t, resp.body)
		if code, _ := errorEnvelope(t, body); code != "VALIDATION_ERROR" || body["validation"] == nil {
			t.Fatalf("%s envelope = %v want VALIDATION_ERROR + validation", name, body)
		}
	}
	assert410 := func(name string, resp importHTTPResponse) {
		t.Helper()
		if resp.status != http.StatusGone {
			t.Fatalf("%s status = %d want 410: %s", name, resp.status, resp.body)
		}
		if parseJSONMap(t, resp.body)["error_code"] != "IMPORT_TOKEN_EXPIRED" {
			t.Fatalf("%s envelope = %s want IMPORT_TOKEN_EXPIRED", name, resp.body)
		}
	}

	// 非法 body + 未知 token → 422（不是 410）。
	for name, tc := range map[string]struct {
		body        []byte
		contentType string
	}{
		"bad mapping array + unknown token": {[]byte(`{"mapping":[]}`), "application/json"},
		"malformed json + unknown token":    {[]byte(`{"mapping":`), "application/json"},
		"missing body + unknown token":      {nil, ""},
	} {
		resp := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+unknown+"/preview", token, tc.body, tc.contentType, nil)
		assert422(name, resp)
	}
	// 合法 body + 未知 token → 410。
	assert410("valid body + unknown token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+unknown+"/preview", token, []byte(`{}`), "application/json", nil))

	// 基线 preview 与非法 body + 合法 token 后的 token 内容一致。
	baseline := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{}`), "application/json", nil)
	if baseline.status != http.StatusOK {
		t.Fatalf("baseline preview = %d %s", baseline.status, baseline.body)
	}
	assert422("bad mapping array + valid token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{"mapping":[]}`), "application/json", nil))
	assert422("malformed json + valid token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{`), "application/json", nil))
	after := appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{}`), "application/json", nil)
	if after.status != http.StatusOK {
		t.Fatalf("preview after bad body = %d %s", after.status, after.body)
	}
	if !bytes.Equal(baseline.body, after.body) {
		t.Fatalf("token content changed after invalid body:\nbefore=%s\nafter=%s", baseline.body, after.body)
	}

	// 过期 token：非法 body 仍先 422；合法 body 才 410。
	env.now = env.now.Add(31 * time.Minute)
	assert422("malformed json + expired token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{`), "application/json", nil))
	assert422("bad mapping array + expired token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{"mapping":[]}`), "application/json", nil))
	assert410("valid body + expired token",
		appRequest(t, env.app, http.MethodPost, "/api/v1/import/"+tok+"/preview", token, []byte(`{}`), "application/json", nil))
}
