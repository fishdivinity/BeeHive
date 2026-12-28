package routers

import (
	"encoding/json"
	"testing"
)

func TestParseDTOBoolPydanticLax(t *testing.T) {
	good := map[string]bool{
		"true": true, `"true"`: true, `"YES"`: true, `"on"`: true, `"1"`: true, `"t"`: true,
		"false": false, `"false"`: false, `"NO"`: false, `"off"`: false, `"0"`: false, `"f"`: false,
		"1": true, "0": false, "1.0": true, "0.0": false, "-0.0": false, "1e0": true, "1.00": true,
	}
	for raw, want := range good {
		got, err := parseDTOBool(json.RawMessage(raw), "flag", fieldSpec{}, true)
		if err != nil {
			t.Fatalf("parseDTOBool(%s) error: %+v", raw, err)
		}
		if got != want {
			t.Fatalf("parseDTOBool(%s) = %v want %v", raw, got, want)
		}
	}
	bad := []string{`" yes "`, `"on "`, `"1.0"`, `""`, `"2"`, `"1_0"`, `"maybe"`, `2`, `-1`, `1.5`, `2.0`, `1e2`, `[]`, `{}`}
	for _, raw := range bad {
		if _, err := parseDTOBool(json.RawMessage(raw), "flag", fieldSpec{}, true); err == nil {
			t.Fatalf("parseDTOBool(%s) should be rejected", raw)
		}
	}
	if v, err := parseDTOBool(json.RawMessage(`null`), "flag", fieldSpec{}, true); err != nil || v != nil {
		t.Fatalf("nullable null = %v err=%v", v, err)
	}
	if _, err := parseDTOBool(json.RawMessage(`null`), "flag", fieldSpec{}, false); err == nil {
		t.Fatal("non-nullable null should fail")
	}
}
