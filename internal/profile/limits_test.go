package profile

import (
	"strings"
	"testing"
)

func TestBuildPatchRejectsOversizedProfileJSON(t *testing.T) {
	big := strings.Repeat("x", maxProfileJSONBytes+1)
	for _, field := range []string{"appearance", "ai_config"} {
		_, verr := BuildPatch(map[string]any{field: map[string]any{"value": big}})
		if verr == nil || verr.Field != field || !strings.Contains(verr.Message, "too large") {
			t.Fatalf("%s oversized validation = %+v", field, verr)
		}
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
