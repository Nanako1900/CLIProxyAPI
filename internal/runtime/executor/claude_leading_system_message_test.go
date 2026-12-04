package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	wantLeadingSystemSnippet = "messages.0: use the top-level 'system' parameter for the initial system prompt; the directive-only form (content: [] with output_config) is accepted at any position"
	wantEmptySystem0Snippet  = "messages.0: system content must contain at least one block"
	wantEmptySystem1Snippet  = "messages.1: system content must contain at least one block"
)

func leadingSystemPayload(model string) []byte {
	return []byte(`{"model":"` + model + `","max_tokens":32,` +
		`"messages":[{"role":"system","content":[{"type":"text","text":"Initial rule"}]},` +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}],` +
		`"metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"account_uuid\":\"\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"}}`)
}

func leadingDirectivePayload(model string) []byte {
	return []byte(`{"model":"` + model + `","max_tokens":32,` +
		`"messages":[{"role":"system","content":[],"output_config":{"effort":"low"}},` +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
}

func assertClaudeSystemMessageRejected(t *testing.T, err error, upstream *midSystemUpstream, wantSnippet string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want rejection containing %q", wantSnippet)
	}
	if upstream.called {
		t.Fatalf("upstream must not be called for a guaranteed rejection; got %s", upstream.body)
	}
	var statusCoder interface{ StatusCode() int }
	if !errors.As(err, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want a 400 status error", err)
	}
	var scoped interface{ IsRequestScoped() bool }
	if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
		t.Fatalf("error = %v, want a request-scoped error so no credential is retried", err)
	}
	if !strings.Contains(err.Error(), wantSnippet) {
		t.Fatalf("error = %v, want snippet %q", err, wantSnippet)
	}
}

func sendClaudePayload(t *testing.T, path string, ex *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, model string, payload []byte, headers http.Header) error {
	t.Helper()
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers}
	switch path {
	case "execute":
		_, err := ex.Execute(ctx, auth, req, opts)
		return err
	case "stream":
		result, err := ex.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	case "count_tokens":
		_, err := ex.CountTokens(ctx, auth, req, opts)
		return err
	default:
		t.Fatalf("unknown path %q", path)
		return nil
	}
}

func TestValidateClaudeSystemMessages(t *testing.T) {
	for _, test := range []struct {
		name        string
		payload     string
		wantSnippet string
	}{
		{name: "leading system string content", wantSnippet: wantLeadingSystemSnippet,
			payload: `{"messages":[{"role":"system","content":"initial"},{"role":"user","content":"hi"}]}`},
		{name: "leading system array content", wantSnippet: wantLeadingSystemSnippet,
			payload: `{"messages":[{"role":"system","content":[{"type":"text","text":"initial"}]},{"role":"user","content":"hi"}]}`},
		{name: "leading system content with output_config", wantSnippet: wantLeadingSystemSnippet,
			payload: `{"messages":[{"role":"system","content":[{"type":"text","text":"initial"}],"output_config":{"effort":"low"}},{"role":"user","content":"hi"}]}`},
		{name: "leading system role casing is ignored", wantSnippet: wantLeadingSystemSnippet,
			payload: `{"messages":[{"role":"SySTeM","content":"initial"},{"role":"user","content":"hi"}]}`},
		{name: "leading system role whitespace is ignored", wantSnippet: wantLeadingSystemSnippet,
			payload: `{"messages":[{"role":" system ","content":"initial"},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array without output_config", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[]},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array with empty output_config", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[],"output_config":{}},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array with null output_config", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[],"output_config":null},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array with blank effort", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[],"output_config":{"effort":"  "}},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array with null effort", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[],"output_config":{"effort":null}},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty array with empty nested timing object", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":[],"output_config":{"timing":{}}},{"role":"user","content":"hi"}]}`},
		{name: "leading system empty string content with output_config", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":"","output_config":{"effort":"low"}},{"role":"user","content":"hi"}]}`},
		{name: "leading system whitespace string content", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":"   "},{"role":"user","content":"hi"}]}`},
		{name: "leading system missing content with output_config", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","output_config":{"effort":"low"}},{"role":"user","content":"hi"}]}`},
		{name: "leading system null content", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"system","content":null},{"role":"user","content":"hi"}]}`},
		{name: "leading system uppercase role with directive fields", wantSnippet: wantEmptySystem0Snippet,
			payload: `{"messages":[{"role":"SySTeM","content":[],"output_config":{"effort":"low"}},{"role":"user","content":"hi"}]}`},
		{name: "mid-conversation system empty array without output_config", wantSnippet: wantEmptySystem1Snippet,
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"system","content":[]}]}`},
		{name: "mid-conversation system empty array with empty output_config", wantSnippet: wantEmptySystem1Snippet,
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{}}]}`},
		{name: "mid-conversation system empty string content", wantSnippet: wantEmptySystem1Snippet,
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"system","content":""}]}`},
		{name: "later index empty system reports exact index", wantSnippet: "messages.2: system content must contain at least one block",
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"system","content":[]}]}`},
		{name: "leading directive-only system with effort",
			payload: `{"messages":[{"role":"system","content":[],"output_config":{"effort":"low"}},{"role":"user","content":"hi"}]}`},
		{name: "leading directive-only system with timing",
			payload: `{"messages":[{"role":"system","content":[],"output_config":{"timing":{"now":"2026-09-23T00:00:00Z"}}},{"role":"user","content":"hi"}]}`},
		{name: "mid-conversation directive-only system",
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":"low"}},{"role":"user","content":"next"}]}`},
		{name: "mid-conversation system after user",
			payload: `{"messages":[{"role":"user","content":"hi"},{"role":"system","content":"mid"}]}`},
		{name: "top-level system only",
			payload: `{"system":"initial","messages":[{"role":"user","content":"hi"}]}`},
		{name: "empty messages", payload: `{"messages":[]}`},
		{name: "missing messages", payload: `{"model":"claude-opus-5-5"}`},
		{name: "non-array messages", payload: `{"messages":"system"}`},
		{name: "bare string message", payload: `{"messages":["system"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateClaudeSystemMessages([]byte(test.payload))
			if test.wantSnippet == "" {
				if err != nil {
					t.Fatalf("validateClaudeSystemMessages error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateClaudeSystemMessages error = nil, want %q", test.wantSnippet)
			}
			var statusCoder interface{ StatusCode() int }
			if !errors.As(err, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
				t.Fatalf("error = %v, want 400", err)
			}
			var scoped interface{ IsRequestScoped() bool }
			if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
				t.Fatalf("error = %v, want request-scoped", err)
			}
			if !strings.Contains(err.Error(), test.wantSnippet) {
				t.Fatalf("error = %v, want snippet %q", err, test.wantSnippet)
			}
		})
	}
}

func TestClaudeExecutor_LeadingSystemMessageRejectedOnEveryUpstreamPath(t *testing.T) {
	const model = "claude-opus-5-5"
	nativeHeaders := claudeNativeHelperHeaders("claude-code-20250219,"+claudeNativeHelperCoreBetas, "gzip, deflate, br, zstd")

	for _, scenario := range []struct {
		name    string
		cfg     *config.Config
		auth    func() *cliproxyauth.Auth
		headers http.Header
	}{
		{
			name: "first-party standard caller",
			cfg:  midSystemConfig(),
			auth: midSystemAuth,
		},
		{
			name:    "confirmed native caller",
			cfg:     midSystemConfig(),
			auth:    midSystemAuth,
			headers: nativeHeaders,
		},
		{
			name: "third-party gateway",
			cfg: &config.Config{ClaudeKey: []config.ClaudeKey{{
				APIKey: "key-123", BaseURL: "https://gateway.example",
			}}},
			auth: func() *cliproxyauth.Auth {
				return &cliproxyauth.Auth{Attributes: map[string]string{
					"api_key": "key-123", "base_url": "https://gateway.example",
				}}
			},
		},
	} {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(scenario.name+"/"+path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				ex := NewClaudeExecutor(scenario.cfg)
				err := sendClaudePayload(t, path, ex, upstream.context(t, scenario.headers), scenario.auth(), model, leadingSystemPayload(model), scenario.headers)
				if scenario.name == "third-party gateway" && path == "count_tokens" {
					// Custom base URLs use local token counting, which also rejects role=system with 400.
					if err == nil || upstream.called {
						t.Fatalf("local count_tokens err=%v called=%v, want 400 without upstream call", err, upstream.called)
					}
					return
				}
				assertClaudeSystemMessageRejected(t, err, upstream, wantLeadingSystemSnippet)
			})
		}
	}
}

func TestClaudeExecutor_EmptySystemMessageRejectedOnEveryUpstreamPath(t *testing.T) {
	const model = "claude-opus-5-5"
	nativeHeaders := claudeNativeHelperHeaders("claude-code-20250219,"+claudeNativeHelperCoreBetas, "gzip, deflate, br, zstd")

	payloadCases := []struct {
		name        string
		payload     []byte
		wantSnippet string
	}{
		{
			name:        "leading empty array",
			payload:     []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"system","content":[]},{"role":"user","content":"hi"}]}`),
			wantSnippet: wantEmptySystem0Snippet,
		},
		{
			name:        "leading empty output_config object",
			payload:     []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"system","content":[],"output_config":{}},{"role":"user","content":"hi"}]}`),
			wantSnippet: wantEmptySystem0Snippet,
		},
		{
			name:        "mid-conversation empty array",
			payload:     []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"user","content":"hi"},{"role":"system","content":[]}]}`),
			wantSnippet: wantEmptySystem1Snippet,
		},
	}

	for _, pc := range payloadCases {
		for _, confirmed := range []bool{false, true} {
			var headers http.Header
			callerName := "standard"
			if confirmed {
				headers = nativeHeaders
				callerName = "confirmed_native"
			}
			for _, path := range []string{"execute", "stream", "count_tokens"} {
				t.Run(pc.name+"/"+callerName+"/"+path, func(t *testing.T) {
					upstream := &midSystemUpstream{}
					ex := NewClaudeExecutor(midSystemConfig())
					err := sendClaudePayload(t, path, ex, upstream.context(t, headers), midSystemAuth(), model, pc.payload, headers)
					assertClaudeSystemMessageRejected(t, err, upstream, pc.wantSnippet)
				})
			}
		}
	}
}

func TestClaudeExecutor_LeadingDirectiveOnlySystemMessageForwarded(t *testing.T) {
	const model = "claude-opus-5-5"
	for _, path := range []string{"execute", "stream", "count_tokens"} {
		t.Run(path, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(midSystemConfig())
			if err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, leadingDirectivePayload(model), nil); err != nil {
				t.Fatalf("sendClaudePayload(%s) error = %v, want directive-only messages.0 forwarded", path, err)
			}
			if !upstream.called {
				t.Fatal("expected directive-only request to reach upstream")
			}
			if got := ojson.GetBytes(upstream.body, "messages.0.role").String(); got != "system" {
				t.Fatalf("messages.0.role = %q, want system; body=%s", got, upstream.body)
			}
			if got := ojson.GetBytes(upstream.body, "messages.0.output_config.effort").String(); got != "low" {
				t.Fatalf("messages.0.output_config.effort = %q, want low; body=%s", got, upstream.body)
			}
		})
	}
}

func TestClaudeExecutor_LeadingSystemMessageOptInRebuildsTextButRejectsEmptyWithoutOutputConfig(t *testing.T) {
	const model = "claude-opus-5-5"
	t.Run("text content rebuilt to top-level", func(t *testing.T) {
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(midSystemConfig())
		auth := midSystemAuth()
		auth.Attributes["rebuild_mid_system_message"] = "true"
		if err := sendClaudePayload(t, "execute", ex, upstream.context(t, nil), auth, model, leadingSystemPayload(model), nil); err != nil {
			t.Fatalf("Execute() error = %v, want opt-in rebuild to rescue request", err)
		}
		if !upstream.called {
			t.Fatal("expected rebuilt request to reach upstream")
		}
		if got := ojson.GetBytes(upstream.body, "messages.0.role").String(); got != "user" {
			t.Fatalf("messages.0.role = %q, want user; body=%s", got, upstream.body)
		}
	})

	t.Run("empty content without output_config still rejected", func(t *testing.T) {
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(midSystemConfig())
		auth := midSystemAuth()
		auth.Attributes["rebuild_mid_system_message"] = "true"
		payload := []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"system","content":[]},{"role":"user","content":"hi"}]}`)
		err := sendClaudePayload(t, "execute", ex, upstream.context(t, nil), auth, model, payload, nil)
		assertClaudeSystemMessageRejected(t, err, upstream, wantEmptySystem0Snippet)
	})
}

func TestClaudeExecutor_LeadingSystemMessagePayloadRulesBarrier(t *testing.T) {
	const model = "claude-opus-5-5"
	models := []config.PayloadModelRule{{Name: model, Protocol: "claude"}}

	t.Run("payload filter repairs leading system turn", func(t *testing.T) {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := midSystemConfig()
				cfg.Payload = config.PayloadConfig{
					Filter: []config.PayloadFilterRule{{
						Models: models,
						Params: []string{`messages.#(role=="system")#`},
					}},
				}
				ex := NewClaudeExecutor(cfg)
				if err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, leadingSystemPayload(model), nil); err != nil {
					t.Fatalf("repaired request rejected: %v", err)
				}
				if !upstream.called {
					t.Fatal("repaired request did not reach upstream")
				}
				if got := ojson.GetBytes(upstream.body, "messages.0.role").String(); got != "user" {
					t.Fatalf("messages.0.role = %q, want user; body=%s", got, upstream.body)
				}
			})
		}
	})

	t.Run("payload filter stripping output_config from directive rejected", func(t *testing.T) {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := midSystemConfig()
				cfg.Payload = config.PayloadConfig{
					Filter: []config.PayloadFilterRule{{
						Models: models,
						Params: []string{"messages.0.output_config"},
					}},
				}
				ex := NewClaudeExecutor(cfg)
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, leadingDirectivePayload(model), nil)
				assertClaudeSystemMessageRejected(t, err, upstream, wantEmptySystem0Snippet)
			})
		}
	})

	t.Run("payload filter stripping effort leaves empty output_config rejected", func(t *testing.T) {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := midSystemConfig()
				cfg.Payload = config.PayloadConfig{
					Filter: []config.PayloadFilterRule{{
						Models: models,
						Params: []string{"messages.0.output_config.effort"},
					}},
				}
				ex := NewClaudeExecutor(cfg)
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, leadingDirectivePayload(model), nil)
				assertClaudeSystemMessageRejected(t, err, upstream, wantEmptySystem0Snippet)
			})
		}
	})

	t.Run("payload override introducing leading system turn rejected", func(t *testing.T) {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := midSystemConfig()
				cfg.Payload = config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: models,
						Params: map[string]any{
							"messages": []any{
								map[string]any{"role": "system", "content": "injected"},
								map[string]any{"role": "user", "content": "hi"},
							},
						},
					}},
				}
				ex := NewClaudeExecutor(cfg)
				validPayload := []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, validPayload, nil)
				assertClaudeSystemMessageRejected(t, err, upstream, wantLeadingSystemSnippet)
			})
		}
	})

	t.Run("payload override introducing mid-conversation empty system turn rejected", func(t *testing.T) {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := midSystemConfig()
				cfg.Payload = config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: models,
						Params: map[string]any{
							"messages": []any{
								map[string]any{"role": "user", "content": "hi"},
								map[string]any{"role": "system", "content": []any{}},
							},
						},
					}},
				}
				ex := NewClaudeExecutor(cfg)
				validPayload := []byte(`{"model":"` + model + `","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), model, validPayload, nil)
				assertClaudeSystemMessageRejected(t, err, upstream, wantEmptySystem1Snippet)
			})
		}
	})
}
