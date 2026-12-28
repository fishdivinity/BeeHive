package routers

import (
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
// 失败以 403 拒绝（对应上游 accept 前 close(1008)），成功后接管连接且不设空闲读超时。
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
	if err != nil || user == nil {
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
		_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
		if err := writeAll(conn, []byte(response)); err != nil {
			_ = conn.Close()
			return
		}
		_ = conn.SetWriteDeadline(time.Time{})
		wc := &wsConn{conn: conn, userID: user.ID}
		s.hub.add(wc)
		defer s.hub.remove(wc)
		defer conn.Close()
		wc.readLoop()
	})
	return nil
}

var _ = httpx.FormatTime
