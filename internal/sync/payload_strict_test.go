package sync

import "testing"

func TestDecodePayloadRejectsTrailingValueAndAllowsEmpty(t *testing.T) {
	env := newTestEnv(t)
	if _, err := env.engine.decodePayload([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("payload with trailing JSON value should be rejected")
	}
	fields, err := env.engine.decodePayload(nil)
	if err != nil || len(fields) != 0 {
		t.Fatalf("empty payload = %v err=%v", fields, err)
	}
	fields, err = env.engine.decodePayload([]byte(`{"a":1}`))
	if err != nil || fields["a"] == nil {
		t.Fatalf("valid payload = %v err=%v", fields, err)
	}
}
