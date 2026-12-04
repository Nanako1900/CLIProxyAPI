package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accounting"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestAccountUsageEndToEndAndAccessControl(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	authPath := filepath.Join(authDir, "claude-main.json")
	if errWrite := os.WriteFile(authPath, []byte(`{"type":"claude","email":"dev@example.com"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	addedAt := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	manager := coreauth.NewManager(nil, nil, nil)
	authRecord := &coreauth.Auth{
		ID:         "claude-main.json",
		FileName:   "claude-main.json",
		Provider:   "claude",
		Label:      "claude-main.json",
		PoolID:     "pool-max",
		ProxyURL:   "socks5://secretuser:secretpass@198.51.100.42:1080",
		Status:     coreauth.StatusActive,
		CreatedAt:  addedAt,
		UpdatedAt:  addedAt,
		Attributes: map[string]string{"path": authPath},
		Metadata: map[string]any{
			"account_id":      "acct-stable-e2e",
			"email":           "dev@example.com",
			"plan_type":       "claude_max",
			"rate_limit_tier": "default_claude_max_20x",
		},
	}
	if _, errReg := manager.Register(context.Background(), authRecord); errReg != nil {
		t.Fatal(errReg)
	}
	accountKey, accountLabel := accounting.IdentityForAuth(authRecord)

	// Omit UsageAccounting.Enabled to verify accounting is enabled by default.
	cfg := &config.Config{
		AuthDir: authDir,
		UsageAccounting: config.UsageAccountingConfig{
			Pricing: config.UsagePricingConfig{SourceURL: "http://127.0.0.1:1/offline"},
		},
	}
	cfg.RemoteManagement.SecretKey = "configured-for-local-password"
	s := NewServer(cfg, manager, nil, filepath.Join(t.TempDir(), "config.yaml"), WithLocalManagementPassword("test-password"), WithRouterConfigurator(func(engine *gin.Engine, base *handlers.BaseAPIHandler, _ *config.Config) {
		engine.POST("/accounting-test", func(c *gin.Context) {
			ctx, cancel := base.GetContextWithCancel(nil, c, context.Background())
			defer cancel()
			usage.PublishRecord(ctx, usage.Record{
				RequestID:    "http-execution",
				AuthID:       authRecord.ID,
				AuthIndex:    authRecord.Index,
				AccountKey:   accountKey,
				AccountLabel: accountLabel,
				Provider:     "claude",
				Model:        "claude-opus-5-5",
				Detail: usage.Detail{
					Reported:     true,
					InputTokens:  1_000_000,
					OutputTokens: 1_000_000,
				},
			})
			c.Status(http.StatusOK)
		})
	}))
	t.Cleanup(func() {
		if errStop := s.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	})
	request := func(method, path string, body []byte, authorized bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, path, bytes.NewReader(body))
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		req.RemoteAddr = "127.0.0.1:1234"
		if authorized {
			req.Header.Set("Authorization", "Bearer test-password")
		}
		response := httptest.NewRecorder()
		s.engine.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s: status %d, body %s", path, response.Code, response.Body.String())
		}
		return response
	}

	// Before any request, credentials list already includes usage_accounting with 0 spend,
	// durable added_at, and sanitized v8 finance metadata (pool_id, plan_type, proxy_host).
	credBefore := request(http.MethodGet, "/v8/management/credentials", nil, true, 200)
	credBeforeDoc := ojson.NewDoc(credBefore.Body.Bytes())
	if credBeforeDoc.Get("files.0.usage_accounting.currency").String() != "CNY" ||
		credBeforeDoc.Get("files.0.usage_accounting.added_at").String() != addedAt.Format(time.RFC3339) ||
		credBeforeDoc.Get("files.0.usage_accounting.executions").Int() != 0 {
		t.Fatalf("unexpected initial credential usage_accounting: %s", credBefore.Body.String())
	}
	if credBeforeDoc.Get("files.0.pool_id").String() != "pool-max" ||
		credBeforeDoc.Get("files.0.plan_type").String() != "max_20x" ||
		credBeforeDoc.Get("files.0.proxy_host").String() != "198.51.100.42:1080" {
		t.Fatalf("unexpected v8 credential finance metadata: %s", credBefore.Body.String())
	}
	if bytes.Contains(credBefore.Body.Bytes(), []byte("secretuser")) || bytes.Contains(credBefore.Body.Bytes(), []byte("secretpass")) {
		t.Fatalf("proxy credentials leaked in v8 credentials response: %s", credBefore.Body.String())
	}

	request(http.MethodPost, "/accounting-test", nil, false, 200)
	if errProcess := s.usageAccounting.Store().ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}

	// After recording usage, GET /v8/management/credentials reflects accumulated CNY cost directly on the account.
	credAfter := request(http.MethodGet, "/v8/management/credentials", nil, true, 200)
	credAfterDoc := ojson.NewDoc(credAfter.Body.Bytes())
	if credAfterDoc.Get("files.0.usage_accounting.executions").Int() != 1 ||
		credAfterDoc.Get("files.0.usage_accounting.output_tokens").Int() != 1_000_000 ||
		credAfterDoc.Get("files.0.usage_accounting.total_cost").String() != "24.000000000000000000" {
		t.Fatalf("unexpected post-usage credential usage_accounting: %s", credAfter.Body.String())
	}

	const prefix = "/v8/management/observability/usage"
	request(http.MethodGet, prefix+"/accounts", nil, false, 401)
	response := request(http.MethodGet, prefix+"/accounts", nil, true, 200)
	root := ojson.NewDoc(response.Body.Bytes())
	id := root.Get("items.0.account_uid").String()
	if id == "" || root.Get("currency").String() != "CNY" || root.Get("items.0.totals.output_tokens").Int() != 1_000_000 || root.Get("items.0.totals.executions").Int() != 1 {
		t.Fatal(response.Body.String())
	}
	request(http.MethodGet, prefix+"/accounts/"+id, nil, true, 200)
	request(http.MethodGet, prefix+"/accounts/"+id+"/requests", nil, true, 200)
	request(http.MethodGet, prefix+"/accounts/unknown", nil, true, 404)
	request(http.MethodGet, prefix+"/accounts?limit=201", nil, true, 400)
	request(http.MethodGet, prefix+"/accounts?from=bad", nil, true, 400)
	request(http.MethodGet, prefix+"/accounts?from=2026-11-09&to=2026-11-01", nil, true, 400)

	// Test batched daily/hourly rollup endpoint with timezone support.
	dailyResp := request(http.MethodGet, prefix+"/daily?tz=Asia/Shanghai&granularity=day", nil, true, 200)
	dailyDoc := ojson.NewDoc(dailyResp.Body.Bytes())
	if dailyDoc.Get("total").Int() != 1 ||
		dailyDoc.Get("tz").String() != "Asia/Shanghai" ||
		dailyDoc.Get("granularity").String() != "day" ||
		dailyDoc.Get("tz_mode").String() != "events_tz" ||
		dailyDoc.Get("items.0.account_uid").String() != id ||
		dailyDoc.Get("items.0.totals.executions").Int() != 1 {
		t.Fatalf("unexpected daily rollup response: %s", dailyResp.Body.String())
	}
	hourlyResp := request(http.MethodGet, prefix+"/daily?tz=Asia/Shanghai&granularity=hour", nil, true, 200)
	hourlyDoc := ojson.NewDoc(hourlyResp.Body.Bytes())
	if hourlyDoc.Get("total").Int() != 1 || !hourlyDoc.Get("items.0.hour").Exists() {
		t.Fatalf("unexpected hourly rollup response: %s", hourlyResp.Body.String())
	}
	request(http.MethodGet, prefix+"/daily?tz=Invalid/Zone", nil, true, 400)
	request(http.MethodGet, prefix+"/daily?granularity=minute", nil, true, 400)
	request(http.MethodGet, prefix+"/daily?limit=1001", nil, true, 400)

	statusResp := request(http.MethodGet, prefix+"/status", nil, true, 200)
	if ojson.NewDoc(statusResp.Body.Bytes()).Get("currency").String() != "CNY" {
		t.Fatalf("expected CNY currency in status: %s", statusResp.Body.String())
	}

	// Test pushing MeowAPI pricing via PUT /v8/management/observability/usage/pricing.
	pushPayload := []byte(`{"success":true,"group_ratio":{"GPT Pro号池":0.25},"data":[{"model_name":"gpt-6.2-sol","quota_type":0,"enable_groups":["GPT Pro号池"],"billing_mode":"tiered_expr","billing_expr":"tier(\"standard\", p * 2 + c * 10)"}]}`)
	pushResp := request(http.MethodPut, prefix+"/pricing", pushPayload, true, 200)
	if ojson.NewDoc(pushResp.Body.Bytes()).Get("price_source").String() != "api:push" {
		t.Fatalf("unexpected pricing push response: %s", pushResp.Body.String())
	}

	dashboard := request(http.MethodGet, "/usage.html", nil, false, 200)
	if dashboard.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("dashboard missing CSP")
	}
}
