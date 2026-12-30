package routers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/fishdivinity/beehive/internal/httpx"
)

func TestSyncPullFullVersionGateMatrix(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "gate.db"))
	token, deviceID := syncRegister(t, env.app, "gate@example.com", "app")
	userID := mustUserID(t, env, "gate@example.com")
	deviceVersion := func() string {
		t.Helper()
		dev, err := env.store.DeviceByID(context.Background(), userID, deviceID)
		if err != nil || dev == nil || dev.AppVersion == nil {
			t.Fatalf("read device: %+v err=%v", dev, err)
		}
		return *dev.AppVersion
	}
	/// 初始注册写入的版本是 4.1.0（合法）。
	if got := deviceVersion(); got != "4.1.0" {
		t.Fatalf("initial device version = %q", got)
	}
	old := map[string]string{HeaderAppVersion: "3.9.0"}
	// pull 无 device、空 device、空 restore 都按请求头门禁 426。
	for _, path := range []string{
		"/api/v1/sync/pull?since=0",
		"/api/v1/sync/pull?since=0&device_id=",
		"/api/v1/sync/pull?since=0&restore_device_id=",
	} {
		status, parsed, raw := authRequest(t, env.app, http.MethodGet, path, nil, authHeaders(token, old))
		if status != http.StatusUpgradeRequired || parsed["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
			t.Fatalf("pull old header %s = %d %s", path, status, raw)
		}
	}
	// full 无设备也按请求头门禁 426。
	status, parsed, raw := authRequest(t, env.app, http.MethodGet, "/api/v1/sync/full?ledger_id=L1", nil, authHeaders(token, old))
	if status != http.StatusUpgradeRequired || parsed["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("full old header = %d %s", status, raw)
	}
	// 缺版本头不拦；缺设备不是 426。
	for _, path := range []string{
		"/api/v1/sync/pull?since=0",
		"/api/v1/sync/pull?since=0&device_id=",
		"/api/v1/sync/full?ledger_id=L1",
		"/api/v1/sync/ledgers",
	} {
		status, _, raw := authRequest(t, env.app, http.MethodGet, path, nil, bearer(token))
		if status != http.StatusOK {
			t.Fatalf("missing header should pass %s = %d %s", path, status, raw)
		}
	}
	// 合法版本头不变/通过。
	status, _, raw = authRequest(t, env.app, http.MethodGet, "/api/v1/sync/pull?since=0&device_id="+url.QueryEscape(deviceID), nil,
		authHeaders(token, map[string]string{HeaderAppVersion: "4.5.0"}))
	if status != http.StatusOK {
		t.Fatalf("valid header pull = %d %s", status, raw)
	}
	if got := deviceVersion(); got != "4.5.0" {
		t.Fatalf("valid pull header did not refresh device version: %q", got)
	}

	// pull 携带 device_id 时旧头 426：设备版本独立提交为旧头，业务/cursor 回滚。
	env2 := newSyncTestEnv(t, filepath.Join(t.TempDir(), "gate2.db"))
	token2, device2 := syncRegister(t, env2.app, "gate2@example.com", "app")
	user2 := mustUserID(t, env2, "gate2@example.com")
	status, parsed, raw = authRequest(t, env2.app, http.MethodGet,
		"/api/v1/sync/pull?since=0&device_id="+url.QueryEscape(device2), nil, authHeaders(token2, old))
	if status != http.StatusUpgradeRequired || parsed["error"].(map[string]any)["code"] != "APP_UPGRADE_REQUIRED" {
		t.Fatalf("pull device old header = %d %s", status, raw)
	}
	dev, err := env2.store.DeviceByID(context.Background(), user2, device2)
	if err != nil || dev == nil || dev.AppVersion == nil || *dev.AppVersion != "3.9.0" {
		t.Fatalf("pull 426 must persist header version: %+v err=%v", dev, err)
	}
	var cursorRows int
	if err := env2.store.WithTx(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sync_cursors`).Scan(&cursorRows)
	}); err != nil {
		t.Fatal(err)
	}
	if cursorRows != 0 {
		t.Fatalf("pull 426 wrote cursors: %d", cursorRows)
	}
	// 省略版本头重试仍 426（设备落库 3.9.0），未改设备版本。
	status, _, _ = authRequest(t, env2.app, http.MethodGet,
		"/api/v1/sync/pull?since=0&device_id="+url.QueryEscape(device2), nil, bearer(token2))
	if status != http.StatusUpgradeRequired {
		t.Fatalf("pull retry without header = %d", status)
	}
	dev, _ = env2.store.DeviceByID(context.Background(), user2, device2)
	if dev == nil || dev.AppVersion == nil || *dev.AppVersion != "3.9.0" {
		t.Fatalf("pull retry changed version: %+v", dev)
	}
}

func TestSyncReturnResultsNullAndEmptyArray(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "results.db"))
	token, deviceID := syncRegister(t, env.app, "results@example.com", "app")
	// return_results=false -> results 为 null。
	status, body, raw := authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push",
		map[string]any{"device_id": deviceID, "changes": []any{}}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("push false = %d %s", status, raw)
	}
	if value, ok := body["results"]; !ok || value != nil {
		t.Fatalf("return_results=false must keep results:null, got %#v", body["results"])
	}
	// return_results=true 且空 changes -> results 为 []。
	status, body, raw = authRequest(t, env.app, http.MethodPost, "/api/v1/sync/push",
		map[string]any{"device_id": deviceID, "changes": []any{}, "return_results": true}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("push true = %d %s", status, raw)
	}
	results, ok := body["results"].([]any)
	if !ok || len(results) != 0 {
		t.Fatalf("return_results=true empty must be [], got %#v", body["results"])
	}
}

func TestSyncUnknownErrorFoldsToStandard500(t *testing.T) {
	s := &Sync{}
	err := s.syncError(errors.New("boom"))
	var apiErr *httpx.APIError
	ok := errors.As(err, &apiErr)
	if !ok || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "Internal server error" {
		t.Fatalf("unknown error = %#v", err)
	}
}
