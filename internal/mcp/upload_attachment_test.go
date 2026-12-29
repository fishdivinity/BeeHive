package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

type uploadAttachmentTestEnv struct {
	*testEnv
	attach *attach.Service
	root   string
	server *httptest.Server
}

func newUploadAttachmentTestEnv(t *testing.T, maxBytes int64) *uploadAttachmentTestEnv {
	t.Helper()
	st := newTestStore(t)
	if _, err := st.DB().ExecContext(context.Background(), `INSERT OR IGNORE INTO ledger_members(ledger_id, user_id, role, joined_at)
		VALUES ('l1', 'u1', 'owner', ?)`, testNowText); err != nil {
		t.Fatalf("seed ledger member: %v", err)
	}
	root := t.TempDir()
	attachments := attach.New(st, attach.WithRoot(root), attach.WithMaxUploadBytes(maxBytes))
	svc, err := New(Options{
		Store:         st,
		Authenticator: newFakeAuthenticator(),
		ServerVersion: "test-version",
		Attachments:   attachments,
		Config:        &config.Config{AttachmentMaxUploadBytes: maxBytes},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.SetHandler("upload_attachment", svc.toolUploadAttachment); err != nil {
		t.Fatalf("SetHandler: %v", err)
	}
	server := httptest.NewServer(svc.Handler())
	t.Cleanup(server.Close)
	return &uploadAttachmentTestEnv{
		testEnv: &testEnv{svc: svc, st: st},
		attach:  attachments,
		root:    root,
		server:  server,
	}
}

func (e *uploadAttachmentTestEnv) callRaw(t *testing.T, pat, argumentsJSON string) (bool, map[string]any, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"upload_attachment","arguments":` + argumentsJSON + `}}`
	resp := doRaw(t, e.server.Client(), e.server.URL, http.MethodPost, "/mcp", pat, body, nil)
	if resp.status != http.StatusOK {
		t.Fatalf("upload_attachment HTTP = %d body=%s", resp.status, resp.body)
	}
	var doc map[string]any
	if err := json.Unmarshal(resp.body, &doc); err != nil {
		t.Fatalf("decode upload_attachment response: %v (%s)", err, resp.body)
	}
	if rpcErr, ok := doc["error"]; ok {
		t.Fatalf("upload_attachment JSON-RPC error: %v", rpcErr)
	}
	result, _ := doc["result"].(map[string]any)
	if result == nil {
		t.Fatalf("upload_attachment missing result: %s", resp.body)
	}
	isError, _ := result["isError"].(bool)
	text := ""
	if content, ok := result["content"].([]any); ok && len(content) > 0 {
		first, _ := content[0].(map[string]any)
		text, _ = first["text"].(string)
	}
	structured, _ := result["structuredContent"].(map[string]any)
	return isError, structured, text
}

func (e *uploadAttachmentTestEnv) callArgs(t *testing.T, pat string, args map[string]any) (bool, map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal upload_attachment args: %v", err)
	}
	return e.callRaw(t, pat, string(raw))
}

func uploadTestRegularFiles(t *testing.T, root string) int {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			count++
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return count
}

func uploadTestStagingFiles(t *testing.T, root string) int {
	t.Helper()
	dir := filepath.Join(root, attach.UploadStagingDir)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return 0
	} else if err != nil {
		t.Fatalf("stat staging dir: %v", err)
	}
	return uploadTestRegularFiles(t, dir)
}

func uploadTestAttachmentRows(t *testing.T, env *uploadAttachmentTestEnv) int {
	t.Helper()
	var count int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files`).Scan(&count); err != nil {
		t.Fatalf("count attachment_files: %v", err)
	}
	return count
}

func uploadTestAssertNoSideEffects(t *testing.T, env *uploadAttachmentTestEnv, wantRows int, wantFiles int) {
	t.Helper()
	if got := uploadTestAttachmentRows(t, env); got != wantRows {
		t.Fatalf("attachment rows = %d, want %d", got, wantRows)
	}
	if got := uploadTestRegularFiles(t, env.root); got != wantFiles {
		t.Fatalf("attachment files = %d, want %d", got, wantFiles)
	}
	if got := uploadTestStagingFiles(t, env.root); got != 0 {
		t.Fatalf("staging files = %d, want 0", got)
	}
}

func TestUploadAttachmentStreamingSuccessAndDedup(t *testing.T) {
	env := newUploadAttachmentTestEnv(t, 8<<20)
	data := make([]byte, (1<<20)+137)
	for i := range data {
		data[i] = byte(i*31 + i/7)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	sum := sha256.Sum256(data)
	wantSHA := hex.EncodeToString(sum[:])
	args := map[string]any{
		"file_name":      "receipt 中文.bin",
		"content_base64": encoded,
		"ledger_id":      "ext-l1",
		"mime_type":      "application/octet-stream",
	}
	isErr, structured, text := env.callArgs(t, testPATWrite, args)
	if isErr {
		t.Fatalf("upload_attachment failed: %s", text)
	}
	if structured == nil || structured["file_id"] == "" || structured["size"] != float64(len(data)) ||
		structured["sha256"] != wantSHA || structured["ledger_id"] != "ext-l1" ||
		structured["file_name"] != "receipt 中文.bin" || structured["mime_type"] != "application/octet-stream" {
		t.Fatalf("upload_attachment structuredContent = %v text=%s", structured, text)
	}
	fileID, _ := structured["file_id"].(string)
	var storagePath string
	var sizeBytes int64
	var storedSHA string
	var fileName, mimeType sql.NullString
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT storage_path, size_bytes, sha256, file_name, mime_type
		FROM attachment_files WHERE id = ?`, fileID).Scan(&storagePath, &sizeBytes, &storedSHA, &fileName, &mimeType); err != nil {
		t.Fatalf("query attachment row: %v", err)
	}
	if sizeBytes != int64(len(data)) || storedSHA != wantSHA || fileName.String != "receipt 中文.bin" || mimeType.String != "application/octet-stream" {
		t.Fatalf("attachment row = size %d sha %s name %+v mime %+v", sizeBytes, storedSHA, fileName, mimeType)
	}
	stored, err := os.ReadFile(storagePath)
	if err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("stored attachment mismatch: len=%d err=%v", len(stored), err)
	}
	uploadTestAssertNoSideEffects(t, env, 1, 1)

	dupArgs := map[string]any{
		"file_name":      "copy.bin",
		"content_base64": encoded,
		"ledger_id":      "ext-l1",
	}
	isErr, dup, text := env.callArgs(t, testPATWrite, dupArgs)
	if isErr {
		t.Fatalf("duplicate upload_attachment failed: %s", text)
	}
	if dup["file_id"] != fileID || dup["size"] != float64(len(data)) || dup["sha256"] != wantSHA {
		t.Fatalf("duplicate upload structuredContent = %v", dup)
	}
	uploadTestAssertNoSideEffects(t, env, 1, 1)

	rows, err := env.st.DB().QueryContext(context.Background(), `SELECT status, args_summary FROM mcp_call_logs WHERE tool_name = 'upload_attachment' ORDER BY id`)
	if err != nil {
		t.Fatalf("query call logs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	logCount := 0
	for rows.Next() {
		var status string
		var summary sql.NullString
		if err := rows.Scan(&status, &summary); err != nil {
			t.Fatal(err)
		}
		logCount++
		if status != "ok" {
			t.Fatalf("call log status = %q, want ok", status)
		}
		if summary.Valid {
			if strings.Contains(summary.String, encoded[:64]) || strings.Contains(summary.String, "receipt") ||
				strings.Contains(summary.String, "content_base64") || len(summary.String) > 200 {
				t.Fatalf("call log summary leaked upload fields: %q", summary.String)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if logCount != 2 {
		t.Fatalf("upload_attachment call log rows = %d, want 2", logCount)
	}
}

func TestUploadAttachmentBase64ErrorsAndLimits(t *testing.T) {
	env := newUploadAttachmentTestEnv(t, 64)
	exact := bytes.Repeat([]byte{0xab}, 64)
	isErr, structured, text := env.callArgs(t, testPATWrite, map[string]any{
		"file_name":      "exact.bin",
		"content_base64": base64.StdEncoding.EncodeToString(exact),
		"ledger_id":      "ext-l1",
	})
	if isErr || structured["size"] != float64(64) {
		t.Fatalf("64-byte boundary upload = isError %v structured=%v text=%s", isErr, structured, text)
	}
	uploadTestAssertNoSideEffects(t, env, 1, 1)

	invalidCases := []struct {
		name    string
		args    map[string]any
		wantMsg string
	}{
		{
			name:    "bad_char",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJD!", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "space",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJD ", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "newline",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJD\n", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "tab",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJD\t", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "data_url",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "data:text/plain;base64,QUJD", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "bad_padding",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJD=", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "short_group",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "QUJ", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "all_padding",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "====", "ledger_id": "ext-l1"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "empty",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "", "ledger_id": "ext-l1"},
			wantMsg: "Attachment file is empty",
		},
		{
			name:    "too_large_second_check",
			args:    map[string]any{"file_name": "a.bin", "content_base64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 65)), "ledger_id": "ext-l1"},
			wantMsg: "Attachment upload too large",
		},
		{
			name:    "too_large_precheck_before_bad_chars",
			args:    map[string]any{"file_name": "a.bin", "content_base64": strings.Repeat("!", 100), "ledger_id": "ext-l1"},
			wantMsg: "Attachment upload too large",
		},
		{
			name:    "invalid_before_ledger",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "!!!", "ledger_id": "NOPE"},
			wantMsg: uploadAttachmentBase64Error,
		},
		{
			name:    "empty_before_ledger",
			args:    map[string]any{"file_name": "a.bin", "content_base64": "", "ledger_id": "NOPE"},
			wantMsg: "Attachment file is empty",
		},
		{
			name:    "oversize_before_ledger",
			args:    map[string]any{"file_name": "a.bin", "content_base64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 65)), "ledger_id": "NOPE"},
			wantMsg: "Attachment upload too large",
		},
		{
			name:    "file_name_before_base64",
			args:    map[string]any{"file_name": "   ", "content_base64": "!!!", "ledger_id": "ext-l1"},
			wantMsg: "file_name must not be empty",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			isErr, _, text := env.callArgs(t, testPATWrite, tc.args)
			if !isErr || text != "Error executing tool upload_attachment: "+tc.wantMsg {
				t.Fatalf("error = isError %v text=%q, want %q", isErr, text, tc.wantMsg)
			}
			uploadTestAssertNoSideEffects(t, env, 1, 1)
		})
	}

	// 合法但带非零尾位的 Base64 与标准库非严格解码一致；未知账本仍返回状态字典。
	isErr, structured, text = env.callArgs(t, testPATWrite, map[string]any{
		"file_name":      "tail.bin",
		"content_base64": "QR==",
		"ledger_id":      "NOPE",
	})
	if isErr || structured == nil || structured["status"] != "ledger_not_found" {
		t.Fatalf("non-strict base64 plus unknown ledger = isError %v structured=%v text=%s", isErr, structured, text)
	}
	uploadTestAssertNoSideEffects(t, env, 1, 1)

	// 带 JSON 转义或非 ASCII 的 content_base64 回退原来字符串解码路径，语义不变。
	isErr, structured, text = env.callRaw(t, testPATWrite,
		`{"file_name":"escaped.bin","content_base64":"QUJDRA\u003d=","ledger_id":"ext-l1"}`)
	if isErr || structured == nil || structured["size"] != float64(4) {
		t.Fatalf("escaped base64 upload = isError %v structured=%v text=%s", isErr, structured, text)
	}
	uploadTestAssertNoSideEffects(t, env, 2, 2)
}

func TestUploadAttachmentValidationBeforeScopeAndAudit(t *testing.T) {
	env := newUploadAttachmentTestEnv(t, 1<<20)
	isErr, _, text := env.callRaw(t, testPATRead, `{"file_name":"a.bin"}`)
	if !isErr || !strings.HasPrefix(text, "Error executing tool upload_attachment: invalid arguments:") {
		t.Fatalf("read PAT invalid args = isError %v text=%q", isErr, text)
	}
	if got := uploadTestLogRows(t, env); got != 0 {
		t.Fatalf("invalid args created %d call logs, want 0", got)
	}
	isErr, _, text = env.callRaw(t, testPATRead,
		`{"file_name":"a.bin","content_base64":"QUJD","ledger_id":"ext-l1"}`)
	if !isErr || !strings.Contains(text, "PAT missing required scope: mcp:write") {
		t.Fatalf("read PAT valid args = isError %v text=%q", isErr, text)
	}
	if got := uploadTestLogRows(t, env); got != 0 {
		t.Fatalf("scope failure created %d call logs, want 0", got)
	}
	uploadTestAssertNoSideEffects(t, env, 0, 0)
}

func uploadTestLogRows(t *testing.T, env *uploadAttachmentTestEnv) int {
	t.Helper()
	var count int
	if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_call_logs`).Scan(&count); err != nil {
		t.Fatalf("count mcp_call_logs: %v", err)
	}
	return count
}

func legacyUploadAttachmentValidate(spec *ToolSpec, raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	args := map[string]any{}
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := pyjson.DecodeUseNumber(trimmed, &args); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
		if args == nil {
			args = map[string]any{}
		}
	}
	if err := spec.resolved.Validate(args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	applySchemaDefaults(spec.schemaNode, spec.schemaNode, args)
	coerceSchemaNumbers(spec.schemaNode, spec.schemaNode, args)
	return args, nil
}

func TestValidateUploadAttachmentArgumentsMatchesLegacy(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	var spec *ToolSpec
	for _, item := range specs {
		if item.Name == "upload_attachment" {
			spec = item
			break
		}
	}
	if spec == nil {
		t.Fatal("upload_attachment spec missing")
	}
	cases := []string{
		`{"file_name":"a.bin","content_base64":"QUJD"}`,
		`{"file_name":"a.bin","content_base64":"QUJD","ledger_id":null,"mime_type":null}`,
		`{"file_name":"a.bin","content_base64":"QUJD","ledger_id":"ext-l1","mime_type":"text/plain","extra":1}`,
		`{"file_name":"a.bin","content_base64":"QUJD","content_base64":"QUJDRA=="}`,
		`{"file_name":"a.bin","content_base64":"QU\u004aD"}`,
		`{}`,
		`{"file_name":"a.bin"}`,
		`{"content_base64":"QUJD"}`,
		`{"file_name":1,"content_base64":"QUJD"}`,
		`{"file_name":"a.bin","content_base64":1}`,
		`{"file_name":"a.bin","content_base64":null}`,
		`{"file_name":"a.bin","content_base64":[]}`,
		`{"file_name":"a.bin","content_base64":"QUJD","ledger_id":1}`,
		`{"file_name":"a.bin","content_base64":"QUJD","mime_type":1}`,
		`{"file_name":"a.bin","content_base64":"QUJD","extra":{"nested":[true,1.5,null]}}`,
		`[]`,
		`null`,
		``,
		`{`,
		`{"file_name":`,
		`{"file_name":"a.bin","content_base64":"QUJD"} trailing`,
	}
	for i, raw := range cases {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			got, gotErr := spec.validateArguments(json.RawMessage(raw))
			want, wantErr := legacyUploadAttachmentValidate(spec, json.RawMessage(raw))
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error mismatch: got=%v want=%v raw=%s", gotErr, wantErr, raw)
			}
			if gotErr != nil {
				if gotErr.Error() != wantErr.Error() {
					t.Fatalf("error text mismatch:\n got %q\nwant %q", gotErr, wantErr)
				}
				return
			}
			normalizedGot := mapsClone(got)
			normalizedWant := mapsClone(want)
			if _, ok := normalizedGot["content_base64"]; ok {
				normalizedGot["content_base64"] = ""
			}
			if _, ok := normalizedWant["content_base64"]; ok {
				normalizedWant["content_base64"] = ""
			}
			if !reflect.DeepEqual(normalizedGot, normalizedWant) {
				t.Fatalf("args mismatch:\n got %#v\nwant %#v", normalizedGot, normalizedWant)
			}
		})
	}
}

func mapsClone(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func TestValidateUploadAttachmentArgumentsDoesNotMaterializeContent(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	var spec *ToolSpec
	for _, item := range specs {
		if item.Name == "upload_attachment" {
			spec = item
			break
		}
	}
	if spec == nil {
		t.Fatal("upload_attachment spec missing")
	}
	encoded := strings.Repeat("QUJD", 1<<18)
	raw := []byte(`{"file_name":"a.bin","content_base64":"` + encoded + `","ledger_id":"ext-l1"}`)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	args, err := spec.validateArguments(raw)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("validateArguments: %v", err)
	}
	fastAlloc := after.TotalAlloc - before.TotalAlloc
	if args["content_base64"] != "" {
		t.Fatalf("fast path materialized content_base64 as %T", args["content_base64"])
	}

	runtime.ReadMemStats(&before)
	legacy, err := legacyUploadAttachmentValidate(spec, raw)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("legacy validateArguments: %v", err)
	}
	legacyAlloc := after.TotalAlloc - before.TotalAlloc
	if legacy["content_base64"] != encoded {
		t.Fatal("legacy validation did not materialize content_base64")
	}
	if fastAlloc > 256<<10 {
		t.Fatalf("upload_attachment validation allocated %d bytes for %d-byte base64, want <= 256 KiB", fastAlloc, len(encoded))
	}
	if int64(legacyAlloc) < int64(len(encoded)) {
		t.Fatalf("legacy upload_attachment validation allocated only %d bytes for %d-byte base64", legacyAlloc, len(encoded))
	}
	t.Logf("%d-byte base64: fast validate TotalAlloc delta=%d bytes, legacy=%d bytes", len(encoded), fastAlloc, legacyAlloc)
}

func TestValidateStandardBase64MatchesStdEncoding(t *testing.T) {
	corpus := []string{
		"", "Q", "QQ", "QQ=", "QQ==", "QR==", "QUJD", "QUJD=", "QUJD==", "AAAA====",
		"AB==", "A===", "====", "AB=C", "ABC=DEF=", "QUJD\n", "QUJD\r\n", "QUJD ", "QUJD\t",
		"AA=A", "AAA=", "AAA==", "AAAA=", "AAAA==", "////", "++++", "----", "____",
		"SGVsbG8=", "SGVsbG8", "SGVsbG8==", "AQIDBAUGBwg=", "data:text/plain;base64,QUJD",
		"\x00", "\xff", "QUJD\x00", "QUJD\nQUJD",
	}
	for _, encoded := range corpus {
		t.Run(fmt.Sprintf("%q", encoded), func(t *testing.T) {
			assertBase64MatchesReference(t, encoded)
		})
	}
}

func assertBase64MatchesReference(t *testing.T, encoded string) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(encoded)
	wantOK := err == nil && !strings.ContainsAny(encoded, " \t\r\n")
	gotLen, gotOK := validateStandardBase64([]byte(encoded))
	if gotOK != wantOK {
		t.Fatalf("ok mismatch for %q: got %v (len=%d), want %v", encoded, gotOK, gotLen, wantOK)
	}
	if !gotOK {
		return
	}
	if gotLen != int64(len(data)) {
		t.Fatalf("decoded len for %q = %d, want %d", encoded, gotLen, len(data))
	}
	var buf bytes.Buffer
	if err := decodeValidatedBase64(&buf, []byte(encoded)); err != nil {
		t.Fatalf("decodeValidatedBase64(%q): %v", encoded, err)
	}
	if !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("decoded bytes for %q = %x, want %x", encoded, buf.Bytes(), data)
	}
}

func FuzzValidateStandardBase64(f *testing.F) {
	for _, seed := range []string{
		"", "QUJD", "QUJD=", "QUJD ", "QUJD\n", "QQ==", "QR==", "====", "AB=C", "////",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, encoded string) {
		assertBase64MatchesReference(t, encoded)
	})
}

func FuzzRawJSONObjectFields(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`{"a":1,"b":[true,null,1.5e2],"c":"x\"y"}`,
		`{"a":1,"a":2}`,
		` {"a": {"b": {"c": "d"}}} `,
		`{"pay\u006coad":[]}`,
		`[]`, `null`, `{"a":`, `{"a":1} trailing`, "\xff",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		trimmed := bytes.TrimSpace(raw)
		fields, ok := rawJSONObjectFields(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			if ok {
				t.Fatalf("non-object input accepted: %q", raw)
			}
			return
		}
		var legacy map[string]json.RawMessage
		err := json.Unmarshal(trimmed, &legacy)
		if err != nil {
			if ok {
				t.Fatalf("invalid JSON accepted: %q", raw)
			}
			return
		}
		if !ok {
			t.Fatalf("valid JSON object rejected: %q", raw)
		}
		if len(fields) != len(legacy) {
			t.Fatalf("field count = %d, want %d, input=%q", len(fields), len(legacy), raw)
		}
		for key, want := range legacy {
			got, exists := fields[key]
			if !exists || !bytes.Equal(got, want) {
				t.Fatalf("field %q = %q (exists=%v), want %q, input=%q", key, got, exists, want, raw)
			}
		}
	})
}

func TestDecodeUploadAttachmentBase64StreamAllocatesBounded(t *testing.T) {
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i * 17)
	}
	encoded := []byte(base64.StdEncoding.EncodeToString(data))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	decodedLen, ok := validateStandardBase64(encoded)
	if !ok {
		t.Fatal("large valid base64 rejected")
	}
	if err := decodeValidatedBase64(io.Discard, encoded); err != nil {
		t.Fatalf("decodeValidatedBase64: %v", err)
	}
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	if decodedLen != int64(len(data)) {
		t.Fatalf("decoded length = %d, want %d", decodedLen, len(data))
	}
	if alloc > 256<<10 {
		t.Fatalf("stream validation + decode allocated %d bytes for 1MiB payload, want <= 256 KiB", alloc)
	}
	t.Logf("1MiB decoded from %d-byte base64: TotalAlloc delta=%d bytes", len(encoded), alloc)
}

func TestUploadAttachmentLargeRawContent(t *testing.T) {
	env := newUploadAttachmentTestEnv(t, 8<<20)
	data := make([]byte, 3<<20)
	for i := range data {
		data[i] = byte(i ^ (i >> 8))
	}
	args := map[string]any{
		"file_name":      "large.bin",
		"content_base64": base64.StdEncoding.EncodeToString(data),
		"ledger_id":      "ext-l1",
	}
	isErr, structured, text := env.callArgs(t, testPATWrite, args)
	if isErr {
		t.Fatalf("large upload_attachment failed: %s", text)
	}
	sum := sha256.Sum256(data)
	if structured["size"] != float64(len(data)) || structured["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("large upload structuredContent = %v", structured)
	}
	uploadTestAssertNoSideEffects(t, env, 1, 1)
}
