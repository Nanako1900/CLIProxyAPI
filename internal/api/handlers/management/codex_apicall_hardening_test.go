package management

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestDetectAPICallProviderIncludesOpenAIAPIHost(t *testing.T) {
	t.Parallel()

	for _, rawURL := range []string{
		"https://api.openai.com/v1/responses",
		"https://API.OPENAI.COM./v1/models",
		"https://chatgpt.com/backend-api/wham/usage",
		"https://auth.openai.com/oauth/token",
	} {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("parse %q: %v", rawURL, err)
		}
		if got := detectAPICallProvider(parsed, nil); got != "codex" {
			t.Fatalf("detectAPICallProvider(%q) = %q, want codex", rawURL, got)
		}
	}
}

func TestAPICallCodexStripsBrowserHeadersAndSuppressesBrowserUA(t *testing.T) {
	t.Parallel()

	var captured http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	codexAuth := &coreauth.Auth{
		ID:       "codex-browser-strip@example.com.json",
		Provider: "codex",
		Metadata: map[string]any{"access_token": "tok-1"},
	}
	if _, err := manager.Register(context.Background(), codexAuth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	authIndex := codexAuth.EnsureIndex()

	h := &Handler{
		cfg:         &config.Config{},
		authManager: manager,
	}
	router := gin.New()
	router.POST("/", h.APICall)

	body, _ := json.Marshal(map[string]any{
		"authIndex": authIndex,
		"method":    "GET",
		"url":       upstream.URL + "/backend-api/wham/usage",
		"header": map[string]string{
			"Authorization":  "Bearer $TOKEN$",
			"User-Agent":     "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
			"Referer":        "https://panel.internal/accounts",
			"Origin":         "https://panel.internal",
			"Sec-Fetch-Site": "same-origin",
			"Sec-Ch-Ua":      `"Chromium";v="134"`,
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	for _, forbidden := range []string{"Referer", "Origin", "Sec-Fetch-Site", "Sec-Ch-Ua", "User-Agent"} {
		if got := captured.Get(forbidden); got != "" {
			t.Fatalf("expected %s stripped, got %q", forbidden, got)
		}
	}
}

func TestAPICallInvalidAuthProxyFailsClosedInsteadOfGlobalFallback(t *testing.T) {
	t.Parallel()

	var upstreamHit atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	codexAuth := &coreauth.Auth{
		ID:       "codex-bad-proxy@example.com.json",
		Provider: "codex",
		ProxyURL: "bad-scheme://127.0.0.1:9999",
		Metadata: map[string]any{"access_token": "tok-1"},
	}
	if _, err := manager.Register(context.Background(), codexAuth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	authIndex := codexAuth.EnsureIndex()

	h := &Handler{
		cfg: &config.Config{
			SDKConfig: sdkconfig.SDKConfig{ProxyURL: "direct"},
		},
		authManager: manager,
	}
	router := gin.New()
	router.POST("/", h.APICall)

	body, _ := json.Marshal(map[string]any{
		"authIndex": authIndex,
		"method":    "GET",
		"url":       upstream.URL + "/probe",
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (fail-closed on invalid auth.ProxyURL); body=%s", rec.Code, rec.Body.String())
	}
	if upstreamHit.Load() {
		t.Fatal("upstream contacted via global direct fallback despite invalid auth.ProxyURL")
	}
}

func TestApplyAuthFileHeadersPatchCaseInsensitive(t *testing.T) {
	t.Parallel()

	auth := &coreauth.Auth{
		Metadata: map[string]any{
			"headers": map[string]any{
				"User-Agent": "old-ua",
				"X-Keep":     "1",
			},
		},
	}

	// Lowercase update replaces Title-Case key without leaving duplicates.
	applyAuthFileHeadersPatch(auth, map[string]any{"user-agent": "new-ua"})
	got := coreauth.ExtractCustomHeadersFromMetadata(auth.Metadata)
	if len(got) != 2 || got["user-agent"] != "new-ua" || got["User-Agent"] != "" {
		t.Fatalf("unexpected headers after case-insensitive replace: %#v", got)
	}

	// Uppercase empty value deletes lowercase key.
	applyAuthFileHeadersPatch(auth, map[string]any{"USER-AGENT": ""})
	got = coreauth.ExtractCustomHeadersFromMetadata(auth.Metadata)
	if len(got) != 1 || got["X-Keep"] != "1" {
		t.Fatalf("unexpected headers after case-insensitive delete: %#v", got)
	}
}
