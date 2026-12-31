package profile

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildPatchRejectsOversizedProfileJSON(t *testing.T) {
	big := strings.Repeat("x", maxProfileJSONBytes+1)
	for _, field := range []string{"appearance", "ai_config", "github_community"} {
		_, verr := BuildPatch(map[string]any{field: map[string]any{"value": big}})
		if verr == nil || verr.Field != field || !strings.Contains(verr.Message, "too large") {
			t.Fatalf("%s oversized validation = %+v", field, verr)
		}
	}
}

func TestBuildPatchAcceptsLargeAIConfig(t *testing.T) {
	if maxProfileJSONBytes <= 64<<10 {
		t.Fatalf("maxProfileJSONBytes = %d, want above 64KiB", maxProfileJSONBytes)
	}
	padding := strings.Repeat("x", 96<<10)
	aiConfig := map[string]any{
		"providers": []any{map[string]any{
			"id":          "provider-1",
			"savedModels": []any{map[string]any{"id": "model-1", "name": padding}},
			"protocol":    "standardChat",
		}},
		"binding": map[string]any{
			"chatProviderId": "provider-1",
			"chatModelId":    "model-1",
			"textProviderId": "provider-1",
			"textModelId":    "model-1",
		},
		"thinking": map[string]any{
			"thinkingMode":            "followModel",
			"thinkingEffort":          "high",
			"bookkeepingThinkingMode": "off",
		},
	}
	in, verr := BuildPatch(map[string]any{"ai_config": aiConfig})
	if verr != nil || in.AIConfig == nil {
		t.Fatalf("large ai_config validation = %+v", verr)
	}
	encoded, err := json.Marshal(aiConfig)
	if err != nil || len(encoded) <= 64<<10 || len(encoded) >= maxProfileJSONBytes {
		t.Fatalf("large ai_config encoded size = %d err=%v, want (64KiB, %d)", len(encoded), err, maxProfileJSONBytes)
	}
}

func TestBuildPatchRejectsDeeplyNestedProfileJSON(t *testing.T) {
	deep := map[string]any{"leaf": true}
	for range maxProfileJSONDepth {
		deep = map[string]any{"next": deep}
	}
	_, verr := BuildPatch(map[string]any{"appearance": deep})
	if verr == nil || verr.Field != "appearance" || !strings.Contains(verr.Message, "deeply nested") {
		t.Fatalf("deep appearance validation = %+v", verr)
	}
	_, verr = BuildPatch(map[string]any{"ai_config": deep})
	if verr == nil || verr.Field != "ai_config" || !strings.Contains(verr.Message, "deeply nested") {
		t.Fatalf("deep ai_config validation = %+v", verr)
	}
}
