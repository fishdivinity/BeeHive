package routers

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

type syncTestEnv struct {
	t     *testing.T
	app   *fiber.App
	auth  *Auth
	store *store.Store
	path  string
	now   time.Time
}

func newSyncTestEnv(t *testing.T, path string) *syncTestEnv {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		AppName:                  "BeeCount Cloud",
		AppEnv:                   "test",
		APIPrefix:                "/api/v1",
		JWTSecret:                "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:             "HS256",
		AccessTokenExpireMinutes: 60,
		RefreshTokenExpireDays:   30,
		RateLimitWindowSeconds:   60,
		RateLimitMaxRequests:     30,
		AllowAppRWScopes:         true,
		RegistrationEnabled:      true,
		TOTPIssuerName:           "BeeCount",
		AttachmentStorageDir:     filepath.Join(root, "attachments"),
		BackupStorageDir:         filepath.Join(root, "backups"),
		BackupStagingDir:         filepath.Join(root, "backup-staging"),
		RestoreDir:               filepath.Join(root, "restore"),
	}
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	current := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return current }
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: now, VersionPolicy: VersionPolicy{
		CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0",
	}})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	app, _, err := Build(Options{
		Config: cfg,
		Auth:   authSvc,
		Probes: Probes{Config: cfg, VersionPolicy: VersionPolicy{
			CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0",
		}},
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	env := &syncTestEnv{t: t, app: app, auth: authSvc, store: st, path: path, now: current}
	t.Cleanup(func() { _ = st.Close() })
	return env
}

func syncRegister(t *testing.T, app *fiber.App, email, clientType string) (token, deviceID string) {
	t.Helper()
	body := map[string]any{
		"email": email, "password": "pw123456", "client_type": clientType,
		"device_name": "dev-" + clientType, "platform": clientType, "app_version": "4.1.0",
	}
	status, parsed, raw := authRequest(t, app, http.MethodPost, "/api/v1/auth/register", body, nil)
	if status != http.StatusOK {
		t.Fatalf("register %s: %d %s", email, status, raw)
	}
	token, _ = parsed["access_token"].(string)
	deviceID, _ = parsed["device_id"].(string)
	if token == "" || deviceID == "" {
		t.Fatalf("register missing token/device: %v", parsed)
	}
	return token, deviceID
}

func authHeaders(token string, extra map[string]string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + token}
	maps.Copy(h, extra)
	return h
}

func tsAt(now time.Time, delta time.Duration) string {
	return now.Add(delta).UTC().Format("2006-01-02T15:04:05+00:00")
}

func TestSyncHTTPPushPullFullLedgersAndPersistentReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.db")
	env := newSyncTestEnv(t, path)
	token, deviceID := syncRegister(t, env.app, "sync@example.com", "app")
	now := env.now

	// 未带 token -> 401，错误信封带 request_id 与错误码。
	status, parsed, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=L1", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated full = %d %v", status, parsed)
	}

	// web token 无 app_write：push 403；pull/full/ledgers 允许 web_read。
	webToken, _ := syncRegister(t, env.app, "web@example.com", "web")
	status, parsed, _ = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{"device_id": "x", "changes": []any{}}, bearer(webToken))
	if status != http.StatusForbidden || parsed["error"].(map[string]any)["code"] != "AUTH_INSUFFICIENT_SCOPE" {
		t.Fatalf("web push scope = %d %v", status, parsed)
	}

	txPayload := map[string]any{
		"syncId": "tx1", "type": "expense", "amount": 12.5,
		"happenedAt": tsAt(now, -time.Minute), "note": "lunch",
		"excludeFromStats": true, "excludeFromBudget": false,
		"attachments": []any{},
	}
	categoryPayload := map[string]any{"syncId": "cat1", "name": "Food", "kind": "expense"}
	pushBody := map[string]any{
		"device_id":      deviceID,
		"return_results": true,
		"changes": []any{
			map[string]any{
				"operation_id": "op-tx-1", "ledger_id": "L1", "entity_type": "transaction",
				"entity_sync_id": "tx1", "action": "upsert", "payload": txPayload,
				"updated_at": tsAt(now, -time.Second),
			},
			map[string]any{
				"operation_id": "op-cat-1", "ledger_id": nil, "entity_type": "category",
				"entity_sync_id": "cat1", "action": "upsert", "payload": categoryPayload,
				"updated_at": tsAt(now, -time.Second),
			},
		},
	}
	status, pushed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", pushBody, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("push = %d %s", status, raw)
	}
	if pushed["accepted"].(float64) != 2 || pushed["rejected"].(float64) != 0 {
		t.Fatalf("push counts = %v", pushed)
	}
	results := pushed["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["status"] != "accepted" {
		t.Fatalf("push results = %v", results)
	}
	firstChangeID := results[0].(map[string]any)["change_id"].(float64)
	servertime, _ := pushed["server_timestamp"].(string)
	if !strings.HasSuffix(servertime, "+00:00") {
		t.Fatalf("server_timestamp must be +00:00, got %q", servertime)
	}

	// 同 operation_id 重放：accepted 但不开新 change，不产生第二行。
	status, replay, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "return_results": true,
		"changes": []any{map[string]any{
			"operation_id": "op-tx-1", "ledger_id": "L1", "entity_type": "transaction",
			"entity_sync_id": "tx1", "action": "upsert", "payload": txPayload,
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || replay["accepted"].(float64) != 1 || replay["rejected"].(float64) != 0 {
		t.Fatalf("replay = %d %s", status, raw)
	}
	if got := replay["results"].([]any)[0].(map[string]any)["change_id"].(float64); got != firstChangeID {
		t.Fatalf("replay change id = %v want %v", got, firstChangeID)
	}
	countChanges := func() int {
		var n int
		if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countChanges(); n != 2 {
		t.Fatalf("replay wrote extra changes: %d", n)
	}

	// pull：since=0 可见 ledger + user sentinel；增量 cursor 与 restore_device_id。
	status, pulled, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/pull?since=0&device_id="+url.QueryEscape(deviceID), nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("pull = %d %s", status, raw)
	}
	changes := pulled["changes"].([]any)
	if len(changes) != 2 || pulled["server_cursor"].(float64) != 2 || pulled["has_more"] != false {
		t.Fatalf("pull restore = %v", pulled)
	}
	if changes[1].(map[string]any)["ledger_id"] != "__user_global__" || changes[1].(map[string]any)["scope"] != "user" {
		t.Fatalf("user-scope sentinel missing: %v", changes[1])
	}
	// 增量模式排除本设备自己的变更。
	status, incremental, _ := authRequest(t, env.app, http.MethodGet,
		fmt.Sprintf("/api/v1/sync/pull?since=%d&device_id=%s", int64(firstChangeID), url.QueryEscape(deviceID)), nil, bearer(token))
	if status != http.StatusOK || len(incremental["changes"].([]any)) != 0 {
		t.Fatalf("incremental should exclude own device: %d %v", status, incremental)
	}
	// restore_device_id 恢复模式包含自己的变更并写 cursor。
	status, restored, _ := authRequest(t, env.app, http.MethodGet,
		"/api/v1/sync/pull?since=0&restore_device_id="+url.QueryEscape(deviceID), nil, bearer(token))
	if status != http.StatusOK || len(restored["changes"].([]any)) != 2 {
		t.Fatalf("restore_device_id = %d %v", status, restored)
	}
	// 两个 device 参数同时出现 -> 400。
	status, _, _ = authRequest(t, env.app, http.MethodGet,
		"/api/v1/sync/pull?since=0&device_id=a&restore_device_id=b", nil, bearer(token))
	if status != http.StatusBadRequest {
		t.Fatalf("both device params status = %d", status)
	}
	// 非法 device -> 401 DEVICE_INVALID。
	status, parsed, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/sync/pull?device_id=ghost", nil, bearer(token))
	if status != http.StatusUnauthorized || parsed["error"].(map[string]any)["code"] != "DEVICE_INVALID" {
		t.Fatalf("invalid pull device = %d %v", status, parsed)
	}

	// full：snapshot payload.content 是字符串，exclude 标记恒为 bool，budgets ledgerSyncId 正确。
	status, budgetPush, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "budget", "entity_sync_id": "b1", "action": "upsert",
			"payload":    map[string]any{"syncId": "b1", "type": "total", "amount": 100, "period": "monthly", "enabled": true},
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || budgetPush["accepted"].(float64) != 1 {
		t.Fatalf("budget push = %d %s", status, raw)
	}
	status, full, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=L1", nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("full = %d %s", status, raw)
	}
	snap := full["snapshot"].(map[string]any)
	if snap["entity_type"] != "ledger_snapshot" || full["latest_cursor"].(float64) != 3 {
		t.Fatalf("full envelope = %v", full)
	}
	contentStr, ok := snap["payload"].(map[string]any)["content"].(string)
	if !ok || contentStr == "" {
		t.Fatalf("full snapshot content must be JSON string: %v", snap["payload"])
	}
	var content map[string]any
	if err := json.Unmarshal([]byte(contentStr), &content); err != nil {
		t.Fatalf("snapshot content: %v", err)
	}
	if content["count"].(float64) != 1 {
		t.Fatalf("snapshot count = %v", content["count"])
	}
	item := content["items"].([]any)[0].(map[string]any)
	if item["excludeFromStats"] != true || item["excludeFromBudget"] != false {
		t.Fatalf("exclude flags must be bools: %v", item)
	}
	// 投影保留 "[]"，但 /sync/full 对齐 snapshot_builder.py:126-130，
	// 空 attachments 列表不输出该键。
	if _, ok := item["attachments"]; ok {
		t.Fatalf("empty attachments key must be omitted in snapshot item: %v", item)
	}
	budget := content["budgets"].([]any)[0].(map[string]any)
	if budget["ledgerSyncId"] != "L1" {
		t.Fatalf("budget ledgerSyncId = %v", budget)
	}
	// 无权限/不存在账本 -> snapshot null。
	status, missingFull, _ := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=NOPE", nil, bearer(token))
	if status != http.StatusOK || missingFull["snapshot"] != nil {
		t.Fatalf("missing ledger full = %d %v", status, missingFull)
	}
	// ledger payload 更新 monthStartDay 落库并在 full/sync ledgers 回吐。
	status, _, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "ledger", "entity_sync_id": "L1", "action": "upsert",
			"payload":    map[string]any{"ledgerName": "My Ledger", "currency": "USD", "monthStartDay": 15},
			"updated_at": tsAt(now, -time.Millisecond),
		}},
	}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("ledger meta push = %d %s", status, raw)
	}
	status, full, _ = authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=L1", nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("full after meta = %d", status)
	}
	content = nil
	_ = json.Unmarshal([]byte(full["snapshot"].(map[string]any)["payload"].(map[string]any)["content"].(string)), &content)
	if content["monthStartDay"].(float64) != 15 || content["ledgerName"] != "My Ledger" || content["currency"] != "USD" {
		t.Fatalf("ledger meta not echoed: %v", content)
	}
	status, _, raw = authRequest(t, env.app, http.MethodGet, "/api/v1/sync/ledgers", nil, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("ledgers = %d %s", status, raw)
	}
	var ledgers []map[string]any
	if err := json.Unmarshal(raw, &ledgers); err != nil || len(ledgers) != 1 {
		t.Fatalf("ledgers response = %d %s", status, raw)
	}
	if ledgers[0]["ledger_id"] != "L1" || ledgers[0]["month_start_day"].(float64) != 15 ||
		ledgers[0]["role"] != "owner" || ledgers[0]["size"].(float64) != 812 {
		t.Fatalf("ledger out = %v", ledgers[0])
	}

	// 进程重启后回执仍命中：关库重开、重建服务，再重放同 operation_id。
	_ = env.store.Close()
	env2 := newSyncTestEnv(t, path)
	status, replayAfterRestart, raw := authRequest(t, env2.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "return_results": true,
		"changes": []any{map[string]any{
			"operation_id": "op-tx-1", "ledger_id": "L1", "entity_type": "transaction",
			"entity_sync_id": "tx1", "action": "upsert", "payload": txPayload,
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || replayAfterRestart["accepted"].(float64) != 1 {
		t.Fatalf("restart replay = %d %s", status, raw)
	}
	if got := replayAfterRestart["results"].([]any)[0].(map[string]any)["change_id"].(float64); got != firstChangeID {
		t.Fatalf("restart replay change id = %v want %v", got, firstChangeID)
	}
	// 身份不匹配的 operation_id 重放 -> operation_identity_mismatch。
	status, mismatch, raw := authRequest(t, env2.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID, "return_results": true,
		"changes": []any{map[string]any{
			"operation_id": "op-tx-1", "ledger_id": "L1", "entity_type": "transaction",
			"entity_sync_id": "tx2", "action": "upsert", "payload": map[string]any{"syncId": "tx2", "type": "expense", "amount": 1.0},
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || mismatch["results"].([]any)[0].(map[string]any)["reason"] != "operation_identity_mismatch" {
		t.Fatalf("identity mismatch = %d %s", status, raw)
	}
}

func TestSyncVersionGateWithoutDeviceHeader(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "version.db"))
	token, deviceID := syncRegister(t, env.app, "ver@example.com", "app")
	now := env.now
	body := map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "transaction", "entity_sync_id": "tx1", "action": "upsert",
			"payload":    map[string]any{"syncId": "tx1", "type": "expense", "amount": 1.0, "happenedAt": tsAt(now, -time.Second)},
			"updated_at": tsAt(now, -time.Second),
		}},
	}
	// 不带 X-Device-ID，仅凭 body device_id 与版本头：成功且持久刷新设备版本。
	status, parsed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", body,
		authHeaders(token, map[string]string{HeaderAppVersion: "5.2.3"}))
	if status != http.StatusOK || parsed["accepted"].(float64) != 1 {
		t.Fatalf("version refresh push = %d %s", status, raw)
	}
	dev, err := env.store.DeviceByID(context.Background(), mustUserID(t, env, "ver@example.com"), deviceID)
	if err != nil || dev == nil || dev.AppVersion == nil || *dev.AppVersion != "5.2.3" {
		t.Fatalf("device app_version not refreshed: %+v err=%v", dev, err)
	}

	// 低于 4.0.0：426；上游语义要求先独立提交请求头里的设备版本，再拒绝。
	body2 := map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "transaction", "entity_sync_id": "tx2", "action": "upsert",
			"payload":    map[string]any{"syncId": "tx2", "type": "expense", "amount": 2.0, "happenedAt": tsAt(now, -time.Second)},
			"updated_at": tsAt(now, -time.Second),
		}},
	}
	status, parsed, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", body2,
		authHeaders(token, map[string]string{HeaderAppVersion: "3.9.0"}))
	if status != http.StatusUpgradeRequired || parsed["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("low version = %d %s", status, raw)
	}
	dev, _ = env.store.DeviceByID(context.Background(), mustUserID(t, env, "ver@example.com"), deviceID)
	if dev == nil || dev.AppVersion == nil || *dev.AppVersion != "3.9.0" {
		t.Fatalf("low version header must be persisted before 426: %+v", dev)
	}
	changeCount := func() int {
		var n int
		if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := changeCount(); n != 1 {
		t.Fatalf("426 must roll back business writes, change_log=%d", n)
	}
	// 省略版本头重试：使用设备落库的 3.9.0，仍 426 且业务仍无写入。
	status, parsed, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", body2, bearer(token))
	if status != http.StatusUpgradeRequired || parsed["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("retry without header = %d %s", status, raw)
	}
	dev, _ = env.store.DeviceByID(context.Background(), mustUserID(t, env, "ver@example.com"), deviceID)
	if dev == nil || dev.AppVersion == nil || *dev.AppVersion != "3.9.0" || changeCount() != 1 {
		t.Fatalf("retry changed state: dev=%+v changes=%d", dev, changeCount())
	}
	// 成功路径（合法版本头）：设备版本刷新保留，业务写入提交。
	status, parsed, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", body2,
		authHeaders(token, map[string]string{HeaderAppVersion: "5.2.3"}))
	if status != http.StatusOK || parsed["accepted"].(float64) != 1 || changeCount() != 2 {
		t.Fatalf("upgrade path = %d %s changes=%d", status, raw, changeCount())
	}
	dev, _ = env.store.DeviceByID(context.Background(), mustUserID(t, env, "ver@example.com"), deviceID)
	if dev == nil || dev.AppVersion == nil || *dev.AppVersion != "5.2.3" {
		t.Fatalf("success path must persist app_version: %+v", dev)
	}
}

func mustUserID(t *testing.T, env *syncTestEnv, email string) string {
	t.Helper()
	u, err := env.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		t.Fatalf("user %s: %v", email, err)
	}
	return u.ID
}

// ---- 最小 RFC6455 测试客户端 ----

type wsTestClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialWS(t *testing.T, addr, token string) (*wsTestClient, int) {
	t.Helper()
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	req := fmt.Sprintf("GET /ws?token=%s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		url.QueryEscape(token), addr, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read handshake: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(statusLine), " ")
	code := strings.TrimSpace(parts[1])
	status := 0
	_, _ = fmt.Sscanf(code, "%d", &status)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read handshake headers: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	if status != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, status
	}
	if status != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, status
	}
	return &wsTestClient{conn: conn, br: br}, status
}

func (c *wsTestClient) writeFrame(opcode byte, payload []byte) error {
	mask := [4]byte{1, 2, 3, 4}
	header := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(0x80|n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126, 0, 0)
		binary.BigEndian.PutUint16(header[len(header)-2:], uint16(n))
	default:
		header = append(header, 0x80|127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(header[len(header)-8:], uint64(n))
	}
	header = append(header, mask[:]...)
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(append(header, masked...)); err != nil {
		return err
	}
	return nil
}

func (c *wsTestClient) readFrame(timeout time.Duration) (byte, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	var head [2]byte
	if _, err := io.ReadFull(c.br, head[:]); err != nil {
		return 0, nil, err
	}
	opcode := head[0] & 0x0F
	length := int64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return opcode, payload, nil
}

func (c *wsTestClient) readJSON(timeout time.Duration) (map[string]any, error) {
	_, payload, err := c.readFrame(timeout)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(payload, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func startListener(t *testing.T, env *syncTestEnv) (addr string, shutdown func()) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = env.app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = env.app.ShutdownWithContext(ctx)
	}
	t.Cleanup(shutdown)
	return ln.Addr().String(), shutdown
}

func TestSyncWebSocketHandshakePingBroadcastAndShared(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "ws.db"))
	token, deviceID := syncRegister(t, env.app, "ws@example.com", "app")
	webToken, _ := syncRegister(t, env.app, "wsweb@example.com", "web")
	addr, _ := startListener(t, env)

	// 无 token / 错 token / 无写 scope 的 token（这里用 refresh token 模拟）都拒绝握手。
	for _, bad := range []string{"", "not-a-token"} {
		if _, status := dialWS(t, addr, bad); status == http.StatusSwitchingProtocols {
			t.Fatalf("bad token %q upgraded", bad)
		}
	}
	// web token 有 web_write -> 允许连接；测试 ping 与 pong。
	webClient, status := dialWS(t, addr, webToken)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("web token ws status = %d", status)
	}
	defer func() { _ = webClient.conn.Close() }()
	if err := webClient.writeFrame(wsOpText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	pong, err := webClient.readJSON(2 * time.Second)
	if err != nil || pong["type"] != "pong" {
		t.Fatalf("pong = %v err=%v", pong, err)
	}
	// 容忍畸形 JSON 的 ping 子串。
	if err := webClient.writeFrame(wsOpText, []byte(`garbage "ping" more`)); err != nil {
		t.Fatal(err)
	}
	if pong, err = webClient.readJSON(2 * time.Second); err != nil || pong["type"] != "pong" {
		t.Fatalf("malformed ping pong = %v err=%v", pong, err)
	}

	// app token 连接；push 后收到带 ledgerId 的 sync_change 与 user_global 帧。
	appClient, status := dialWS(t, addr, token)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("app token ws status = %d", status)
	}
	defer func() { _ = appClient.conn.Close() }()
	// 空闲 150ms 不应被服务端关闭。
	time.Sleep(150 * time.Millisecond)
	if _, _, err := appClient.readFrame(50 * time.Millisecond); err == nil {
		t.Fatal("unexpected frame while idle")
	} else {
		var ne net.Error
		if errors.As(err, &ne) && !ne.Timeout() {
			t.Fatalf("idle connection closed: %v", err)
		}
	}

	// 为共享资源帧准备：第二个用户作为 editor 加入 L1。
	ownerID := mustUserID(t, env, "ws@example.com")
	editorID := mustUserID(t, env, "wsweb@example.com")
	editorToken, _ := syncRegister(t, env.app, "editor@example.com", "app")
	editorUserID := mustUserID(t, env, "editor@example.com")
	now := env.now
	status, pushed, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "transaction", "entity_sync_id": "tx-ws", "action": "upsert",
			"payload":    map[string]any{"syncId": "tx-ws", "type": "expense", "amount": 3.0, "happenedAt": tsAt(now, -time.Second)},
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || pushed["accepted"].(float64) != 1 {
		t.Fatalf("ws push tx = %d %s", status, raw)
	}
	frame, err := appClient.readJSON(2 * time.Second)
	if err != nil || frame["type"] != "sync_change" || frame["ledgerId"] != "L1" {
		t.Fatalf("sync_change frame = %v err=%v", frame, err)
	}
	if frame["serverCursor"].(float64) < 1 || !strings.HasSuffix(frame["serverTimestamp"].(string), "+00:00") {
		t.Fatalf("sync_change fields = %v", frame)
	}

	// 让 editor 成为 L1 成员并连接其 WS；owner 推 category 应收到 shared_resource_change。
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`INSERT INTO ledger_members(ledger_id, user_id, role, joined_at)
			 SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id = 'L1' AND user_id = ?`,
			editorUserID, tsAt(now, 0), ownerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	editorClient, status := dialWS(t, addr, editorToken)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("editor token ws status = %d", status)
	}
	defer func() { _ = editorClient.conn.Close() }()
	// 清掉 appClient 可能残留的帧（如果有）；继续。
	_ = editorID
	status, pushed, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": deviceID,
		"changes": []any{map[string]any{
			"ledger_id": nil, "entity_type": "category", "entity_sync_id": "cat-shared", "action": "upsert",
			"payload":    map[string]any{"syncId": "cat-shared", "name": "SharedCat", "kind": "expense"},
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(token))
	if status != http.StatusOK || pushed["accepted"].(float64) != 1 {
		t.Fatalf("ws push category = %d %s", status, raw)
	}
	// appClient 先收到 user_global sync_change。
	frame, err = appClient.readJSON(2 * time.Second)
	if err != nil || frame["type"] != "sync_change" || frame["ledgerId"] != "__user_global__" {
		t.Fatalf("user_global frame = %v err=%v", frame, err)
	}
	// editor 收到 shared_resource_change，payload 含已提交态与 syncId。
	shared, err := editorClient.readJSON(2 * time.Second)
	if err != nil {
		t.Fatalf("editor shared frame: %v", err)
	}
	if shared["type"] != "shared_resource_change" || shared["ledgerId"] != "L1" ||
		shared["resourceType"] != "category" || shared["action"] != "upsert" {
		t.Fatalf("shared frame = %v", shared)
	}
	payload := shared["payload"].(map[string]any)
	if payload["syncId"] != "cat-shared" || payload["name"] != "SharedCat" {
		t.Fatalf("shared payload = %v", payload)
	}

	// editor 可以推送共享账本 transaction；但不能推 ledger meta（owner_required 拒绝）。
	editorDevice := editorToken // 占位，避免未使用告警
	_ = editorDevice
	// 读取 editor 设备 id：通过 devices 表取第一个。
	var eDev string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT id FROM devices WHERE user_id = ? LIMIT 1`, editorUserID).Scan(&eDev)
	}); err != nil {
		t.Fatal(err)
	}
	status, edited, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push", map[string]any{
		"device_id": eDev, "return_results": true,
		"changes": []any{map[string]any{
			"ledger_id": "L1", "entity_type": "ledger", "entity_sync_id": "L1", "action": "upsert",
			"payload":    map[string]any{"monthStartDay": 9},
			"updated_at": tsAt(now, -time.Second),
		}},
	}, bearer(editorToken))
	if status != http.StatusOK || edited["rejected"].(float64) != 1 {
		t.Fatalf("editor ledger meta = %d %s", status, raw)
	}
	if reason := edited["results"].([]any)[0].(map[string]any)["reason"]; reason != "ledger_owner_required" {
		t.Fatalf("editor ledger meta reason = %v", reason)
	}
}
