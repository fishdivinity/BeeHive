package sync

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
)

type syncBoundaryCounter struct {
	series []map[string]string
}

func (c *syncBoundaryCounter) IncLabeled(_ string, labels map[string]string, _ float64) {
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
	}
	c.series = append(c.series, copied)
}

func TestSyncPayloadBoundaryObservation(t *testing.T) {
	const sentinel = "note-must-not-leak-424242"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	counter := &syncBoundaryCounter{}
	obs := payload.NewObserver(logger, counter)

	env := newTestEnv(t)
	eng, err := New(env.store, WithClock(func() time.Time { return env.now }), WithPayloadObserver(obs))
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	env.engine = eng
	env.push("d1", txChange("L1", "tx-obs", ActionUpsert,
		env.now.Add(-time.Second).Format(time.RFC3339), map[string]any{
			"syncId": "tx-obs", "type": "expense", "amount": 9.5,
			"happenedAt": env.now.Add(-time.Minute).Format("2006-01-02T15:04:05+00:00"),
			"note":       sentinel,
		}))
	if _, err := env.engine.Pull(env.ctx, PullRequest{UserID: "u1", Since: 0, Limit: 100}); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if _, err := env.engine.decodePayload([]byte("{bad")); err == nil {
		t.Fatal("malformed decode must fail")
	}

	ops := map[string]string{}
	for _, labels := range counter.series {
		if labels["mode"] != string(payload.ModePlaintext) || labels["envelope_version"] != "1" {
			t.Fatalf("unexpected labels: %v", labels)
		}
		ops[labels["op"]] = labels["result"]
	}
	if ops[payload.OpSyncEncode] != string(payload.ResultOK) {
		t.Fatalf("sync encode result = %q, want ok", ops[payload.OpSyncEncode])
	}
	if ops[payload.OpSyncDecode] != string(payload.ResultInvalid) {
		t.Fatalf("sync decode result = %q, want invalid (last decode)", ops[payload.OpSyncDecode])
	}
	logsText := logs.String()
	if strings.Contains(logsText, sentinel) {
		t.Fatalf("payload content leaked into logs: %s", logsText)
	}
	if !strings.Contains(logsText, "op=sync_encode") || !strings.Contains(logsText, "result=invalid") {
		t.Fatalf("boundary log missing bounded fields: %s", logsText)
	}
}
