package write

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/payload"
)

type writeBoundaryCounter struct {
	series []map[string]string
}

func (c *writeBoundaryCounter) IncLabeled(_ string, labels map[string]string, _ float64) {
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
	}
	c.series = append(c.series, copied)
}

func TestWritePayloadBoundaryObservation(t *testing.T) {
	const sentinel = "write-note-must-not-leak-535353"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	counter := &writeBoundaryCounter{}
	obs := payload.NewObserver(logger, counter)
	env := newTestEnv(t, WithPayloadObserver(obs))

	req := txCreatePayload()
	req["note"] = sentinel
	env.createTx("obs-key", req)

	if len(counter.series) == 0 {
		t.Fatal("write boundary did not record any metric")
	}
	for _, labels := range counter.series {
		if labels["op"] != payload.OpWrite || labels["mode"] != string(payload.ModePlaintext) ||
			labels["envelope_version"] != "1" || labels["result"] != string(payload.ResultOK) {
			t.Fatalf("unexpected write boundary labels: %v", labels)
		}
	}
	logsText := logs.String()
	if strings.Contains(logsText, sentinel) {
		t.Fatalf("payload content leaked into logs: %s", logsText)
	}
	if !strings.Contains(logsText, "op=write") || !strings.Contains(logsText, "result=ok") {
		t.Fatalf("write boundary log missing bounded fields: %s", logsText)
	}
}
