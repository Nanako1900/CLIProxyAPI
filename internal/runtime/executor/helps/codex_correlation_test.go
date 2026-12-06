package helps

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestScopeCodexUUIDForAuth_DeterministicDisjointIdempotent(t *testing.T) {
	raw := NewCodexUUIDv7()
	if parsed, err := uuid.Parse(raw); err != nil || parsed.Version() != 7 {
		t.Fatalf("expected valid UUIDv7 from NewCodexUUIDv7, got %q (err=%v)", raw, err)
	}

	// Empty authID is a no-op so auth-less unit tests remain untouched.
	if got := ScopeCodexUUIDForAuth("", raw); got != raw {
		t.Fatalf("empty authID modified uuid: got %q want %q", got, raw)
	}

	a1 := ScopeCodexUUIDForAuth("auth-a", raw)
	a2 := ScopeCodexUUIDForAuth("auth-a", raw)
	b1 := ScopeCodexUUIDForAuth("auth-b", raw)

	if a1 != a2 {
		t.Fatalf("same (authID, raw) not deterministic: %q != %q", a1, a2)
	}
	if a1 == raw || b1 == raw || a1 == b1 {
		t.Fatalf("expected distinct scoped UUIDs across accounts: raw=%q a=%q b=%q", raw, a1, b1)
	}
	for label, id := range map[string]string{"a1": a1, "b1": b1} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.Version() != 7 {
			t.Fatalf("%s is not valid UUIDv7: %q (err=%v)", label, id, err)
		}
	}

	// Idempotent on repeated passes for the same authID.
	if again := ScopeCodexUUIDForAuth("auth-a", a1); again != a1 {
		t.Fatalf("ScopeCodexUUIDForAuth not idempotent: first=%q second=%q", a1, again)
	}
}

func TestScrubCodexCorrelationForAuth_IsolatesFailoverAndTurnState(t *testing.T) {
	authA := &cliproxyauth.Auth{ID: "acct-a", Provider: "codex"}
	authB := &cliproxyauth.Auth{ID: "acct-b", Provider: "codex"}

	RecordCodexTurnStateOwner("ts-owned-by-a", "acct-a")

	origSession := NewCodexUUIDv7()
	origReqID := NewCodexUUIDv7()
	origTurnID := NewCodexUUIDv7()
	origInstall := uuid.NewString()
	rawMeta := `{"installation_id":"` + origInstall + `","session_id":"` + origSession + `","thread_id":"` + origSession + `","turn_id":"` + origTurnID + `","window_id":"` + origSession + `:2","model":"gpt-5.4","turn_started_at_unix_ms":1770000000000}`

	buildInputs := func() (http.Header, *ojson.Doc) {
		h := http.Header{}
		h.Set("X-Codex-Turn-State", "ts-owned-by-a")
		h.Set("Session-Id", origSession)
		h.Set("Thread-Id", origSession)
		h.Set("X-Codex-Window-Id", origSession+":2")
		h.Set("X-Client-Request-Id", origReqID)
		h.Set("X-Codex-Turn-Metadata", rawMeta)
		doc := ojson.NewDocString(`{"prompt_cache_key":"` + origSession + `","client_metadata":{"x-codex-window-id":"` + origSession + `:2","x-codex-turn-metadata":` + strconv.Quote(rawMeta) + `}}`)
		return h, doc
	}

	// Attempt 0 on owner account A: turn-state preserved, IDs scoped to A.
	hA, docA := buildInputs()
	ScrubCodexCorrelationForAuth(context.Background(), hA, docA, authA, "gpt-5.4-codex")
	if got := hA.Get("X-Codex-Turn-State"); got != "ts-owned-by-a" {
		t.Fatalf("owner account lost turn-state: got %q", got)
	}
	if hA.Get("Session-Id") != docA.Get("prompt_cache_key").String() {
		t.Fatalf("header Session-Id (%q) != body prompt_cache_key (%q)", hA.Get("Session-Id"), docA.Get("prompt_cache_key").String())
	}
	if hA.Get("Session-Id") != hA.Get("Thread-Id") {
		t.Fatalf("Session-Id (%q) != Thread-Id (%q)", hA.Get("Session-Id"), hA.Get("Thread-Id"))
	}
	if hA.Get("X-Codex-Window-Id") != hA.Get("Session-Id")+":2" {
		t.Fatalf("window ID prefix mismatch: %q vs %q", hA.Get("X-Codex-Window-Id"), hA.Get("Session-Id"))
	}
	if hA.Get("X-Codex-Turn-Metadata") != docA.Get("client_metadata.x-codex-turn-metadata").String() {
		t.Fatalf("header and body turn-metadata diverged on attempt 0")
	}
	metaA := ojson.NewDocString(hA.Get("X-Codex-Turn-Metadata"))
	if metaA.Get("installation_id").String() == origInstall {
		t.Fatalf("installation_id was not scoped per account")
	}
	if metaA.Get("model").String() != "gpt-5.4-codex" {
		t.Fatalf("turn metadata model not synced to upstreamModel: got %q", metaA.Get("model").String())
	}

	// Failover attempt 1 on account B: turn-state MUST be stripped, every ID MUST differ from A,
	// AND header/body turn-metadata must still match each other!
	failCtx := cliproxyexecutor.WithFailoverAttempt(context.Background(), 1)
	hB, docB := buildInputs()
	ScrubCodexCorrelationForAuth(failCtx, hB, docB, authB, "gpt-5.4-codex")
	if got := hB.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("cross-account failover leaked X-Codex-Turn-State: %q", got)
	}
	if hB.Get("Session-Id") == hA.Get("Session-Id") {
		t.Fatalf("Session-Id collided across accounts: %q", hB.Get("Session-Id"))
	}
	if hB.Get("X-Client-Request-Id") == hA.Get("X-Client-Request-Id") {
		t.Fatalf("X-Client-Request-Id collided on failover: %q", hB.Get("X-Client-Request-Id"))
	}
	if hB.Get("X-Codex-Turn-Metadata") != docB.Get("client_metadata.x-codex-turn-metadata").String() {
		t.Fatalf("header and body turn-metadata diverged on failover:\nhdr=%s\nbody=%s",
			hB.Get("X-Codex-Turn-Metadata"), docB.Get("client_metadata.x-codex-turn-metadata").String())
	}
	metaB := ojson.NewDocString(hB.Get("X-Codex-Turn-Metadata"))
	if metaB.Get("installation_id").String() == metaA.Get("installation_id").String() {
		t.Fatalf("installation_id collided across accounts: %q", metaB.Get("installation_id").String())
	}
	if metaB.Get("turn_id").String() == metaA.Get("turn_id").String() {
		t.Fatalf("turn_id collided across accounts: %q", metaB.Get("turn_id").String())
	}
	if metaB.Get("turn_started_at_unix_ms").Int() == metaA.Get("turn_started_at_unix_ms").Int() {
		t.Fatalf("turn_started_at_unix_ms was not jittered on failover")
	}

	// Even on attempt 0, sending Account A's turn-state on Account B must strip it via owner registry.
	hBOwnerCheck, _ := buildInputs()
	ScrubCodexCorrelationForAuth(context.Background(), hBOwnerCheck, nil, authB, "gpt-5.4")
	if got := hBOwnerCheck.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("account B accepted account A's turn-state on attempt 0: %q", got)
	}
}

func TestReconcileCodexTurnMetadataHeaders_ExecAndAttestation(t *testing.T) {
	// 1. Incoming codex_exec metadata with turn_trigger="exec" rewritten to codex-tui must strip turn_metadata.
	in := http.Header{}
	in.Set("User-Agent", "codex_exec/0.118.0 (Mac OS 26.4.1; arm64) xterm-256color")
	in.Set("X-Codex-Turn-Metadata", `{"installation_id":"abc","turn_trigger":"exec"}`)
	in.Set("X-Oai-Attestation", "attest-1")

	out := in.Clone()
	out.Set("User-Agent", "codex-tui/0.174.0 (Mac OS 26.4.1; arm64) ghostty")
	ReconcileCodexTurnMetadataHeaders(out, in)
	if out.Get("X-Codex-Turn-Metadata") != "" {
		t.Fatalf("expected turn_trigger=exec metadata stripped on codex-tui, got %q", out.Get("X-Codex-Turn-Metadata"))
	}
	if out.Get("X-Oai-Attestation") != "" {
		t.Fatalf("expected X-Oai-Attestation stripped on family change, got %q", out.Get("X-Oai-Attestation"))
	}

	// 2. Native codex_exec with installation_id MUST be preserved when staying codex_exec.
	outExec := in.Clone()
	outExec.Set("User-Agent", "codex_exec/0.174.0 (Mac OS 26.4.1; arm64) ghostty")
	ReconcileCodexTurnMetadataHeaders(outExec, in)
	if outExec.Get("X-Codex-Turn-Metadata") == "" {
		t.Fatalf("expected codex_exec metadata with installation_id preserved on codex_exec")
	}

	// 3. Unknown/non-Codex incoming UA carrying X-Oai-Attestation must have attestation stripped.
	inUnknown := http.Header{}
	inUnknown.Set("User-Agent", "Mozilla/5.0")
	inUnknown.Set("X-Oai-Attestation", "attest-2")
	outUnknown := inUnknown.Clone()
	outUnknown.Set("User-Agent", "codex-tui/0.174.0 (Mac OS 26.4.1; arm64) ghostty")
	ReconcileCodexTurnMetadataHeaders(outUnknown, inUnknown)
	if outUnknown.Get("X-Oai-Attestation") != "" {
		t.Fatalf("expected X-Oai-Attestation stripped when incoming family is unknown, got %q", outUnknown.Get("X-Oai-Attestation"))
	}
}
