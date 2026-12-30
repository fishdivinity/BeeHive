package routers

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/importdata"
	"github.com/fishdivinity/beehive/internal/store"
)

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func newImportTestEnvWithCache(t *testing.T, cache *importdata.TokenCache) *importTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := writeTestConfig(t)
	cfg.RAGIndexCacheDir = filepath.Join(root, "rag-cache")
	cfg.AttachmentStorageDir = filepath.Join(root, "attachments")
	if err := os.MkdirAll(cfg.AttachmentStorageDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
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
		Config:      cfg,
		Auth:        authSvc,
		Write:       writeSvc,
		WSHub:       hub,
		Probes:      Probes{Config: cfg, VersionPolicy: policy},
		ImportCache: cache,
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

func TestImportMultipartStreamParsesFieldsAndFile(t *testing.T) {
	body, contentType := multipartPayload(t,
		map[string]string{"target_ledger_id": "L1", "tz_offset_minutes": "480"},
		"file", "data.csv", "text/csv", []byte("a,b\n1,2\n"))
	up, apiErr := parseImportMultipartStream(bytes.NewReader(body), contentType, int64(len(body)))
	if apiErr != nil {
		t.Fatalf("parse stream: %+v", apiErr)
	}
	if up.fileName != "data.csv" || string(up.data) != "a,b\n1,2\n" {
		t.Fatalf("file = %q %q", up.fileName, up.data)
	}
	if up.fields["target_ledger_id"] != "L1" || up.fields["tz_offset_minutes"] != "480" {
		t.Fatalf("fields = %+v", up.fields)
	}
}

func TestImportMultipartStreamStopsAtFileLimit(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), importdata.MaxFileBytes+(2<<20))
	body, contentType := multipartPayload(t, nil, "file", "big.csv", "text/csv", payload)
	cr := &countingReader{r: bytes.NewReader(body)}
	_, apiErr := parseImportMultipartStream(cr, contentType, -1)
	if apiErr == nil || apiErr.Status != http.StatusRequestEntityTooLarge ||
		apiErr.Extra["error_code"] != importdata.CodeFileTooLarge {
		t.Fatalf("apiErr = %+v, want 413 %s", apiErr, importdata.CodeFileTooLarge)
	}
	if maxRead := int64(importdata.MaxFileBytes + 64*1024); cr.n > maxRead {
		t.Fatalf("read %d bytes before rejecting, want at most %d", cr.n, maxRead)
	}
	if cr.n >= int64(len(body)) {
		t.Fatalf("read entire %d byte multipart body instead of stopping at the file limit", len(body))
	}
}

func TestImportMultipartStreamRejectsDeclaredOversizeWithoutReading(t *testing.T) {
	body, contentType := multipartPayload(t, nil, "file", "small.csv", "text/csv", []byte("a,b\n1,2\n"))
	cr := &countingReader{r: bytes.NewReader(body)}
	_, apiErr := parseImportMultipartStream(cr, contentType, int64(maxImportMultipartBytes+1))
	if apiErr == nil || apiErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("apiErr = %+v, want 413", apiErr)
	}
	if cr.n != 0 {
		t.Fatalf("read %d bytes despite declared oversized body", cr.n)
	}
}

func TestImportReadFileHeaderRejectsOversizeWithoutOpening(t *testing.T) {
	fh := &multipart.FileHeader{Filename: "big.csv", Size: int64(importdata.MaxFileBytes) + 1}
	_, apiErr := readFileHeaderBounded(fh)
	if apiErr == nil || apiErr.Status != http.StatusRequestEntityTooLarge ||
		apiErr.Extra["error_code"] != importdata.CodeFileTooLarge {
		t.Fatalf("apiErr = %+v, want 413 %s", apiErr, importdata.CodeFileTooLarge)
	}
}

func TestImportUploadRejectsPayloadOverTokenBudget(t *testing.T) {
	cache := importdata.NewTokenCacheWithOptions(importdata.TokenCacheOptions{
		TTL:             importdata.TokenTTL,
		MaxBytes:        4096,
		MaxUserBytes:    512,
		MaxEntries:      4,
		CleanupInterval: time.Hour,
	})
	t.Cleanup(cache.Close)
	env := newImportTestEnvWithCache(t, cache)
	token, _ := env.register("import-budget@example.com", "web")
	env.createLedger(token, "BUD", "Budget", "CNY")
	csv := []byte("类型,金额,时间,分类\n支出,12.50,2026-01-02 08:00:00,餐饮\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "BUD"}, "b.csv", csv)
	if up.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	body := parseJSONMap(t, up.body)
	if body["error_code"] != importdata.CodePayloadTooLarge {
		t.Fatalf("error_code = %v want %s (%s)", body["error_code"], importdata.CodePayloadTooLarge, up.body)
	}
	if got, _ := body["limit_bytes"].(float64); got != 512 {
		t.Fatalf("limit_bytes = %v want 512", body["limit_bytes"])
	}
	if n := cache.EntryCount(); n != 0 {
		t.Fatalf("rejected upload stored %d cache entries", n)
	}
}

func TestImportUploadFlagsExtremeAmountAsParseError(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-amount@example.com", "web")
	env.createLedger(token, "AMT", "Amount", "CNY")
	csv := []byte("类型,金额,时间,分类\n" +
		"支出,1e1001,2026-01-02 08:00:00,餐饮\n" +
		"支出,12.50,2026-01-02 09:00:00,餐饮\n")
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "AMT"}, "amount.csv", csv)
	if up.status != http.StatusOK {
		t.Fatalf("upload = %d %s", up.status, up.body)
	}
	summary := parseJSONMap(t, up.body)
	stats, _ := summary["stats"].(map[string]any)
	if stats["parse_errors_total"].(float64) != 1 {
		t.Fatalf("parse_errors_total = %v want 1 (%s)", stats["parse_errors_total"], up.body)
	}
	errs, _ := stats["parse_errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("parse_errors = %v", stats["parse_errors"])
	}
	first := errs[0].(map[string]any)
	if first["code"] != "PARSE_INVALID_FIELD" || first["field_name"] != "amount" || first["row_number"].(float64) != 2 {
		t.Fatalf("parse error = %v", first)
	}
	samples, _ := summary["sample_transactions"].([]any)
	if len(samples) != 1 {
		t.Fatalf("sample_transactions = %v", summary["sample_transactions"])
	}
	if got := samples[0].(map[string]any)["amount"]; got != "12.50" {
		t.Fatalf("sample amount = %v want 12.50", got)
	}
}

func TestImportUploadRejectsOversizedXLSXColumn(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-wide@example.com", "web")
	env.createLedger(token, "WIDE", "Wide", "CNY")
	sheet := `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
		`<row r="1"><c r="A1" t="inlineStr"><is><t>类型</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c></row>` +
		`<row r="2"><c r="A2" t="inlineStr"><is><t>支出</t></is></c><c r="IW2"><v>1</v></c></row>` +
		`</sheetData></worksheet>`
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range map[string]string{
		"xl/workbook.xml":            `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="first" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   sheet,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "WIDE"}, "wide.xlsx", buf.Bytes())
	if up.status != http.StatusInternalServerError {
		t.Fatalf("wide xlsx upload = %d %s", up.status, up.body)
	}
}

func TestImportTokenLocksUseFixedShards(t *testing.T) {
	var imp Import
	requireImportLockArray(&imp.tokenLocks) // 编译期守卫：锁表必须为固定长度数组
	firstShard := importTokenShard("imp_same")
	secondShard := importTokenShard("imp_same")
	if firstShard != secondShard {
		t.Fatal("shard selection must be deterministic")
	}
	seen := make(map[int]struct{})
	for i := range 10000 {
		idx := importTokenShard("imp_" + strconv.Itoa(i))
		if idx < 0 || idx >= importTokenLockShards {
			t.Fatalf("shard index = %d out of range", idx)
		}
		seen[idx] = struct{}{}
	}
	if len(seen) != importTokenLockShards {
		t.Fatalf("used %d shards across many tokens, want all %d", len(seen), importTokenLockShards)
	}
	for i := range 1000 {
		unlock := imp.lockToken("imp_" + strconv.Itoa(i))
		unlock()
	}
}

func requireImportLockArray(*[importTokenLockShards]sync.Mutex) {}

func TestImportMultipartStreamRejectsNonMultipart(t *testing.T) {
	if _, apiErr := parseImportMultipartStream(strings.NewReader("x"), "application/json", 1); apiErr == nil || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("apiErr = %+v, want 422", apiErr)
	}
	if _, apiErr := parseImportMultipartStream(strings.NewReader("x"), "multipart/form-data", 1); apiErr == nil {
		t.Fatal("missing boundary should be rejected")
	}
}
