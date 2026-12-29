package routers

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fishdivinity/beehive/internal/config"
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

	wsDefaultMaxConnections        = 4096
	wsDefaultMaxConnectionsPerUser = 16
	wsDefaultIdleTimeout           = 90 * time.Second
	wsDefaultSendQueueSize         = 64
	wsDefaultSendQueueBytes        = 1 << 20
)

var (
	// ErrWSSendQueueFull 表示连接发送队列已满或待发字节超限，该连接已被断开。
	ErrWSSendQueueFull = errors.New("ws: send queue full")
	// ErrWSConnectionClosed 表示连接已关闭，无法再入队。
	ErrWSConnectionClosed = errors.New("ws: connection closed")
)

// WSHubLimits 是连接数、空闲超时与每连接发送队列的硬上限。
type WSHubLimits struct {
	MaxConnections        int
	MaxConnectionsPerUser int
	IdleTimeout           time.Duration
	SendQueueSize         int
	SendQueueBytes        int
}

// DefaultWSHubLimits 返回默认连接限制；90s 空闲窗口容忍客户端 20s 心跳偶发丢失。
func DefaultWSHubLimits() WSHubLimits {
	return WSHubLimits{
		MaxConnections:        wsDefaultMaxConnections,
		MaxConnectionsPerUser: wsDefaultMaxConnectionsPerUser,
		IdleTimeout:           wsDefaultIdleTimeout,
		SendQueueSize:         wsDefaultSendQueueSize,
		SendQueueBytes:        wsDefaultSendQueueBytes,
	}
}

func normalizeWSHubLimits(limits WSHubLimits) WSHubLimits {
	defaults := DefaultWSHubLimits()
	if limits.MaxConnections <= 0 {
		limits.MaxConnections = defaults.MaxConnections
	}
	if limits.MaxConnectionsPerUser <= 0 {
		limits.MaxConnectionsPerUser = defaults.MaxConnectionsPerUser
	}
	if limits.IdleTimeout <= 0 {
		limits.IdleTimeout = defaults.IdleTimeout
	}
	if limits.SendQueueSize <= 0 {
		limits.SendQueueSize = defaults.SendQueueSize
	}
	if limits.SendQueueBytes <= 0 {
		limits.SendQueueBytes = defaults.SendQueueBytes
	}
	return limits
}

// WSHubLimitsFromEnv 读取 WS_MAX_CONNECTIONS / WS_MAX_CONNECTIONS_PER_USER /
// WS_IDLE_TIMEOUT / WS_SEND_QUEUE_SIZE / WS_SEND_QUEUE_BYTES 覆盖默认值。
func WSHubLimitsFromEnv() WSHubLimits {
	limits := DefaultWSHubLimits()
	limits.MaxConnections = wsIntEnv("WS_MAX_CONNECTIONS", limits.MaxConnections)
	limits.MaxConnectionsPerUser = wsIntEnv("WS_MAX_CONNECTIONS_PER_USER", limits.MaxConnectionsPerUser)
	limits.IdleTimeout = wsDurationEnv("WS_IDLE_TIMEOUT", limits.IdleTimeout)
	limits.SendQueueSize = wsIntEnv("WS_SEND_QUEUE_SIZE", limits.SendQueueSize)
	limits.SendQueueBytes = wsIntEnv("WS_SEND_QUEUE_BYTES", limits.SendQueueBytes)
	return limits
}

// WSHubLimitsForConfig 用 Config 中非空的 WS 限额覆盖 WS_* 环境变量/内置默认值。
// 空字段继续回退到环境或默认值，兼容直接构造 Config 的调用方。
func WSHubLimitsForConfig(cfg *config.Config) WSHubLimits {
	limits := WSHubLimitsFromEnv()
	if cfg == nil {
		return limits
	}
	overrides := cfg.WSHubOverrides()
	if overrides.MaxConnections > 0 {
		limits.MaxConnections = intLimitFromConfig(overrides.MaxConnections)
	}
	if overrides.MaxConnectionsPerUser > 0 {
		limits.MaxConnectionsPerUser = intLimitFromConfig(overrides.MaxConnectionsPerUser)
	}
	if overrides.IdleTimeout > 0 {
		limits.IdleTimeout = overrides.IdleTimeout
	}
	if overrides.SendQueueSize > 0 {
		limits.SendQueueSize = intLimitFromConfig(overrides.SendQueueSize)
	}
	if overrides.SendQueueBytes > 0 {
		limits.SendQueueBytes = intLimitFromConfig(overrides.SendQueueBytes)
	}
	return limits
}

// NewWSHubForConfig 构造使用正式 Config 限额的 hub；未设置的字段回退到
// WS_* 环境变量与内置默认值。
func NewWSHubForConfig(metrics *httpx.Metrics, cfg *config.Config) *WSHub {
	return NewWSHubWithLimits(metrics, WSHubLimitsForConfig(cfg))
}

func wsIntEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func wsDurationEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// WSHub 是按 user_id 分组的进程内连接注册表。
// 只保存自有连接；不同用户/账本的事件经 BroadcastToUser 精确投递，不会串数据。
type WSHub struct {
	mu      sync.Mutex
	conns   map[string]map[*wsConn]struct{}
	count   int
	limits  WSHubLimits
	metrics *httpx.Metrics
}

// NewWSHub 构造 hub；metrics 可为 nil。限制默认取环境变量或内置默认值。
func NewWSHub(metrics *httpx.Metrics) *WSHub {
	return NewWSHubWithLimits(metrics, WSHubLimitsFromEnv())
}

// NewWSHubWithLimits 构造带显式限制的 hub（测试/嵌入用）。
func NewWSHubWithLimits(metrics *httpx.Metrics, limits WSHubLimits) *WSHub {
	return &WSHub{
		conns:   map[string]map[*wsConn]struct{}{},
		limits:  normalizeWSHubLimits(limits),
		metrics: metrics,
	}
}

func (h *WSHub) newConn(conn net.Conn, userID string) *wsConn {
	c := &wsConn{
		conn:        conn,
		userID:      userID,
		idleTimeout: h.limits.IdleTimeout,
		queueSize:   h.limits.SendQueueSize,
		queueBytes:  int64(h.limits.SendQueueBytes),
	}
	c.ensureQueue()
	return c
}

func (h *WSHub) add(c *wsConn) bool {
	if h == nil || c == nil {
		return false
	}
	h.mu.Lock()
	if h.limits.MaxConnections > 0 && h.count >= h.limits.MaxConnections {
		h.mu.Unlock()
		h.incMetric("beecount_ws_connections_rejected_total")
		return false
	}
	group := h.conns[c.userID]
	if h.limits.MaxConnectionsPerUser > 0 && len(group) >= h.limits.MaxConnectionsPerUser {
		h.mu.Unlock()
		h.incMetric("beecount_ws_connections_rejected_total")
		return false
	}
	if _, exists := group[c]; exists {
		h.mu.Unlock()
		return true
	}
	if group == nil {
		group = map[*wsConn]struct{}{}
		h.conns[c.userID] = group
	}
	group[c] = struct{}{}
	c.tracked = true
	h.count++
	users, conns := len(h.conns), h.count
	h.mu.Unlock()
	h.publishGauges(users, conns)
	return true
}

func (h *WSHub) remove(c *wsConn) {
	if h == nil || c == nil {
		return
	}
	h.mu.Lock()
	if group := h.conns[c.userID]; group != nil {
		if _, exists := group[c]; exists {
			delete(group, c)
			if c.tracked {
				c.tracked = false
				if h.count > 0 {
					h.count--
				}
			}
			if len(group) == 0 {
				delete(h.conns, c.userID)
			}
		}
	}
	users, conns := len(h.conns), h.count
	h.mu.Unlock()
	h.publishGauges(users, conns)
}

func (h *WSHub) publishGauges(users, conns int) {
	if h.metrics == nil {
		return
	}
	h.metrics.SetGauge("beecount_online_ws_users", float64(users))
	h.metrics.SetGauge("beecount_online_ws_connections", float64(conns))
}

func (h *WSHub) incMetric(name string) {
	if h.metrics != nil {
		h.metrics.Inc(name, 1)
	}
}

func (h *WSHub) addMetric(name string, delta float64) {
	if h.metrics != nil {
		h.metrics.Inc(name, delta)
	}
}

// CloseUser 关闭某用户的全部连接并立即从注册表移除；返回断开的连接数。
// 调用方不应持锁；底层连接关闭会唤醒读写协程完成清理。
func (h *WSHub) CloseUser(userID string) int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	group := h.conns[userID]
	targets := make([]*wsConn, 0, len(group))
	for c := range group {
		targets = append(targets, c)
		if c.tracked {
			c.tracked = false
			if h.count > 0 {
				h.count--
			}
		}
	}
	delete(h.conns, userID)
	users, conns := len(h.conns), h.count
	h.mu.Unlock()
	for _, c := range targets {
		c.close()
	}
	h.publishGauges(users, conns)
	if len(targets) > 0 {
		h.addMetric("beecount_ws_forced_disconnects_total", float64(len(targets)))
	}
	return len(targets)
}

// OnlineUsers 返回当前有连接的去重用户数。
func (h *WSHub) OnlineUsers() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// Connections 返回当前连接总数。
func (h *WSHub) Connections() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

// BroadcastToUser 把帧非阻塞地入队到该用户的全部连接。
// 发送队列满或待发字节超限的慢消费者会被断开并从注册表移除，错误汇总返回。
func (h *WSHub) BroadcastToUser(userID string, payload map[string]any) error {
	if h == nil {
		return nil
	}
	raw, err := json.Marshal(httpx.JSONSafe(payload))
	if err != nil {
		return err
	}
	h.mu.Lock()
	group := h.conns[userID]
	targets := make([]*wsConn, 0, len(group))
	for c := range group {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	var errs []error
	for _, c := range targets {
		if err := c.enqueue(wsOpText, raw); err != nil {
			errs = append(errs, fmt.Errorf("ws enqueue: %w", err))
			if errors.Is(err, ErrWSSendQueueFull) {
				h.incMetric("beecount_ws_slow_consumer_disconnects_total")
			}
			c.close()
			h.remove(c)
		}
	}
	return errors.Join(errs...)
}

type wsConn struct {
	conn   net.Conn
	userID string
	write  sync.Mutex

	initMu      sync.Mutex
	send        chan wsOutbound
	done        chan struct{}
	started     bool
	queueSize   int
	queueBytes  int64
	queuedBytes atomic.Int64
	closed      atomic.Bool
	closeOnce   sync.Once
	idleTimeout time.Duration
	tracked     bool
}

type wsOutbound struct {
	opcode  byte
	payload []byte
}

func (c *wsConn) ensureQueue() {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.send != nil {
		return
	}
	size := c.queueSize
	if size <= 0 {
		size = wsDefaultSendQueueSize
	}
	bytes := c.queueBytes
	if bytes <= 0 {
		bytes = wsDefaultSendQueueBytes
	}
	c.queueSize = size
	c.queueBytes = bytes
	c.send = make(chan wsOutbound, size)
	c.done = make(chan struct{})
}

func (c *wsConn) startWriter() {
	c.ensureQueue()
	c.initMu.Lock()
	if c.started || c.closed.Load() {
		c.initMu.Unlock()
		return
	}
	c.started = true
	send, done := c.send, c.done
	c.initMu.Unlock()
	go c.writeLoop(send, done)
}

func (c *wsConn) writeLoop(send chan wsOutbound, done chan struct{}) {
	for {
		select {
		case <-done:
			return
		case msg := <-send:
			c.queuedBytes.Add(-int64(len(msg.payload)))
			if err := c.writeFrame(msg.opcode, msg.payload); err != nil {
				c.close()
				return
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}
}

func (c *wsConn) close() {
	c.closed.Store(true)
	c.closeOnce.Do(func() {
		c.initMu.Lock()
		done := c.done
		c.initMu.Unlock()
		if done != nil {
			close(done)
		}
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// enqueue 把一帧放入有界队列；队列或字节预算耗尽时立即断开该连接。
func (c *wsConn) enqueue(opcode byte, payload []byte) error {
	if c.closed.Load() {
		return ErrWSConnectionClosed
	}
	if c.conn == nil {
		c.close()
		return ErrWSConnectionClosed
	}
	c.ensureQueue()
	c.startWriter()
	c.initMu.Lock()
	send, done := c.send, c.done
	c.initMu.Unlock()
	select {
	case <-done:
		return ErrWSConnectionClosed
	default:
	}
	size := int64(len(payload))
	if c.queuedBytes.Add(size) > c.queueBytes {
		c.queuedBytes.Add(-size)
		c.close()
		return ErrWSSendQueueFull
	}
	select {
	case <-done:
		c.queuedBytes.Add(-size)
		return ErrWSConnectionClosed
	case send <- wsOutbound{opcode: opcode, payload: payload}:
		return nil
	default:
		c.queuedBytes.Add(-size)
		c.close()
		return ErrWSSendQueueFull
	}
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
	idle := c.idleTimeout
	if idle <= 0 {
		idle = wsDefaultIdleTimeout
	}
	var message []byte
	for {
		if c.conn == nil {
			return
		}
		// 空闲期限按收到任意帧刷新；客户端 20s 文本心跳与协议 ping 都会续期。
		_ = c.conn.SetReadDeadline(time.Now().Add(idle))
		opcode, fin, payload, err := readWSFrame(c.conn)
		if err != nil {
			return
		}
		switch opcode {
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, payload)
			return
		case wsOpPing:
			if err := c.enqueue(wsOpPong, payload); err != nil {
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
				if err := c.enqueue(wsOpText, []byte(`{"type":"pong"}`)); err != nil {
					return
				}
			}
		default:
			continue
		}
	}
}
