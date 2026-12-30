package routers

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

func newPipeConn(t *testing.T, userID string) (*wsConn, net.Conn) {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return &wsConn{conn: server, userID: userID}, client
}

func TestWSHubCloseUser(t *testing.T) {
	hub := NewWSHub(httpx.NewMetrics())
	c1, client1 := newPipeConn(t, "u1")
	c2, _ := newPipeConn(t, "u1")
	other, _ := newPipeConn(t, "u2")
	for _, c := range []*wsConn{c1, c2, other} {
		if !hub.add(c) {
			t.Fatalf("add %s failed", c.userID)
		}
	}
	if hub.OnlineUsers() != 2 {
		t.Fatalf("OnlineUsers = %d, want 2", hub.OnlineUsers())
	}
	if got := hub.CloseUser("u1"); got != 2 {
		t.Fatalf("CloseUser(u1) = %d, want 2", got)
	}
	if hub.OnlineUsers() != 1 {
		t.Fatalf("OnlineUsers after close = %d, want 1", hub.OnlineUsers())
	}
	if got := hub.CloseUser("u1"); got != 0 {
		t.Fatalf("second CloseUser(u1) = %d, want 0", got)
	}
	if got := hub.CloseUser("missing"); got != 0 {
		t.Fatalf("CloseUser(missing) = %d, want 0", got)
	}
	_ = client1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client1.Read(make([]byte, 1)); err == nil {
		t.Fatal("closed connection still readable")
	}
	if hub.OnlineUsers() != 1 {
		t.Fatalf("OnlineUsers after missing = %d, want 1", hub.OnlineUsers())
	}
}

func TestWSHubConnectionLimits(t *testing.T) {
	metrics := httpx.NewMetrics()
	hub := NewWSHubWithLimits(metrics, WSHubLimits{
		MaxConnections:        2,
		MaxConnectionsPerUser: 1,
		IdleTimeout:           5 * time.Second,
		SendQueueSize:         4,
		SendQueueBytes:        4096,
	})
	c1, _ := newPipeConn(t, "u1")
	c2, _ := newPipeConn(t, "u1")
	c3, _ := newPipeConn(t, "u2")
	c4, _ := newPipeConn(t, "u3")
	if !hub.add(c1) {
		t.Fatal("first user connection should be accepted")
	}
	if hub.add(c2) {
		t.Fatal("same user second connection should be rejected")
	}
	if !hub.add(c3) {
		t.Fatal("second user connection should be accepted")
	}
	if hub.add(c4) {
		t.Fatal("connection above global cap should be rejected")
	}
	hub.remove(c1)
	if !hub.add(c4) {
		t.Fatal("connection after remove should be accepted")
	}
	rendered := metrics.RenderPrometheus()
	for _, want := range []string{
		"beecount_online_ws_users 2",
		"beecount_online_ws_connections 2",
		"beecount_ws_connections_rejected_total 2",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("metrics missing %q:\n%s", want, rendered)
		}
	}
}

func TestWSHubBroadcastNonBlockingAndSlowConsumer(t *testing.T) {
	metrics := httpx.NewMetrics()
	hub := NewWSHubWithLimits(metrics, WSHubLimits{
		MaxConnections:        10,
		MaxConnectionsPerUser: 10,
		IdleTimeout:           5 * time.Second,
		SendQueueSize:         2,
		SendQueueBytes:        1024,
	})
	// 无连接时广播不报错。
	if err := hub.BroadcastToUser("nobody", map[string]any{"type": "x"}); err != nil {
		t.Fatalf("broadcast without conns = %v", err)
	}
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	c := hub.newConn(server, "slow")
	if !hub.add(c) {
		t.Fatal("add slow conn failed")
	}
	c.startWriter()
	payload := map[string]any{"type": "sync_change", "pad": strings.Repeat("x", 300)}
	start := time.Now()
	var gotErr error
	for range 20 {
		if err := hub.BroadcastToUser("slow", payload); err != nil {
			gotErr = err
			break
		}
	}
	elapsed := time.Since(start)
	if gotErr == nil {
		t.Fatal("broadcast to slow consumer should eventually fail")
	}
	if !errors.Is(gotErr, ErrWSSendQueueFull) {
		t.Fatalf("broadcast error = %v, want ErrWSSendQueueFull", gotErr)
	}
	if elapsed > time.Second {
		t.Fatalf("broadcast loop blocked request thread: %v", elapsed)
	}
	if hub.OnlineUsers() != 0 {
		t.Fatalf("slow consumer still online: %d", hub.OnlineUsers())
	}
	rendered := metrics.RenderPrometheus()
	if !strings.Contains(rendered, "beecount_ws_slow_consumer_disconnects_total 1") {
		t.Fatalf("slow consumer metric missing:\n%s", rendered)
	}
}

func TestWSConnIdleTimeoutAndPingHeartbeat(t *testing.T) {
	limits := DefaultWSHubLimits()
	limits.IdleTimeout = 150 * time.Millisecond
	hub := NewWSHubWithLimits(nil, limits)

	server, client := net.Pipe()
	c := hub.newConn(server, "idle")
	c.startWriter()
	go c.readLoop()
	defer c.close()
	ws := &wsTestClient{conn: client, br: bufio.NewReader(client)}
	for range 6 {
		time.Sleep(50 * time.Millisecond)
		if err := ws.writeFrame(wsOpText, []byte(`{"type":"ping"}`)); err != nil {
			t.Fatalf("ping write: %v", err)
		}
		if _, payload, err := ws.readFrame(200 * time.Millisecond); err != nil || !strings.Contains(string(payload), `"pong"`) {
			t.Fatalf("pong = %q err=%v", payload, err)
		}
	}
	// 停发心跳超过空闲上限后服务端主动断开。
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := ws.readFrame(time.Second); err == nil {
		t.Fatal("idle connection should be closed")
	}
}

func TestWebSocketHandshakeDisabledUserAndCloseUser(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	tok, userID := env.register("ws-disabled@example.com", "web")
	addr := startLimitTestListener(t, env.app)
	client, status := dialWS(t, addr, tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("enabled handshake = %d", status)
	}
	t.Cleanup(func() { _ = client.conn.Close() })

	// 禁用用户后：既有连接由 CloseUser 主动断开，新握手被拒。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_enabled=0 WHERE id=?`, userID); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	if got := env.hub.CloseUser(userID); got != 1 {
		t.Fatalf("CloseUser = %d, want 1", got)
	}
	_ = client.conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := client.readFrame(time.Second); err == nil {
		t.Fatal("existing connection still receives frames after CloseUser")
	}
	if _, status := dialWS(t, addr, tok); status != http.StatusForbidden {
		t.Fatalf("disabled user handshake = %d, want 403", status)
	}
	// 重新启用后可连接；删除用户后握手被拒。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_enabled=1 WHERE id=?`, userID); err != nil {
		t.Fatalf("enable user: %v", err)
	}
	client2, status := dialWS(t, addr, tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("re-enabled handshake = %d", status)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `DELETE FROM users WHERE id=?`, userID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if _, status := dialWS(t, addr, tok); status != http.StatusForbidden {
		t.Fatalf("deleted user handshake = %d, want 403", status)
	}
	if client2 != nil {
		_ = client2.conn.Close()
	}
}
