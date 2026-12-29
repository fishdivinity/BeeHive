package routers

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/auth"
	"github.com/fishdivinity/beehive/internal/httpx"
)

const wsAcceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func rejectWS(c fiber.Ctx) error {
	return c.SendStatus(http.StatusForbidden)
}

// websocket 实现 GET /ws?token=<access_token>：鉴权在握手前完成，
// 失败以 403 拒绝（对应上游 accept 前 close(1008)）；成功后接管连接，
// 以心跳空闲窗口关闭静默连接（客户端 20s 文本 ping 会刷新该窗口）。
func (s *Sync) websocket(c fiber.Ctx) error {
	token := strings.TrimSpace(c.Query("token"))
	if token == "" {
		return rejectWS(c)
	}
	claims, err := s.auth.tokens.ParseAccessToken(token)
	if err != nil {
		return rejectWS(c)
	}
	scopes := auth.NewScopeSet(claims.Scopes)
	if !scopes.AllowsAny(auth.ScopeAppWrite, auth.ScopeWebWrite) {
		return rejectWS(c)
	}
	userID := strings.TrimSpace(claims.Subject)
	if userID == "" {
		return rejectWS(c)
	}
	user, err := s.store.UserByID(c.Context(), userID)
	if err != nil || user == nil || !user.IsEnabled {
		return rejectWS(c)
	}
	wsKey := strings.TrimSpace(c.Get("Sec-WebSocket-Key"))
	if !strings.EqualFold(c.Get("Upgrade"), "websocket") || wsKey == "" {
		return c.SendStatus(http.StatusBadRequest)
	}
	hash := sha1.Sum([]byte(wsKey + wsAcceptGUID))
	accept := base64.StdEncoding.EncodeToString(hash[:])
	response := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"

	fctx := c.RequestCtx()
	fctx.HijackSetNoResponse(true)
	fctx.Hijack(func(conn net.Conn) {
		wc := s.hub.newConn(conn, user.ID)
		if !s.hub.add(wc) {
			writeWSRejection(conn)
			return
		}
		defer s.hub.remove(wc)
		defer wc.close()
		// 关闭与握手并发时复验启用状态，避免管理员已断开的用户又挂回连接。
		fresh, err := s.store.UserByID(context.Background(), user.ID)
		if err != nil || fresh == nil || !fresh.IsEnabled {
			writeWSRejection(conn)
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
		if err := writeAll(conn, []byte(response)); err != nil {
			return
		}
		_ = conn.SetWriteDeadline(time.Time{})
		wc.startWriter()
		wc.readLoop()
	})
	return nil
}

func writeWSRejection(conn net.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	_ = writeAll(conn, []byte("HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
	_ = conn.Close()
}

var _ = httpx.FormatTime
