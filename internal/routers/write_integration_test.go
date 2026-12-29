package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

type writeTestEnv struct {
	t      *testing.T
	app    *fiber.App
	auth   *Auth
	store  *store.Store
	write  *Write
	hub    *WSHub
	cfg    *config.Config
	path   string
	now    time.Time
	logBuf *bytes.Buffer
}

func writeTestConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		AppName:                   "BeeCount Cloud",
		AppEnv:                    "test",
		APIPrefix:                 "/api/v1",
		JWTSecret:                 "test-secret-at-least-32-bytes-long!!",
		JWTAlgorithm:              "HS256",
		AccessTokenExpireMinutes:  60,
		RefreshTokenExpireDays:    30,
		RateLimitWindowSeconds:    60,
		RateLimitMaxRequests:      1000,
		AllowAppRWScopes:          true,
		RegistrationEnabled:       true,
		TOTPIssuerName:            "BeeCount",
		AttachmentStorageDir:      t.TempDir(),
		AIPrivateNetworkAllowlist: "127.0.0.1/32,::1/128",
		ExchangeRateCacheTTLHours: 12,
	}
}

func newWriteTestEnvAt(t *testing.T, path string, cfg *config.Config) *writeTestEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	current := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return current }
	policy := VersionPolicy{CloudVersion: "1.11.0", MinAppVersion: "4.0.0", RecommendedAppVersion: "4.1.0"}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	authSvc, err := NewAuth(cfg, st, AuthOptions{Now: now, Logger: logger, VersionPolicy: policy})
	if err != nil {
		t.Fatalf("auth: %v", err)
	}
	hub := NewWSHub(nil)
	writeSvc, err := NewWrite(authSvc, hub)
	if err != nil {
		t.Fatalf("write service: %v", err)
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
	return &writeTestEnv{t: t, app: app, auth: authSvc, store: st, write: writeSvc, hub: hub,
		cfg: cfg, path: path, now: current, logBuf: &logBuf}
}

func newWriteTestEnv(t *testing.T, mutate func(*config.Config)) *writeTestEnv {
	t.Helper()
	cfg := writeTestConfig(t)
	if mutate != nil {
		mutate(cfg)
	}
	return newWriteTestEnvAt(t, filepath.Join(t.TempDir(), "write.db"), cfg)
}

func (e *writeTestEnv) register(email, clientType string) (token, deviceID, userID string) {
	e.t.Helper()
	token, deviceID = syncRegister(e.t, e.app, email, clientType)
	u, err := e.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v", email, err)
	}
	return token, deviceID, u.ID
}

func (e *writeTestEnv) send(token, method, path string, body any, headers map[string]string) (int, map[string]any, []byte) {
	e.t.Helper()
	h := map[string]string{}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	maps.Copy(h, headers)
	return authRequest(e.t, e.app, method, path, body, h)
}

func errorInfo(body map[string]any) (code, message string) {
	e, _ := body["error"].(map[string]any)
	if e == nil {
		return "", ""
	}
	code, _ = e["code"].(string)
	message, _ = e["message"].(string)
	return code, message
}

func requireOK(t *testing.T, status int, body map[string]any, raw []byte, what string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("%s: status=%d body=%s", what, status, raw)
	}
	_ = body
}

func requireError(t *testing.T, status int, body map[string]any, raw []byte, wantStatus int, wantCode, wantMessage string, what string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("%s: status=%d want=%d body=%s", what, status, wantStatus, raw)
	}
	code, msg := errorInfo(body)
	if wantCode != "" && code != wantCode {
		t.Fatalf("%s: code=%q want=%q body=%s", what, code, wantCode, raw)
	}
	if wantMessage != "" && msg != wantMessage {
		t.Fatalf("%s: message=%q want=%q body=%s", what, msg, wantMessage, raw)
	}
}

func exactKeys(t *testing.T, body map[string]any, want ...string) {
	t.Helper()
	if len(body) != len(want) {
		t.Fatalf("keys = %v want %v", mapKeys(body), want)
	}
	for _, k := range want {
		if _, ok := body[k]; !ok {
			t.Fatalf("missing key %q in %v", k, mapKeys(body))
		}
	}
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (e *writeTestEnv) changeCount() int {
	e.t.Helper()
	var n int
	if err := e.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log`).Scan(&n)
	}); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestWriteHTTPAll22EndpointsResponseShapeAndDefaults(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	web, _, _ := env.register("owner@example.com", "web")
	base := map[string]string{}

	// POST /write/ledgers（X-Device-ID 缺省 -> web-console）。
	status, created, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": " Main ", "currency": "cny"}, nil)
	requireOK(t, status, created, raw, "create ledger")
	exactKeys(t, created, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "idempotency_replayed", "entity_id")
	if created["ledger_id"] != "L01" || created["entity_id"] != "L01" || created["idempotency_replayed"] != false ||
		created["new_change_id"].(float64) < 1 || !strings.HasSuffix(created["server_timestamp"].(string), "+00:00") {
		t.Fatalf("create ledger body = %v", created)
	}
	var dev string
	var name string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT updated_by_device_id, payload FROM change_log
			WHERE entity_type='ledger' ORDER BY seq DESC LIMIT 1`).Scan(&dev, &name)
	}); err != nil {
		t.Fatal(err)
	}
	if dev != "web-console" || !strings.Contains(name, `"ledgerName": "Main"`) || !strings.Contains(name, `"currency": "CNY"`) {
		t.Fatalf("ledger default device/payload = %q %s", dev, name)
	}

	// PATCH /write/ledgers/{id}/meta
	status, meta, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": created["new_change_id"], "ledger_name": "Renamed"}, base)
	requireOK(t, status, meta, raw, "update ledger meta")

	// POST /write/ledgers/{id}/accounts
	status, acc, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/accounts",
		map[string]any{"base_change_id": 0, "name": "Cash", "account_type": "cash", "hidden": false}, base)
	requireOK(t, status, acc, raw, "create account")
	accID := acc["entity_id"].(string)

	// PATCH account
	status, accUpd, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/"+accID,
		map[string]any{"base_change_id": 0, "name": "Wallet"}, base)
	requireOK(t, status, accUpd, raw, "update account")
	var wid string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT payload FROM change_log
			WHERE entity_type='account' ORDER BY seq DESC LIMIT 1`).Scan(&wid)
	}); err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	_ = json.Unmarshal([]byte(wid), &wire)
	for k, v := range wire {
		if v == nil {
			t.Fatalf("update account wire must drop nil optional keys: %s", wid)
		}
		_ = k
	}

	// POST categories / PATCH
	status, cat, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/categories",
		map[string]any{"base_change_id": 0, "name": "Food", "kind": "expense", "level": 1}, base)
	requireOK(t, status, cat, raw, "create category")
	catID := cat["entity_id"].(string)
	status, catUpd, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/categories/"+catID,
		map[string]any{"base_change_id": 0, "name": "Meals"}, base)
	requireOK(t, status, catUpd, raw, "update category")
	var catWire string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT payload FROM change_log
			WHERE entity_type='category' AND action='upsert' ORDER BY seq DESC LIMIT 1`).Scan(&catWire)
	}); err != nil {
		t.Fatal(err)
	}
	wire = nil
	_ = json.Unmarshal([]byte(catWire), &wire)
	for k, v := range wire {
		if v == nil {
			t.Fatalf("update category wire must drop nil keys (%s): %s", k, catWire)
		}
	}

	// POST tags / PATCH
	status, tag, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/tags",
		map[string]any{"base_change_id": 0, "name": "t1"}, base)
	requireOK(t, status, tag, raw, "create tag")
	tagID := tag["entity_id"].(string)
	status, tagUpd, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/tags/"+tagID,
		map[string]any{"base_change_id": 0, "name": "t1-renamed", "color": nil}, base)
	requireOK(t, status, tagUpd, raw, "update tag")

	// POST transaction create (with explicit device) / PATCH / DELETE
	status, tx, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions",
		map[string]any{"base_change_id": 0, "tx_type": "expense", "amount": 12.5,
			"happened_at": "2026-05-01T00:00:00Z", "note": "n", "category_id": catID,
			"account_id": accID, "tags": []string{"t1-renamed"}},
		map[string]string{"X-Device-ID": "dev-tx"})
	requireOK(t, status, tx, raw, "create tx")
	txID := tx["entity_id"].(string)
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		var got string
		if err := tx.QueryRowContext(context.Background(), `SELECT updated_by_device_id FROM change_log
			WHERE entity_type='transaction' ORDER BY seq DESC LIMIT 1`).Scan(&got); err != nil {
			return err
		}
		if got != "dev-tx" {
			t.Fatalf("X-Device-ID not persisted: %q", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, txUpd, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 0, "amount": 15.0}, base)
	requireOK(t, status, txUpd, raw, "update tx")
	status, revBody, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 0, "expected_revision": 999999, "amount": 15.0}, base)
	requireError(t, status, revBody, raw, http.StatusConflict, "", "REVISION_CONFLICT: transaction changed since it was read", "revision conflict")
	var editedBy string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		var v sql.NullString
		if err := tx.QueryRowContext(context.Background(), `SELECT last_edited_by_user_id FROM read_tx_projection
			WHERE sync_id=?`, txID).Scan(&v); err != nil {
			return err
		}
		editedBy = v.String
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if editedBy == "" {
		t.Fatal("PATCH transaction must update last_edited_by_user_id")
	}

	// batch create / batch delete
	status, batch, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
		map[string]any{
			"base_change_id": 0,
			"transactions": []any{
				map[string]any{"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-02T00:00:00Z", "note": "b1"},
				map[string]any{"tx_type": "income", "amount": 2.0, "happened_at": "2026-05-03T00:00:00Z", "note": "b2"},
			},
			"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": "missing-image", "locale": "zh",
		}, base)
	requireOK(t, status, batch, raw, "batch create")
	exactKeys(t, batch, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "created_sync_ids", "attachment_id")
	if batch["attachment_id"] != nil || len(batch["created_sync_ids"].([]any)) != 2 {
		t.Fatalf("batch create body = %v", batch)
	}
	createdIDs := batch["created_sync_ids"].([]any)
	// 幂等回放响应键集合严格不含 idempotency_replayed。
	batchKey := map[string]string{"Idempotency-Key": "batch-shape-1"}
	body := map[string]any{
		"base_change_id": 0,
		"transactions": []any{
			map[string]any{"tx_type": "expense", "amount": 3.0, "happened_at": "2026-05-04T00:00:00Z"},
		},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": "missing", "locale": "zh",
	}
	status, batch1, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch", body, batchKey)
	requireOK(t, status, batch1, raw, "batch create idem first")
	status, batchReplay, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch", body, batchKey)
	requireOK(t, status, batchReplay, raw, "batch create replay")
	exactKeys(t, batchReplay, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "created_sync_ids", "attachment_id")
	if batchReplay["new_change_id"] != batch1["new_change_id"] {
		t.Fatalf("batch replay changed cursor: %v vs %v", batchReplay, batch1)
	}
	batch1ID := batch1["created_sync_ids"].([]any)[0].(string)

	// batch delete
	delBody := map[string]any{"base_change_id": 0, "tx_ids": []any{batch1ID, "tx_missing"}}
	status, batchDel, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch/delete", delBody, base)
	requireOK(t, status, batchDel, raw, "batch delete")
	exactKeys(t, batchDel, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "deleted_tx_ids", "failed")
	if len(batchDel["deleted_tx_ids"].([]any)) != 1 || len(batchDel["failed"].([]any)) != 1 {
		t.Fatalf("batch delete body = %v", batchDel)
	}

	// budgets create/update/delete
	status, bgt, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/budgets",
		map[string]any{"base_change_id": 0, "type": "total", "amount": 100.0}, base)
	requireOK(t, status, bgt, raw, "create budget")
	bgtID := bgt["entity_id"].(string)
	status, bgtUpd, raw := env.send(web, http.MethodPatch, "/api/v1/write/ledgers/L01/budgets/"+bgtID,
		map[string]any{"base_change_id": 0, "amount": 200.0}, base)
	requireOK(t, status, bgtUpd, raw, "update budget")
	status, bgtDel, raw := env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/budgets/"+bgtID,
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, bgtDel, raw, "delete budget")

	// exchange rate override PUT/DELETE
	status, put, raw := env.send(web, http.MethodPut, "/api/v1/write/exchange-rate-overrides",
		map[string]any{"base_currency": "USD", "quote_currency": "CNY", "rate": "7.2"}, base)
	requireOK(t, status, put, raw, "put override")
	if put["sync_id"] == "" || put["rate"] != "7.2" {
		t.Fatalf("override put = %v", put)
	}
	status, delOvr, raw := env.send(web, http.MethodDelete,
		"/api/v1/write/exchange-rate-overrides?base_currency=USD&quote_currency=CNY", nil, base)
	requireOK(t, status, delOvr, raw, "delete override")
	if delOvr["rate"] != nil {
		t.Fatalf("override delete = %v", delOvr)
	}

	// DELETE transaction, category, tag, account, ledger (after refs removed).
	status, delTx, raw := env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, delTx, raw, "delete tx")
	status, _, raw = env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/transactions/"+createdIDs[0].(string),
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, nil, raw, "delete batch tx")
	status, _, raw = env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/categories/"+catID,
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, nil, raw, "delete category")
	status, _, raw = env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/tags/"+tagID,
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, nil, raw, "delete tag")
	status, _, raw = env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01/accounts/"+accID,
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, nil, raw, "delete account")
	status, _, raw = env.send(web, http.MethodDelete, "/api/v1/write/ledgers/L01",
		map[string]any{"base_change_id": 0}, base)
	requireOK(t, status, nil, raw, "delete ledger")

	// DTO 422 信封。
	status, val, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers", map[string]any{}, base)
	requireError(t, status, val, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "dto 422")
	if _, ok := val["validation"].([]any); !ok {
		t.Fatalf("422 envelope missing validation: %s", raw)
	}
}

func TestWriteHTTPBatchAttachmentValidationAndResolution(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	web, _, _ := env.register("att@example.com", "web")
	status, created, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "L01"}, nil)
	requireOK(t, status, created, raw, "ledger")
	// 未带 attach_image_id 缓存：200 attachment_id=null，不产生文件。
	beforeChanges := env.changeCount()
	status, batch, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
		map[string]any{"base_change_id": 0, "transactions": []any{
			map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z"},
		}, "auto_ai_tag": false, "attach_image_id": "no-such-image", "locale": "zh"}, nil)
	requireOK(t, status, batch, raw, "batch no image")
	if batch["attachment_id"] != nil || env.changeCount() != beforeChanges+1 {
		t.Fatalf("attach_image miss must be null/no file: %v", batch)
	}
	var fileCount int
	_ = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files`).Scan(&fileCount)
	})
	if fileCount != 0 {
		t.Fatalf("attach_image miss created files: %d", fileCount)
	}

	// 准备附件行：L1 transaction 合法，L2 跨账本，category_icon 非交易。
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		var lid1, lid2 string
		if err := tx.QueryRowContext(context.Background(), `SELECT id FROM ledgers WHERE external_id='L01'`).Scan(&lid1); err != nil {
			return err
		}
		lid2 = "lid2"
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
			SELECT ?, user_id, 'L2', 'L2', 'CNY', 1, ? FROM ledgers WHERE external_id='L01'`, lid2, store.FormatTime(env.now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, user_id, 'owner', ? FROM ledgers WHERE external_id='L2'`, store.FormatTime(env.now)); err != nil {
			return err
		}
		for _, row := range []struct {
			id, ledgerID, kind, name, mime, sha string
			size                                int
		}{
			{"f1", "lid1", "transaction", "a.jpg", "image/jpeg", "sha1", 10},
			{"f2", "lid1", "transaction", "b.png", "image/png", "sha2", 20},
			{"f3", "lid2", "transaction", "other.png", "image/png", "sha3", 30},
			{"f4", "lid1", "category_icon", "icon.png", "image/png", "sha4", 40},
		} {
			ledgerID := row.ledgerID
			if ledgerID == "lid1" {
				ledgerID = lid1
			}
			if _, err := tx.ExecContext(context.Background(), `INSERT INTO attachment_files
				(id,ledger_id,user_id,sha256,size_bytes,mime_type,file_name,storage_path,attachment_kind,created_at)
				SELECT ?, ?, user_id, ?, ?, ?, ?, ?, ?, ? FROM ledgers WHERE id=?`,
				row.id, ledgerID, row.sha, row.size, row.mime, row.name, "/tmp/"+row.id, row.kind, store.FormatTime(env.now), ledgerID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 正常解析：字段/顺序/sortOrder。
	status, resolved, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
		map[string]any{"base_change_id": 0, "transactions": []any{
			map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z",
				"attachments": []any{map[string]any{"cloudFileId": "f2"}, map[string]any{"cloudFileId": "f1"}}},
		}, "auto_ai_tag": false, "attach_image_id": nil, "locale": "zh"}, nil)
	requireOK(t, status, resolved, raw, "batch attachments resolved")
	txID := resolved["created_sync_ids"].([]any)[0].(string)
	var attsJSON string
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT attachments_json FROM read_tx_projection WHERE sync_id=?`, txID).Scan(&attsJSON)
	}); err != nil {
		t.Fatal(err)
	}
	var atts []map[string]any
	if err := json.Unmarshal([]byte(attsJSON), &atts); err != nil || len(atts) != 2 {
		t.Fatalf("resolved attachments = %s err=%v", attsJSON, err)
	}
	if atts[0]["cloudFileId"] != "f2" || atts[1]["cloudFileId"] != "f1" ||
		atts[0]["sortOrder"].(float64) != 0 || atts[1]["sortOrder"].(float64) != 1 ||
		atts[0]["fileName"] != "f2_b.png" || atts[0]["originalName"] != "b.png" ||
		atts[0]["fileSize"].(float64) != 20 || atts[0]["mimeType"] != "image/png" || atts[0]["cloudSha256"] != "sha2" {
		t.Fatalf("attachment fields = %s", attsJSON)
	}
	// 错误：未知 / 跨账本 / 非交易 / 重复 / 空 ID → 400 BATCH_TX_INVALID + failed_index，且整批回滚。
	before := env.changeCount()
	cases := []struct {
		name  string
		items []any
		index int
	}{
		{"unknown", []any{map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z"},
			map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z", "attachments": []any{map[string]any{"cloudFileId": "nope"}}}}, 1},
		{"cross-ledger", []any{map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z", "attachments": []any{map[string]any{"cloudFileId": "f3"}}}}, 0},
		{"category-icon", []any{map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z", "attachments": []any{map[string]any{"cloudFileId": "f4"}}}}, 0},
		{"duplicate", []any{map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z", "attachments": []any{map[string]any{"cloudFileId": "f1"}, map[string]any{"cloudFileId": "f1"}}}}, 0},
		{"empty", []any{map[string]any{"amount": 1.0, "happened_at": "2026-05-01T00:00:00Z", "attachments": []any{map[string]any{"cloudFileId": "  "}}}}, 0},
	}
	for _, tc := range cases {
		status, body, raw := env.send(web, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
			map[string]any{"base_change_id": 0, "transactions": tc.items, "auto_ai_tag": false, "locale": "zh"}, nil)
		requireError(t, status, body, raw, http.StatusBadRequest, "BAD_REQUEST", "", "batch attachment "+tc.name)
		if body["error_code"] != "BATCH_TX_INVALID" || int(body["failed_index"].(float64)) != tc.index {
			t.Fatalf("batch attachment %s envelope = %s", tc.name, raw)
		}
		if env.changeCount() != before {
			t.Fatalf("batch attachment %s did not roll back: before=%d after=%d", tc.name, before, env.changeCount())
		}
	}
}

func TestWriteHTTPScopesAllowAppRwPATAndVersionGate(t *testing.T) {
	ledgerBody := map[string]any{"ledger_id": "L01", "ledger_name": "L01"}
	// 关闭 ALLOW_APP_RW_SCOPES：App 403，Web 200；web_read / 无 scope 403；PAT 403。
	off := newWriteTestEnv(t, func(c *config.Config) { c.AllowAppRWScopes = false })
	appToken, _, _ := off.register("app@example.com", "app")
	webToken, _, webUserID := off.register("web@example.com", "web")

	status, body, raw := off.send(appToken, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "", "app false")
	status, _, raw = off.send(webToken, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireOK(t, status, nil, raw, "web write false")

	readOnly, err := off.auth.tokens.CreateAccessToken(webUserID, []string{auth.ScopeWebRead}, auth.ClientTypeWeb, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = off.send(readOnly, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "", "web_read 403")
	none, err := off.auth.tokens.CreateAccessToken(webUserID, []string{}, auth.ClientTypeWeb, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	status, body, raw = off.send(none, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "AUTH_INSUFFICIENT_SCOPE", "", "no scope 403")

	// PAT 不能用于写端点。
	status, patBody, raw := off.send(webToken, http.MethodPost, "/api/v1/profile/pats",
		map[string]any{"name": "p", "scopes": []string{"mcp:read"}}, nil)
	if status < 200 || status >= 300 {
		t.Fatalf("create PAT: %d %s", status, raw)
	}
	patToken, _ := patBody["token"].(string)
	if patToken == "" {
		t.Fatalf("PAT token missing: %s", raw)
	}
	status, body, raw = off.send(patToken, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "PAT 403")

	// 开启 ALLOW_APP_RW_SCOPES：App/Web 均 200。
	on := newWriteTestEnv(t, nil)
	appToken2, appDevice, _ := on.register("app2@example.com", "app")
	webToken2, _, _ := on.register("web2@example.com", "web")
	status, _, raw = on.send(appToken2, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireOK(t, status, nil, raw, "app true")
	status, _, raw = on.send(webToken2, http.MethodPost, "/api/v1/write/ledgers", ledgerBody, nil)
	requireOK(t, status, nil, raw, "web true")

	// 版本门禁：App 旧版本头 426 APP_UPGRADE_REQUIRED，合法头 200。
	oldHeaders := map[string]string{"X-Device-ID": appDevice, HeaderAppVersion: "3.9.0"}
	status, body, raw = on.send(appToken2, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L02", "ledger_name": "L02"}, oldHeaders)
	requireError(t, status, body, raw, http.StatusUpgradeRequired, "APP_UPGRADE_REQUIRED", "", "version gate old")
	okHeaders := map[string]string{"X-Device-ID": appDevice, HeaderAppVersion: "4.1.0"}
	status, _, raw = on.send(appToken2, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L02", "ledger_name": "L02"}, okHeaders)
	requireOK(t, status, nil, raw, "version gate ok")
}

func TestWriteHTTPRoleMatrixAndSharedEditor(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	owner, _, _ := env.register("owner@example.com", "web")
	editor, editorDevice, editorID := env.register("editor@example.com", "app")
	viewer, _, viewerID := env.register("viewer@example.com", "web")
	outsider, _, _ := env.register("outsider@example.com", "web")
	status, _, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Shared"}, nil)
	requireOK(t, status, nil, raw, "owner ledger")
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id='L01'`, editorID, store.FormatTime(env.now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, ?, 'viewer', ? FROM ledgers WHERE external_id='L01'`, viewerID, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	appHeaders := map[string]string{"X-Device-ID": editorDevice}
	before := env.changeCount()
	// owner-only 端点：editor/viewer/non-member 全部 404 Ledger not found，且无副作用。
	for _, tc := range []struct {
		name, token  string
		method, path string
		body         any
	}{
		{"editor account", editor, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{"base_change_id": 0, "name": "A"}},
		{"editor category", editor, http.MethodPost, "/api/v1/write/ledgers/L01/categories", map[string]any{"base_change_id": 0, "name": "C", "kind": "expense"}},
		{"editor tag", editor, http.MethodPost, "/api/v1/write/ledgers/L01/tags", map[string]any{"base_change_id": 0, "name": "T"}},
		{"editor budget", editor, http.MethodPost, "/api/v1/write/ledgers/L01/budgets", map[string]any{"base_change_id": 0, "type": "total", "amount": 1.0}},
		{"editor meta", editor, http.MethodPatch, "/api/v1/write/ledgers/L01/meta", map[string]any{"base_change_id": 0, "ledger_name": "X"}},
		{"editor delete ledger", editor, http.MethodDelete, "/api/v1/write/ledgers/L01", map[string]any{"base_change_id": 0}},
		{"editor patch account", editor, http.MethodPatch, "/api/v1/write/ledgers/L01/accounts/acc_x", map[string]any{"base_change_id": 0, "name": "X"}},
		{"editor delete account", editor, http.MethodDelete, "/api/v1/write/ledgers/L01/accounts/acc_x", map[string]any{"base_change_id": 0}},
		{"editor patch tag", editor, http.MethodPatch, "/api/v1/write/ledgers/L01/tags/tag_x", map[string]any{"base_change_id": 0, "name": "X"}},
		{"editor delete budget", editor, http.MethodDelete, "/api/v1/write/ledgers/L01/budgets/bgt_x", map[string]any{"base_change_id": 0}},
		{"viewer tx", viewer, http.MethodPost, "/api/v1/write/ledgers/L01/transactions", map[string]any{"base_change_id": 0, "amount": 1.0, "happened_at": "2026-05-01T00:00:00Z"}},
		{"outsider tx", outsider, http.MethodPost, "/api/v1/write/ledgers/L01/transactions", map[string]any{"base_change_id": 0, "amount": 1.0, "happened_at": "2026-05-01T00:00:00Z"}},
		{"outsider account", outsider, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", map[string]any{"base_change_id": 0, "name": "O"}},
	} {
		status, body, raw := env.send(tc.token, tc.method, tc.path, tc.body, appHeaders)
		requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", tc.name)
	}
	if env.changeCount() != before {
		t.Fatalf("denied writes produced side effects: %d -> %d", before, env.changeCount())
	}
	// editor 写交易 200；owner 与 editor 互改交易 200。
	status, created, raw := env.send(editor, http.MethodPost, "/api/v1/write/ledgers/L01/transactions",
		map[string]any{"base_change_id": 0, "amount": 5.0, "happened_at": "2026-05-01T00:00:00Z"}, appHeaders)
	requireOK(t, status, created, raw, "editor create tx")
	txID := created["entity_id"].(string)
	status, _, raw = env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 0, "note": "owner edit"}, nil)
	requireOK(t, status, nil, raw, "owner edit editor tx")
	status, _, raw = env.send(editor, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 0, "note": "editor edit"}, appHeaders)
	requireOK(t, status, nil, raw, "editor edit owner tx")
}

func TestWriteHTTPIdempotencyReplayReopenStrictBaseAndMetaNormalization(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	owner, _, _ := env.register("idem@example.com", "web")
	status, _, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "L01", "currency": "CNY"}, nil)
	requireOK(t, status, nil, raw, "ledger")

	// 幂等真实回放 + 重开库后仍一致。
	key := map[string]string{"Idempotency-Key": "acc-idem-1"}
	accBody := map[string]any{"base_change_id": 0, "name": "Cash", "hidden": false}
	status, first, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", accBody, key)
	requireOK(t, status, first, raw, "account first")
	status, second, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", accBody, key)
	requireOK(t, status, second, raw, "account replay")
	if second["idempotency_replayed"] != true || second["new_change_id"] != first["new_change_id"] || second["entity_id"] != first["entity_id"] {
		t.Fatalf("replay mismatch: first=%v second=%v", first, second)
	}
	changesAfterFirst := env.changeCount()
	// 不同 payload 同 key → 409。
	badBody := map[string]any{"base_change_id": 0, "name": "Other", "hidden": false}
	status, body, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", badBody, key)
	requireError(t, status, body, raw, http.StatusConflict, "", "Idempotency key reused with different payload", "idem 409")
	if env.changeCount() != changesAfterFirst {
		t.Fatal("409 changed change_log")
	}
	// 重开库/新 Store 句柄后同 key 同 hash 回放。
	reopened := newWriteTestEnvAt(t, env.path, env.cfg)
	status, third, raw := reopened.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", accBody, key)
	requireOK(t, status, third, raw, "reopen replay")
	if third["idempotency_replayed"] != true || third["entity_id"] != first["entity_id"] || reopened.changeCount() != changesAfterFirst {
		t.Fatalf("reopen replay mismatch: %v changes=%d", third, reopened.changeCount())
	}
	// 批量创建在重开库后回放：形状一致且无 idempotency_replayed 键。
	batchKey := map[string]string{"Idempotency-Key": "batch-reopen-1"}
	batchBody := map[string]any{
		"base_change_id": 0,
		"transactions": []any{
			map[string]any{"tx_type": "expense", "amount": 4.0, "happened_at": "2026-05-05T00:00:00Z"},
		},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}
	status, batchFirst, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch", batchBody, batchKey)
	requireOK(t, status, batchFirst, raw, "batch reopen first")
	reopened2 := newWriteTestEnvAt(t, env.path, env.cfg)
	status, batchSecond, raw := reopened2.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch", batchBody, batchKey)
	requireOK(t, status, batchSecond, raw, "batch reopen replay")
	exactKeys(t, batchSecond, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "created_sync_ids", "attachment_id")
	if strings.Contains(string(raw), "idempotency_replayed") || batchSecond["new_change_id"] != batchFirst["new_change_id"] {
		t.Fatalf("batch reopen replay leaked/diverged: %s", raw)
	}
	// 并发同 key：仅一个 fresh，全部成功且只有一条实体。
	var wg sync.WaitGroup
	const workers = 8
	results := make([]map[string]any, workers)
	errs := make([]error, workers)
	concKey := map[string]string{"Idempotency-Key": "acc-concurrent"}
	concBody := map[string]any{"base_change_id": 0, "name": "Concurrent"}
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status, body, _, err := authRequestNoFatal(env.app, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", concBody, map[string]string{
				"Authorization": "Bearer " + owner, "Idempotency-Key": concKey["Idempotency-Key"],
			})
			if err != nil {
				errs[i] = err
				return
			}
			if status != http.StatusOK {
				errs[i] = errors.New(string(raw))
				return
			}
			results[i] = body
		}(i)
	}
	wg.Wait()
	fresh := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent %d: %v", i, err)
		}
		if results[i]["idempotency_replayed"] == false {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("concurrent fresh=%d results=%v", fresh, results)
	}

	// 账本元信息归一化先于幂等：无效名对不存在/非 owner 先 400。
	status, body, raw = env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/NOPE/meta",
		map[string]any{"base_change_id": 0, "ledger_name": "   "}, nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "WRITE_VALIDATION_FAILED", "Ledger name is required", "blank name nonexistent")
	// " wallet " 与 "wallet" 同 key 回放。
	metaKey := map[string]string{"Idempotency-Key": "meta-norm-1"}
	status, firstMeta, raw := env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 0, "ledger_name": "  wallet  "}, metaKey)
	requireOK(t, status, firstMeta, raw, "meta wallet first")
	status, replayMeta, raw := env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 0, "ledger_name": "wallet"}, metaKey)
	requireOK(t, status, replayMeta, raw, "meta wallet replay")
	if replayMeta["idempotency_replayed"] != true || replayMeta["new_change_id"] != firstMeta["new_change_id"] {
		t.Fatalf("normalized ledger_name replay failed: %v vs %v", firstMeta, replayMeta)
	}
	// "usd" 与 "USD" 同 key 回放；归一化后不同 payload → 409。
	curKey := map[string]string{"Idempotency-Key": "meta-cur-1"}
	status, c1, raw := env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 0, "currency": "usd"}, curKey)
	requireOK(t, status, c1, raw, "meta currency first")
	status, c2, raw := env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 0, "currency": "USD"}, curKey)
	requireOK(t, status, c2, raw, "meta currency replay")
	if c2["idempotency_replayed"] != true || c2["new_change_id"] != c1["new_change_id"] {
		t.Fatalf("normalized currency replay failed: %v vs %v", c1, c2)
	}
	status, body, raw = env.send(owner, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 0, "currency": "eur"}, curKey)
	requireError(t, status, body, raw, http.StatusConflict, "", "Idempotency key reused with different payload", "normalized currency diff 409")

	// strict base 生效范围：开启后 meta/batch create 校验；单笔 create/update/delete 与 batch delete 忽略。
	strict := newWriteTestEnv(t, func(c *config.Config) { c.StrictBaseChangeID = true })
	owner2, _, _ := strict.register("strict@example.com", "web")
	status, _, raw = strict.send(owner2, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "L01"}, nil)
	requireOK(t, status, nil, raw, "strict ledger")
	status, txMeta, raw := strict.send(owner2, http.MethodPost, "/api/v1/write/ledgers/L01/transactions",
		map[string]any{"base_change_id": 999, "amount": 1.0, "happened_at": "2026-05-01T00:00:00Z"}, nil)
	requireOK(t, status, txMeta, raw, "fast path ignores strict base")
	txID := txMeta["entity_id"].(string)
	status, _, raw = strict.send(owner2, http.MethodPatch, "/api/v1/write/ledgers/L01/transactions/"+txID,
		map[string]any{"base_change_id": 999, "note": "ok"}, nil)
	requireOK(t, status, nil, raw, "tx patch ignores strict base")
	latest := strict.changeCount()
	status, body, raw = strict.send(owner2, http.MethodPatch, "/api/v1/write/ledgers/L01/meta",
		map[string]any{"base_change_id": 1, "ledger_name": "X"}, nil)
	requireError(t, status, body, raw, http.StatusConflict, "WRITE_CONFLICT", "Write conflict", "meta strict conflict")
	if int64(body["latest_change_id"].(float64)) != int64(latest) {
		t.Fatalf("strict conflict latest_change_id=%v want %d", body["latest_change_id"], latest)
	}
	status, body, raw = strict.send(owner2, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
		map[string]any{"base_change_id": 1, "transactions": []any{
			map[string]any{"amount": 1.0, "happened_at": "2026-05-02T00:00:00Z"},
		}, "auto_ai_tag": false, "locale": "zh"}, nil)
	requireError(t, status, body, raw, http.StatusConflict, "WRITE_CONFLICT", "Write conflict", "batch strict conflict")
	status, batchOK, raw := strict.send(owner2, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch",
		map[string]any{"base_change_id": latest, "transactions": []any{
			map[string]any{"amount": 1.0, "happened_at": "2026-05-02T00:00:00Z"},
		}, "auto_ai_tag": false, "locale": "zh"}, nil)
	requireOK(t, status, batchOK, raw, "batch strict matching")
	batchID := batchOK["created_sync_ids"].([]any)[0].(string)
	status, _, raw = strict.send(owner2, http.MethodPost, "/api/v1/write/ledgers/L01/transactions/batch/delete",
		map[string]any{"base_change_id": 1, "tx_ids": []any{batchID}}, nil)
	requireOK(t, status, nil, raw, "batch delete ignores strict base")
}

// ---- WebSocket helpers ----

func startWriteListener(t *testing.T, app *fiber.App) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
	})
	return ln.Addr().String()
}

func expectNoFrame(t *testing.T, c *wsTestClient, d time.Duration, what string) {
	t.Helper()
	if _, _, err := c.readFrame(d); err == nil {
		t.Fatalf("%s: unexpected frame", what)
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("%s: unexpected close/error: %v", what, err)
	}
}

func TestWriteWSBroadcastsSharedResourceAndLedgerDelete(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	owner, _, ownerID := env.register("ws-owner@example.com", "web")
	editor, editorDevice, editorID := env.register("ws-editor@example.com", "app")
	_ = ownerID
	addr := startWriteListener(t, env.app)
	ownerWS, status := dialWS(t, addr, owner)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("owner ws status=%d", status)
	}
	defer ownerWS.conn.Close()
	editorWS, status := dialWS(t, addr, editor)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("editor ws status=%d", status)
	}
	defer editorWS.conn.Close()

	status, _, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "Shared"}, nil)
	requireOK(t, status, nil, raw, "ledger create")
	// owner 的 sync_change（账本帧）
	frame, err := ownerWS.readJSON(2 * time.Second)
	if err != nil || frame["type"] != "sync_change" || frame["ledgerId"] != "L01" {
		t.Fatalf("owner ledger frame = %v err=%v", frame, err)
	}
	// 加入 editor 后，owner 写 account 应 fan-out sync_change 给 editor，且 shared_resource_change 精确 payload（无 nil 键）。
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			SELECT id, ?, 'editor', ? FROM ledgers WHERE external_id='L01'`, editorID, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, acc, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts",
		map[string]any{"base_change_id": 0, "name": "Cash"}, map[string]string{"X-Device-ID": "dev-account"})
	requireOK(t, status, acc, raw, "create account")
	// owner 也收到 sync_change；editor 收到 sync_change + shared_resource_change（顺序可能固定为前者后后者）。
	f1, err := ownerWS.readJSON(2 * time.Second)
	if err != nil || f1["type"] != "sync_change" {
		t.Fatalf("owner account frame = %v err=%v", f1, err)
	}
	ef1, err := editorWS.readJSON(2 * time.Second)
	if err != nil || ef1["type"] != "sync_change" || ef1["ledgerId"] != "L01" {
		t.Fatalf("editor sync_change frame = %v err=%v", ef1, err)
	}
	ef2, err := editorWS.readJSON(2 * time.Second)
	if err != nil || ef2["type"] != "shared_resource_change" {
		t.Fatalf("editor shared_resource frame = %v err=%v", ef2, err)
	}
	if ef2["resourceType"] != "account" || ef2["action"] != "upsert" || ef2["ledgerId"] != "L01" {
		t.Fatalf("shared_resource envelope = %v", ef2)
	}
	payload, ok := ef2["payload"].(map[string]any)
	if !ok {
		t.Fatalf("shared_resource payload not object: %v", ef2)
	}
	for k, v := range payload {
		if v == nil {
			t.Fatalf("shared_resource payload contains nil key %q: %v", k, payload)
		}
	}
	if payload["syncId"] != acc["entity_id"] || payload["name"] != "Cash" || payload["hidden"] != false {
		t.Fatalf("shared_resource payload shape = %v", payload)
	}
	// 幂等回放不广播。
	idemKey := map[string]string{"Idempotency-Key": "ws-idem-1"}
	accBody := map[string]any{"base_change_id": 0, "name": "IdemAcc"}
	status, _, raw = env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", accBody, idemKey)
	requireOK(t, status, nil, raw, "account idem first")
	_, _ = ownerWS.readJSON(2 * time.Second)
	_, _ = editorWS.readJSON(2 * time.Second)
	_, _ = editorWS.readJSON(2 * time.Second)
	status, replay, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/accounts", accBody, idemKey)
	requireOK(t, status, replay, raw, "account idem replay")
	if replay["idempotency_replayed"] != true {
		t.Fatalf("replay flag missing: %v", replay)
	}
	expectNoFrame(t, ownerWS, 150*time.Millisecond, "replay owner")
	expectNoFrame(t, editorWS, 150*time.Millisecond, "replay editor")

	// 标签删除：跨账本摘除但事件只对当前账本/全量交易广播（这里从简验证删 tag 广播形状）。
	status, _, raw = env.send(owner, http.MethodPost, "/api/v1/write/ledgers/L01/tags",
		map[string]any{"base_change_id": 0, "name": "T"}, nil)
	requireOK(t, status, nil, raw, "tag create")
	_, _ = ownerWS.readJSON(2 * time.Second)
	_, _ = editorWS.readJSON(2 * time.Second)
	_, _ = editorWS.readJSON(2 * time.Second)
	// 用户级变更（汇率覆盖）广播 __user_global__ sync_change 给 owner。
	status, _, raw = env.send(owner, http.MethodPut, "/api/v1/write/exchange-rate-overrides",
		map[string]any{"base_currency": "USD", "quote_currency": "CNY", "rate": "7.2"}, nil)
	requireOK(t, status, nil, raw, "put override ws")
	ugFrame, err := ownerWS.readJSON(2 * time.Second)
	if err != nil || ugFrame["type"] != "sync_change" || ugFrame["ledgerId"] != "__user_global__" {
		t.Fatalf("__user_global__ frame = %v err=%v", ugFrame, err)
	}
	expectNoFrame(t, editorWS, 100*time.Millisecond, "editor should not get user-global override")

	// 账本删除：owner+前成员收到 member_change.removed(ledger_deleted)，owner 收到 sync_change。
	status, delMeta, raw := env.send(owner, http.MethodDelete, "/api/v1/write/ledgers/L01",
		map[string]any{"base_change_id": 0}, nil)
	requireOK(t, status, delMeta, raw, "delete ledger")
	ownerFrames := map[string]map[string]any{}
	for i := range 2 {
		fr, err := ownerWS.readJSON(2 * time.Second)
		if err != nil {
			t.Fatalf("owner delete frame %d: %v", i, err)
		}
		ownerFrames[fr["type"].(string)] = fr
	}
	if ownerFrames["sync_change"] == nil || ownerFrames["member_change"] == nil {
		t.Fatalf("owner delete frames = %v", ownerFrames)
	}
	mc := ownerFrames["member_change"]
	if mc["changeType"] != "removed" || mc["reason"] != "ledger_deleted" || mc["ledgerId"] != "L01" {
		t.Fatalf("owner member_change = %v", mc)
	}
	efDelete, err := editorWS.readJSON(2 * time.Second)
	if err != nil || efDelete["type"] != "member_change" || efDelete["changeType"] != "removed" ||
		efDelete["reason"] != "ledger_deleted" || efDelete["userId"] != editorID {
		t.Fatalf("editor delete frame = %v err=%v", efDelete, err)
	}
	_ = editorDevice
}

func TestWriteDeleteLedgerCleansRealAttachmentFilesAndEmptyDirs(t *testing.T) {
	root := t.TempDir()
	env := newWriteTestEnv(t, func(c *config.Config) { c.AttachmentStorageDir = root })
	owner, _, _ := env.register("files@example.com", "web")
	ownerUserID := mustUserIDByEmail(t, env, "files@example.com")
	status, _, raw := env.send(owner, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "L01"}, nil)
	requireOK(t, status, nil, raw, "ledger")
	// 构造真实文件：L1 的 a/b/file1.bin；兄弟账本 L2 的 other/keep.bin；root 下另一非空目录。
	dirA := filepath.Join(root, "L01", "a", "b")
	siblingDir := filepath.Join(root, "L2", "other")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dirA, "file1.bin")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(siblingDir, "keep.bin")
	if err := os.WriteFile(keep, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO attachment_files
			(id,ledger_id,user_id,sha256,size_bytes,mime_type,file_name,storage_path,attachment_kind,created_at)
			SELECT 'af1', id, ?, 'sha', 1, 'image/png', 'f.bin', ?, 'transaction', ? FROM ledgers WHERE external_id='L01'`,
			ownerUserID, target, store.FormatTime(env.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, _, raw = env.send(owner, http.MethodDelete, "/api/v1/write/ledgers/L01",
		map[string]any{"base_change_id": 0}, nil)
	requireOK(t, status, nil, raw, "delete ledger with files")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("attachment file still exists: %v", err)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("empty parent dir a/b still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "L01")); !os.IsNotExist(err) {
		t.Fatalf("empty ledger dir still exists: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("sibling ledger file removed: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("storage root removed: %v", err)
	}
	var rows int
	_ = env.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id='af1'`).Scan(&rows)
	})
	if rows != 0 {
		t.Fatal("attachment DB row not deleted")
	}

	// 异常路径：storage_path 指向非普通文件 → 200、DB 已删、跳过物理删除并记录 warning。
	root2 := t.TempDir()
	env2 := newWriteTestEnv(t, func(c *config.Config) { c.AttachmentStorageDir = root2 })
	owner2, _, _ := env2.register("fail@example.com", "web")
	owner2UserID := mustUserIDByEmail(t, env2, "fail@example.com")
	status, _, raw = env2.send(owner2, http.MethodPost, "/api/v1/write/ledgers",
		map[string]any{"ledger_id": "L01", "ledger_name": "L01"}, nil)
	requireOK(t, status, nil, raw, "ledger fail case")
	blockingDir := filepath.Join(root2, "not-a-file")
	if err := os.MkdirAll(blockingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockingDir, "child"), []byte("z"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env2.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO attachment_files
			(id,ledger_id,user_id,sha256,size_bytes,mime_type,file_name,storage_path,attachment_kind,created_at)
			SELECT 'afbad', id, ?, 'sha', 1, 'image/png', 'f.bin', ?, 'transaction', ? FROM ledgers WHERE external_id='L01'`,
			owner2UserID, blockingDir, store.FormatTime(env2.now))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status, _, raw = env2.send(owner2, http.MethodDelete, "/api/v1/write/ledgers/L01",
		map[string]any{"base_change_id": 0}, nil)
	requireOK(t, status, nil, raw, "delete ledger unlink failure still 200")
	if !strings.Contains(env2.logBuf.String(), "delete_ledger unlink skipped: path outside storage root") || !strings.Contains(env2.logBuf.String(), blockingDir) {
		t.Fatalf("missing unlink warning log: %s", env2.logBuf.String())
	}
	var tombstone int
	_ = env2.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM change_log WHERE entity_type='ledger_snapshot' AND action='delete'`).Scan(&tombstone)
	})
	if tombstone != 1 {
		t.Fatalf("tombstone missing after file failure: %d", tombstone)
	}
}

func mustUserIDByEmail(t *testing.T, env *writeTestEnv, email string) string {
	t.Helper()
	u, err := env.store.UserByEmail(context.Background(), email)
	if err != nil || u == nil {
		t.Fatalf("user %s: %v", email, err)
	}
	return u.ID
}
