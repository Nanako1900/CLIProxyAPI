package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

type authFilesRPMTestExecutor struct{}

func (*authFilesRPMTestExecutor) Identifier() string { return "codex" }
func (*authFilesRPMTestExecutor) Execute(_ context.Context, a *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(a.ID)}, nil
}
func (*authFilesRPMTestExecutor) ExecuteStream(_ context.Context, a *coreauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(a.ID)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}
func (*authFilesRPMTestExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}
func (*authFilesRPMTestExecutor) CountTokens(ctx context.Context, a *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return (&authFilesRPMTestExecutor{}).Execute(ctx, a, req, opts)
}
func (*authFilesRPMTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func TestListAuthFilesV8ExposesLiveRuntimeMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	t.Cleanup(manager.StopAutoRefresh)
	manager.RegisterExecutor(&authFilesRPMTestExecutor{})

	enabled := true
	authDir := t.TempDir()
	pooledPath := filepath.Join(authDir, "codex-pooled.json")
	freePath := filepath.Join(authDir, "codex-free.json")
	for _, path := range []string{pooledPath, freePath} {
		if err := os.WriteFile(path, []byte(`{"type":"codex"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pooled := &coreauth.Auth{
		ID:         "codex-pooled.json",
		FileName:   "codex-pooled.json",
		Provider:   "codex",
		PoolID:     "gpt-pool",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"path": pooledPath},
		Metadata:   map[string]any{"pool_id": "gpt-pool"},
	}
	unpooled := &coreauth.Auth{
		ID:         "codex-free.json",
		FileName:   "codex-free.json",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"path": freePath},
	}
	for _, a := range []*coreauth.Auth{pooled, unpooled} {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.4", Object: "model"}})
		id := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	policy := config.PoolPolicy{
		RulePreset:      config.PoolRulePresetGPTRPMGuard,
		UnlistedMembers: "disabled",
		Selection:       config.PoolSelectionPolicy{Algorithm: "round-robin"},
		Affinity:        config.PoolAffinityPolicy{TTL: "1h", RebindOn: "quota"},
		Retry:           config.PoolRetryPolicy{MaxAttemptsTotal: 10, MaxAcquireWait: "0s"},
		RateLimit:       config.PoolRateLimitPolicy{PerAccountRPM: 2, MaxQueued: 0, MaxWait: "0s"},
		Tiers: []config.PoolTier{{
			ID:       "tier-1",
			Priority: 100,
			Members:  []config.PoolTierMember{{CredentialRef: coreauth.PoolCredentialRef(pooled), Weight: 1}},
		}},
	}
	cfg := &config.Config{
		AuthDir: authDir,
		SDKConfig: config.SDKConfig{
			AccountPools: config.AccountPoolsConfig{
				Enabled: true,
				Pools: []config.AccountPool{{
					ID:      "gpt-pool",
					Name:    "GPT Pool",
					Enabled: &enabled,
					Scheduling: &config.PoolScheduling{
						SchemaVersion:  1,
						InstanceID:     "inst-gpt",
						Revision:       1,
						PolicyRevision: 1,
						ActivePolicy:   policy,
						Experiment:     config.PoolExperiment{Mode: "off"},
					},
				}},
			},
			PoolClients: []config.PoolClient{{ID: "c1", APIKey: "k1", AllowedPools: []string{"*"}}},
		},
	}
	manager.SetConfig(cfg)

	// Drive 2 requests on pooled Codex account (reaches 2/2 RPM cap, producing rpm_reset_seconds > 0).
	poolCtx := pool.WithScope(context.Background(), pool.Scope{ID: "gpt-pool", Provider: "config-inline", Principal: "k1"})
	for range 2 {
		if _, err := manager.Execute(poolCtx, []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5.4"}, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("pooled execute failed: %v", err)
		}
	}

	h := NewHandlerWithoutConfigFilePath(cfg, manager)

	// Check v8 credentials list (both full and paginated).
	for _, query := range []string{"", "?page=1&page_size=10"} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Set(ConfigV8ContextKey, true)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials"+query, nil)
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("v8 query=%q status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		body := rec.Body.Bytes()
		foundPooled := false
		foundUnpooled := false
		ojson.GetBytes(body, "files").ForEach(func(_, item ojson.Result) bool {
			name := item.Get("name").String()
			rt := item.Get("runtime_metrics")
			if !rt.Exists() {
				t.Fatalf("v8 query=%q missing runtime_metrics for %s", query, name)
			}
			switch name {
			case "codex-pooled.json":
				foundPooled = true
				if rt.Get("rpm_used").Int() != 2 || rt.Get("rpm_limit").Int() != 2 || rt.Get("rpm_reset_seconds").Int() <= 0 {
					t.Fatalf("unexpected pooled runtime_metrics: %s", rt.Raw)
				}
			case "codex-free.json":
				foundUnpooled = true
				if rt.Get("rpm_used").Int() != 0 || rt.Get("rpm_limit").Int() != 0 || rt.Get("in_flight").Int() != 0 {
					t.Fatalf("unexpected unpooled runtime_metrics: %s", rt.Raw)
				}
			}
			return true
		})
		if !foundPooled || !foundUnpooled {
			t.Fatalf("v8 query=%q missing expected files: pooled=%v unpooled=%v body=%s", query, foundPooled, foundUnpooled, string(body))
		}
	}

	// Legacy v0 path must NOT emit runtime_metrics.
	recV0 := httptest.NewRecorder()
	ctxV0, _ := gin.CreateTestContext(recV0)
	ctxV0.Request = httptest.NewRequest(http.MethodGet, "/v0/management/auth-files", nil)
	h.ListAuthFiles(ctxV0)
	if recV0.Code != http.StatusOK {
		t.Fatalf("v0 status=%d body=%s", recV0.Code, recV0.Body.String())
	}
	ojson.GetBytes(recV0.Body.Bytes(), "files").ForEach(func(_, item ojson.Result) bool {
		if item.Get("runtime_metrics").Exists() {
			t.Fatalf("v0 response should not include runtime_metrics: %s", item.Raw)
		}
		return true
	})
}
