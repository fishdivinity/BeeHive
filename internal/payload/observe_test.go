package payload

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

type metricCall struct {
	name   string
	labels map[string]string
}

type recordingCounter struct {
	calls []metricCall
}

func (c *recordingCounter) IncLabeled(name string, labels map[string]string, delta float64) {
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
	}
	c.calls = append(c.calls, metricCall{name: name, labels: copied})
}

func TestObserverRecordsOnlyBoundedMetadata(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	counter := &recordingCounter{}
	obs := NewObserver(logger, counter)

	obs.Observe(OpSyncDecode, CurrentInfo(), ResultOK, 1500*time.Microsecond)
	if len(counter.calls) != 1 {
		t.Fatalf("metric calls = %d, want 1", len(counter.calls))
	}
	call := counter.calls[0]
	if call.name != MetricsName {
		t.Fatalf("metric name = %q, want %q", call.name, MetricsName)
	}
	wantLabels := map[string]string{
		"op": OpSyncDecode, "mode": string(ModePlaintext),
		"envelope_version": "1", "result": string(ResultOK),
	}
	if len(call.labels) != len(wantLabels) {
		t.Fatalf("labels = %v, want %v", call.labels, wantLabels)
	}
	for k, want := range wantLabels {
		if call.labels[k] != want {
			t.Fatalf("label %s = %q, want %q", k, call.labels[k], want)
		}
	}
	line := logs.String()
	for _, want := range []string{"op=sync_decode", "mode=plaintext", "envelope_version=1", "result=ok", "duration_ms="} {
		if !strings.Contains(line, want) {
			t.Fatalf("log %q missing %q", line, want)
		}
	}
}

func TestObserverNeverLogsPayloadOrErrorText(t *testing.T) {
	const sentinel = "secret-note-987654"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	counter := &recordingCounter{}
	obs := NewObserver(logger, counter)

	_, err := Identity().Decode([]byte(`{"note":"` + sentinel + `"`))
	if err == nil {
		t.Fatal("expected malformed decode")
	}
	obs.Observe(OpSyncDecode, CurrentInfo(), Classify(err), time.Millisecond)
	stored := errors.New("storage failure for " + sentinel)
	obs.Observe(OpSyncEncode, CurrentInfo(), Classify(stored), time.Millisecond)

	if strings.Contains(logs.String(), sentinel) {
		t.Fatalf("log leaked payload/error content: %s", logs.String())
	}
	for _, call := range counter.calls {
		for _, v := range call.labels {
			if strings.Contains(v, sentinel) {
				t.Fatalf("metric label leaked content: %v", call.labels)
			}
		}
	}
	if counter.calls[0].labels["result"] != string(ResultInvalid) {
		t.Fatalf("malformed result = %q, want invalid", counter.calls[0].labels["result"])
	}
	if counter.calls[1].labels["result"] != string(ResultError) {
		t.Fatalf("storage result = %q, want error", counter.calls[1].labels["result"])
	}
}

func TestNilObserverIsNoop(t *testing.T) {
	var obs *Observer
	obs.Observe(OpWrite, CurrentInfo(), ResultOK, time.Second)
	if NewObserver(nil, nil) != nil {
		t.Fatal("NewObserver(nil, nil) must return nil")
	}
}

func TestObserverRendersPrometheusSeries(t *testing.T) {
	metrics := httpx.NewMetrics()
	NewObserver(nil, metrics).Observe(OpSyncDecode, CurrentInfo(), ResultOK, time.Millisecond)
	got := metrics.RenderPrometheus()
	want := `beehive_payload_operations_total{envelope_version="1",mode="plaintext",op="sync_decode",result="ok"} 1`
	if !strings.Contains(got, "# TYPE beehive_payload_operations_total counter") || !strings.Contains(got, want) {
		t.Fatalf("metrics output missing payload series:\n%s", got)
	}
}
