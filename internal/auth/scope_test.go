package auth

import (
	"strings"
	"testing"
)

func TestScopeConstantsMatchUpstream(t *testing.T) {
	got := map[string]string{
		"app_write": ScopeAppWrite,
		"web_read":  ScopeWebRead,
		"web_write": ScopeWebWrite,
		"ops_write": ScopeOpsWrite,
		"mcp:read":  ScopeMCPRead,
		"mcp:write": ScopeMCPWrite,
	}
	for want, actual := range got {
		if actual != want {
			t.Errorf("scope constant = %q, want %q", actual, want)
		}
	}
	if ClientTypeApp != "app" || ClientTypeWeb != "web" {
		t.Errorf("client types = %q/%q", ClientTypeApp, ClientTypeWeb)
	}
}

func TestResolveScopes(t *testing.T) {
	cases := []struct {
		clientType string
		want       string
	}{
		{ClientTypeWeb, "web_read,web_write,ops_write"},
		{ClientTypeApp, "app_write"},
		{"", "app_write"},
		{"mobile", "app_write"},
		{"Web", "app_write"},
		{"WEB", "app_write"},
		{" web ", "app_write"},
	}
	for _, tc := range cases {
		got := ResolveScopes(tc.clientType)
		if strings.Join(got, ",") != tc.want {
			t.Errorf("ResolveScopes(%q) = %v, want %q", tc.clientType, got, tc.want)
		}
	}
	first := ResolveScopes(ClientTypeWeb)
	first[0] = "mutated"
	second := ResolveScopes(ClientTypeWeb)
	if second[0] != ScopeWebRead {
		t.Fatalf("ResolveScopes leaked mutable shared slice: %v", second)
	}
}

func TestNormalizeScopes(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"nil", nil, ""},
		{"empty", []string{}, ""},
		{"drops empties", []string{"", ScopeAppWrite, ""}, "app_write"},
		{"dedupes preserving first order", []string{ScopeWebWrite, ScopeAppWrite, ScopeWebWrite, ScopeWebRead}, "web_write,app_write,web_read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := NormalizeScopes(tc.in)
			if out == nil {
				t.Fatal("NormalizeScopes returned nil slice")
			}
			if got := strings.Join(out, ","); got != tc.want {
				t.Fatalf("NormalizeScopes = %q, want %q", got, tc.want)
			}
		})
	}
	input := []string{ScopeAppWrite, ScopeWebRead}
	_ = NormalizeScopes(input)
	if input[0] != ScopeAppWrite || input[1] != ScopeWebRead {
		t.Fatalf("NormalizeScopes mutated input: %v", input)
	}
}

func TestScopeSetSemantics(t *testing.T) {
	app := NewScopeSet([]string{ScopeAppWrite})
	web := NewScopeSet(ResolveScopes(ClientTypeWeb))
	mixed := NewScopeSet([]string{ScopeWebRead, "", ScopeWebWrite, ScopeAppWrite})

	cases := []struct {
		name    string
		set     ScopeSet
		scope   string
		wantHas bool
	}{
		{"app has app_write", app, ScopeAppWrite, true},
		{"app lacks web_read", app, ScopeWebRead, false},
		{"web lacks app_write", web, ScopeAppWrite, false},
		{"web has ops_write", web, ScopeOpsWrite, true},
		{"mixed has web_read", mixed, ScopeWebRead, true},
		{"mixed has app_write", mixed, ScopeAppWrite, true},
		{"unknown scope", web, "admin", false},
		{"empty scope", NewScopeSet([]string{""}), "", false},
		{"nil set", nil, ScopeAppWrite, false},
	}
	for _, tc := range cases {
		if got := tc.set.Has(tc.scope); got != tc.wantHas {
			t.Errorf("%s: Has(%q) = %v, want %v", tc.name, tc.scope, got, tc.wantHas)
		}
	}

	// 契约里的 any(app_write,web_write) 只要求候选交集非空；all(web_read,app_write) 要求同时持有。
	allCases := []struct {
		name     string
		set      ScopeSet
		required []string
		wantAll  bool
		wantAny  bool
	}{
		{"app vs any(app_write,web_write)", app, []string{ScopeAppWrite, ScopeWebWrite}, false, true},
		{"app vs all(web_read,app_write)", app, []string{ScopeWebRead, ScopeAppWrite}, false, true},
		{"app vs web_write only", app, []string{ScopeWebWrite}, false, false},
		{"web vs any(app_write,web_write)", web, []string{ScopeAppWrite, ScopeWebWrite}, false, true},
		{"web vs all(app_write,web_write)", web, []string{ScopeAppWrite, ScopeWebWrite}, false, true},
		{"web vs all(web_read,ops_write)", web, []string{ScopeWebRead, ScopeOpsWrite}, true, true},
		{"mixed vs all(app_write,web_write)", mixed, []string{ScopeAppWrite, ScopeWebWrite}, true, true},
		{"empty required allows all/any (upstream empty-set rule)", app, nil, true, true},
		{"empty required string never matches", app, []string{""}, false, false},
		{"unknown required never matches", web, []string{"admin"}, false, false},
	}
	for _, tc := range allCases {
		if got := tc.set.AllowsAll(tc.required...); got != tc.wantAll {
			t.Errorf("%s: AllowsAll = %v, want %v", tc.name, got, tc.wantAll)
		}
		if got := tc.set.AllowsAny(tc.required...); got != tc.wantAny {
			t.Errorf("%s: AllowsAny = %v, want %v", tc.name, got, tc.wantAny)
		}
	}
}

func TestSessionClaimsScopeHelpers(t *testing.T) {
	claims := SessionClaims{Scopes: []string{ScopeWebRead, ScopeWebWrite, ScopeOpsWrite}}
	if !claims.HasScope(ScopeWebWrite) || claims.HasScope(ScopeAppWrite) {
		t.Fatalf("HasScope mismatch on %v", claims.Scopes)
	}
	if !claims.AllowsAll(ScopeWebRead, ScopeOpsWrite) {
		t.Fatal("AllowsAll should accept simultaneously held scopes")
	}
	if claims.AllowsAll(ScopeAppWrite, ScopeWebWrite) {
		t.Fatal("AllowsAll must not succeed through any-intersection")
	}
	if !claims.AllowsAny(ScopeAppWrite, ScopeWebWrite) {
		t.Fatal("AllowsAny should accept one matching scope")
	}
	if claims.AllowsAny(ScopeAppWrite) {
		t.Fatal("AllowsAny should reject when disjoint")
	}
}
