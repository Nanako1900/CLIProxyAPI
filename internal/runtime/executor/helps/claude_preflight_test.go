package helps

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	"google.golang.org/protobuf/encoding/protowire"
)

const preflightTestObservedCAISv2 = "CAISqwIKiAEIEBgCKkBHRlRBsNiptQUWfPoOhuQKwi5LnncZVO9bB5jqOs76D7uBtgktML0zqJtNmLHXHHcgD6lk4MQu4QBXzFd1lbC3Mg5jbGF1ZGUtZmFibGUtNTgBQgh0aGlua2luZ1okZDk3NDM5NzUtNGJiMC00OTM2LTllMjgtZDViMGQyMWJkYzQ4EgxCGh+XVFFFeySAjtAaDL/A1LltGu6MMJ+eXSIwsN0oBpDrqLv22UBfkMnTotnIbkvkOyb9xZHgigG6OZVHaI3gThm+maLKmgO5PrFLKlDFYp+YZksy/wKwszJlnLTPzAK+NUlfzagOE1ymtZTXhAYK260XyFYmg/te/C231+Fr/hoX+EJoUBnrn0gD7hqMISOT+TaFEuOXYsN517GfaxgB"

func buildPreflightTestEFormSignature(channelID uint64, infra *uint64, includeCrypto bool) string {
	var ch []byte
	ch = protowire.AppendTag(ch, 1, protowire.VarintType)
	ch = protowire.AppendVarint(ch, channelID)
	if infra != nil {
		ch = protowire.AppendTag(ch, 2, protowire.VarintType)
		ch = protowire.AppendVarint(ch, *infra)
	}
	ch = protowire.AppendTag(ch, 3, protowire.VarintType)
	ch = protowire.AppendVarint(ch, 2)
	if includeCrypto {
		ch = protowire.AppendTag(ch, 5, protowire.BytesType)
		ch = protowire.AppendBytes(ch, bytes.Repeat([]byte{0xAB}, 64))
	}
	ch = protowire.AppendTag(ch, 6, protowire.BytesType)
	ch = protowire.AppendString(ch, "claude-sonnet-4-5")

	var container []byte
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, ch)
	if includeCrypto {
		container = protowire.AppendTag(container, 4, protowire.BytesType)
		container = protowire.AppendBytes(container, bytes.Repeat([]byte{0xCD}, 48))
	}

	var payload []byte
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return base64.StdEncoding.EncodeToString(payload)
}

func buildPreflightTestCAISSignature(infra *uint64) string {
	return buildPreflightTestCAISSignatureWithOptions(16, infra, 64, "thinking")
}

func buildPreflightTestCAISSignatureWithOptions(channelID uint64, infra *uint64, sigBytesLen int, blockKind string) string {
	var ch []byte
	ch = protowire.AppendTag(ch, 1, protowire.VarintType)
	ch = protowire.AppendVarint(ch, channelID)
	if infra != nil {
		ch = protowire.AppendTag(ch, 2, protowire.VarintType)
		ch = protowire.AppendVarint(ch, *infra)
	}
	if sigBytesLen > 0 {
		ch = protowire.AppendTag(ch, 5, protowire.BytesType)
		ch = protowire.AppendBytes(ch, bytes.Repeat([]byte{0xEF}, sigBytesLen))
	}
	ch = protowire.AppendTag(ch, 6, protowire.BytesType)
	ch = protowire.AppendString(ch, "claude-opus-5")
	if blockKind != "" {
		ch = protowire.AppendTag(ch, 8, protowire.BytesType)
		ch = protowire.AppendString(ch, blockKind)
	}

	var container []byte
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, ch)

	var payload []byte
	payload = protowire.AppendTag(payload, 1, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 2)
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return base64.StdEncoding.EncodeToString(payload)
}

func makeNonCanonicalPaddedBase64(t *testing.T, encoded string) string {
	t.Helper()
	// Ensure we pick a payload whose canonical base64 ends with '=' or '==' and
	// flip a low unused trailing bit before the padding character so non-strict
	// base64 accepts it while strict RFC 4648 decoding rejects it.
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode base64 fixture: %v", err)
	}
	if len(decoded)%3 == 0 {
		t.Fatalf("fixture %q has no padding to corrupt", encoded)
	}
	raw := []byte(encoded)
	lastDataIdx := len(raw) - 1
	for lastDataIdx > 0 && raw[lastDataIdx] == '=' {
		lastDataIdx--
	}
	const stdAlpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	idx := strings.IndexByte(stdAlpha, raw[lastDataIdx])
	if idx < 0 {
		t.Fatalf("unexpected base64 char %q", raw[lastDataIdx])
	}
	raw[lastDataIdx] = stdAlpha[idx^1]
	return string(raw)
}

func assertPreflightRejected(t *testing.T, err error, wantSnippet string) {
	t.Helper()
	if err == nil {
		t.Fatalf("ValidateClaudeUpstreamRequest() = nil, want rejection containing %q", wantSnippet)
	}
	var statusCoder interface{ StatusCode() int }
	if !errors.As(err, &statusCoder) || statusCoder.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want 400 status error", err)
	}
	var scoped interface{ IsRequestScoped() bool }
	if !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
		t.Fatalf("error = %v, want IsRequestScoped() == true", err)
	}
	if !strings.Contains(err.Error(), wantSnippet) {
		t.Fatalf("error = %q, want snippet %q", err.Error(), wantSnippet)
	}
}

func TestValidateClaudeUpstreamRequest_RejectsInvalidThinkingSignatures(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	awsInfra := uint64(1)
	googleInfra := uint64(2)
	unknownInfra := uint64(9)

	validClassicE := buildPreflightTestEFormSignature(12, nil, true)
	awsE := buildPreflightTestEFormSignature(12, &awsInfra, true)
	googleE := buildPreflightTestEFormSignature(12, &googleInfra, true)
	unknownE := buildPreflightTestEFormSignature(12, &unknownInfra, true)
	antigravityR := base64.StdEncoding.EncodeToString([]byte(googleE))
	antigravityQ := signaturetest.AntigravityCAQS()
	stubE := buildPreflightTestEFormSignature(12, nil, false)
	zeroChannelE := buildPreflightTestEFormSignature(0, nil, true)
	googleCAIS := buildPreflightTestCAISSignature(&googleInfra)
	awsCAIS := buildPreflightTestCAISSignature(&awsInfra)
	zeroChannelCAIS := buildPreflightTestCAISSignatureWithOptions(0, nil, 64, "thinking")
	shortCryptoCAIS := buildPreflightTestCAISSignatureWithOptions(16, nil, 4, "thinking")
	nonCanonicalE := makeNonCanonicalPaddedBase64(t, buildPreflightTestEFormSignature(12, nil, true))
	nonCanonicalCAIS := makeNonCanonicalPaddedBase64(t, buildPreflightTestCAISSignatureWithOptions(16, nil, 63, "thinking"))

	// Record validClassicE in positive cache to test classic E-form tampering detection.
	RecordClaudeThinkingSignatureHash(validClassicE, sha256.Sum256([]byte("original thinking")))

	// Record a structurally valid E-form in negative cache.
	negSig := buildPreflightTestEFormSignature(16, nil, true)
	negReq := []byte(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"rejected thought","signature":"` + negSig + `"}]}]}`)
	negErr := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`)
	RecordClaudeUpstreamInvalidThinkingSignature(negReq, http.StatusBadRequest, negErr, true)

	opts := ClaudePreflightOptions{FirstPartyAnthropic: true, NativeClaudeSource: true}

	cases := []struct {
		name     string
		thinking string
		sigJSON  string
		want     string
	}{
		{name: "missing signature", thinking: `"ok"`, sigJSON: ``, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "empty signature", thinking: `"ok"`, sigJSON: `,"signature":""`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "null signature", thinking: `"ok"`, sigJSON: `,"signature":null`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "numeric signature", thinking: `"ok"`, sigJSON: `,"signature":123`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "malformed base64", thinking: `"ok"`, sigJSON: `,"signature":"E!!!invalid!!!"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "whitespace wrapped", thinking: `"ok"`, sigJSON: `,"signature":" ` + validClassicE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "cache prefix leaked", thinking: `"ok"`, sigJSON: `,"signature":"claude#` + validClassicE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "codex commentary marker", thinking: `"ok"`, sigJSON: `,"signature":"` + sigcompat.CodexCommentarySignatureMarker + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "gpt fernet signature", thinking: `"ok"`, sigJSON: `,"signature":"gAAAAABopenai-encrypted"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "bedrock aws infra E-form", thinking: `"ok"`, sigJSON: `,"signature":"` + awsE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "vertex google infra E-form", thinking: `"ok"`, sigJSON: `,"signature":"` + googleE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "unknown non-default infra E-form", thinking: `"ok"`, sigJSON: `,"signature":"` + unknownE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "antigravity R double-layer", thinking: `"ok"`, sigJSON: `,"signature":"` + antigravityR + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "antigravity Q double-layer CAQS", thinking: `"ok"`, sigJSON: `,"signature":"` + antigravityQ + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "google infra CAIS", thinking: `"ok"`, sigJSON: `,"signature":"` + googleCAIS + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "aws infra CAIS", thinking: `"ok"`, sigJSON: `,"signature":"` + awsCAIS + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "stub E-form missing crypto bytes", thinking: `"ok"`, sigJSON: `,"signature":"` + stubE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "zero channel_id E-form", thinking: `"ok"`, sigJSON: `,"signature":"` + zeroChannelE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "zero channel_id CAIS", thinking: `"ok"`, sigJSON: `,"signature":"` + zeroChannelCAIS + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "short crypto bytes CAIS", thinking: `"ok"`, sigJSON: `,"signature":"` + shortCryptoCAIS + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "non-canonical trailing pad bits E-form", thinking: `"ok"`, sigJSON: `,"signature":"` + nonCanonicalE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "non-canonical trailing pad bits CAIS", thinking: `"ok"`, sigJSON: `,"signature":"` + nonCanonicalCAIS + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "tampered thinking text on classic E-form", thinking: `"edited thinking"`, sigJSON: `,"signature":"` + validClassicE + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "previously upstream-rejected pair", thinking: `"rejected thought"`, sigJSON: `,"signature":"` + negSig + `"`, want: "messages.1.content.0: Invalid `signature` in `thinking` block"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"model":"claude-opus-4-6","max_tokens":1024,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":` + tc.thinking + tc.sigJSON + `},{"type":"text","text":"ans"}]},` +
				`{"role":"user","content":"next"}]}`)
			assertPreflightRejected(t, ValidateClaudeUpstreamRequest(payload, opts), tc.want)
		})
	}
}

func TestValidateClaudeUpstreamRequest_RejectsGuaranteed400Shapes(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	validCAIS := preflightTestObservedCAISv2
	opts := ClaudePreflightOptions{FirstPartyAnthropic: true, NativeClaudeSource: true}

	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{name: "invalid JSON", payload: `{not json`, want: "valid JSON"},
		{name: "non-object JSON", payload: `[]`, want: "JSON object"},
		{name: "missing model", payload: `{"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, want: "model"},
		{name: "zero max_tokens", payload: `{"model":"claude-opus-4-6","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, want: "max_tokens"},
		{name: "null max_tokens", payload: `{"model":"claude-opus-4-6","max_tokens":null,"messages":[{"role":"user","content":"hi"}]}`, want: "max_tokens"},
		{name: "float max_tokens", payload: `{"model":"claude-opus-4-6","max_tokens":12.5,"messages":[{"role":"user","content":"hi"}]}`, want: "max_tokens"},
		{name: "non-text top-level system block", payload: `{"model":"claude-opus-4-6","max_tokens":64,"system":[{"type":"image"}],"messages":[{"role":"user","content":"hi"}]}`, want: "system.0.type: Input should be 'text'"},
		{name: "cache_control on empty system text", payload: `{"model":"claude-opus-4-6","max_tokens":64,"system":[{"type":"text","text":"   ","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`, want: "empty text block"},
		{name: "empty messages", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[]}`, want: "messages must be a non-empty array"},
		{name: "leading system content", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"system","content":"init"},{"role":"user","content":"hi"}]}`, want: "messages.0: use the top-level 'system' parameter"},
		{name: "empty system content", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"system","content":[],"output_config":{}},{"role":"user","content":"hi"}]}`, want: "messages.0: system content must contain at least one block"},
		{name: "thinking inside system message", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"thinking","thinking":"x","signature":"` + validCAIS + `"}]}]}`, want: "not allowed in system messages"},
		{name: "leading assistant on non-thread", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"assistant","content":"hi"}]}`, want: `first message must use the "user" role`},
		{name: "empty user content array", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[]}]}`, want: "non-empty content"},
		{name: "non-final empty assistant array", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[]},{"role":"user","content":"next"}]}`, want: "non-empty content"},
		{name: "thinking in user message", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"thinking","thinking":"x","signature":"` + validCAIS + `"}]}]}`, want: "thinking blocks are only allowed in assistant messages"},
		{name: "redacted_thinking in user message", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"redacted_thinking","data":"abc"}]}]}`, want: "redacted_thinking blocks are only allowed in assistant messages"},
		{name: "empty redacted_thinking data", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"  "}]}]}`, want: "messages.1.content.0.data"},
		{name: "missing thinking field in thinking block", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","signature":"` + validCAIS + `"}]}]}`, want: "messages.1.content.0.thinking"},
		{name: "cache_control on thinking block", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"ok","signature":"` + validCAIS + `","cache_control":{"type":"ephemeral"}}]}]}`, want: "cache_control cannot be set on thinking blocks"},
		{name: "cache_control on empty message text", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"","cache_control":{"type":"ephemeral"}}]}]}`, want: "empty text block"},
		{name: "more than 4 cache_control breakpoints", payload: `{"model":"claude-opus-4-6","max_tokens":64,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"s1","cache_control":{"type":"ephemeral"}},{"type":"text","text":"s2","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"u1","cache_control":{"type":"ephemeral"}},{"type":"text","text":"u2","cache_control":{"type":"ephemeral"}}]}]}`, want: "maximum of 4 blocks with cache_control"},
		{name: "tool_use in user message", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]}]}`, want: "tool_use blocks are only allowed in assistant messages"},
		{name: "tool_use non-object input", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":"bad"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, want: "messages.1.content.0.input"},
		{name: "tool_result in assistant message", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, want: "tool_result blocks are only allowed in user messages"},
		{name: "orphan tool_use at end", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]}]}`, want: "without `tool_result` blocks immediately after: t1"},
		{name: "missing one parallel tool_result", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}},{"type":"tool_use","id":"t2","name":"g","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, want: "without `tool_result` blocks immediately after: t2"},
		{name: "orphan tool_result at messages.0", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, want: "unexpected `tool_use_id` found in `tool_result` blocks: t1"},
		{name: "mismatched tool_result id", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"tool_result","tool_use_id":"t_other","content":"ok"}]}]}`, want: "unexpected `tool_use_id` found in `tool_result` blocks: t_other"},
		{name: "duplicate tool_result id", payload: `{"model":"claude-opus-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"tool_result","tool_use_id":"t1","content":"dup"}]}]}`, want: "duplicate tool_result"},
		{name: "thinking budget below 1024", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":512},"messages":[{"role":"user","content":"hi"}]}`, want: "budget_tokens must be an integer >= 1024"},
		{name: "thinking budget >= max_tokens", payload: `{"model":"claude-opus-4-6","max_tokens":1024,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`, want: "max_tokens must be greater than thinking.budget_tokens"},
		{name: "thinking + forced tool_choice any", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`, want: "tool_choice forces tool use"},
		{name: "thinking + forced tool_choice tool", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"tool_choice":{"type":"tool","name":"lookup"},"messages":[{"role":"user","content":"hi"}]}`, want: "tool_choice forces tool use"},
		{name: "thinking + temperature != 1", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"temperature":0.5,"messages":[{"role":"user","content":"hi"}]}`, want: "temperature may only be set to 1"},
		{name: "thinking + top_p < 0.95", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"top_p":0.9,"messages":[{"role":"user","content":"hi"}]}`, want: "top_p must be between 0.95 and 1"},
		{name: "thinking + top_k set", payload: `{"model":"claude-opus-4-6","max_tokens":2048,"thinking":{"type":"adaptive"},"top_k":40,"messages":[{"role":"user","content":"hi"}]}`, want: "top_k may not be set"},
		{name: "tool_choice type=tool missing name", payload: `{"model":"claude-opus-4-6","max_tokens":64,"tool_choice":{"type":"tool"},"messages":[{"role":"user","content":"hi"}]}`, want: "tool_choice.name"},
		{name: "custom tool missing name", payload: `{"model":"claude-opus-4-6","max_tokens":64,"tools":[{"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, want: "tools.0.name"},
		{name: "custom tool non-object input_schema", payload: `{"model":"claude-opus-4-6","max_tokens":64,"tools":[{"name":"bad","input_schema":"nope"}],"messages":[{"role":"user","content":"hi"}]}`, want: "tools.0.input_schema"},
		{name: "non-object top-level output_config", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":"high","messages":[{"role":"user","content":"hi"}]}`, want: "output_config must be an object"},
		{name: "top-level output_config.effort minimal", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":"minimal"},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort none", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":"none"},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort auto", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":"auto"},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort empty", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":""},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort uppercase", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":"HIGH"},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort whitespace padded", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":" high "},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "top-level output_config.effort numeric", payload: `{"model":"claude-opus-4-7","max_tokens":64,"output_config":{"effort":123},"messages":[{"role":"user","content":"hi"}]}`, want: "output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "directive system message invalid effort minimal", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"system","content":[],"output_config":{"effort":"minimal"}},{"role":"user","content":"hi"}]}`, want: "messages.0.output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "directive system message empty effort", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"system","content":[],"output_config":{"effort":""}},{"role":"user","content":"hi"}]}`, want: "messages.0.output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
		{name: "directive system message non-object output_config", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"system","content":[],"output_config":"low"},{"role":"user","content":"hi"}]}`, want: "messages.0.output_config must be an object"},
		{name: "user message invalid output_config.effort", payload: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi","output_config":{"effort":"ultra"}}]}`, want: "messages.0.output_config.effort: Input should be 'low', 'medium', 'high', 'xhigh' or 'max'"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPreflightRejected(t, ValidateClaudeUpstreamRequest([]byte(tc.payload), opts), tc.want)
		})
	}
}

// TestValidateClaudeUpstreamRequest_AllowsAllLegitimateFeatures pins zero false
// positives across MCP (client + remote mcp_servers/mcp_toolset), web search,
// web fetch, code execution, tool search, advisor, inline tools, directives,
// Claude Threads, omitted/redacted/CAIS/CAQS thinking, count_tokens, and
// third-party Claude gateways.
func TestValidateClaudeUpstreamRequest_AllowsAllLegitimateFeatures(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	validClassicE := buildPreflightTestEFormSignature(12, nil, true)
	validModernE := buildPreflightTestEFormSignature(16, nil, true)
	validCAIS := preflightTestObservedCAISv2

	// Record modern E-form (channel_id=16) and CAIS in cache to verify summarized/modified
	// display text on newer channels is NEVER false-positive rejected.
	RecordClaudeThinkingSignatureHash(validClassicE, sha256.Sum256([]byte("exact classic thought")))
	RecordClaudeThinkingSignatureHash(validModernE, sha256.Sum256([]byte("original summary")))
	RecordClaudeThinkingSignatureHash(validCAIS, sha256.Sum256([]byte("original cais summary")))

	firstPartyNative := ClaudePreflightOptions{FirstPartyAnthropic: true, NativeClaudeSource: true}
	firstPartyTranslated := ClaudePreflightOptions{FirstPartyAnthropic: true, NativeClaudeSource: false}
	firstPartyCountTokens := ClaudePreflightOptions{FirstPartyAnthropic: true, CountTokens: true, NativeClaudeSource: true}
	thirdParty := ClaudePreflightOptions{FirstPartyAnthropic: false, NativeClaudeSource: true}

	cases := []struct {
		name    string
		opts    ClaudePreflightOptions
		payload string
	}{
		{
			name: "MCP client tools with structured tool_result",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-4-6","max_tokens":4096,"thinking":{"type":"adaptive"},` +
				`"tools":[{"name":"mcp__github__list_issues","description":"List issues","input_schema":{"type":"object","properties":{"repo":{"type":"string"}}}}],` +
				`"messages":[` +
				`{"role":"user","content":"list open issues"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"summarized differently","signature":"` + validModernE + `"},{"type":"tool_use","id":"toolu_mcp1","name":"mcp__github__list_issues","input":{"repo":"foo/bar"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_mcp1","content":[{"type":"text","text":"issue #1"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}]}`,
		},
		{
			name: "Remote MCP mcp_servers + mcp_toolset + mcp_tool_use/mcp_tool_result",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-4-6","max_tokens":4096,` +
				`"mcp_servers":[{"type":"url","url":"https://mcp.example.com/sse","name":"linear"}],` +
				`"tools":[{"type":"mcp_toolset","mcp_server_name":"linear"}],` +
				`"tool_choice":{"type":"tool","name":"linear_create_issue"},` +
				`"messages":[` +
				`{"role":"user","content":"create a ticket"},` +
				`{"role":"assistant","content":[{"type":"mcp_tool_use","id":"mcptoolu_1","name":"linear_create_issue","server_name":"linear","input":{"title":"Bug"}},{"type":"mcp_tool_result","tool_use_id":"mcptoolu_1","is_error":false,"content":[{"type":"text","text":"LIN-42"}]},{"type":"text","text":"Created LIN-42."}]},` +
				`{"role":"user","content":"thanks"}]}`,
		},
		{
			name: "Web search server_tool_use + web_search_tool_result + pause_turn",
			opts: firstPartyNative,
			payload: `{"model":"claude-sonnet-4-6","max_tokens":4096,"thinking":{"type":"adaptive"},` +
				`"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":5},{"type":"web_fetch_20250910","name":"web_fetch"}],` +
				`"messages":[` +
				`{"role":"user","content":"latest Go release"},` +
				`{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"latest Go release"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://go.dev","title":"Go","encrypted_content":"abc"}]}]}]}`,
		},
		{
			name: "Code execution + Advisor + Tool Search + defer_loading + tool_reference",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-5-5","max_tokens":8192,"thinking":{"type":"adaptive"},` +
				`"tools":[` +
				`{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"},` +
				`{"type":"code_execution_20250522","name":"code_execution"},` +
				`{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-5"},` +
				`{"name":"mcp__db__query","input_schema":{"type":"object"},"defer_loading":true}],` +
				`"messages":[` +
				`{"role":"user","content":"query db"},` +
				`{"role":"assistant","content":[` +
				`{"type":"server_tool_use","id":"srv_ts1","name":"tool_search_tool_bm25","input":{"query":"db"}},` +
				`{"type":"tool_search_tool_result","tool_use_id":"srv_ts1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"mcp__db__query"}]}},` +
				`{"type":"server_tool_use","id":"srv_adv1","name":"advisor","input":{}},` +
				`{"type":"advisor_redacted_result","tool_use_id":"srv_adv1","encrypted_content":"opaque"},` +
				`{"type":"tool_use","id":"toolu_db1","name":"mcp__db__query","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_db1","content":[{"type":"tool_reference","tool_name":"mcp__db__query"},{"type":"text","text":"rows=3"}]}]}]}`,
		},
		{
			name: "Effort/timing directives at messages.0 and between tool_use and tool_result + inline tool_addition",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-5-5","max_tokens":4096,` +
				`"messages":[` +
				`{"role":"system","content":[],"output_config":{"effort":"low"}},` +
				`{"role":"user","content":"run tool"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read_file","input":{}}]},` +
				`{"role":"system","content":[],"output_config":{"timing":{"now":"2026-09-23T00:00:00Z"}}},` +
				`{"role":"system","content":[{"type":"tool_addition","tools":[{"name":"extra","input_schema":{"type":"object"}}]}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`,
		},
		{
			name: "Parallel tool_use answered across consecutive user turns",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-4-6","max_tokens":4096,"messages":[` +
				`{"role":"user","content":"do two things"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"a","input":{}},{"type":"tool_use","id":"t2","name":"b","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"r1"}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"r2"}]}]}`,
		},
		{
			name: "Claude Thread continuation starting with user tool_result",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-5","max_tokens":2048,"thread":{"type":"continue","previous_message_id":"msg_thread_1"},` +
				`"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_from_thread","content":"ok"}]}]}`,
		},
		{
			name: "Classic E-form verbatim + omitted empty thinking + redacted_thinking + CAIS v2 + valid sampling",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-5","max_tokens":4096,"thinking":{"type":"adaptive"},"temperature":1,"top_p":0.95,"tool_choice":{"type":"auto"},` +
				`"system":[],"cache_control":{"type":"ephemeral"},` +
				`"messages":[` +
				`{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},` +
				`{"role":"assistant","content":[` +
				`{"type":"thinking","thinking":"exact classic thought","signature":"` + validClassicE + `"},` +
				`{"type":"thinking","thinking":"","signature":"` + validModernE + `"},` +
				`{"type":"thinking","thinking":"changed summary on CAIS","signature":"` + validCAIS + `"},` +
				`{"type":"redacted_thinking","data":"redacted-payload"},` +
				`{"type":"compaction","content":"summary"},` +
				`{"type":"text","text":"answer"}]},` +
				`{"role":"user","content":"next","cache_control":null},` +
				`{"role":"assistant","content":[]}]}`,
		},
		{
			name: "Translated Responses source with classic E-form differing text",
			opts: firstPartyTranslated,
			payload: `{"model":"claude-sonnet-4-5","max_tokens":2048,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"translated summary","signature":"` + validClassicE + `"},{"type":"text","text":"ok"}]},` +
				`{"role":"user","content":"next"}]}`,
		},
		{
			name: "count_tokens ending on assistant tool_use without max_tokens",
			opts: firstPartyCountTokens,
			payload: `{"model":"claude-opus-4-6","messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"search","input":{"q":"go"}}]}]}`,
		},
		{
			name: "All valid output_config shapes and efforts plus CAIS narration",
			opts: firstPartyNative,
			payload: `{"model":"claude-opus-5-5","max_tokens":4096,"output_config":{"effort":"xhigh","format":{"type":"json_schema","schema":{"type":"object"}}},` +
				`"messages":[` +
				`{"role":"system","content":[],"output_config":{"effort":"low"}},` +
				`{"role":"system","content":[],"output_config":{"effort":"medium"}},` +
				`{"role":"system","content":[],"output_config":{"effort":"high"}},` +
				`{"role":"system","content":[],"output_config":{"effort":"max"}},` +
				`{"role":"system","content":[],"output_config":{"effort":null,"timing":{"now":"2026-12-13T00:00:00Z"}}},` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"narration summary","signature":"` + buildPreflightTestCAISSignatureWithOptions(16, nil, 64, "narration") + `"},{"type":"text","text":"ok"}]},` +
				`{"role":"user","content":"next","output_config":null}]}`,
		},
		{
			name: "count_tokens with valid output_config.effort and null effort",
			opts: firstPartyCountTokens,
			payload: `{"model":"claude-opus-4-7","output_config":{"effort":"max"},` +
				`"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "Third-party gateway allows leading assistant, opaque compat signature, and custom effort",
			opts: thirdParty,
			payload: `{"model":"mimo-v2","output_config":{"effort":"minimal"},"messages":[` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"r","signature":"EgI="},{"type":"text","text":"ok"}]},` +
				`{"role":"user","content":"next"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateClaudeUpstreamRequest([]byte(tc.payload), tc.opts); err != nil {
				t.Fatalf("ValidateClaudeUpstreamRequest() unexpected error = %v", err)
			}
		})
	}
}

func TestValidateClaudeUpstreamRequest_ThirdPartyStillRejectsCommentaryMarker(t *testing.T) {
	payload := []byte(`{"model":"mimo-v2","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"` + sigcompat.CodexCommentarySignatureMarker + `"}]}]}`)
	assertPreflightRejected(t, ValidateClaudeUpstreamRequest(payload, ClaudePreflightOptions{FirstPartyAnthropic: false}), "Invalid `signature` in `thinking` block")
}
