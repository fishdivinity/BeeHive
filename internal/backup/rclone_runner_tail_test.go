package backup

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// 大 stderr 输出（>1 MiB）+ 末尾 TAIL-MARKER / 最终 stats JSON，
// 重复多次验证 reader 先读到 EOF 再 Wait，不丢尾部输出。
func TestRcloneRunnerLargeOutputTailAndTimeout(t *testing.T) {
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "copyto")
	t.Setenv("FAKE_BIG_STDERR", "1")
	t.Setenv("FAKE_EXIT", "0")
	runner := NewRcloneRunner(os.Args[0], "/tmp/conf")
	runner.LogCaptureMaxBytes = 8 << 20
	for i := range 30 {
		var last *Progress
		rc, logText, err := runner.Run(context.Background(), []string{"copyto", "a", "b"}, func(p Progress) {
			pp := p
			last = &pp
		}, 0)
		if err != nil || rc != 0 {
			t.Fatalf("iter %d: rc=%d err=%v", i, rc, err)
		}
		if len(logText) < 1<<20 {
			t.Fatalf("iter %d: captured log only %d bytes", i, len(logText))
		}
		if !strings.Contains(logText, "TAIL-MARKER") || !strings.HasSuffix(strings.TrimSpace(logText), "TAIL-MARKER") {
			t.Fatalf("iter %d: captured log missing tail marker (len=%d)", i, len(logText))
		}
		if last == nil || last.BytesTransferred != 777 || last.BytesTotal != 888 || last.Speed != 9.5 {
			t.Fatalf("iter %d: last progress = %+v", i, last)
		}
	}
	// 非零退出：日志尾部 marker 保留（上层 error_message 取尾部 500 字符）。
	t.Setenv("FAKE_EXIT", "5")
	rc, logText, err := runner.Run(context.Background(), []string{"copyto", "a", "b"}, nil, 0)
	if err != nil || rc != 5 {
		t.Fatalf("failure run rc=%d err=%v", rc, err)
	}
	if !strings.HasSuffix(strings.TrimSpace(logText), "TAIL-MARKER") || !strings.Contains(logText, `"bytes":777`) {
		t.Fatalf("failure log tail = %q", lastRunes(logText, 200))
	}
	// 超时仍返回 ErrRcloneTimeout。
	t.Setenv("FAKE_BIG_STDERR", "")
	t.Setenv("FAKE_SLEEP_MS", "5000")
	_, _, err = runner.Run(context.Background(), []string{"copyto", "a", "b"}, nil, 100*time.Millisecond)
	if !errors.Is(err, ErrRcloneTimeout) {
		t.Fatalf("timeout err = %v, want ErrRcloneTimeout", err)
	}
}

func TestServiceTargetErrorMessageKeepsTailMarker(t *testing.T) {
	env := newBackupTestEnv(t)
	ctx := context.Background()
	env.seedUser("u1", "u1@example.com")
	r := env.createRemote(ctx, "u1", RemoteCreateInput{Name: "plain", BackendType: "local", Config: map[string]string{}})
	sch, err := env.svc.CreateSchedule(ctx, "u1", ScheduleCreateInput{
		Name: "s", CronExpr: "0 4 * * *", RetentionDays: 30, IncludeAttachments: false, Enabled: true, RemoteIDs: []int64{r.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	env.svc.rclone = &realRclone{
		manager:       NewRcloneConfigManager(env.cfg.RcloneConfigPath, os.Args[0]),
		binary:        os.Args[0],
		logCaptureMax: 8 << 20,
	}
	t.Setenv("BEHIVE_FAKE_RCLONE_MODE", "copyto")
	t.Setenv("FAKE_BIG_STDERR", "1")
	t.Setenv("FAKE_EXIT", "5")
	run := env.runNowAndWait("u1", sch.ID)
	if run.Status != "failed" || len(run.Targets) != 1 || run.Targets[0].Status != "failed" {
		t.Fatalf("run = %+v", run)
	}
	msg := run.Targets[0].ErrorMessage
	if msg == nil || !strings.HasSuffix(strings.TrimSpace(*msg), "TAIL-MARKER") ||
		!strings.Contains(*msg, `"bytes":777`) || len([]rune(*msg)) != 500 {
		t.Fatalf("target error_message = %v (len=%d)", msg, func() int {
			if msg == nil {
				return -1
			}
			return len([]rune(*msg))
		}())
	}
}
