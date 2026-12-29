package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

func newBackupLimitEnv(t *testing.T, maxBytes int64) (*adminTestEnv, string, string) {
	t.Helper()
	env := newAdminTestEnv(t, func(cfg *config.Config) {
		cfg.BackupMaxUploadBytes = maxBytes
	})
	adminTok, _, adminID := env.register("backup-limit-admin@example.com", "web")
	env.promoteAdmin(adminID)
	now := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-bk-limit', ?, 'EXT-LIMIT', 'Backup Limit', 'CNY', 1, ?)`, adminID, now)
	env.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-bk-limit', ?, 'owner', ?)`, adminID, now)
	return env, adminTok, "EXT-LIMIT"
}

// TestAIParseTxImageOversizeRejectedByUploadBudget verifies the AI image
// endpoint rejects a file larger than 5MiB from its multipart header/size
// before passing it to the vision pipeline, keeping the existing error code
// and detail.
func TestAIParseTxImageOversizeRejectedByUploadBudget(t *testing.T) {
	env := newAITestEnv(t, aiTestEnvOptions{emptyIndex: true})
	tok, _ := env.register("ai-oversize@example.com", "web")
	tooBig := bytes.Repeat([]byte("a"), 5*1024*1024+1)
	body, contentType := multipartPayload(t, nil, "image", "big.jpg", "image/jpeg", tooBig)
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/ai/parse-tx-image", tok, body, contentType, nil)
	if resp.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("AI image 5MiB+1 = %d %s", resp.status, resp.body)
	}
	parsed := parseJSONMap(t, resp.body)
	if parsed["error_code"] != "AI_IMAGE_TOO_LARGE" || parsed["detail"] != "image size 5242881 exceeds 5MB" {
		t.Fatalf("AI image oversize body = %v", parsed)
	}
}

// TestBackupSnapshotUploadRejectsOversizedBodyBeforeParse verifies that the
// request body budget is enforced before JSON decoding: a body larger than the
// backup upload limit (plus wrapper slack) is rejected with the upload 413 even
// when it is not valid JSON. A parse-first handler would return 422 instead.
func TestBackupSnapshotUploadRejectsOversizedBodyBeforeParse(t *testing.T) {
	const limit = 512
	env, tok, _ := newBackupLimitEnv(t, limit)
	addr := startAdminListener(t, env.app)
	status, raw := rawAdminBodyHeadRequest(t, addr, "/api/v1/admin/backups/upload-snapshot", tok,
		"application/json", limit+backupSnapshotBodySlack+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized invalid body = %d %s, want 413 before JSON parse", status, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, raw)
	}
	if body["detail"] != "Backup upload too large" {
		t.Fatalf("oversized body detail = %v, want Backup upload too large", body["detail"])
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_snapshots`); n != 0 {
		t.Fatalf("oversized body created %d snapshots", n)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_artifacts`); n != 0 {
		t.Fatalf("oversized body created %d artifacts", n)
	}
}

// rawAdminBodyHeadRequest sends only headers with a large Content-Length so the
// route-level guard rejects before the body is read or parsed.
func rawAdminBodyHeadRequest(t *testing.T, addr, path, token, contentType string, contentLength int64) (int, []byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
		path, addr, token, contentType, contentLength)
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write head: %v", err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil && len(raw) == 0 {
		t.Fatalf("read response: %v", err)
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("malformed response: %q", raw)
	}
	var status int
	_, _ = fmt.Sscanf(fields[1], "%d", &status)
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return status, []byte(body)
}

// TestBackupSnapshotUploadConcurrencyBudget verifies the single process-wide
// snapshot upload slot: while it is held, another upload is rejected with 429
// before decoding and without creating rows; once released, uploads succeed.
func TestBackupSnapshotUploadConcurrencyBudget(t *testing.T) {
	env, tok, ledger := newBackupLimitEnv(t, 1<<20)
	if cap(backupSnapshotUploadSem) != 1 {
		t.Fatalf("snapshot upload semaphore capacity = %d, want 1", cap(backupSnapshotUploadSem))
	}
	body := map[string]any{
		"ledger_id": ledger,
		"payload":   map[string]any{"content": `{"items":[]}`},
	}
	backupSnapshotUploadSem <- struct{}{}
	defer func() {
		select {
		case <-backupSnapshotUploadSem:
		default:
		}
	}()
	status, parsed, raw := env.send(tok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", body)
	if status != http.StatusTooManyRequests {
		t.Fatalf("upload while slot busy = %d %s, want 429", status, raw)
	}
	if parsed["detail"] != "Backup upload already in progress" {
		t.Fatalf("busy detail = %v", parsed["detail"])
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_snapshots`); n != 0 {
		t.Fatalf("rejected upload created %d snapshots", n)
	}
	<-backupSnapshotUploadSem

	status, parsed, raw = env.send(tok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", body)
	if status != http.StatusOK || parsed["snapshot_id"] == nil || parsed["snapshot_id"] == "" {
		t.Fatalf("upload after release = %d %s", status, raw)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_snapshots`); n != 1 {
		t.Fatalf("successful upload created %d snapshots, want 1", n)
	}
	// The slot is released after a successful upload.
	status, _, raw = env.send(tok, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", body)
	if status != http.StatusOK {
		t.Fatalf("second upload after release = %d %s", status, raw)
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_snapshots`); n != 2 {
		t.Fatalf("second upload created %d total snapshots, want 2", n)
	}
}

// TestUploadDBOversizeStillReturnsUploadTooLarge keeps the multipart backup DB
// endpoint's existing 413 envelope while it switches to bounded reading.
func TestUploadDBOversizeStillReturnsUploadTooLarge(t *testing.T) {
	const limit = 512
	env, tok, ledger := newBackupLimitEnv(t, limit)
	status, body, raw := attMultipart(t, env.app, tok, "/api/v1/admin/backups/upload-db",
		map[string]string{"ledger_id": ledger}, "file", "big.sqlite3", "application/octet-stream",
		[]byte(strings.Repeat("x", limit+1)))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload-db oversize = %d %s, want 413", status, raw)
	}
	if body["detail"] != "Backup upload too large" {
		t.Fatalf("upload-db oversize detail = %v", body["detail"])
	}
	if n := env.scalarInt(`SELECT COUNT(*) FROM backup_artifacts`); n != 0 {
		t.Fatalf("oversized upload-db created %d artifacts", n)
	}
}

func TestBackupUploadRouteLimitIndependentOfAttachmentLimit(t *testing.T) {
	policyFor := func(attachmentMax int64) *httpx.RouteLimitPolicy {
		cfg := &config.Config{
			APIPrefix:                "/api/v1",
			BackupMaxUploadBytes:     1024,
			AttachmentMaxUploadBytes: attachmentMax,
		}
		return routeLimitPolicy(cfg, transportConfigFor(cfg))
	}
	want := int(admin.BackupUploadBodyBudget(1024))
	if want != 1024+int(admin.BackupUploadBodySlackBytes) {
		t.Fatalf("budget = %d, want %d", want, 1024+int(admin.BackupUploadBodySlackBytes))
	}
	for _, path := range []string{"/api/v1/admin/backups/upload-db", "/api/v1/admin/backups/upload-snapshot"} {
		small := policyFor(1<<20).Resolve(http.MethodPost, path).BodyBytes
		large := policyFor(256<<20).Resolve(http.MethodPost, path).BodyBytes
		if small != want || large != want {
			t.Fatalf("%s body limit small=%d large=%d want=%d", path, small, large, want)
		}
	}
}

func TestUploadDBBodyBudgetIndependentOfAttachmentLimit(t *testing.T) {
	const limit = 512
	// 附件上限远大于备份预算：备份路由仍应按 512+64KiB 独立限额拒绝。
	// 这里通过原始请求头发送一个超过预算的 Content-Length，验证不会等到
	// 完整 multipart 解析后才由 handler 返回 422。
	envLarge := newAdminTestEnv(t, func(cfg *config.Config) {
		cfg.BackupMaxUploadBytes = limit
		cfg.AttachmentMaxUploadBytes = 64 << 20
	})
	adminTok, _, adminID := envLarge.register("backup-attachment-limit-admin@example.com", "web")
	envLarge.promoteAdmin(adminID)
	now := store.FormatTime(envLarge.now)
	envLarge.exec(`INSERT INTO ledgers(id, user_id, external_id, name, currency, month_start_day, created_at)
		VALUES ('l-bk-limit2', ?, 'EXT-LIMIT2', 'Backup Limit', 'CNY', 1, ?)`, adminID, now)
	envLarge.exec(`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at) VALUES ('l-bk-limit2', ?, 'owner', ?)`, adminID, now)
	addr := startAdminListener(t, envLarge.app)
	status, raw := rawAdminBodyHeadRequest(t, addr, "/api/v1/admin/backups/upload-db", adminTok,
		"multipart/form-data; boundary=b", 1<<20)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload-db oversized body = %d %s, want 413", status, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body["detail"] != "Backup upload too large" {
		t.Fatalf("upload-db oversized envelope = %s err=%v", raw, err)
	}
}

func rawChunkedOversizeRequest(t *testing.T, addr, path, token, contentType string, chunkSize int) (int, []byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// 服务端在越界时立即写 413 并关闭连接；并发读响应，避免未读请求体触发
	// RST 时把未取走的 413 响应一并丢掉。
	type response struct {
		raw []byte
		err error
	}
	respCh := make(chan response, 1)
	go func() {
		raw, err := io.ReadAll(conn)
		respCh <- response{raw: raw, err: err}
	}()
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: %s\r\nTransfer-Encoding: chunked\r\n\r\n",
		path, addr, token, contentType)
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatalf("write chunked head: %v", err)
	}
	// 发送一个超过预算的 chunk；不发送 chunk 尾帧或结束块，服务端读完越界字节即拒绝，
	// 避免连接上遗留未读字节导致关闭时产生 RST、冲掉刚发出的 413 响应。
	chunk := fmt.Sprintf("%x\r\n%s", chunkSize, strings.Repeat("x", chunkSize))
	_, _ = conn.Write([]byte(chunk))
	res := <-respCh
	raw := res.raw
	if res.err != nil && len(raw) == 0 {
		t.Fatalf("read chunked response: %v", res.err)
	}
	statusLine, rest, _ := strings.Cut(string(raw), "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		t.Fatalf("malformed chunked response: %q", raw)
	}
	var status int
	_, _ = fmt.Sscanf(fields[1], "%d", &status)
	_, body, _ := strings.Cut(rest, "\r\n\r\n")
	return status, []byte(body)
}

func TestBackupSnapshotChunkedOversizeRejectedWithoutFullRead(t *testing.T) {
	const limit = 512
	env, tok, _ := newBackupLimitEnv(t, limit)
	addr := startAdminListener(t, env.app)
	status, body := rawChunkedOversizeRequest(t, addr, "/api/v1/admin/backups/upload-snapshot", tok,
		"application/json", limit+int(backupSnapshotBodySlack)+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked snapshot oversize = %d %s, want 413", status, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed["detail"] != "Backup upload too large" {
		t.Fatalf("chunked snapshot envelope = %s err=%v", body, err)
	}
}

func TestUploadDBChunkedOversizeRejectedBeforeMultipartParse(t *testing.T) {
	const limit = 512
	env, tok, _ := newBackupLimitEnv(t, limit)
	addr := startAdminListener(t, env.app)
	status, body := rawChunkedOversizeRequest(t, addr, "/api/v1/admin/backups/upload-db", tok,
		"multipart/form-data; boundary=b", limit+int(backupSnapshotBodySlack)+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked upload-db oversize = %d %s, want 413", status, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed["detail"] != "Backup upload too large" {
		t.Fatalf("chunked upload-db envelope = %s err=%v", body, err)
	}
}

func postBackupSnapshotRaw(t *testing.T, env *adminTestEnv, token string, raw []byte) (int, map[string]any, []byte) {
	t.Helper()
	resp := appRequest(t, env.app, http.MethodPost, "/api/v1/admin/backups/upload-snapshot", token, raw, "application/json", nil)
	var parsed map[string]any
	if len(resp.body) > 0 {
		if err := json.Unmarshal(resp.body, &parsed); err != nil {
			t.Fatalf("decode upload-snapshot response: %v (%s)", err, resp.body)
		}
	}
	return resp.status, parsed, resp.body
}

func firstValidationMessage(body map[string]any) string {
	items, _ := body["validation"].([]any)
	if len(items) == 0 {
		return ""
	}
	first, _ := items[0].(map[string]any)
	message, _ := first["msg"].(string)
	return message
}

func snapshotContentFromDB(t *testing.T, env *adminTestEnv, snapshotID string) string {
	t.Helper()
	var snapshotJSON string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT snapshot_json FROM backup_snapshots WHERE id = ?`, snapshotID).Scan(&snapshotJSON); err != nil {
		t.Fatalf("read snapshot_json: %v", err)
	}
	decoded, err := pyjson.DecodeOrdered([]byte(snapshotJSON))
	if err != nil {
		t.Fatalf("decode snapshot_json: %v", err)
	}
	obj, ok := decoded.(pyjson.Object)
	if !ok {
		t.Fatalf("snapshot_json decoded as %T, want object", decoded)
	}
	contentValue, ok := obj.Get("content")
	if !ok {
		t.Fatalf("snapshot_json missing content")
	}
	content, ok := contentValue.(string)
	if !ok {
		t.Fatalf("snapshot_json content is %T, want string", contentValue)
	}
	return content
}

func TestDecodeBackupSnapshotBodyFieldsMatchesRawMessageMap(t *testing.T) {
	cases := []string{
		`{}`,
		` { "ledger_id" : "EXT-LIMIT" , "payload" : { "content" : "{\"a\":1}" } } `,
		`{"ledger_id":123,"ledger_id":"last","payload":[1,2],"payload":{"z":1},"note":null}`,
		`{"a":1,"b":"x\"y","c":{"nested":[true,false,null,1.5e2]},"d":[]}`,
		`{"\u006c\u0065dger_id":"EXT-LIMIT","payload":{"content":"{}"}}`,
		`{"payload":{"content":"a}b,c\"d"}}`,
		`{"a":[]}`,
		`{"a":{}}`,
		`{"a":"\\"}`,
		`{"a":"\u00e9\ud83d\ude00"}`,
		``,
		`   `,
		`null`,
		`[]`,
		`"x"`,
		`{`,
		`{"a":1`,
		`{"a":1,}`,
		`{"a":1} trailing`,
		`{"a":NaN}`,
		`{"a":Infinity}`,
		`{"a":+1}`,
		`{"a":01}`,
		`{a:1}`,
		"\xef\xbb\xbf{}",
		`{"a":1}{"b":2}`,
		`{"a":"\x"}`,
		`{"a":1,, "b":2}`,
		`{"a" 1}`,
		`{"a":}`,
		"{\"a\":\"\xff\"}",
		"{\"\xff\":1}",
		`{"a":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `}`,
	}
	for i, raw := range cases {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			var legacy map[string]json.RawMessage
			legacyErr := decodeJSONObjectBytes([]byte(raw), &legacy)
			fields, apiErr := decodeBackupSnapshotBodyFields([]byte(raw))
			if (legacyErr == nil) != (apiErr == nil) {
				t.Fatalf("result mismatch: RawMessage decode=%v, field split=%v, input=%q", legacyErr, apiErr, raw)
			}
			if legacyErr != nil {
				if legacyErr.Status != apiErr.Status || legacyErr.Code != apiErr.Code || legacyErr.Message != apiErr.Message ||
					fmt.Sprint(legacyErr.Validation) != fmt.Sprint(apiErr.Validation) {
					t.Fatalf("error mismatch: RawMessage decode=%+v, field split=%+v, input=%q", legacyErr, apiErr, raw)
				}
				return
			}
			if len(legacy) != len(fields) {
				t.Fatalf("field count = %d, want %d, input=%q", len(fields), len(legacy), raw)
			}
			for key, want := range legacy {
				got, ok := fields[key]
				if !ok || !bytes.Equal(got, want) {
					t.Fatalf("field %q = %q (present=%v), want %q, input=%q", key, got, ok, want, raw)
				}
			}
		})
	}
}

func FuzzDecodeBackupSnapshotBodyFieldsMatchesRawMessageMap(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`{"ledger_id":"EXT-LIMIT","payload":{"content":"{}"}}`,
		`{"a":1,"a":2,"b":{"c":[true,null,1.5e2]}}`,
		`{"a":"x\"y","b":"\\"}`,
		`{"pay\u006coad":[]}`,
		`{"a":NaN}`,
		`{"a":1} trailing`,
		`[]`,
		`null`,
		`{"a":`,
		"\xff",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var legacy map[string]json.RawMessage
		legacyErr := decodeJSONObjectBytes(raw, &legacy)
		fields, apiErr := decodeBackupSnapshotBodyFields(raw)
		if (legacyErr == nil) != (apiErr == nil) {
			t.Fatalf("result mismatch: RawMessage decode=%v, field split=%v, input=%q", legacyErr, apiErr, raw)
		}
		if legacyErr != nil {
			if legacyErr.Status != apiErr.Status || legacyErr.Code != apiErr.Code || legacyErr.Message != apiErr.Message ||
				fmt.Sprint(legacyErr.Validation) != fmt.Sprint(apiErr.Validation) {
				t.Fatalf("error mismatch: RawMessage decode=%+v, field split=%+v, input=%q", legacyErr, apiErr, raw)
			}
			return
		}
		if len(legacy) != len(fields) {
			t.Fatalf("field count = %d, want %d, input=%q", len(fields), len(legacy), raw)
		}
		for key, want := range legacy {
			got, ok := fields[key]
			if !ok || !bytes.Equal(got, want) {
				t.Fatalf("field %q = %q (present=%v), want %q, input=%q", key, got, ok, want, raw)
			}
		}
	})
}

func TestDecodeBackupSnapshotBodyFieldsDoesNotCopyLargePayload(t *testing.T) {
	const payloadBytes = 1 << 20
	var bodyBuilder strings.Builder
	bodyBuilder.Grow(payloadBytes + 128)
	bodyBuilder.WriteString(`{"ledger_id":"EXT-LIMIT","payload":{"content":"`)
	bodyBuilder.WriteString(strings.Repeat("a", payloadBytes))
	bodyBuilder.WriteString(`"},"metadata":{"source":"x"}}`)
	body := []byte(bodyBuilder.String())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fields, apiErr := decodeBackupSnapshotBodyFields(body)
	runtime.ReadMemStats(&after)
	if apiErr != nil {
		t.Fatalf("decodeBackupSnapshotBodyFields: %v", apiErr)
	}
	splitAlloc := after.TotalAlloc - before.TotalAlloc

	var legacy map[string]json.RawMessage
	runtime.ReadMemStats(&before)
	legacyErr := decodeJSONObjectBytes(body, &legacy)
	runtime.ReadMemStats(&after)
	if legacyErr != nil {
		t.Fatalf("decodeJSONObjectBytes: %v", legacyErr)
	}
	legacyAlloc := after.TotalAlloc - before.TotalAlloc
	if !bytes.Equal(fields["payload"], legacy["payload"]) {
		t.Fatal("field split payload differs from RawMessage decode")
	}
	if splitAlloc > 256<<10 {
		t.Fatalf("field split allocated %d bytes for a 1MiB payload, want <= 256 KiB", splitAlloc)
	}
	if legacyAlloc < payloadBytes {
		t.Fatalf("RawMessage decode allocated %d bytes for a 1MiB payload, want >= %d", legacyAlloc, payloadBytes)
	}
	t.Logf("1MiB payload: field split TotalAlloc delta=%d bytes, RawMessage map decode=%d bytes", splitAlloc, legacyAlloc)
}

func TestUploadSnapshotLargeRawBodies(t *testing.T) {
	env, tok, ledger := newBackupLimitEnv(t, 8<<20)
	filler := strings.Repeat(`中文<&>\n\"x`, 1<<15)
	content := `{"items":[{"syncId":"tx-1","note":"` + filler + `","nested":{"a":[1,2,3],"b":{"k":"v"}}}],"count":1}`

	t.Run("large_content", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"ledger_id": ledger,
			"payload":   map[string]any{"content": content, "extra": "x"},
			"metadata":  map[string]any{"source": "大内容<&>"},
		})
		if err != nil {
			t.Fatal(err)
		}
		status, parsed, raw := postBackupSnapshotRaw(t, env, tok, body)
		if status != http.StatusOK {
			t.Fatalf("large content upload = %d %s", status, raw)
		}
		snapshotID, _ := parsed["snapshot_id"].(string)
		if snapshotID == "" {
			t.Fatalf("large content upload missing snapshot_id: %s", raw)
		}
		if got := snapshotContentFromDB(t, env, snapshotID); got != content {
			t.Fatalf("large content mismatch: got %d bytes, want %d bytes", len(got), len(content))
		}
	})

	t.Run("large_data_wrap", func(t *testing.T) {
		data := strings.Repeat(`数据<&>\n\"x`, 1<<15)
		body, err := json.Marshal(map[string]any{
			"ledger_id": ledger,
			"payload":   map[string]any{"data": data},
		})
		if err != nil {
			t.Fatal(err)
		}
		status, parsed, raw := postBackupSnapshotRaw(t, env, tok, body)
		if status != http.StatusOK {
			t.Fatalf("large data upload = %d %s", status, raw)
		}
		snapshotID, _ := parsed["snapshot_id"].(string)
		if snapshotID == "" {
			t.Fatalf("large data upload missing snapshot_id: %s", raw)
		}
		inner, err := pyjson.DecodeOrdered([]byte(snapshotContentFromDB(t, env, snapshotID)))
		if err != nil {
			t.Fatalf("decode wrapped content: %v", err)
		}
		innerObj, ok := inner.(pyjson.Object)
		if !ok {
			t.Fatalf("wrapped content decoded as %T, want object", inner)
		}
		gotData, _ := innerObj.Get("data")
		if gotData != data {
			t.Fatalf("wrapped data mismatch: got %d bytes, want %d bytes", len(fmt.Sprint(gotData)), len(data))
		}
	})
}

func TestUploadSnapshotRawBodyDuplicateAndEscapedFields(t *testing.T) {
	env, tok, ledger := newBackupLimitEnv(t, 1<<20)
	cases := []struct {
		name        string
		raw         string
		wantContent string
	}{
		{
			name:        "duplicate_payload_last_wins",
			raw:         `{"ledger_id":"` + ledger + `","payload":{"content":"{\"a\":1}"},"payload":{"content":"{\"b\":2}"}}`,
			wantContent: `{"b":2}`,
		},
		{
			name:        "duplicate_ledger_last_wins",
			raw:         `{"ledger_id":123,"ledger_id":"` + ledger + `","payload":{"content":"{\"c\":3}"}}`,
			wantContent: `{"c":3}`,
		},
		{
			name:        "escaped_top_level_key",
			raw:         `{"ledger_id":"` + ledger + `","pay\u006coad":{"content":"{\"d\":4}"}}`,
			wantContent: `{"d":4}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, parsed, raw := postBackupSnapshotRaw(t, env, tok, []byte(tc.raw))
			if status != http.StatusOK {
				t.Fatalf("upload = %d %s", status, raw)
			}
			snapshotID, _ := parsed["snapshot_id"].(string)
			if snapshotID == "" {
				t.Fatalf("upload missing snapshot_id: %s", raw)
			}
			if got := snapshotContentFromDB(t, env, snapshotID); got != tc.wantContent {
				t.Fatalf("snapshot content = %q, want %q", got, tc.wantContent)
			}
		})
	}
	status, parsed, raw := postBackupSnapshotRaw(t, env, tok, []byte(`{"ledger_id":"`+ledger+`","ledger_id":12,"payload":{"content":"{}"}}`))
	requireError(t, status, parsed, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "duplicate ledger last invalid")
	if msg := firstValidationMessage(parsed); msg != "Input should be a valid string" {
		t.Fatalf("duplicate ledger validation msg = %q", msg)
	}
}

func TestUploadSnapshotRawBodyValidationOrder(t *testing.T) {
	env, tok, ledger := newBackupLimitEnv(t, 1<<20)
	const (
		validationCode    = "VALIDATION_ERROR"
		validationMessage = "Request validation failed"
	)
	cases := []struct {
		name              string
		raw               string
		wantStatus        int
		wantCode          string
		wantMessage       string
		wantValidationMsg string
	}{
		{
			name:              "missing_body",
			raw:               "",
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Field required",
		},
		{
			name:              "null_body",
			raw:               "null",
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid JSON object",
		},
		{
			name:              "invalid_json",
			raw:               `{"ledger_id":`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Invalid JSON body",
		},
		{
			name:              "nan_in_envelope",
			raw:               `{"ledger_id":"` + ledger + `","payload":{"content":"{}"},"metadata":{"x":NaN}}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Invalid JSON body",
		},
		{
			name:              "ledger_before_payload",
			raw:               `{"ledger_id":12,"payload":"bad","note":123}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid string",
		},
		{
			name:              "payload_required_before_note",
			raw:               `{"ledger_id":"` + ledger + `","note":123}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Field required",
		},
		{
			name:              "payload_type_before_note",
			raw:               `{"ledger_id":"` + ledger + `","payload":"bad","note":123}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid dictionary",
		},
		{
			name:              "payload_null_before_note",
			raw:               `{"ledger_id":"` + ledger + `","payload":null,"note":123}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid dictionary",
		},
		{
			name:              "note_before_metadata",
			raw:               `{"ledger_id":"` + ledger + `","payload":{"content":"{}"},"note":123,"metadata":null}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid string",
		},
		{
			name:              "metadata_null",
			raw:               `{"ledger_id":"` + ledger + `","payload":{"content":"{}"},"metadata":null}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid dictionary",
		},
		{
			name:              "note_before_content_validation",
			raw:               `{"ledger_id":"` + ledger + `","payload":{"content":"not-json"},"note":123}`,
			wantStatus:        http.StatusUnprocessableEntity,
			wantCode:          validationCode,
			wantMessage:       validationMessage,
			wantValidationMsg: "Input should be a valid string",
		},
		{
			name:        "invalid_content",
			raw:         `{"ledger_id":"` + ledger + `","payload":{"content":"not-json"}}`,
			wantStatus:  http.StatusBadRequest,
			wantMessage: "Snapshot content is not valid JSON",
		},
		{
			name:       "nan_inside_content_string",
			raw:        `{"ledger_id":"` + ledger + `","payload":{"content":"{\"x\":NaN}"}}`,
			wantStatus: http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, parsed, raw := postBackupSnapshotRaw(t, env, tok, []byte(tc.raw))
			if tc.wantStatus == http.StatusOK {
				if status != http.StatusOK || parsed["snapshot_id"] == nil {
					t.Fatalf("upload = %d %s, want 200", status, raw)
				}
				return
			}
			requireError(t, status, parsed, raw, tc.wantStatus, tc.wantCode, tc.wantMessage, tc.name)
			if tc.wantValidationMsg != "" {
				if msg := firstValidationMessage(parsed); msg != tc.wantValidationMsg {
					t.Fatalf("validation msg = %q, want %q, body=%s", msg, tc.wantValidationMsg, raw)
				}
			}
		})
	}
}
