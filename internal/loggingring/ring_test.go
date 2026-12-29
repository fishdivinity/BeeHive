package loggingring

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRingCapacityClampAndEviction(t *testing.T) {
	if got := New(10).Capacity(); got != 100 {
		t.Fatalf("min capacity = %d, want 100", got)
	}
	ring := New(100)
	for range 120 {
		ring.Append(Entry{Level: "INFO", Logger: "app", Message: "m"})
	}
	if ring.LatestSeq() != 120 {
		t.Fatalf("latest seq = %d, want 120", ring.LatestSeq())
	}
	items := ring.Snapshot(Query{})
	if len(items) != 100 {
		t.Fatalf("snapshot len = %d, want 100", len(items))
	}
	if items[0].Seq != 21 || items[99].Seq != 120 {
		t.Fatalf("seq range = %d..%d, want 21..120", items[0].Seq, items[99].Seq)
	}
}

func TestRingQueryFilters(t *testing.T) {
	ring := New(100)
	ring.Append(Entry{TS: "2026-01-01T00:00:00+00:00", Level: "DEBUG", Logger: "src.routers.sync", Message: "hello world"})
	ring.Append(Entry{TS: "2026-01-01T00:00:01+00:00", Level: "INFO", Logger: "src.routers.read", Message: "Hello There", LedgerID: "l1"})
	ring.Append(Entry{TS: "2026-01-01T00:00:02+00:00", Level: "ERROR", Logger: "uvicorn.access", Message: "boom"})

	// level 阈值
	if got := ring.Snapshot(Query{Level: "warning"}); len(got) != 1 || got[0].Message != "boom" {
		t.Fatalf("level filter = %+v", got)
	}
	// 非法 level 忽略过滤
	if got := ring.Snapshot(Query{Level: "nope"}); len(got) != 3 {
		t.Fatalf("invalid level should not filter, got %d", len(got))
	}
	// sources logger 前缀 OR
	got := ring.Snapshot(Query{Sources: []string{"uvicorn", "src.routers.read"}})
	if len(got) != 2 {
		t.Fatalf("sources filter = %+v", got)
	}
	// q 大小写不敏感，匹配 message 与 logger
	got = ring.Snapshot(Query{Q: "HELLO"})
	if len(got) != 2 {
		t.Fatalf("q filter = %+v", got)
	}
	got = ring.Snapshot(Query{Q: "sync"})
	if len(got) != 1 || got[0].Logger != "src.routers.sync" {
		t.Fatalf("q logger filter = %+v", got)
	}
	// since_seq 排除 <=
	since := int64(1)
	if got := ring.Snapshot(Query{SinceSeq: &since}); len(got) != 2 || got[0].Seq != 2 {
		t.Fatalf("since_seq = %+v", got)
	}
	// limit 返回最后 N 条
	got = ring.Snapshot(Query{Limit: 1})
	if len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("limit = %+v", got)
	}
	if got := ring.Snapshot(Query{Limit: 100000}); len(got) != 3 {
		t.Fatalf("limit clamp high = %d", len(got))
	}
}

func TestRingNilAndGlobalInstall(t *testing.T) {
	var ring *Ring
	if ring.Capacity() != 0 || ring.LatestSeq() != 0 || len(ring.Snapshot(Query{})) != 0 {
		t.Fatalf("nil ring should report zero capacity/seq and empty snapshot")
	}
	SetGlobal(nil)
	installed := Install(1000)
	if installed.Capacity() != 1000 {
		t.Fatalf("install capacity = %d", installed.Capacity())
	}
	if again := Install(50); again != installed {
		t.Fatalf("Install should be idempotent")
	}
	if Get() != installed {
		t.Fatalf("Get should return installed ring")
	}
	// slog handler 写入 ring，并带可选字段
	logger := slog.New(NewHandler(nil, installed))
	logger.Info("sync push accept", "ledger_id", "L1", "user_id", "U1", "device_id", "D1", "entity_type", "transaction", "tag", "x")
	items := installed.Snapshot(Query{Q: "sync push"})
	if len(items) != 1 {
		t.Fatalf("slog entries = %+v", items)
	}
	entry := items[0]
	if entry.Level != "INFO" || entry.Logger != "root" || entry.LedgerID != "L1" || entry.UserID != "U1" ||
		entry.DeviceID != "D1" || entry.EntityType != "transaction" || entry.Tag != "x" {
		t.Fatalf("slog entry = %+v", entry)
	}
	if !strings.HasSuffix(entry.TS, "+00:00") {
		t.Fatalf("ts must be UTC ISO with +00:00: %s", entry.TS)
	}
	// 包装下游 handler 时透传
	called := false
	wrapped := NewHandler(handlerFunc(func(ctx context.Context, rec slog.Record) error {
		called = true
		return nil
	}), New(100))
	_ = wrapped.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelWarn, "msg", 0))
	if !called {
		t.Fatalf("downstream handler not called")
	}
	// Named / With("logger") / With("component") 覆盖默认 root；后写 attr 优先。
	namedRing := New(100)
	base := slog.New(NewHandler(nil, namedRing))
	Named(base, "src.routers.admin").Info("admin action")
	base.With("component", "beecount.data_cleanup").Warn("cleanup warn")
	base.With("logger", "src.routers.sync").With("logger", "src.routers.write").Info("override")
	Named(base, "").Error("default root")
	items = namedRing.Snapshot(Query{})
	if len(items) != 4 || items[0].Logger != "src.routers.admin" || items[1].Logger != "beecount.data_cleanup" ||
		items[2].Logger != "src.routers.write" || items[3].Logger != "root" {
		t.Fatalf("named logger entries = %+v", items)
	}
	// FATAL 是 CRITICAL 的别名（rank 50），参与过滤。
	namedRing.Append(Entry{Level: "CRITICAL", Logger: "beecount.errors", Message: "critical"})
	namedRing.Append(Entry{Level: "ERROR", Logger: "beecount.errors", Message: "not fatal"})
	items = namedRing.Snapshot(Query{Level: "FATAL"})
	if len(items) != 1 || items[0].Message != "critical" {
		t.Fatalf("FATAL filter = %+v", items)
	}
	if parseLevel("fatal") != 50 || parseLevel("FATAL") != 50 {
		t.Fatalf("parseLevel(FATAL) = %d", parseLevel("FATAL"))
	}
	SetGlobal(nil)
}

func TestRingWraparoundOrderAndFilters(t *testing.T) {
	ring := New(100)
	for i := 1; i <= 350; i++ {
		ring.Append(Entry{Level: "INFO", Logger: "app", Message: "m-" + strconv.Itoa(i)})
	}
	items := ring.Snapshot(Query{})
	if len(items) != 100 {
		t.Fatalf("snapshot len = %d, want 100", len(items))
	}
	if items[0].Seq != 251 || items[0].Message != "m-251" || items[99].Seq != 350 || items[99].Message != "m-350" {
		t.Fatalf("wraparound order = %d/%s .. %d/%s", items[0].Seq, items[0].Message, items[99].Seq, items[99].Message)
	}
	for i := 1; i < len(items); i++ {
		if items[i].Seq != items[i-1].Seq+1 {
			t.Fatalf("snapshot not ordered at %d: %d after %d", i, items[i].Seq, items[i-1].Seq)
		}
	}
	if got := ring.Snapshot(Query{Limit: 3}); len(got) != 3 || got[0].Seq != 348 || got[2].Seq != 350 {
		t.Fatalf("limit snapshot = %+v", got)
	}
	since := int64(347)
	if got := ring.Snapshot(Query{SinceSeq: &since}); len(got) != 3 || got[0].Seq != 348 || got[2].Seq != 350 {
		t.Fatalf("since snapshot = %+v", got)
	}
}

func TestRingConcurrentAppendSnapshot(t *testing.T) {
	ring := New(100)
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := range 250 {
				ring.Append(Entry{Logger: "app", Message: "w" + strconv.Itoa(worker) + "-" + strconv.Itoa(i)})
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 100 {
				items := ring.Snapshot(Query{Limit: 10})
				for i := 1; i < len(items); i++ {
					if items[i].Seq <= items[i-1].Seq {
						t.Errorf("snapshot order broken: %d after %d", items[i].Seq, items[i-1].Seq)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if ring.LatestSeq() != 1000 {
		t.Fatalf("latest seq = %d, want 1000", ring.LatestSeq())
	}
}

func BenchmarkRingAppendFull(b *testing.B) {
	ring := New(DefaultCapacity)
	for i := range DefaultCapacity {
		ring.Append(Entry{Logger: "app", Message: "fill-" + strconv.Itoa(i)})
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		ring.Append(Entry{Logger: "app", Message: "event"})
	}
}

func BenchmarkRingSnapshotFull(b *testing.B) {
	ring := New(DefaultCapacity)
	for i := range DefaultCapacity {
		ring.Append(Entry{Logger: "app", Message: "fill-" + strconv.Itoa(i)})
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = ring.Snapshot(Query{Limit: 200})
	}
}

type handlerFunc func(context.Context, slog.Record) error

func (f handlerFunc) Enabled(context.Context, slog.Level) bool { return true }
func (f handlerFunc) Handle(ctx context.Context, rec slog.Record) error {
	return f(ctx, rec)
}
func (f handlerFunc) WithAttrs([]slog.Attr) slog.Handler { return f }
func (f handlerFunc) WithGroup(string) slog.Handler      { return f }
