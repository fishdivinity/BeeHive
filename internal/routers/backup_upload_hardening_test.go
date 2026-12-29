package routers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/admin"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/httpx"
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
