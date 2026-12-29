package profile

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
)

// TestReadPathsUseReadPoolWhileWriteHeld 证明资料读取与 MCP 调用历史不占用唯一写连接：
// 写事务一直持有写锁未提交时，两个纯读接口仍能在读池完成，并且保持用户隔离。
func TestReadPathsUseReadPoolWhileWriteHeld(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	uid, other := e.users["u1"], e.users["u2"]

	if _, err := e.svc.Update(ctx, uid, "u1@example.com", &PatchInput{DisplayName: new("Alice")}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	if err := e.st.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO mcp_call_logs
			(id,user_id,pat_id,pat_prefix,pat_name,tool_name,status,error_message,args_summary,duration_ms,client_ip,called_at)
			VALUES (1,?,NULL,NULL,NULL,'add_tx','ok',NULL,NULL,5,NULL,'2026-06-01 10:00:00.000000')`, uid)
		return err
	}); err != nil {
		t.Fatalf("seed mcp call: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	writeDone := make(chan error, 1)
	var once sync.Once
	releaseWrite := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseWrite)
	go func() {
		writeDone <- e.st.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE user_profiles SET display_name = display_name WHERE user_id = ?`, uid); err != nil {
				return err
			}
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-writeDone:
		t.Fatalf("write transaction ended before reads: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not start")
	}

	t.Run("Get", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		p, err := e.svc.Get(callCtx, uid, "u1@example.com")
		if err != nil {
			t.Fatalf("Get while write held: %v", err)
		}
		if p == nil || p.DisplayName == nil || *p.DisplayName != "Alice" || p.Email != "u1@example.com" {
			t.Fatalf("profile = %+v", p)
		}
	})

	t.Run("ListMCPCalls", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		out, err := e.svc.ListMCPCalls(callCtx, uid, MCPCallFilter{Limit: 50})
		if err != nil {
			t.Fatalf("ListMCPCalls while write held: %v", err)
		}
		if out == nil || out.Total != 1 || len(out.Items) != 1 || out.Items[0].ID != 1 || out.Items[0].ToolName != "add_tx" {
			t.Fatalf("mcp calls = %+v", out)
		}
		otherOut, err := e.svc.ListMCPCalls(callCtx, other, MCPCallFilter{Limit: 50})
		if err != nil || otherOut == nil || otherOut.Total != 0 || len(otherOut.Items) != 0 {
			t.Fatalf("other user's mcp calls = %+v err=%v", otherOut, err)
		}
	})

	releaseWrite()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write transaction failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("write transaction did not finish after release")
	}
}
