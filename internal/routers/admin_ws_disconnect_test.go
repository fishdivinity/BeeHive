package routers

import (
	"net/http"
	"testing"
	"time"
)

// TestAdminDisableAndDeleteCloseUserWebSockets drives the admin HTTP
// endpoints: disabling or deleting a user closes existing WebSocket
// connections for that user immediately.
func TestAdminDisableAndDeleteCloseUserWebSockets(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	targetTok, targetID := env.register("ws-admin-close@example.com", "web")
	adminTok, adminID := env.register("ws-admin-close-admin@example.com", "web")
	if _, err := env.store.DB().Exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, adminID); err != nil {
		t.Fatalf("promote admin: %v", err)
	}
	addr := startLimitTestListener(t, env.app)

	connect := func() *wsTestClient {
		t.Helper()
		client, status := dialWS(t, addr, targetTok)
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("ws handshake status = %d", status)
		}
		t.Cleanup(func() { _ = client.conn.Close() })
		return client
	}
	expectClosed := func(client *wsTestClient, label string) {
		t.Helper()
		_ = client.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, _, err := client.readFrame(2 * time.Second); err == nil {
			t.Fatalf("%s: existing websocket connection is still open", label)
		}
	}

	first := connect()
	status, body, raw := env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+targetID, map[string]any{"is_enabled": false})
	if status != http.StatusOK || body["is_enabled"] != false {
		t.Fatalf("disable user = %d %s", status, raw)
	}
	expectClosed(first, "disable")

	status, _, raw = env.send(adminTok, http.MethodPatch, "/api/v1/admin/users/"+targetID, map[string]any{"is_enabled": true})
	if status != http.StatusOK {
		t.Fatalf("re-enable user = %d %s", status, raw)
	}
	second := connect()
	status, _, raw = env.send(adminTok, http.MethodDelete, "/api/v1/admin/users/"+targetID, nil)
	if status != http.StatusOK {
		t.Fatalf("delete user = %d %s", status, raw)
	}
	expectClosed(second, "delete")
}
