package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutor_UA21331_CloakedCoherenceIsolationAndCacheScope(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const targetUA = "claude-cli/2.1.331 (external, cli)"

	cases := []struct {
		name         string
		globalUA     string
		perAccountUA string
	}{
		{
			name:     "global header-defaults UA 2.1.331",
			globalUA: targetUA,
		},
		{
			name:         "per-account UA override 2.1.331 over older global",
			globalUA:     "claude-cli/2.1.321 (external, cli)",
			perAccountUA: targetUA,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedHeaders []http.Header
			var capturedWireNames [][]string
			var capturedBodies [][]byte
			call := 0
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				bodyBytes, _ := io.ReadAll(req.Body)
				capturedBodies = append(capturedBodies, bodyBytes)
				capturedHeaders = append(capturedHeaders, req.Header.Clone())
				reqCopy := req.Clone(req.Context())
				reqCopy.Body = http.NoBody
				reqCopy.ContentLength = 0
				capturedWireNames = append(capturedWireNames, serializedHeaderNames(t, reqCopy))
				call++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"application/json"},
						"request-id":   {fmt.Sprintf("req_ua21331_%d", call)},
					},
					Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
						`{"id":"msg_ua21331_%d","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`,
						call,
					))),
					Request: req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			cfg := &config.Config{}
			cfg.ClaudeHeaderDefaults.UserAgent = tc.globalUA
			exec := NewClaudeExecutor(cfg)

			authA := directClaudeOAuthAuth()
			authA.ID = "oauth-21331-a-" + uuid.NewString()
			authA.Attributes["base_url"] = "https://api.anthropic.com"
			if tc.perAccountUA != "" {
				authA.Attributes["header:User-Agent"] = tc.perAccountUA
			}

			authB := directClaudeOAuthAuth()
			authB.ID = "oauth-21331-b-" + uuid.NewString()
			authB.Attributes["base_url"] = "https://api.anthropic.com"
			if tc.perAccountUA != "" {
				authB.Attributes["header:User-Agent"] = tc.perAccountUA
			}

			turn1 := []byte(`{
				"model": "claude-opus-5-5",
				"max_tokens": 128,
				"system": [{"type": "text", "text": "caller global system", "cache_control": {"type": "ephemeral", "scope": "global"}}],
				"messages": [{"role": "user", "content": "turn 1 prompt for 2.1.331"}]
			}`)
			turn1Tool := []byte(`{
				"model": "claude-opus-5-5",
				"max_tokens": 128,
				"system": [{"type": "text", "text": "caller global system", "cache_control": {"type": "ephemeral", "scope": "global"}}],
				"messages": [
					{"role": "user", "content": "turn 1 prompt for 2.1.331"},
					{"role": "assistant", "content": [{"type": "tool_use", "id": "toolu_01", "name": "Read", "input": {"path": "a.go"}, "signature": "foreign_sig", "model": "gemini-3-pro"}]},
					{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_01", "content": "file content"}]}
				]
			}`)
			turn2 := []byte(`{
				"model": "claude-opus-5-5",
				"max_tokens": 128,
				"system": [{"type": "text", "text": "caller global system"}],
				"messages": [
					{"role": "user", "content": "turn 1 prompt for 2.1.331"},
					{"role": "assistant", "content": "done"},
					{"role": "user", "content": "turn 2 prompt for 2.1.331"}
				]
			}`)

			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
				Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "sess-ua21331-" + uuid.NewString()},
			}

			for _, payload := range [][]byte{turn1, turn1Tool, turn2} {
				if _, errExec := exec.Execute(ctx, authA, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); errExec != nil {
					t.Fatalf("Execute(authA) error = %v", errExec)
				}
			}
			// Send the exact same turn1 conversation on a second credential to verify UUIDv4 session isolation.
			if _, errExec := exec.Execute(ctx, authB, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: turn1}, opts); errExec != nil {
				t.Fatalf("Execute(authB) error = %v", errExec)
			}

			if len(capturedBodies) != 4 {
				t.Fatalf("captured %d requests, want 4", len(capturedBodies))
			}

			// 1. UA, billing version 2.1.331.<fp>, valid CCH signature, and turn progression on account A.
			wantFP := computeFingerprint("turn 1 prompt for 2.1.331", "2.1.331")
			for i := 0; i < 4; i++ {
				if gotUA := helps.HeaderValueCaseInsensitive(capturedHeaders[i], "User-Agent"); gotUA != targetUA {
					t.Errorf("req[%d] User-Agent = %q, want %q", i, gotUA, targetUA)
				}
				billing := ojson.GetBytes(capturedBodies[i], "system.0.text").String()
				if gotVer := extractBillingTagValueFor8693(billing, "cc_version"); gotVer != "2.1.331."+wantFP {
					t.Errorf("req[%d] cc_version = %q, want %q (billing=%q)", i, gotVer, "2.1.331."+wantFP, billing)
				}
				if gotEP := extractBillingTagValueFor8693(billing, "cc_entrypoint"); gotEP != "cli" {
					t.Errorf("req[%d] cc_entrypoint = %q, want cli", i, gotEP)
				}
				if gotOrigin := extractBillingTagValueFor8693(billing, "cc_turn_origin"); gotOrigin != "human" {
					t.Errorf("req[%d] cc_turn_origin = %q, want human", i, gotOrigin)
				}
				resigned, errSign := signAnthropicMessagesBody(capturedBodies[i])
				if errSign != nil {
					t.Fatalf("req[%d] signAnthropicMessagesBody() error = %v", i, errSign)
				}
				if !bytes.Equal(resigned, capturedBodies[i]) {
					t.Errorf("req[%d] outgoing body CCH signature mismatch", i)
				}

				// Wire header casing & order (Issue #8842).
				wireNames := capturedWireNames[i]
				xAppIdx := indexOfHeaderName(wireNames, "x-app")
				promptIdx := indexOfHeaderName(wireNames, "x-claude-code-prompt-id")
				classIdx := indexOfHeaderName(wireNames, "x-claude-code-request-class")
				ploverIdx := indexOfHeaderName(wireNames, "x-claude-code-sandy-plover")
				clientReqIdx := indexOfHeaderName(wireNames, "x-client-request-id")
				sessionIdx := indexOfHeaderName(wireNames, "X-Claude-Code-Session-Id")
				stainlessIdx := indexOfHeaderName(wireNames, "X-Stainless-Arch")
				if !(sessionIdx >= 0 && stainlessIdx > sessionIdx && xAppIdx >= 0 && xAppIdx < promptIdx && promptIdx < classIdx && classIdx < ploverIdx && ploverIdx < clientReqIdx) {
					t.Errorf("req[%d] unexpected wire header order: %v", i, wireNames)
				}
				promptID := extractBillingTagValueFor8693(billing, "cc_prompt_id")
				if gotPromptHdr := helps.HeaderValueCaseInsensitive(capturedHeaders[i], "x-claude-code-prompt-id"); gotPromptHdr != promptID {
					t.Errorf("req[%d] x-claude-code-prompt-id = %q, want billing cc_prompt_id %q", i, gotPromptHdr, promptID)
				}
				if gotClass := helps.HeaderValueCaseInsensitive(capturedHeaders[i], "x-claude-code-request-class"); gotClass != "main" {
					t.Errorf("req[%d] x-claude-code-request-class = %q, want main", i, gotClass)
				}
				if gotPlover := helps.HeaderValueCaseInsensitive(capturedHeaders[i], "x-claude-code-sandy-plover"); gotPlover != "[]" {
					t.Errorf("req[%d] x-claude-code-sandy-plover = %q, want []", i, gotPlover)
				}

				// Beta slot ordering: tool-provenance-2026-10-26 directly before thinking-token-count-2026-05-13.
				betas := helps.HeaderValueCaseInsensitive(capturedHeaders[i], "Anthropic-Beta")
				assertBetaSubsequenceOrder(t, betas, []string{
					"claude-code-20250219",
					"oauth-2025-04-20",
					"prompt-caching-scope-2026-01-05",
					"tool-provenance-2026-10-26",
					"thinking-token-count-2026-05-13",
					"extended-cache-ttl-2025-04-11",
					"cache-diagnosis-2026-04-07",
				})
			}

			// 2. Billing prompt/turn progression on Account A (0/1 -> 0/2 -> 1/1).
			b0 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
			b1 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
			b2 := ojson.GetBytes(capturedBodies[2], "system.0.text").String()
			if extractBillingTagValueFor8693(b0, "cc_prompt_index") != "0" || extractBillingTagValueFor8693(b0, "cc_turn_index") != "1" {
				t.Errorf("turn 1 counters mismatch: %q", b0)
			}
			if extractBillingTagValueFor8693(b1, "cc_prompt_index") != "0" || extractBillingTagValueFor8693(b1, "cc_turn_index") != "2" {
				t.Errorf("turn 1 tool counters mismatch: %q", b1)
			}
			if extractBillingTagValueFor8693(b1, "cc_prev_req") != "req_ua21331_1" {
				t.Errorf("turn 1 tool cc_prev_req = %q, want req_ua21331_1", extractBillingTagValueFor8693(b1, "cc_prev_req"))
			}
			if extractBillingTagValueFor8693(b2, "cc_prompt_index") != "1" || extractBillingTagValueFor8693(b2, "cc_turn_index") != "1" {
				t.Errorf("turn 2 counters mismatch: %q", b2)
			}

			// 3. Per-credential RFC 4122 UUIDv4 session IDs: stable across turns on A, isolated from B.
			sessA0 := helps.HeaderValueCaseInsensitive(capturedHeaders[0], "X-Claude-Code-Session-Id")
			sessA1 := helps.HeaderValueCaseInsensitive(capturedHeaders[1], "X-Claude-Code-Session-Id")
			sessA2 := helps.HeaderValueCaseInsensitive(capturedHeaders[2], "X-Claude-Code-Session-Id")
			sessB0 := helps.HeaderValueCaseInsensitive(capturedHeaders[3], "X-Claude-Code-Session-Id")
			for label, sid := range map[string]string{"A0": sessA0, "B0": sessB0} {
				parsed, errParse := uuid.Parse(sid)
				if errParse != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
					t.Fatalf("session %s = %q, want RFC 4122 UUIDv4", label, sid)
				}
			}
			if sessA0 != sessA1 || sessA0 != sessA2 {
				t.Errorf("account A session drifted across turns: %q, %q, %q", sessA0, sessA1, sessA2)
			}
			if sessA0 == sessB0 {
				t.Errorf("account A and account B shared cloaked session_id %q", sessA0)
			}
			if metaSessA := ojson.Get(ojson.GetBytes(capturedBodies[0], "metadata.user_id").String(), "session_id").String(); metaSessA != sessA0 {
				t.Errorf("account A metadata.user_id.session_id = %q, want header %q", metaSessA, sessA0)
			}

			// 4. Global cache scope dropped after cloak's unscoped identity breakpoint.
			if strings.Contains(string(capturedBodies[0]), `"scope":"global"`) {
				t.Errorf("turn 1 leaked global cache scope after cloak breakpoint: %s", capturedBodies[0])
			}

			// 5. tool_use provenance fields stripped on turn 1 tool call.
			if strings.Contains(string(capturedBodies[1]), `"foreign_sig"`) || strings.Contains(string(capturedBodies[1]), `"gemini-3-pro"`) {
				t.Errorf("turn 1 tool_use retained provenance fields: %s", capturedBodies[1])
			}
		})
	}
}

func TestClaudeExecutor_UA21331_ConfirmedNativePassthroughPreservesSessionAndRestoresFirstParty(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const targetUA = "claude-cli/2.1.331 (external, cli)"
	nativeSession := "44444444-5555-4666-8777-888888888888"

	var seenHeaders http.Header
	var seenWireNames []string
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		reqCopy := req.Clone(req.Context())
		reqCopy.Body = http.NoBody
		reqCopy.ContentLength = 0
		seenWireNames = serializedHeaderNames(t, reqCopy)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "request-id": {"req_native_21331"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_native_21331","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := &config.Config{}
	cfg.ClaudeHeaderDefaults.UserAgent = targetUA
	auth := directClaudeOAuthAuth()
	auth.ID = "oauth-native-21331-" + uuid.NewString()
	auth.Attributes["base_url"] = "https://api.anthropic.com"

	fp := computeFingerprint("native hello 2.1.331", "2.1.331")
	userID := fmt.Sprintf(`{"device_id":"%s","account_uuid":"%s","session_id":"%s"}`, strings.Repeat("b", 64), "22222222-3333-4444-8555-666666666666", nativeSession)
	escapedUserID := strings.ReplaceAll(userID, `"`, `\"`)
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"medium"},"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"DeferredTool","input_schema":{"type":"object"},"defer_loading":true}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.331.` + fp + `; cc_entrypoint=cli;"},{"type":"text","text":"` + claudeCodeCLIIdentity + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"native hello 2.1.331"}],"metadata":{"user_id":"` + escapedUserID + `"}}`)

	incoming := http.Header{
		"User-Agent":        {targetUA},
		"Anthropic-Beta":    {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,advanced-tool-use-2025-11-20,effort-2025-11-24,thinking-display-updates-2026-08-18"},
		"Anthropic-Version": {"2023-06-01"},
		"Anthropic-Dangerous-Direct-Browser-Access": {"true"},
		"X-App":                    {"cli"},
		"X-Claude-Code-Session-Id": {nativeSession},
		"X-Stainless-Os":           {"MacOS"},
		"X-Stainless-Arch":         {"arm64"},
	}

	if det := helps.DetectClaudeCodeRequest(incoming, payload, false, cfg); !det.Confirmed {
		t.Fatalf("native 2.1.331 request must be detected as confirmed Claude Code")
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	}
	if _, errExec := NewClaudeExecutor(cfg).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if gotSess := helps.HeaderValueCaseInsensitive(seenHeaders, "X-Claude-Code-Session-Id"); gotSess != nativeSession {
		t.Errorf("native passthrough session_id = %q, want preserved %q", gotSess, nativeSession)
	}
	if gotBetas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); gotBetas != claudeIssue8842NativeInteractiveBetas {
		t.Errorf("native passthrough betas mismatch\n got: %s\nwant: %s", gotBetas, claudeIssue8842NativeInteractiveBetas)
	}
	billing := ojson.GetBytes(seenBody, "system.0.text").String()
	if gotVer := extractBillingTagValueFor8693(billing, "cc_version"); gotVer != "2.1.331."+fp {
		t.Errorf("native passthrough cc_version = %q, want 2.1.331.%s", gotVer, fp)
	}
	if gotOrigin := extractBillingTagValueFor8693(billing, "cc_turn_origin"); gotOrigin != "human" {
		t.Errorf("native passthrough cc_turn_origin = %q, want human", gotOrigin)
	}
	if extractBillingTagValueFor8693(billing, "cc_prompt_index") != "0" || extractBillingTagValueFor8693(billing, "cc_turn_index") != "1" {
		t.Errorf("native passthrough counters mismatch: %q", billing)
	}
	resigned, errSign := signAnthropicMessagesBody(seenBody)
	if errSign != nil || !bytes.Equal(resigned, seenBody) {
		t.Errorf("native passthrough CCH signature invalid (err=%v)", errSign)
	}
	xAppIdx := indexOfHeaderName(seenWireNames, "x-app")
	promptIdx := indexOfHeaderName(seenWireNames, "x-claude-code-prompt-id")
	classIdx := indexOfHeaderName(seenWireNames, "x-claude-code-request-class")
	ploverIdx := indexOfHeaderName(seenWireNames, "x-claude-code-sandy-plover")
	clientReqIdx := indexOfHeaderName(seenWireNames, "x-client-request-id")
	if !(xAppIdx >= 0 && xAppIdx < promptIdx && promptIdx < classIdx && classIdx < ploverIdx && ploverIdx < clientReqIdx) {
		t.Errorf("native passthrough wire header order mismatch: %v", seenWireNames)
	}
}
