package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/store"
)

func startSyncPushLimitListener(t *testing.T, app *fiber.App) string {
	t.Helper()
	var listenConfig net.ListenConfig
	ln, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		if err := <-served; err != nil {
			t.Logf("sync push listener exit: %v", err)
		}
	})
	return ln.Addr().String()
}

func syncPushLimitScalar(t *testing.T, env *syncTestEnv, query string, args ...any) int {
	t.Helper()
	var n int
	ctx := context.Background()
	if err := env.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func rawSyncPushLimitHeadRequest(t *testing.T, addr, path, token string, contentLength int64) (int, []byte) {
	t.Helper()
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	authLine := ""
	if token != "" {
		authLine = "Authorization: Bearer " + token + "\r\n"
	}
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\n%sContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		path, addr, authLine, contentLength)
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

// TestSyncPushAcceptsLargeRichBatchAboveDefaultLimit 发送超过默认 1MiB 路由
// 上限的 500 条 App 风格批次。每条交易带长 note、tags/tagIds 与两个附件元数据，
// 覆盖专用 push 预算、JSON 解码与投影写入。
func TestSyncPushAcceptsLargeRichBatchAboveDefaultLimit(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "sync-rich.db"))
	token, deviceID := syncRegister(t, env.app, "sync-rich-batch@example.com", "app")
	now := env.now
	ctx := context.Background()

	seedStatus, seedParsed, seedRaw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"operation_id":   "op-seed-ledger",
			"ledger_id":      "L1",
			"entity_type":    "ledger",
			"entity_sync_id": "L1",
			"action":         "upsert",
			"payload":        map[string]any{"syncId": "L1", "ledgerName": "Rich Ledger", "currency": "CNY", "monthStartDay": 1},
			"updated_at":     tsAt(now, -time.Minute),
		}},
	}, bearer(token))
	if seedStatus != http.StatusOK || seedParsed["accepted"] != float64(1) {
		t.Fatalf("seed ledger push = %d %s", seedStatus, seedRaw)
	}

	var ledgerID, userID string
	if err := env.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT id, user_id FROM ledgers WHERE external_id = ?`, "L1").Scan(&ledgerID, &userID)
	}); err != nil {
		t.Fatalf("read seeded ledger: %v", err)
	}

	const (
		batchSize        = 500
		attachmentsPerTx = 2
	)
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		for i := range batchSize {
			for j := range attachmentsPerTx {
				id := fmt.Sprintf("att-%03d-%d", i, j)
				if _, err := tx.ExecContext(ctx, `INSERT INTO attachment_files(
					id, ledger_id, user_id, sha256, size_bytes, mime_type, file_name, storage_path, attachment_kind, created_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'transaction', ?)`,
					id, ledgerID, userID, fmt.Sprintf("%064x", i*attachmentsPerTx+j+1),
					120000+j, "image/jpeg", fmt.Sprintf("IMG_%03d_%d.jpg", i, j),
					"attachments/"+id+".jpg", store.FormatTime(now)); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed attachment rows: %v", err)
	}

	noteBody := strings.Repeat("超市采购明细：牛奶、面包、水果和日用品；", 24)
	changes := make([]any, 0, batchSize)
	for i := range batchSize {
		txID := fmt.Sprintf("tx-rich-%03d", i)
		attachments := make([]any, 0, attachmentsPerTx)
		for j := range attachmentsPerTx {
			id := fmt.Sprintf("att-%03d-%d", i, j)
			attachments = append(attachments, map[string]any{
				"fileName":     id + ".jpg",
				"originalName": fmt.Sprintf("IMG_%03d_%d.jpg", i, j),
				"fileSize":     120000 + j,
				"width":        1920,
				"height":       1080,
				"sortOrder":    j,
				"cloudFileId":  id,
				"cloudSha256":  fmt.Sprintf("%064x", i*attachmentsPerTx+j+1),
			})
		}
		tagNames := make([]string, 0, 8)
		tagIDs := make([]string, 0, 8)
		for j := range 8 {
			tagNames = append(tagNames, fmt.Sprintf("标签-%d", j))
			tagIDs = append(tagIDs, fmt.Sprintf("tag%03d-%d-4c1a-9e3b-2f6d8a0b1c2d", i, j))
		}
		payload := map[string]any{
			"syncId":            txID,
			"type":              "expense",
			"amount":            100.0 + float64(i),
			"happenedAt":        tsAt(now, -time.Duration(i+1)*time.Second),
			"note":              fmt.Sprintf("离线消费备注 #%03d：%s", i, noteBody),
			"excludeFromStats":  false,
			"excludeFromBudget": i%7 == 0,
			"currencyCode":      "CNY",
			"nativeAmount":      100.0 + float64(i),
			"ledgerSyncId":      "L1",
			"categoryName":      "餐饮美食",
			"categoryKind":      "expense",
			"categoryId":        "cat-food",
			"accountName":       "日常账户",
			"accountId":         "acc-cash",
			"fromAccountName":   "",
			"fromAccountId":     "",
			"toAccountName":     "",
			"toAccountId":       "",
			"tags":              strings.Join(tagNames, ","),
			"tagIds":            tagIDs,
			"attachments":       attachments,
		}
		changes = append(changes, map[string]any{
			"operation_id":   fmt.Sprintf("op-rich-%03d", i),
			"ledger_id":      "L1",
			"entity_type":    "transaction",
			"entity_sync_id": txID,
			"action":         "upsert",
			"payload":        payload,
			"updated_at":     tsAt(now, -time.Second),
		})
	}
	rawBody, err := json.Marshal(map[string]any{
		"device_id":      deviceID,
		"return_results": true,
		"changes":        changes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rawBody) <= httpx.DefaultBodyLimit || len(rawBody) > httpx.SyncPushBodyLimit {
		t.Fatalf("rich batch body = %d bytes, want (%d, %d]", len(rawBody), httpx.DefaultBodyLimit, httpx.SyncPushBodyLimit)
	}
	t.Logf("rich sync push body = %d bytes across %d changes (%d bytes/change)",
		len(rawBody), batchSize, len(rawBody)/batchSize)

	addr := startSyncPushLimitListener(t, env.app)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+addr+"/api/v1/sync/push", bytes.NewReader(rawBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	// 500 条富载荷变更本身较重；race 构建与较慢的 CI 运行器需要高于生产客户端
	// 常规超时的等待时间。
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		t.Fatalf("POST rich sync push: %v", err)
	}
	rawResp, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read push response: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rich sync push = %d %.400s, want 200 (body %d bytes)", resp.StatusCode, rawResp, len(rawBody))
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		t.Fatalf("decode push response: %v raw=%.200s", err, rawResp)
	}
	if parsed["accepted"] != float64(batchSize) || parsed["rejected"] != float64(0) {
		t.Fatalf("rich push counts = accepted %v rejected %v, want %d/0", parsed["accepted"], parsed["rejected"], batchSize)
	}
	results, _ := parsed["results"].([]any)
	if len(results) != batchSize {
		t.Fatalf("rich push results = %d, want %d", len(results), batchSize)
	}
	for i, item := range results {
		result, _ := item.(map[string]any)
		if result["status"] != "accepted" {
			t.Fatalf("rich push result %d = %v, want accepted", i, result)
		}
	}
	if n := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ? AND sync_id LIKE 'tx-rich-%'`, ledgerID); n != batchSize {
		t.Fatalf("projected rich transactions = %d, want %d", n, batchSize)
	}
	if n := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log WHERE ledger_id = ? AND entity_type = 'transaction'`, ledgerID); n != batchSize {
		t.Fatalf("rich transaction changes = %d, want %d", n, batchSize)
	}
	var note, tags, attachments string
	if err := env.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(note,''), COALESCE(tags_csv,''), COALESCE(attachments_json,'')
			FROM read_tx_projection WHERE ledger_id = ? AND sync_id = ?`, ledgerID, "tx-rich-000").Scan(&note, &tags, &attachments)
	}); err != nil {
		t.Fatalf("read projected rich transaction: %v", err)
	}
	if !strings.Contains(note, "超市采购明细") {
		t.Fatalf("projected note missing rich text: %q", note[:min(len(note), 80)])
	}
	if !strings.Contains(tags, "标签-0") {
		t.Fatalf("projected tags missing tag names: %q", tags)
	}
	if !strings.Contains(attachments, "att-000-0") || !strings.Contains(attachments, "att-000-1") {
		t.Fatalf("projected attachments missing resolved file ids: %q", attachments)
	}
}

func TestSyncPushRejectsBodyOverLegacyLimitWithoutWrites(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "sync-oversize.db"))
	token, _ := syncRegister(t, env.app, "sync-oversize@example.com", "app")
	addr := startSyncPushLimitListener(t, env.app)

	beforeChanges := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log`)
	beforeLedgers := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM ledgers`)
	beforeTx := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM read_tx_projection`)

	status, raw := rawSyncPushLimitHeadRequest(t, addr, "/api/v1/sync/push", token, int64(httpx.LegacyApp40PushBodyLimit)+1)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit sync push = %d %.300s, want 413", status, raw)
	}
	if after := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log`); after != beforeChanges {
		t.Fatalf("over-limit push wrote change_log rows: %d -> %d", beforeChanges, after)
	}
	if after := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM ledgers`); after != beforeLedgers {
		t.Fatalf("over-limit push wrote ledgers: %d -> %d", beforeLedgers, after)
	}
	if after := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM read_tx_projection`); after != beforeTx {
		t.Fatalf("over-limit push wrote transactions: %d -> %d", beforeTx, after)
	}
}

// TestSyncPushLargeBodyStillRequiresAuth 验证大请求预算不会绕过鉴权：超过默认
// 上限的未认证请求仍返回 401，且不写入账本或变更。
func TestSyncPushLargeBodyStillRequiresAuth(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "sync-push-auth.db"))
	addr := startSyncPushLimitListener(t, env.app)
	rawBody, err := json.Marshal(map[string]any{
		"device_id": "unauthenticated-device",
		"changes":   []any{},
		"padding":   strings.Repeat("x", 2<<20),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rawBody) <= httpx.DefaultBodyLimit || len(rawBody) > httpx.SyncPushBodyLimit {
		t.Fatalf("unauthenticated probe body = %d bytes, want (%d, %d]", len(rawBody), httpx.DefaultBodyLimit, httpx.SyncPushBodyLimit)
	}
	beforeChanges := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log`)
	beforeLedgers := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM ledgers`)
	// 只发头、不发送声明的大 body，避免服务端提前 401 关闭连接时客户端写阶段
	// 收到 RST，导致传输错误掩盖真实的 401。
	status, rawResp := rawSyncPushLimitHeadRequest(t, addr, "/api/v1/sync/push", "", int64(len(rawBody)))
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated large push = %d %.300s, want 401", status, rawResp)
	}
	if after := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log`); after != beforeChanges {
		t.Fatalf("unauthenticated push wrote change_log rows: %d -> %d", beforeChanges, after)
	}
	if after := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM ledgers`); after != beforeLedgers {
		t.Fatalf("unauthenticated push wrote ledgers: %d -> %d", beforeLedgers, after)
	}
}
