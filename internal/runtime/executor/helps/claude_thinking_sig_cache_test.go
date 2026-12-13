package helps

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClaudeThinkingSignatureCache_NonStreamAndTamperDetection(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	sig := "EsigValidExampleForCacheTest1234567890=="
	thinking := "step 1: check config\nstep 2: verify signature"
	resp := []byte(`{"id":"msg_1","type":"message","role":"assistant","content":[` +
		`{"type":"thinking","thinking":"step 1: check config\nstep 2: verify signature","signature":"` + sig + `"},` +
		`{"type":"text","text":"done"}]}`)

	// Cache miss always allows.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "anything", true); !ok {
		t.Fatalf("cache miss rejected: %s", reason)
	}

	// Non-first-party responses must not populate the first-party positive cache.
	RecordClaudeThinkingSignatureResponse(resp, false)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "tampered", true); !ok {
		t.Fatalf("non-first-party response should not populate cache, got reject: %s", reason)
	}

	// First-party response records digest; verbatim passes, tampered fails when classic hash check enabled.
	RecordClaudeThinkingSignatureResponse(resp, true)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, thinking, true); !ok {
		t.Fatalf("verbatim replay rejected: %s", reason)
	}
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, thinking+" extra", true); ok {
		t.Fatal("tampered thinking text must be rejected when checkThinkingHash=true")
	}
	// Newer CAIS/channel>=16 or translated paths disable text-hash comparison.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "summarized", false); !ok {
		t.Fatalf("checkThinkingHash=false should allow positive cache hit, got reject: %s", reason)
	}
}

func TestClaudeThinkingSignatureCache_EmptyOmittedThinking(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	sig := "EsigOmittedThinking1234567890=="
	resp := []byte(`{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + sig + `"}]}`)
	RecordClaudeThinkingSignatureResponse(resp, true)

	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "", true); !ok {
		t.Fatalf("empty omitted thinking replay rejected: %s", reason)
	}
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, "injected text", true); ok {
		t.Fatal("non-empty tampered thinking for omitted block must be rejected when checkThinkingHash=true")
	}
}

func TestClaudeThinkingSignatureStreamObserver(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	obs := NewClaudeThinkingSignatureStreamObserver(true)
	events := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"role\":\"assistant\",\"content\":[]}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hello \"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"world\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"EsigPart1\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"Part2==\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"init\",\"signature\":\"\"}}\n\n",
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"boom\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
	}
	for _, ev := range events {
		obs.ObserveSSEEvent([]byte(ev))
	}

	if ok, reason := CheckClaudeThinkingSignatureIntegrity("EsigPart1Part2==", "hello world", true); !ok {
		t.Fatalf("streamed thinking verbatim replay rejected: %s", reason)
	}
	if ok, _ := CheckClaudeThinkingSignatureIntegrity("EsigPart1Part2==", "hello mutated", true); ok {
		t.Fatal("streamed thinking tampered replay should be rejected")
	}
}

func TestClaudeThinkingSignatureCache_NegativeCacheLifecycle(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	sig := "EsigCorruptedBytes1234567890=="
	reqBody := []byte(`{"model":"claude-opus-4-6","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"bad thought","signature":"` + sig + `"},{"type":"text","text":"ok"}]},` +
		`{"role":"user","content":"next"}]}`)
	errBody := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"},"request_id":"req_test"}`)

	opusScope := ClaudeThinkingSignatureCacheScope("", "claude-opus-4-6")
	sonnetScope := ClaudeThinkingSignatureCacheScope("", "claude-sonnet-4-5")

	// Non-400 or non-first-party must not negative-cache.
	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusInternalServerError, errBody, true)
	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusBadRequest, errBody, false)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad thought", false, opusScope); !ok {
		t.Fatalf("unexpected rejection before valid 400 record: %s", reason)
	}

	// First-party 400 negative-caches the exact (scope, model, sig, thinking) pair.
	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusBadRequest, errBody, true)
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, "bad thought", false, opusScope); ok {
		t.Fatal("expected exact rejected (model, sig, thinking) pair to be rejected by negative cache")
	}

	// Different model is isolated from claude-opus-4-6's negative cache entry.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad thought", false, sonnetScope); !ok {
		t.Fatalf("different model should not be blocked by claude-opus-4-6 negative cache: %s", reason)
	}

	// Changing thinking text or signature bypasses the negative cache entry.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "fixed thought", false, opusScope); !ok {
		t.Fatalf("different thinking text should not be blocked by negative cache: %s", reason)
	}
	if ok, reason := CheckClaudeThinkingSignatureIntegrity("EotherSig==", "bad thought", false, opusScope); !ok {
		t.Fatalf("different signature should not be blocked by negative cache: %s", reason)
	}

	// Recording a verified positive response in the same scope supersedes the negative cache entry.
	RecordClaudeThinkingSignatureHash(sig, sha256.Sum256([]byte("bad thought")), opusScope)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad thought", true, opusScope); !ok {
		t.Fatalf("positive record in same scope should supersede negative cache: %s", reason)
	}
}

func TestClaudeThinkingSignatureCache_Upstream400OverridesUnscopedPositiveWithinScopeAndModel(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	SetClaudeThinkingSignatureCacheNowFuncForTest(func() time.Time { return now })

	sig := "EsigObservedThenRejected1234567890=="
	opusPoolA := ClaudeThinkingSignatureCacheScope("pool:claude-a", "claude-opus-4-6")
	sonnetPoolA := ClaudeThinkingSignatureCacheScope("pool:claude-a", "claude-sonnet-4-5")
	sonnetPoolB := ClaudeThinkingSignatureCacheScope("pool:claude-b", "claude-sonnet-4-5")

	// Turn 1 observed (sig, "good thought") from claude-opus-4-6 in pool A.
	RecordClaudeThinkingSignatureHash(sig, sha256.Sum256([]byte("good thought")), opusPoolA)

	// Turn 2 replays the exact same pair on claude-sonnet-4-5 in pool A and receives upstream 400.
	reqBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"good thought","signature":"` + sig + `"}]}]}`)
	errBody := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`)
	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusBadRequest, errBody, true, "pool:claude-a")

	// Retrying on claude-sonnet-4-5 in pool A must be blocked (positive must not shadow scoped negative).
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, "good thought", true, sonnetPoolA); ok {
		t.Fatal("scoped upstream 400 must block retry even when signature exists in positive cache")
	}
	// Original model in pool A and another pool remain unaffected.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "good thought", true, opusPoolA); !ok {
		t.Fatalf("original model scope was unexpectedly blocked: %s", reason)
	}
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "good thought", true, sonnetPoolB); !ok {
		t.Fatalf("other pool scope was unexpectedly blocked: %s", reason)
	}

	// Advancing past TTL restores access cleanly.
	now = now.Add(claudeThinkingSigNegativeTTL + time.Second)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "good thought", true, sonnetPoolA); !ok {
		t.Fatalf("negative cache entry did not expire after TTL: %s", reason)
	}
}

func TestClaudeThinkingSignatureCache_PositiveDoesNotShadowNegativeOnModernModels(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	sig := "CAISmodernSigExample1234567890=="
	RecordClaudeThinkingSignatureHash(sig, sha256.Sum256([]byte("original summary")))

	// Verbatim replay always passes.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "original summary", false); !ok {
		t.Fatalf("verbatim replay rejected: %s", reason)
	}
	// Modified text on CAIS / channel>=16 is initially permitted (checkThinkingHash=false).
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "tampered summary", false); !ok {
		t.Fatalf("initial modified summary on modern model should pass before upstream rejection: %s", reason)
	}

	// Upstream rejects the tampered pair with 400 Invalid signature.
	reqBody := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"tampered summary","signature":"` + sig + `"}]}]}`)
	errBody := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`)
	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusBadRequest, errBody, true)

	// Retrying the exact rejected (sig, tampered) pair must be blocked even though sig is in positive cache.
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, "tampered summary", false); ok {
		t.Fatal("positive cache entry shadowed negative cache for tampered modern-model thinking pair")
	}
	// The original verified verbatim pair must still pass.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "original summary", false); !ok {
		t.Fatalf("verified verbatim pair was unexpectedly blocked: %s", reason)
	}
}

func TestClaudeThinkingSignatureCache_NegativeTTLAndScopeIsolation(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	SetClaudeThinkingSignatureCacheNowFuncForTest(func() time.Time { return now })

	sig := "EsigScopedNegativeTest1234567890=="
	reqBody := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"bad","signature":"` + sig + `"}]}]}`)
	errBody := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`)

	RecordClaudeUpstreamInvalidThinkingSignature(reqBody, http.StatusBadRequest, errBody, true, "pool:claude-a")

	// Same scope is blocked within TTL.
	if ok, _ := CheckClaudeThinkingSignatureIntegrity(sig, "bad", false, "pool:claude-a"); ok {
		t.Fatal("expected rejection in pool:claude-a within TTL")
	}
	// Other pools and unpooled traffic are isolated and unaffected.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad", false, "pool:claude-b"); !ok {
		t.Fatalf("pool:claude-b was affected by pool:claude-a negative cache: %s", reason)
	}
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad", false); !ok {
		t.Fatalf("unpooled scope was affected by pool:claude-a negative cache: %s", reason)
	}

	// Advancing deterministic clock past negative TTL expires the entry cleanly.
	now = now.Add(claudeThinkingSigNegativeTTL + time.Second)
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(sig, "bad", false, "pool:claude-a"); !ok {
		t.Fatalf("negative cache entry did not expire after TTL: %s", reason)
	}
}

func TestClaudeThinkingSignatureStreamObserver_OversizedSigBounded(t *testing.T) {
	ResetClaudeThinkingSignatureCacheForTest()
	defer ResetClaudeThinkingSignatureCacheForTest()

	obs := NewClaudeThinkingSignatureStreamObserver(true)
	oversized := "E" + strings.Repeat("A", claudeThinkingStreamSigCap+16)
	obs.ObserveSSEEvent([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"hi\",\"signature\":\"\"}}\n\n"))
	obs.ObserveSSEEvent([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"" + oversized + "\"}}\n\n"))
	obs.ObserveSSEEvent([]byte("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))

	// Oversized streamed signature must be dropped instead of cached.
	if ok, reason := CheckClaudeThinkingSignatureIntegrity(oversized, "different", true); !ok {
		t.Fatalf("oversized streamed signature should not have been recorded in positive cache: %s", reason)
	}
}
