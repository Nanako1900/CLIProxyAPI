package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

func claudePreflightTestEFormSig(channelID uint64, infra *uint64) string {
	var ch []byte
	ch = protowire.AppendTag(ch, 1, protowire.VarintType)
	ch = protowire.AppendVarint(ch, channelID)
	if infra != nil {
		ch = protowire.AppendTag(ch, 2, protowire.VarintType)
		ch = protowire.AppendVarint(ch, *infra)
	}
	ch = protowire.AppendTag(ch, 3, protowire.VarintType)
	ch = protowire.AppendVarint(ch, 2)
	ch = protowire.AppendTag(ch, 5, protowire.BytesType)
	ch = protowire.AppendBytes(ch, bytes.Repeat([]byte{0x42}, 64))
	ch = protowire.AppendTag(ch, 6, protowire.BytesType)
	ch = protowire.AppendString(ch, "claude-sonnet-4-5")

	var container []byte
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, ch)
	container = protowire.AppendTag(container, 4, protowire.BytesType)
	container = protowire.AppendBytes(container, bytes.Repeat([]byte{0x24}, 48))

	var payload []byte
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return base64.StdEncoding.EncodeToString(payload)
}

func assertClaudePreflightRejectedWithoutUpstream(t *testing.T, err error, called bool, wantSnippet string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want rejection containing %q", wantSnippet)
	}
	if called {
		t.Fatalf("upstream must not be called when preflight rejects; err=%v", err)
	}
	var statusCoder interface{ StatusCode() int }
	if !errors.As(err, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want 400 status error", err)
	}
	var scoped interface{ IsRequestScoped() bool }
	if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
		t.Fatalf("error = %v, want request-scoped error", err)
	}
	var stopper interface{ IsRequestStop() bool }
	if !errors.As(err, &stopper) || !stopper.IsRequestStop() {
		t.Fatalf("error = %v, want IsRequestStop() == true", err)
	}
	if strings.HasPrefix(err.Error(), "invalid_request_error:") {
		t.Fatalf("error = %q, must not embed redundant invalid_request_error prefix", err.Error())
	}
	if !strings.Contains(err.Error(), wantSnippet) {
		t.Fatalf("error = %q, want snippet %q", err.Error(), wantSnippet)
	}
}

func TestClaudeExecutor_PreflightRejectsCrossInfraThinkingSignaturesOnAllPaths(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	awsInfra := uint64(1)
	googleInfra := uint64(2)
	awsE := claudePreflightTestEFormSig(12, &awsInfra)
	googleE := claudePreflightTestEFormSig(12, &googleInfra)
	antigravityR := base64.StdEncoding.EncodeToString([]byte(googleE))

	for _, tc := range []struct {
		name string
		sig  string
	}{
		{name: "bedrock aws E-form", sig: awsE},
		{name: "vertex google E-form", sig: googleE},
		{name: "antigravity R-form unwrapped to google E-form", sig: antigravityR},
	} {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				ex := NewClaudeExecutor(midSystemConfig())
				payload := []byte(`{"model":"claude-opus-4-6","max_tokens":1024,"messages":[` +
					`{"role":"user","content":"hi"},` +
					`{"role":"assistant","content":[{"type":"thinking","thinking":"thought","signature":"` + tc.sig + `"},{"type":"text","text":"ans"}]},` +
					`{"role":"user","content":"next"}]}`)
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-4-6", payload, nil)
				assertClaudePreflightRejectedWithoutUpstream(t, err, upstream.called, "messages.1.content.0: Invalid `signature` in `thinking` block")
			})
		}
	}
}

func TestClaudeExecutor_PreflightObservesResponseAndBlocksTamperedClassicThinking(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	validClassicE := claudePreflightTestEFormSig(12, nil)
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			helps.ResetClaudeThinkingSignatureCacheForTest()

			calls := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if stream {
					sse := strings.Join([]string{
						`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
						`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
						`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"verified "}}`,
						`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thought"}}`,
						`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + validClassicE + `"}}`,
						`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
						`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
						`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
						`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":1}`,
						`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
						`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
					}, "\n\n") + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
						Request:    req,
					}, nil
				}
				respJSON := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[` +
					`{"type":"thinking","thinking":"verified thought","signature":"` + validClassicE + `"},` +
					`{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(respJSON)),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			ex := NewClaudeExecutor(midSystemConfig())
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "key-123"}}

			path := mode
			// Turn 1: upstream issues validClassicE bound to "verified thought".
			turn1 := []byte(`{"model":"claude-sonnet-4-5","max_tokens":2048,"messages":[{"role":"user","content":"hi"}]}`)
			if err := sendClaudePayload(t, path, ex, ctx, auth, "claude-sonnet-4-5", turn1, nil); err != nil {
				t.Fatalf("turn 1 failed: %v", err)
			}
			if calls != 1 {
				t.Fatalf("calls after turn 1 = %d, want 1", calls)
			}

			// Turn 2 (verbatim): allowed to reach upstream.
			turn2Valid := []byte(`{"model":"claude-sonnet-4-5","max_tokens":2048,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"verified thought","signature":"` + validClassicE + `"},{"type":"text","text":"ok"}]},` +
				`{"role":"user","content":"follow up"}]}`)
			if err := sendClaudePayload(t, path, ex, ctx, auth, "claude-sonnet-4-5", turn2Valid, nil); err != nil {
				t.Fatalf("turn 2 verbatim failed: %v", err)
			}
			if calls != 2 {
				t.Fatalf("calls after turn 2 verbatim = %d, want 2", calls)
			}

			// Turn 3 (tampered thinking text): rejected locally without calling upstream.
			turn3Tampered := []byte(`{"model":"claude-sonnet-4-5","max_tokens":2048,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"tampered thought","signature":"` + validClassicE + `"},{"type":"text","text":"ok"}]},` +
				`{"role":"user","content":"follow up"}]}`)
			errTampered := sendClaudePayload(t, path, ex, ctx, auth, "claude-sonnet-4-5", turn3Tampered, nil)
			assertClaudePreflightRejectedWithoutUpstream(t, errTampered, calls != 2, "messages.1.content.0: Invalid `signature` in `thinking` block")
		})
	}
}

func TestClaudeExecutor_PreflightNegativeCachesUpstream400InvalidThinkingSignature(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	corruptedSig := claudePreflightTestEFormSig(16, nil)
	calls := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			errJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"},"request_id":"req_neg_1"}`
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(errJSON)),
				Request:    req,
			}, nil
		}
		okJSON := `{"id":"msg_ok","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(okJSON)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	ex := NewClaudeExecutor(midSystemConfig())
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "key-123"}}
	badPayload := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"corrupted","signature":"` + corruptedSig + `"},{"type":"text","text":"ans"}]},` +
		`{"role":"user","content":"retry"}]}`)

	// Attempt 1 reaches upstream and receives 400 Invalid signature.
	if err := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-opus-4-6", badPayload, nil); err == nil {
		t.Fatal("attempt 1 unexpectedly succeeded")
	}
	if calls != 1 {
		t.Fatalf("calls after attempt 1 = %d, want 1", calls)
	}

	// Attempt 2 with exact same broken (sig, thinking) pair is blocked locally without hitting upstream.
	errRetry := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-opus-4-6", badPayload, nil)
	assertClaudePreflightRejectedWithoutUpstream(t, errRetry, calls != 1, "messages.1.content.0: Invalid `signature` in `thinking` block")

	// A request without the broken pair still succeeds.
	goodPayload := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"messages":[{"role":"user","content":"fresh"}]}`)
	if err := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-opus-4-6", goodPayload, nil); err != nil {
		t.Fatalf("fresh request failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls after fresh request = %d, want 2", calls)
	}
}

func TestClaudeExecutor_PreflightRunsAfterPayloadConfigFinalBarrier(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	t.Run("payload override introducing invalid temperature with thinking is rejected after payload barrier", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeKey: []config.ClaudeKey{{APIKey: "key-123"}},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "claude-opus-4-6"}},
					Params: map[string]any{"temperature": 0.3},
				}},
			},
		}
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(cfg)
		payload := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`)
		err := sendClaudePayload(t, "execute", ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-4-6", payload, nil)
		assertClaudePreflightRejectedWithoutUpstream(t, err, upstream.called, "temperature may only be set to 1")
	})

	t.Run("payload filter removing bad top_k allows request through preflight", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeKey: []config.ClaudeKey{{APIKey: "key-123"}},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "claude-opus-4-6"}},
					Params: []string{"top_k"},
				}},
			},
		}
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(cfg)
		// Send native headers so built-in sampling cleanup leaves caller body untouched
		// and payload filter is what removes top_k before preflight observes the final body.
		nativeHeaders := claudeNativeHelperHeaders("claude-code-20250219,"+claudeNativeHelperCoreBetas, "gzip, deflate, br, zstd")
		payload := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"top_k":40,"messages":[{"role":"user","content":"hi"}]}`)
		if err := sendClaudePayload(t, "execute", ex, upstream.context(t, nativeHeaders), midSystemAuth(), "claude-opus-4-6", payload, nativeHeaders); err != nil {
			t.Fatalf("Execute() failed after payload filter fixed top_k: %v", err)
		}
		if !upstream.called {
			t.Fatal("expected request to reach upstream after payload filter removed top_k")
		}
		if ojson.GetBytes(upstream.body, "top_k").Exists() {
			t.Fatalf("payload filter should have removed top_k: %s", upstream.body)
		}
	})
}

func TestClaudeExecutor_CustomAliasMappedToClaudeModelSanitizesForeignThinking(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	upstream := &midSystemUpstream{}
	ex := NewClaudeExecutor(midSystemConfig())
	ex.upstreamModelNormalizer = func(string) string { return "claude-opus-4-6" }

	payload := []byte(`{"model":"my-custom-alias","max_tokens":1024,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"gpt thought","signature":"gAAAAABopenai-encrypted"},{"type":"text","text":"answer"}]},` +
		`{"role":"user","content":"next"}]}`)

	_, err := ex.Execute(upstream.context(t, nil), midSystemAuth(), cliproxyexecutor.Request{
		Model:   "my-custom-alias",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatalf("Execute() with custom alias mapped to Claude failed: %v", err)
	}
	if !upstream.called {
		t.Fatal("expected sanitized custom-alias request to reach upstream")
	}
	if strings.Contains(string(upstream.body), "gAAAAABopenai-encrypted") {
		t.Fatalf("foreign GPT thinking signature leaked through custom alias: %s", upstream.body)
	}
}

func TestClaudeExecutor_PreflightAllowsMCPAndWebSearchOnAllPaths(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	payload := []byte(`{"model":"claude-opus-4-6","max_tokens":4096,"thinking":{"type":"adaptive"},` +
		`"mcp_servers":[{"type":"url","url":"https://mcp.example.com/sse","name":"docs"}],` +
		`"tools":[` +
		`{"type":"web_search_20250305","name":"web_search","max_uses":5},` +
		`{"type":"mcp_toolset","mcp_server_name":"docs"},` +
		`{"name":"mcp__local__read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],` +
		`"messages":[` +
		`{"role":"user","content":"search docs"},` +
		`{"role":"assistant","content":[` +
		`{"type":"server_tool_use","id":"srv_1","name":"web_search","input":{"query":"mcp spec"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srv_1","content":[]},` +
		`{"type":"mcp_tool_use","id":"mcptu_1","name":"docs_search","server_name":"docs","input":{"q":"auth"}},` +
		`{"type":"mcp_tool_result","tool_use_id":"mcptu_1","content":[{"type":"text","text":"doc text"}]},` +
		`{"type":"tool_use","id":"toolu_1","name":"mcp__local__read","input":{"path":"README.md"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"readme contents"}]}]}`)

	for _, path := range []string{"execute", "stream", "count_tokens"} {
		t.Run(path, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(midSystemConfig())
			if err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-4-6", payload, nil); err != nil {
				t.Fatalf("MCP + web search request failed on %s: %v", path, err)
			}
			if !upstream.called {
				t.Fatalf("expected MCP + web search request to reach upstream on %s", path)
			}
		})
	}
}

func TestClaudeExecutor_PreflightNegativeCacheIsolatedAcrossAccountPools(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	corruptedSig := claudePreflightTestEFormSig(16, nil)
	calls := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			errJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(errJSON)),
				Request:    req,
			}, nil
		}
		okJSON := `{"id":"msg_ok","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(okJSON)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	ex := NewClaudeExecutor(midSystemConfig())
	authPoolA := &cliproxyauth.Auth{PoolID: "claude-pool-a", Attributes: map[string]string{"api_key": "key-a"}}
	authPoolB := &cliproxyauth.Auth{PoolID: "claude-pool-b", Attributes: map[string]string{"api_key": "key-b"}}
	payload := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"corrupted","signature":"` + corruptedSig + `"},{"type":"text","text":"ans"}]},` +
		`{"role":"user","content":"retry"}]}`)

	// Pool A receives 400 Invalid signature from upstream.
	if err := sendClaudePayload(t, "execute", ex, ctx, authPoolA, "claude-opus-4-6", payload, nil); err == nil {
		t.Fatal("pool A attempt 1 unexpectedly succeeded")
	}
	if calls != 1 {
		t.Fatalf("calls after pool A attempt 1 = %d, want 1", calls)
	}

	// Pool A retry is blocked locally without hitting upstream.
	errPoolARetry := sendClaudePayload(t, "execute", ex, ctx, authPoolA, "claude-opus-4-6", payload, nil)
	assertClaudePreflightRejectedWithoutUpstream(t, errPoolARetry, calls != 1, "messages.1.content.0: Invalid `signature` in `thinking` block")

	// Pool B is isolated from Pool A's negative cache and still reaches upstream.
	if err := sendClaudePayload(t, "execute", ex, ctx, authPoolB, "claude-opus-4-6", payload, nil); err != nil {
		t.Fatalf("pool B was blocked by pool A negative cache: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls after pool B attempt = %d, want 2", calls)
	}
}

func TestClaudeExecutor_PreflightRejectsInvalidOutputConfigEffortOnAllPaths(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	cases := []struct {
		name    string
		model   string
		payload string
		want    string
	}{
		{
			name:    "standalone top-level effort minimal without thinking",
			model:   "claude-opus-4-7",
			payload: `{"model":"claude-opus-4-7","max_tokens":1024,"output_config":{"effort":"minimal"},"messages":[{"role":"user","content":"hi"}]}`,
			want:    "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'",
		},
		{
			name:    "standalone top-level effort uppercase without thinking",
			model:   "claude-opus-4-7",
			payload: `{"model":"claude-opus-4-7","max_tokens":1024,"output_config":{"effort":"HIGH"},"messages":[{"role":"user","content":"hi"}]}`,
			want:    "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'",
		},
		{
			name:    "mid-conversation system directive invalid effort",
			model:   "claude-opus-5-5",
			payload: `{"model":"claude-opus-5-5","max_tokens":1024,"messages":[{"role":"system","content":[],"output_config":{"effort":"auto"}},{"role":"user","content":"hi"}]}`,
			want:    "messages.0.output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'",
		},
	}

	for _, tc := range cases {
		for _, path := range []string{"execute", "stream", "count_tokens"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				ex := NewClaudeExecutor(midSystemConfig())
				err := sendClaudePayload(t, path, ex, upstream.context(t, nil), midSystemAuth(), tc.model, []byte(tc.payload), nil)
				assertClaudePreflightRejectedWithoutUpstream(t, err, upstream.called, tc.want)
			})
		}
	}
}

func TestClaudeExecutor_PreflightOutputConfigEffortAfterPayloadConfigFinalBarrier(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	t.Run("payload override introducing invalid output_config.effort is rejected locally", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeKey: []config.ClaudeKey{{APIKey: "key-123"}},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "claude-opus-4-7"}},
					Params: map[string]any{"output_config.effort": "minimal"},
				}},
			},
		}
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(cfg)
		payload := []byte(`{"model":"claude-opus-4-7","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
		err := sendClaudePayload(t, "execute", ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-4-7", payload, nil)
		assertClaudePreflightRejectedWithoutUpstream(t, err, upstream.called, "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'")
	})

	t.Run("payload override fixing invalid standalone output_config.effort reaches upstream", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeKey: []config.ClaudeKey{{APIKey: "key-123"}},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "claude-opus-4-7"}},
					Params: map[string]any{"output_config.effort": "low"},
				}},
			},
		}
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(cfg)
		payload := []byte(`{"model":"claude-opus-4-7","max_tokens":1024,"output_config":{"effort":"minimal"},"messages":[{"role":"user","content":"hi"}]}`)
		if err := sendClaudePayload(t, "execute", ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-4-7", payload, nil); err != nil {
			t.Fatalf("Execute() failed after payload override fixed output_config.effort: %v", err)
		}
		if !upstream.called {
			t.Fatal("expected request to reach upstream after payload override fixed output_config.effort")
		}
		if got := ojson.GetBytes(upstream.body, "output_config.effort").String(); got != "low" {
			t.Fatalf("upstream output_config.effort = %q, want low; body=%s", got, upstream.body)
		}
	})
}

func TestClaudeExecutor_PreflightPositiveDoesNotShadowScopedModelNegativeCache(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	validSig := claudePreflightTestEFormSig(16, nil)
	calls := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		rawBody, _ := io.ReadAll(req.Body)
		model := ojson.GetBytes(rawBody, "model").String()
		if model == "claude-sonnet-4-5" {
			errJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"},"request_id":"req_cross_model"}`
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(errJSON)),
				Request:    req,
			}, nil
		}
		okJSON := `{"id":"msg_opus","type":"message","role":"assistant","model":"claude-opus-4-6","content":[` +
			`{"type":"thinking","thinking":"verified thought","signature":"` + validSig + `"},` +
			`{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(okJSON)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	ex := NewClaudeExecutor(midSystemConfig())
	auth := &cliproxyauth.Auth{PoolID: "claude-pool-a", Attributes: map[string]string{"api_key": "key-123"}}

	// Turn 1: claude-opus-4-6 issues validSig -> recorded in positive cache.
	turn1 := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"messages":[{"role":"user","content":"hi"}]}`)
	if err := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-opus-4-6", turn1, nil); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls after turn 1 = %d, want 1", calls)
	}

	// Turn 2 on claude-sonnet-4-5 replays validSig -> upstream returns 400 Invalid signature.
	replayOnSonnet := []byte(`{"model":"claude-sonnet-4-5","max_tokens":2048,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"verified thought","signature":"` + validSig + `"},{"type":"text","text":"ok"}]},` +
		`{"role":"user","content":"continue"}]}`)
	if err := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-sonnet-4-5", replayOnSonnet, nil); err == nil {
		t.Fatal("first cross-model replay unexpectedly succeeded")
	}
	if calls != 2 {
		t.Fatalf("calls after cross-model 400 = %d, want 2", calls)
	}

	// Turn 2 retry on claude-sonnet-4-5 must be blocked locally despite positive cache entry.
	errRetry := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-sonnet-4-5", replayOnSonnet, nil)
	assertClaudePreflightRejectedWithoutUpstream(t, errRetry, calls != 2, "messages.1.content.0: Invalid `signature` in `thinking` block")

	// Replaying the same pair back on claude-opus-4-6 remains allowed.
	replayOnOpus := []byte(`{"model":"claude-opus-4-6","max_tokens":2048,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"verified thought","signature":"` + validSig + `"},{"type":"text","text":"ok"}]},` +
		`{"role":"user","content":"continue"}]}`)
	if err := sendClaudePayload(t, "execute", ex, ctx, auth, "claude-opus-4-6", replayOnOpus, nil); err != nil {
		t.Fatalf("replay back on claude-opus-4-6 failed: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls after opus replay = %d, want 3", calls)
	}
}

func TestClaudeExecutor_PreflightPreservesValidNativeEffortAndUAHeaders(t *testing.T) {
	helps.ResetClaudeThinkingSignatureCacheForTest()
	defer helps.ResetClaudeThinkingSignatureCacheForTest()

	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		okJSON := `{"id":"msg_native","type":"message","role":"assistant","model":"claude-opus-4-7","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(okJSON)),
			Request:    req,
		}, nil
	})
	nativeHeaders := claudeNativeHelperHeaders("claude-code-20250219,"+claudeNativeHelperCoreBetas+",effort-2025-11-24", "gzip, deflate, br, zstd")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	ex := NewClaudeExecutor(midSystemConfig())
	payload := []byte(`{"model":"claude-opus-4-7","max_tokens":2048,"output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":"hi"}]}`)
	if err := sendClaudePayload(t, "execute", ex, ctx, midSystemAuth(), "claude-opus-4-7", payload, nativeHeaders); err != nil {
		t.Fatalf("valid native request failed: %v", err)
	}
	if got := ojson.GetBytes(seenBody, "output_config.effort").String(); got != "xhigh" {
		t.Fatalf("upstream output_config.effort = %q, want xhigh; body=%s", got, seenBody)
	}
	if ojson.GetBytes(seenBody, "thinking").Exists() {
		t.Fatalf("standalone native effort must not synthesize thinking: %s", seenBody)
	}
	if gotUA := seenHeaders.Get("User-Agent"); gotUA != nativeHeaders.Get("User-Agent") {
		t.Fatalf("upstream User-Agent = %q, want %q", gotUA, nativeHeaders.Get("User-Agent"))
	}
}
