package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

// TestSchedulerRetentionRunsOnlyOnTick 验证清理循环不在启动时立即执行，只在 tick 后按
// now-30d 清理；stop 幂等且等待 goroutine 退出。
func TestSchedulerRetentionRunsOnlyOnTick(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ticks := make(chan time.Time, 1)
	type pruneCall struct{ cutoff time.Time }
	calls := make(chan pruneCall, 2)
	stop := StartSchedulers(context.Background(), SchedulerOptions{
		Clock:          func() time.Time { return now },
		RetentionTicks: ticks,
		Prune: func(_ context.Context, cutoff time.Time) (int64, error) {
			calls <- pruneCall{cutoff: cutoff}
			return 1, nil
		},
	})
	defer stop()
	select {
	case call := <-calls:
		t.Fatalf("prune ran at startup: %+v", call)
	case <-time.After(20 * time.Millisecond):
	}
	now = now.Add(time.Hour)
	ticks <- now
	select {
	case call := <-calls:
		if want := now.Add(-DefaultCallLogRetention); !call.cutoff.Equal(want) {
			t.Fatalf("cutoff = %s want %s", call.cutoff, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prune did not run after tick")
	}
	stop()
	stop() // 幂等
	ticks <- now
	select {
	case call := <-calls:
		t.Fatalf("prune ran after stop: %+v", call)
	case <-time.After(20 * time.Millisecond):
	}
}

// TestSchedulerRecurringEnabledAndDisabled 验证 MCP_RECURRING_ENABLED 语义：
// 开启时启动即跑一轮并按 interval 继续；关闭时不启动循环。
func TestSchedulerRecurringEnabledAndDisabled(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ticks := make(chan time.Time, 2)
	calls := make(chan time.Time, 4)
	stop := StartSchedulers(context.Background(), SchedulerOptions{
		Clock:            func() time.Time { return now },
		RecurringEnabled: true,
		RecurringTicks:   ticks,
		RunRecurring:     func(_ context.Context, at time.Time) { calls <- at },
		RetentionTicks:   make(chan time.Time),
	})
	select {
	case at := <-calls:
		if !at.Equal(now) {
			t.Fatalf("startup recurring at = %s want %s", at, now)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recurring did not run at startup when enabled")
	}
	now = now.Add(30 * time.Second)
	ticks <- now
	select {
	case at := <-calls:
		if !at.Equal(now) {
			t.Fatalf("tick recurring at = %s want %s", at, now)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recurring did not run on tick")
	}
	stop()
	ticks <- now
	select {
	case at := <-calls:
		t.Fatalf("recurring ran after stop: %s", at)
	case <-time.After(20 * time.Millisecond):
	}

	disabledTicks := make(chan time.Time, 2)
	disabledCalls := make(chan time.Time, 4)
	stopDisabled := StartSchedulers(context.Background(), SchedulerOptions{
		Clock:            func() time.Time { return now },
		RecurringEnabled: false,
		RecurringTicks:   disabledTicks,
		RunRecurring:     func(_ context.Context, at time.Time) { disabledCalls <- at },
		RetentionTicks:   make(chan time.Time),
	})
	disabledTicks <- now
	select {
	case at := <-disabledCalls:
		t.Fatalf("recurring ran while disabled: %s", at)
	case <-time.After(30 * time.Millisecond):
	}
	stopDisabled()
}

// TestSchedulerPrunesRealStore 用真实 mcp_call_logs 表验证 30 天边界由注入时钟驱动。
func TestSchedulerPrunesRealStore(t *testing.T) {
	env := newProtocolEnv(t, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	insert := func(tool string, at time.Time) {
		if err := env.st.InsertMCPCallLog(context.Background(), store.MCPCallLogRecord{
			UserID: "u1", ToolName: tool, Status: "ok", CalledAt: at,
		}); err != nil {
			t.Fatalf("insert call log: %v", err)
		}
	}
	insert("old", now.Add(-31*24*time.Hour))
	insert("edge", now.Add(-30*24*time.Hour)) // 恰在边界：严格早于 cutoff 才删，保留
	insert("new", now.Add(-time.Hour))
	ticks := make(chan time.Time, 1)
	done := make(chan struct{})
	stop := StartSchedulers(context.Background(), SchedulerOptions{
		Clock:          func() time.Time { return now },
		Store:          env.st,
		RetentionTicks: ticks,
	})
	ticks <- now
	// 轮询直到 old 被删（Prune 在 scheduler goroutine 里异步执行）。
	deadline := time.Now().Add(2 * time.Second)
	for {
		var count int
		if err := env.st.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_call_logs WHERE tool_name='old'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old call log was not pruned")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(done)
	stop()
	rows, err := env.st.DB().QueryContext(context.Background(), `SELECT tool_name FROM mcp_call_logs ORDER BY tool_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var remaining []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		remaining = append(remaining, name)
	}
	if len(remaining) != 2 || remaining[0] != "edge" || remaining[1] != "new" {
		t.Fatalf("remaining call logs = %v want [edge new]", remaining)
	}
}

// TestSchedulerPrunesExpiredStateRecords 验证：使用由 store 提供的
// 默认清理器时，周期性保留期清理会删除过期的工作流状态与
// 导出文件。
func TestSchedulerPrunesExpiredStateRecords(t *testing.T) {
	env := newProtocolEnv(t, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root := stateRetentionExportRoot(t, env)
	stateRetentionInsertRecord(t, env, "sched-plan", "u1", "import_plan", "ready", `{"ready":true}`, now.Add(-8*24*time.Hour))
	stateRetentionInsertRecord(t, env, "sched-export", "u1", "export", "ready",
		`{"row_count":1,"dataset_revision":1,"file_bytes":7}`, now.Add(-48*time.Hour))
	stateRetentionWriteFile(t, filepath.Join(root, "sched-export.csv"), "\ufeffa\r\n", time.Time{})
	ticks := make(chan time.Time, 1)
	stop := StartSchedulers(context.Background(), SchedulerOptions{
		Clock:          func() time.Time { return now },
		Store:          env.st,
		RetentionTicks: ticks,
	})
	ticks <- now
	deadline := time.Now().Add(3 * time.Second)
	for {
		var count int
		if err := env.st.ReadDB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mcp_state_records
			WHERE id IN ('sched-plan', 'sched-export')`).Scan(&count); err != nil {
			stop()
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("expired state records still present: %d", count)
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	if _, err := os.Stat(filepath.Join(root, "sched-export.csv")); !os.IsNotExist(err) {
		t.Fatalf("expired export file still present: %v", err)
	}
}

// TestBodyLimitAndUploadHeadroom 验证 /mcp 请求体上限接口、401 优先于 413、以及 base64 余量公式。
func TestBodyLimitAndUploadHeadroom(t *testing.T) {
	env := newProtocolEnv(t, func(opts *Options) {
		opts.MaxRequestBytes = 512
	})
	srv := httptest.NewServer(env.svc.Handler())
	defer srv.Close()
	client := srv.Client()
	// 超过上限的合法认证请求 → 413 MCP 信封。
	big := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping", "pad": string(make([]byte, 600))}
	resp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, big, nil)
	assertMCPErrorEnvelope(t, resp, http.StatusRequestEntityTooLarge, "Request body too large")
	// 未认证的超大请求仍是 401（鉴权在请求体上限之前）。
	unauth := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", "", big, nil)
	assertMCPErrorEnvelope(t, unauth, http.StatusUnauthorized, "Missing Authorization header")
	// 未超限的请求正常。
	okResp := doRaw(t, client, srv.URL, http.MethodPost, "/mcp", testPATRead, rpcRequest(2, "ping", nil), nil)
	if okResp.status != http.StatusOK {
		t.Fatalf("small request status = %d body=%s", okResp.status, okResp.text())
	}
	// 上限公式：覆盖 64MiB 附件 base64（ceil(64MiB/3)*4 = 89,478,488）+ 1MiB JSON 余量。
	const maxUpload = 64 << 20
	headroom := MaxRequestBytesForUploadLimit(maxUpload)
	base64Len := int64(((maxUpload + 2) / 3) * 4)
	if headroom < base64Len+(1<<20) {
		t.Fatalf("headroom = %d, need >= base64(%d) + 1MiB", headroom, base64Len)
	}
	if DefaultMaxRequestBytes < headroom {
		t.Fatalf("default max request bytes %d < upload headroom %d", DefaultMaxRequestBytes, headroom)
	}
	if got := MaxRequestBytesForUploadLimit(0); got != DefaultMaxRequestBytes {
		t.Fatalf("MaxRequestBytesForUploadLimit(0) = %d", got)
	}
}
