package routers

import (
	"net/http"
	"testing"
)

func TestSharedInviteShareURLFollowsRequestOrigin(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	ownerToken, _ := env.register("origin@example.com", "web")
	env.createLedger(ownerToken, "L01", "Origin", "CNY", 1)

	send := func(method, path, proto, host string, body any) (int, map[string]any, []byte) {
		t.Helper()
		return authRequest(t, env.app, method, path, body, map[string]string{
			"Authorization":     "Bearer " + ownerToken,
			"X-Forwarded-Proto": proto,
			"X-Forwarded-Host":  host,
		})
	}

	status, created, raw := send(http.MethodPost, "/api/v1/ledgers/L01/invites", "https", "first.example.test", map[string]any{})
	if status != http.StatusCreated {
		t.Fatalf("create invite: status=%d body=%s", status, raw)
	}
	code, _ := created["code"].(string)
	if code == "" {
		t.Fatalf("create invite missing code: %s", raw)
	}
	want := "https://first.example.test/invite/" + code
	if created["share_url"] != want {
		t.Fatalf("create share_url = %v，期望 %s", created["share_url"], want)
	}

	status, _, raw = send(http.MethodGet, "/api/v1/ledgers/L01/invites", "https", "second.example.test", nil)
	if status != http.StatusOK {
		t.Fatalf("list invites: status=%d body=%s", status, raw)
	}
	items := sharedArray(t, raw)
	if len(items) != 1 {
		t.Fatalf("list invites len=%d body=%s", len(items), raw)
	}
	want = "https://second.example.test/invite/" + code
	if items[0]["share_url"] != want {
		t.Fatalf("list share_url = %v，期望 %s", items[0]["share_url"], want)
	}
}
