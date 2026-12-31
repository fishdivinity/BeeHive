// Package loggingring 是 /api/v1/admin/logs 的进程内日志环形缓冲区。
//
// 语义对齐上游 src/logging_ring.py：容量下限 100，带单调递增 seq，捕获阈值跟随
// 日志 handler 的 LOG_LEVEL（默认 info），支持按最低级别、logger 前缀（OR）、
// 关键词、since_seq 过滤，返回最后 N 条。
package loggingring

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultCapacity 是启动时装配的容量。
const DefaultCapacity = 1000

// Entry 是一条日志。可选字段仅在设置时输出（omitempty）。
type Entry struct {
	Seq        int64  `json:"seq"`
	TS         string `json:"ts"`
	Level      string `json:"level"`
	Logger     string `json:"logger"`
	Message    string `json:"message"`
	LedgerID   string `json:"-"`
	UserID     string `json:"-"`
	DeviceID   string `json:"-"`
	EntityType string `json:"-"`
	Tag        string `json:"-"`
}

// MarshalJSON 对齐上游 AdminLogEntryOut：只输出契约字段，缺省的结构化字段
// 显式序列化为 null（Pydantic 默认包含 None）。
func (e Entry) MarshalJSON() ([]byte, error) {
	type wire struct {
		Seq      int64   `json:"seq"`
		TS       string  `json:"ts"`
		Level    string  `json:"level"`
		Logger   string  `json:"logger"`
		Message  string  `json:"message"`
		LedgerID *string `json:"ledger_id"`
		UserID   *string `json:"user_id"`
		DeviceID *string `json:"device_id"`
	}
	w := wire{Seq: e.Seq, TS: e.TS, Level: e.Level, Logger: e.Logger, Message: e.Message}
	if e.LedgerID != "" {
		w.LedgerID = &e.LedgerID
	}
	if e.UserID != "" {
		w.UserID = &e.UserID
	}
	if e.DeviceID != "" {
		w.DeviceID = &e.DeviceID
	}
	return json.Marshal(w)
}

// Query 是一次快照查询的过滤条件。
type Query struct {
	Limit    int
	Level    string
	Q        string
	SinceSeq *int64
	Sources  []string
}

// Ring 是并发安全的定长环形缓冲区。
type Ring struct {
	mu       sync.Mutex
	capacity int
	entries  []Entry
	// head 是最旧条目的下标（未满时恒为 0）；count 是当前有效条目数。
	// Append 只覆盖一个槽位并移动 head，避免满容量后搬移整段数组。
	head  int
	count int
	seq   int64
}

// New 构造容量为 max(100, capacity) 的 ring。
func New(capacity int) *Ring {
	if capacity < 100 {
		capacity = 100
	}
	return &Ring{capacity: capacity, entries: make([]Entry, capacity)}
}

// Capacity 返回容量。
func (r *Ring) Capacity() int {
	if r == nil {
		return 0
	}
	return r.capacity
}

// LatestSeq 返回当前已分配的最大 seq。
func (r *Ring) LatestSeq() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

// Append 追加一条日志并返回带 seq/ts 的最终条目。
func (r *Ring) Append(entry Entry) Entry {
	if r == nil {
		return entry
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	entry.Seq = r.seq
	if entry.TS == "" {
		entry.TS = FormatTime(time.Now())
	}
	if entry.Level == "" {
		entry.Level = "INFO"
	}
	index := r.head + r.count
	if index >= r.capacity {
		index -= r.capacity
	}
	r.entries[index] = entry
	if r.count < r.capacity {
		r.count++
	} else {
		r.head++
		if r.head == r.capacity {
			r.head = 0
		}
	}
	return entry
}

// Snapshot 返回最后 Limit 条满足条件的条目（从旧到新）。
func (r *Ring) Snapshot(q Query) []Entry {
	if r == nil {
		return []Entry{}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > r.capacity {
		limit = r.capacity
	}
	levelRank := parseLevel(q.Level)
	qLow := strings.ToLower(strings.TrimSpace(q.Q))
	var sources []string
	for _, s := range q.Sources {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			sources = append(sources, trimmed)
		}
	}
	r.mu.Lock()
	entries := make([]Entry, r.count)
	if r.count < r.capacity {
		copy(entries, r.entries[:r.count])
	} else {
		first := copy(entries, r.entries[r.head:])
		copy(entries[first:], r.entries[:r.head])
	}
	r.mu.Unlock()

	out := make([]Entry, 0, limit)
	for _, entry := range entries {
		if q.SinceSeq != nil && entry.Seq <= *q.SinceSeq {
			continue
		}
		if levelRank > 0 {
			rank := entryLevelRank(entry.Level)
			if rank <= 0 || rank < levelRank {
				continue
			}
		}
		if len(sources) > 0 {
			matched := false
			for _, prefix := range sources {
				if strings.HasPrefix(entry.Logger, prefix) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if qLow != "" {
			haystack := strings.ToLower(entry.Message + " " + entry.Logger)
			if !strings.Contains(haystack, qLow) {
				continue
			}
		}
		out = append(out, entry)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// FormatTime 输出与契约一致的 UTC ISO 时间（+00:00 后缀）。
func FormatTime(t time.Time) string {
	utc := t.UTC()
	if utc.Nanosecond() == 0 {
		return utc.Format("2006-01-02T15:04:05+00:00")
	}
	return utc.Format("2006-01-02T15:04:05.000000+00:00")
}

func parseLevel(raw string) int {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return 10
	case "INFO":
		return 20
	case "WARN", "WARNING":
		return 30
	case "ERROR":
		return 40
	case "CRITICAL", "FATAL":
		return 50
	default:
		return 0
	}
}

func entryLevelRank(level string) int {
	return parseLevel(level)
}

var global atomic.Pointer[Ring]

// Install 创建并登记进程级 ring（幂等）。同时把 ring 挂到 slog 默认 logger 上，
// 使业务日志进入 ring；重复调用返回第一次安装的实例。
func Install(capacity int) *Ring {
	if existing := global.Load(); existing != nil {
		return existing
	}
	ring := New(capacity)
	if global.CompareAndSwap(nil, ring) {
		prev := slog.Default()
		slog.SetDefault(slog.New(NewHandler(prev.Handler(), ring)))
		return ring
	}
	return global.Load()
}

// Get 返回进程级 ring；未安装时为 nil。
func Get() *Ring { return global.Load() }

// SetGlobal 直接替换进程级 ring（测试用）。
func SetGlobal(r *Ring) { global.Store(r) }

// Handler 包装一个 slog.Handler，把每条记录写入 ring 后再转交下游。
type Handler struct {
	next  slog.Handler
	ring  *Ring
	attrs []slog.Attr
}

// NewHandler 构造包装 handler。
func NewHandler(next slog.Handler, ring *Ring) *Handler {
	return &Handler{next: next, ring: ring}
}

// Enabled 委托下游；nil 下游视为启用。
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	if h.next == nil {
		return true
	}
	return h.next.Enabled(ctx, level)
}

// Handle 写 ring 并转交下游。
func (h *Handler) Handle(ctx context.Context, rec slog.Record) error {
	if h.ring != nil {
		entry := Entry{
			TS:      FormatTime(rec.Time),
			Level:   slogLevelName(rec.Level),
			Logger:  "root",
			Message: rec.Message,
		}
		apply := func(a slog.Attr) bool {
			a.Value = a.Value.Resolve()
			key := a.Key
			val := a.Value.String()
			switch key {
			case "logger", "component":
				if val != "" {
					entry.Logger = val
				}
			case "ledger_id":
				entry.LedgerID = val
			case "user_id":
				entry.UserID = val
			case "device_id":
				entry.DeviceID = val
			case "entity_type":
				entry.EntityType = val
			case "tag":
				entry.Tag = val
			}
			return true
		}
		for _, a := range h.attrs {
			apply(a)
		}
		rec.Attrs(apply)
		h.ring.Append(entry)
	}
	if h.next == nil {
		return nil
	}
	return h.next.Handle(ctx, rec)
}

// WithAttrs 保存结构化字段供后续记录使用。
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cp := *h
	cp.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	if h.next != nil {
		cp.next = h.next.WithAttrs(attrs)
	}
	return &cp
}

// Named 返回带显式 logger 名的派生 logger（对齐 Python logging.getLogger(name)）。
// 生产组件名采用上游兼容名（beecount.access / src.routers.* / src.services.* 等）；
// Handler 读取该 attr 写入 ring 的 logger 字段，下游 handler 也保留该结构化字段。
func Named(logger *slog.Logger, name string) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	if name == "" {
		name = "root"
	}
	return logger.With("logger", name)
}

// WithGroup 转交下游并保持 ring 记录扁平。
func (h *Handler) WithGroup(name string) slog.Handler {
	cp := *h
	if h.next != nil {
		cp.next = h.next.WithGroup(name)
	}
	return &cp
}

func slogLevelName(level slog.Level) string {
	switch {
	case level < slog.LevelInfo:
		return "DEBUG"
	case level < slog.LevelWarn:
		return "INFO"
	case level < slog.LevelError:
		return "WARNING"
	default:
		return "ERROR"
	}
}
