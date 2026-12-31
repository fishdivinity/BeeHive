package routers

import "testing"

func TestDefaultVersionPolicyMatchesUpstream1131(t *testing.T) {
	policy := VersionPolicy{}.normalized()
	if policy.CloudVersion != "1.13.1" || policy.MinAppVersion != "4.0.0" || policy.RecommendedAppVersion != "4.3.0" {
		t.Fatalf("default version policy = %+v, want 1.13.1 / 4.0.0 / 4.3.0", policy)
	}
	if !isVersionBelow("4.1.1 306", policy.RecommendedAppVersion) {
		t.Fatalf("4.1.1 should be below recommended app version %s", policy.RecommendedAppVersion)
	}
	if isVersionBelow("4.1.1 306", policy.MinAppVersion) {
		t.Fatalf("4.1.1 must not be below minimum app version %s", policy.MinAppVersion)
	}
	if isVersionBelow("1.13.1", policy.CloudVersion) {
		t.Fatalf("1.13.1 cloud must satisfy default compatibility version %s", policy.CloudVersion)
	}
}

func TestVersionPolicyIgnoresEnvironmentOverrides(t *testing.T) {
	t.Setenv("MIN_APP_VERSION", "9.9.9")
	t.Setenv("RECOMMENDED_APP_VERSION", "9.9.9")
	policy := LoadVersionPolicy()
	if policy.MinAppVersion != "4.0.0" || policy.RecommendedAppVersion != "4.3.0" || policy.CloudVersion != "1.13.1" {
		t.Fatalf("environment changed version policy: %+v", policy)
	}
}
