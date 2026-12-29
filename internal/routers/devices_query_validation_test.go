package routers

import (
	"net/http"
	"testing"
)

func TestDevicesQueryValidationUsesQueryLoc(t *testing.T) {
	env := newAuthTestEnv(t, nil, nil)
	reg := registerUser(t, env.app, "devices-query@example.com", "app")
	token := reg["access_token"].(string)
	for _, tc := range []struct {
		path, field string
	}{
		{"/api/v1/devices?view=bogus", "view"},
		{"/api/v1/devices?active_within_days=-1", "active_within_days"},
	} {
		status, body, raw := authRequest(t, env.app, http.MethodGet, tc.path, nil, bearer(token))
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d raw=%s", tc.path, status, raw)
		}
		validation, _ := body["validation"].([]any)
		if len(validation) == 0 {
			t.Fatalf("%s missing validation details: %s", tc.path, raw)
		}
		first, _ := validation[0].(map[string]any)
		loc, _ := first["loc"].([]any)
		if len(loc) != 2 || loc[0] != "query" || loc[1] != tc.field {
			t.Fatalf("%s loc=%v want [query %s]", tc.path, loc, tc.field)
		}
	}
}
