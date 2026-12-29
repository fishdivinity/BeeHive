package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

func TestLegacyApp40PushAcceptsOverEightMiB(t *testing.T) {
	env := newSyncTestEnv(t, filepath.Join(t.TempDir(), "sync-legacy-push.db"))
	token, deviceID := syncRegister(t, env.app, "legacy-push@example.com", "app")

	const batchSize = 500
	noteBody := strings.Repeat("旧版未分片增量推送备注：超市采购明细与家庭日常开销记录；", 240)
	changes := make([]any, 0, batchSize)
	for i := range batchSize {
		txID := fmt.Sprintf("legacy-tx-%03d", i)
		changes = append(changes, map[string]any{
			"operation_id":   fmt.Sprintf("legacy-op-%03d", i),
			"ledger_id":      "L1",
			"entity_type":    "transaction",
			"entity_sync_id": txID,
			"action":         "upsert",
			"payload": map[string]any{
				"syncId":            txID,
				"type":              "expense",
				"amount":            10.0 + float64(i),
				"happenedAt":        tsAt(env.now, -time.Duration(i+1)*time.Second),
				"note":              fmt.Sprintf("%03d:%s", i, noteBody),
				"excludeFromStats":  false,
				"excludeFromBudget": false,
				"attachments":       []any{},
				"tags":              "旧版,离线积压",
				"tagIds":            []string{fmt.Sprintf("legacy-tag-%03d", i)},
			},
			"updated_at": tsAt(env.now, -time.Second),
		})
	}
	rawBody, err := json.Marshal(map[string]any{
		"device_id":      deviceID,
		"return_results": false,
		"changes":        changes,
	})
	if err != nil {
		t.Fatalf("marshal legacy push: %v", err)
	}
	if len(rawBody) <= httpx.SyncPushBodyLimit || len(rawBody) > httpx.LegacyApp40PushBodyLimit {
		t.Fatalf("legacy body = %d bytes, want (%d, %d]", len(rawBody), httpx.SyncPushBodyLimit, httpx.LegacyApp40PushBodyLimit)
	}
	t.Logf("legacy sync push body = %d bytes across %d changes", len(rawBody), batchSize)

	addr := startSyncPushLimitListener(t, env.app)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://"+addr+"/api/v1/sync/push", bytes.NewReader(rawBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-BeeCount-App-Version", "4.0.1")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("legacy push request: %v", err)
	}
	rawResp, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read legacy push response: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy push = %d %.300s, want 200 (body=%d bytes)", resp.StatusCode, rawResp, len(rawBody))
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		t.Fatalf("decode legacy push response: %v raw=%.200s", err, rawResp)
	}
	if parsed["accepted"] != float64(batchSize) || parsed["rejected"] != float64(0) {
		t.Fatalf("legacy push counts = accepted %v rejected %v, want %d/0",
			parsed["accepted"], parsed["rejected"], batchSize)
	}
	if n := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM read_tx_projection`); n != batchSize {
		t.Fatalf("legacy projected transactions = %d, want %d", n, batchSize)
	}
	if n := syncPushLimitScalar(t, env, `SELECT COUNT(*) FROM change_log WHERE entity_type = 'transaction'`); n != batchSize {
		t.Fatalf("legacy transaction changes = %d, want %d", n, batchSize)
	}
}
