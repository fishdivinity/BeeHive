package routers

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/fishdivinity/beehive/internal/store"
)

// TestBuildComposesFullRuntimeWithoutInjection 验证统一的组合根：
// 只给 Config + Store，Build 就构造出 auth、hub、
// rate proxy/read/write、RAG、admin、MCP、image cache 与附件 GC 循环，
// 并通过 OnRuntime 报告它们。
func TestBuildComposesFullRuntimeWithoutInjection(t *testing.T) {
	ctx := context.Background()
	cfg := writeTestConfig(t)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "compose.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var runtime Runtime
	app, _, err := Build(Options{
		Config:    cfg,
		Store:     st,
		OnRuntime: func(rt Runtime) { runtime = rt },
		Probes: Probes{
			Config:        cfg,
			VersionPolicy: LoadVersionPolicy(),
		},
	})
	if err != nil {
		t.Fatalf("Build from Config+Store: %v", err)
	}
	if runtime.Auth == nil || runtime.Hub == nil || runtime.Read == nil || runtime.Write == nil ||
		runtime.RAG == nil || runtime.Admin == nil || runtime.MCP == nil ||
		runtime.ImageCache == nil || runtime.GCLoop == nil {
		t.Fatalf("runtime missing parts: %+v", runtime)
	}
	if runtime.Auth.st != st {
		t.Fatal("runtime auth does not use the injected store")
	}
	if runtime.Hub.limits != WSHubLimitsForConfig(cfg) {
		t.Fatalf("runtime hub limits = %+v, want config limits", runtime.Hub.limits)
	}

	// 组合出的依赖图提供 auth、probe、read 与 write 路由。
	if status, body, raw := authRequest(t, app, http.MethodGet, "/ready", nil, nil); status != http.StatusOK || body["status"] != "ready" {
		t.Fatalf("GET /ready = %d %s", status, raw)
	}
	if status, body, raw := authRequest(t, app, http.MethodGet, "/api/v1/version", nil, nil); status != http.StatusOK || body["version"] == "" {
		t.Fatalf("GET /version = %d %s", status, raw)
	}
	token, _ := syncRegister(t, app, "compose@example.com", "web")
	status, parsed, raw := authRequest(t, app, http.MethodPost, "/api/v1/write/ledgers", map[string]any{
		"ledger_id": "COMPOSE1", "ledger_name": "Compose", "currency": "CNY", "month_start_day": 1,
	}, bearer(token))
	if status != http.StatusOK {
		t.Fatalf("create ledger through composed write service = %d %s", status, raw)
	}
	if parsed["ledger_id"] != "COMPOSE1" {
		t.Fatalf("create ledger body = %v", parsed)
	}
}

func TestBuildRequiresStoreWhenAuthMissing(t *testing.T) {
	if _, _, err := Build(Options{Config: writeTestConfig(t)}); err == nil {
		t.Fatal("Build without Auth or Store must fail")
	}
}
