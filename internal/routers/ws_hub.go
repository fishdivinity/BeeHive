package routers

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	wsMaxFramePayload = 4 << 20
	wsWriteTimeout    = 3 * time.Second
)

// WSHub 是按 user_id 分组的进程内连接注册表。
// 只保存自有连接；不同用户/账本的事件经 BroadcastToUser 精确投递，不会串数据。
type WSHub struct {
	mu      sync.Mutex
	conns   map[string]map[*wsConn]struct{}
	metrics *httpx.Metrics
}

// NewWSHub 构造 hub；metrics 可为 nil。
func NewWSHub(metrics *httpx.Metrics) *WSHub {
	return &WSHub{conns: map[string]map[*wsConn]struct{}{}, metrics: metrics}
}

func (h *WSHub) add(c *wsConn) {
	h.mu.Lock()
	group := h.conns[c.userID]
	if group == nil {
		group = map[*wsConn]struct{}{}
		h.conns[c.userID] = group
	}
	group[c] = struct{}{}
	users := len(h.conns)
	h.mu.Unlock()
	h.updateGauge(users)
}

func (h *WSHub) remove(c *wsConn) {
	h.mu.Lock()
	if group := h.conns[c.userID]; group != nil {
		delete(group, c)
		if len(group) == 0 {
			delete(h.conns, c.userID)
		}
	}
	users := len(h.conns)
	h.mu.Unlock()
	h.updateGauge(users)
}

func (h *WSHub) updateGauge(users int) {
	if h.metrics != nil {
		h.metrics.SetGauge("beecount_online_ws_users", float64(users))
	}
}

// OnlineUsers 返回当前有连接的去重用户数。
func (h *WSHub) OnlineUsers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// BroadcastToUser 把帧发给该用户的全部连接；发送失败的连接会被清理。
func (h *WSHub) BroadcastToUser(userID string, payload map[string]any) error {
	raw, err := json.Marshal(httpx.JSONSafe(payload))
	if err != nil {
		return err
	}
	h.mu.Lock()
	targets := make([]*wsConn, 0, len(h.conns[userID]))
	for c := range h.conns[userID] {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	var stale []*wsConn
	for _, c := range targets {
		if err := c.writeFrame(wsOpText, raw); err != nil {
			stale = append(stale, c)
		}
	}
	for _, c := range stale {
		_ = c.conn.Close()
		h.remove(c)
	}
	return nil
}

type wsConn struct {
	conn   net.Conn
	userID string
	write  sync.Mutex
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.write.Lock()
	defer c.write.Unlock()
	header := make([]byte, 0, 10)
	header = append(header, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xFFFF:
		header = append(header, 126, 0, 0)
		binary.BigEndian.PutUint16(header[len(header)-2:], uint16(n))
	default:
		header = append(header, 127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(header[len(header)-8:], uint64(n))
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	if err := writeAll(c.conn, header); err != nil {
		return err
	}
	if n > 0 {
		if err := writeAll(c.conn, payload); err != nil {
			return err
		}
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	return nil
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func readWSFrame(r io.Reader) (opcode byte, fin bool, payload []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return 0, false, nil, err
	}
	fin = head[0]&0x80 != 0
	opcode = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > wsMaxFramePayload {
		return 0, false, nil, errors.New("ws frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(r, mask[:]); err != nil {
			return 0, false, nil, err
		}
	}
	payload = make([]byte, int(length))
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, false, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, fin, payload, nil
}

func (c *wsConn) readLoop() {
	var message []byte
	for {
		opcode, fin, payload, err := readWSFrame(c.conn)
		if err != nil {
			return
		}
		switch opcode {
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, payload)
			return
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return
			}
			continue
		case wsOpPong:
			continue
		case wsOpText, wsOpBinary, wsOpContinuation:
			if opcode != wsOpContinuation {
				message = message[:0]
			}
			if len(message)+len(payload) > wsMaxFramePayload {
				return
			}
			message = append(message, payload...)
			if !fin {
				continue
			}
			text := string(message)
			message = message[:0]
			// 客户端心跳容忍畸形 JSON：命中 `"ping"` 子串或纯文本 ping 都回 pong。
			if strings.Contains(text, `"ping"`) || strings.EqualFold(strings.TrimSpace(text), "ping") {
				if err := c.writeFrame(wsOpText, []byte(`{"type":"pong"}`)); err != nil {
					return
				}
			}
		default:
			continue
		}
	}
}
