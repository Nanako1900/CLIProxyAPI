package management

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func poolSchedulingHandlerFixture(t *testing.T) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte("config-version: 8\nserver: {port: 8317}\naccess: {api-keys: [secret-for-test]}\nrouting:\n  account-pools:\n    enabled: true\n    pools:\n      - {id: alpha, name: Alpha, enabled: true}\n      - {id: beta, name: Beta, enabled: true}\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := auth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	t.Cleanup(m.StopAutoRefresh)
	for _, id := range []string{"alpha", "beta"} {
		if _, err = m.Register(context.Background(), &auth.Auth{ID: id + "-account", Provider: "codex", PoolID: id, Metadata: map[string]any{"access_token": "secret-for-test"}}); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{cfg: cfg, configFilePath: path, authManager: m}
	r := gin.New()
	r.GET("/pools/:id/workspace", h.PoolSchedulingWorkspace)
	r.PUT("/pools/:id/policy", h.PutPoolSchedulingPolicy)
	r.PUT("/pools/:id/experiment", h.PutPoolSchedulingExperiment)
	r.POST("/pools/:id/rollbacks", h.RollbackPoolScheduling)
	r.GET("/pools/:id/operations/:operation_id", h.GetPoolSchedulingOperation)
	r.GET("/pools/:id/revisions", h.GetPoolSchedulingRevisions)
	r.GET("/pools/:id/revisions/:revision", h.GetPoolSchedulingRevision)
	r.PATCH("/config", h.ConfigV8)
	return h, r
}

func poolSchedulingRequest(t *testing.T, r *gin.Engine, method, path string, body []byte, etag, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), "secret-for-test") {
		t.Fatal("response leaked credentials")
	}
	return w
}

func policyBody(t *testing.T, p config.PoolPolicy) []byte {
	t.Helper()
	doc := ojson.NewDocString("{}")
	if err := doc.Set("policy", p); err != nil {
		t.Fatal(err)
	}
	return doc.Bytes()
}

func TestPoolSchedulingPublishCASPersistenceAndReplay(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := func(id string) *httptest.ResponseRecorder {
		return poolSchedulingRequest(t, r, "GET", "/pools/"+id+"/workspace", nil, "", "")
	}
	a, b := read("alpha"), read("beta")
	if a.Code != 200 || b.Code != 200 {
		t.Fatal(a.Body.String(), b.Body.String())
	}
	p := h.authManager.LegacyPoolPolicy("alpha")
	p.Selection.Algorithm = "fill-first"
	key := uuid.NewString()
	body := policyBody(t, p)
	missing := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", body, "", key)
	if missing.Code != 428 {
		t.Fatalf("missing ETag: %d %s", missing.Code, missing.Body.String())
	}
	published := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", body, a.Header().Get("ETag"), key)
	if published.Code != 200 || ojson.GetBytes(published.Body.Bytes(), "state").String() != "effective" {
		t.Fatalf("publish: %d %s", published.Code, published.Body.String())
	}
	loaded, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := loaded.AccountPool("alpha")
	if pool.Scheduling == nil || pool.Scheduling.ActivePolicy.Selection.Algorithm != "fill-first" {
		t.Fatal("policy not durable")
	}
	if read("beta").Header().Get("ETag") != b.Header().Get("ETag") {
		t.Fatal("publishing alpha invalidated beta")
	}
	replay := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", body, a.Header().Get("ETag"), key)
	if replay.Code != 200 {
		t.Fatalf("replay=%d %s", replay.Code, replay.Body.String())
	}
	stale := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", body, a.Header().Get("ETag"), uuid.NewString())
	if stale.Code != 412 {
		t.Fatalf("stale=%d", stale.Code)
	}
	p.Selection.Algorithm = "round-robin"
	conflict := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read("alpha").Header().Get("ETag"), key)
	if conflict.Code != 409 {
		t.Fatalf("reused key=%d", conflict.Code)
	}
	pBeta := h.authManager.LegacyPoolPolicy("beta")
	beta := poolSchedulingRequest(t, r, "PUT", "/pools/beta/policy", policyBody(t, pBeta), b.Header().Get("ETag"), uuid.NewString())
	if beta.Code != 200 {
		t.Fatalf("independent publication=%d %s", beta.Code, beta.Body.String())
	}
}

func TestPoolSchedulingPreparedCommitRecovery(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	h.poolConfigWriter = func(path string, data []byte, mode os.FileMode) error {
		if err := writePoolAtomic(path, data, mode); err != nil {
			return err
		}
		return errors.New("simulated interruption after replace")
	}
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	key := uuid.NewString()
	body := policyBody(t, h.authManager.LegacyPoolPolicy("alpha"))
	pending := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", body, read.Header().Get("ETag"), key)
	if pending.Code != 202 {
		t.Fatalf("pending=%d %s", pending.Code, pending.Body.String())
	}
	view, _ := h.authManager.PoolSchedulingView("alpha")
	if view.EffectiveRevision != 0 {
		t.Fatal("unconfirmed commit was marked effective")
	}
	h.poolConfigWriter = nil
	recovered := poolSchedulingRequest(t, r, "GET", "/pools/alpha/operations/"+key, nil, "", "")
	if recovered.Code != 200 || ojson.GetBytes(recovered.Body.Bytes(), "state").String() != "effective" {
		t.Fatalf("recovery=%d %s", recovered.Code, recovered.Body.String())
	}
	op, err := h.readPoolOperation("alpha", key)
	if err != nil || op.State != "committed" {
		t.Fatalf("audit recovery=%+v %v", op, err)
	}
}

func TestPoolSchedulingFailedWriteDoesNotPublish(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	before, _ := os.ReadFile(h.configFilePath)
	h.poolConfigWriter = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, h.authManager.LegacyPoolPolicy("alpha")), read.Header().Get("ETag"), uuid.NewString())
	if response.Code != 503 {
		t.Fatalf("failure=%d %s", response.Code, response.Body.String())
	}
	after, _ := os.ReadFile(h.configFilePath)
	if !bytes.Equal(before, after) {
		t.Fatal("failed write changed authoritative config")
	}
	view, _ := h.authManager.PoolSchedulingView("alpha")
	if view.EffectiveRevision != 0 {
		t.Fatal("failed write published runtime")
	}
}

func TestPoolSchedulingGenericConfigCannotBypassPublication(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, h.authManager.LegacyPoolPolicy("alpha")), read.Header().Get("ETag"), uuid.NewString())
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	patch := []byte(`{"routing":{"account-pools":{"enabled":true,"pools":[{"id":"alpha","name":"Alpha","enabled":true},{"id":"beta","name":"Beta","enabled":true}]}}}`)
	raw, err := os.ReadFile(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	blocked := poolSchedulingRequest(t, r, "PATCH", "/config", patch, configV8ETag(config.ComputeSourceHash(raw)), "")
	if blocked.Code != 409 {
		t.Fatalf("bypass=%d %s", blocked.Code, blocked.Body.String())
	}
}

func TestPoolSchedulingDeletedPoolCannotReuseAuditIdentity(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	key := uuid.NewString()
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, h.authManager.LegacyPoolPolicy("alpha")), read.Header().Get("ETag"), key)
	if response.Code != 200 {
		t.Fatalf("publish: %d %s", response.Code, response.Body.String())
	}
	patchPools := func(pools []config.AccountPool) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := os.ReadFile(h.configFilePath)
		if err != nil {
			t.Fatal(err)
		}
		doc := ojson.NewDocString("{}")
		if err = doc.Set("routing.account-pools.pools", pools); err != nil {
			t.Fatal(err)
		}
		return poolSchedulingRequest(t, r, "PATCH", "/config", doc.Bytes(), configV8ETag(config.ComputeSourceHash(raw)), "")
	}
	cfg, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	cfg.AccountPools.Pools[0].Enabled = &disabled
	if response = patchPools(cfg.AccountPools.Pools); response.Code != 200 {
		t.Fatalf("disable: %d %s", response.Code, response.Body.String())
	}
	h.authManager.SetConfig(h.cfg)
	member, _ := h.authManager.GetByID("alpha-account")
	member.PoolID = "beta"
	member.Metadata["pool_id"] = "beta"
	if _, err = h.authManager.Update(context.Background(), member); err != nil {
		t.Fatal(err)
	}
	remaining := cfg.AccountPools.Pools[1:]
	if response = patchPools(remaining); response.Code != 200 {
		t.Fatalf("delete: %d %s", response.Code, response.Body.String())
	}
	before, err := os.ReadFile(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	recreated := append(append([]config.AccountPool(nil), remaining...), config.AccountPool{ID: "alpha", Name: "New Alpha", Enabled: &disabled})
	response = patchPools(recreated)
	if response.Code != 409 || ojson.GetBytes(response.Body.Bytes(), "error").String() != "pool_id_retired" {
		t.Fatalf("retired identity reused: %d %s", response.Code, response.Body.String())
	}
	after, err := os.ReadFile(h.configFilePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected recreation changed config", err)
	}
	if op, errRead := h.readPoolOperation("alpha", key); errRead != nil || op.State != "committed" {
		t.Fatalf("deleted pool lost its audit record: %+v %v", op, errRead)
	}
	recreated[len(recreated)-1].ID = "gamma"
	if response = patchPools(recreated); response.Code != 200 {
		t.Fatalf("fresh pool identity rejected: %d %s", response.Code, response.Body.String())
	}
}

func TestPoolSchedulingExperimentRequiresEvidenceAndStableCandidate(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := func() *httptest.ResponseRecorder {
		return poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	}
	p := h.authManager.LegacyPoolPolicy("alpha")
	published := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read().Header().Get("ETag"), uuid.NewString())
	if published.Code != 200 {
		t.Fatal(published.Body.String())
	}
	candidate := p
	candidate.Selection.Algorithm = "fill-first"
	experiment := config.PoolExperiment{ID: "trial-gated", Mode: "canary", CandidatePolicy: &candidate, Percentage: 5}
	body := func() []byte {
		doc := ojson.NewDocString("{}")
		if err := doc.Set("experiment", experiment); err != nil {
			t.Fatal(err)
		}
		return doc.Bytes()
	}
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/experiment", body(), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 409 {
		t.Fatalf("direct canary accepted: %d %s", response.Code, response.Body.String())
	}
	experiment.Mode = "shadow"
	experiment.Percentage = 0
	response = poolSchedulingRequest(t, r, "PUT", "/pools/alpha/experiment", body(), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	experiment.Mode = "canary"
	experiment.Percentage = 5
	response = poolSchedulingRequest(t, r, "PUT", "/pools/alpha/experiment", body(), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 409 || ojson.GetBytes(response.Body.Bytes(), "error").String() != "experiment_evidence_insufficient" {
		t.Fatalf("empty evidence accepted: %d %s", response.Code, response.Body.String())
	}
	candidate.Selection.Algorithm = "round-robin"
	response = poolSchedulingRequest(t, r, "PUT", "/pools/alpha/experiment", body(), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 409 || ojson.GetBytes(response.Body.Bytes(), "error").String() != "experiment_baseline_changed" {
		t.Fatalf("changed candidate reused evidence: %d %s", response.Code, response.Body.String())
	}
}

func TestPoolSchedulingRollbackRevalidatesCurrentMembers(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := func() *httptest.ResponseRecorder {
		return poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	}
	p := h.authManager.LegacyPoolPolicy("alpha")
	first := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read().Header().Get("ETag"), uuid.NewString())
	if first.Code != 200 {
		t.Fatal(first.Body.String())
	}
	p.Selection.Algorithm = "fill-first"
	second := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read().Header().Get("ETag"), uuid.NewString())
	if second.Code != 200 {
		t.Fatal(second.Body.String())
	}
	preview := poolSchedulingRequest(t, r, "GET", "/pools/alpha/revisions/1", nil, "", "")
	if preview.Code != 200 || ojson.GetBytes(preview.Body.Bytes(), "policy.selection.algorithm").String() != "round-robin" {
		t.Fatalf("rollback preview: %d %s", preview.Code, preview.Body.String())
	}
	response := poolSchedulingRequest(t, r, "POST", "/pools/alpha/rollbacks", []byte(`{"revision":1}`), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 200 || ojson.GetBytes(response.Body.Bytes(), "target_revision").Uint() != 3 {
		t.Fatal(response.Body.String())
	}
	a, _ := h.authManager.GetByID("alpha-account")
	a.PoolID = "beta"
	a.Metadata["pool_id"] = "beta"
	if _, err := h.authManager.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	response = poolSchedulingRequest(t, r, "POST", "/pools/alpha/rollbacks", []byte(`{"revision":1}`), read().Header().Get("ETag"), uuid.NewString())
	if response.Code != 422 {
		t.Fatalf("restored foreign membership: %d %s", response.Code, response.Body.String())
	}
}

func TestPoolSchedulingRestartRecoveryNeverReplaysSupersededPolicy(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	p := h.authManager.LegacyPoolPolicy("alpha")
	key := uuid.NewString()
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read.Header().Get("ETag"), key)
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	op, err := h.readPoolOperation("alpha", key)
	if err != nil {
		t.Fatal(err)
	}
	op.State = "prepared"
	if err = h.writePoolOperation(*op); err != nil {
		t.Fatal(err)
	}
	fresh, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	m := auth.NewManager(nil, nil, nil)
	m.SetConfig(fresh)
	t.Cleanup(m.StopAutoRefresh)
	h.authManager = m
	h.cfg = fresh
	response = poolSchedulingRequest(t, r, "GET", "/pools/alpha/operations/"+key, nil, "", "")
	if response.Code != 200 || ojson.GetBytes(response.Body.Bytes(), "state").String() != "effective" {
		t.Fatalf("restart recovery: %d %s", response.Code, response.Body.String())
	}
	loaded, err := h.readPoolOperation("alpha", key)
	if err != nil || loaded.State != "committed" {
		t.Fatalf("audit not recovered: %v %+v", err, loaded)
	}
	p.Tiers = nil
	p.UnlistedMembers = "fallback"
	p.Selection.Algorithm = "fill-first"
	read = poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	response = poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read.Header().Get("ETag"), uuid.NewString())
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	op.State = "prepared"
	if err = h.writePoolOperation(*op); err != nil {
		t.Fatal(err)
	}
	response = poolSchedulingRequest(t, r, "GET", "/pools/alpha/operations/"+key, nil, "", "")
	if response.Code != 200 || ojson.GetBytes(response.Body.Bytes(), "state").String() != "superseded" {
		t.Fatal(response.Body.String())
	}
	view, _ := m.PoolSchedulingView("alpha")
	if view.SuggestedPolicy.Selection.Algorithm != "fill-first" {
		t.Fatal("recovery overwrote newer policy")
	}
}

func TestPoolSchedulingMigrationPinsConfigIdentityAtomically(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	raw, err := os.ReadFile(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, []byte("api-keys:\n  codex:\n    - name: fixture\n      base-url: https://example.invalid/v1\n      keys:\n        - api-key: fixture-api-key\n          pool-id: alpha\n")...)
	if err = os.WriteFile(h.configFilePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	h.authManager.SetConfig(cfg)
	entries, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil || len(entries) != 1 {
		t.Fatal(err)
	}
	before := entries[0]
	if _, err = h.authManager.Register(context.Background(), before); err != nil {
		t.Fatal(err)
	}
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, h.authManager.LegacyPoolPolicy("alpha")), read.Header().Get("ETag"), uuid.NewString())
	if response.Code != 200 {
		t.Fatalf("migration: %d %s", response.Code, response.Body.String())
	}
	saved, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if saved.CodexKey[0].SchedulingID != before.ID {
		t.Fatal("stable identity not persisted with policy")
	}
	saved.CodexKey[0].APIKey = "fixture-rotated"
	rotated, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: saved, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()})
	if err != nil || len(rotated) != 1 || auth.PoolCredentialRef(rotated[0]) != auth.PoolCredentialRef(before) {
		t.Fatal("persisted reference did not survive rotation")
	}
}

func TestPoolSchedulingCanaryAdvancementUsesCurrentEvidence(t *testing.T) {
	previous := config.PoolExperiment{Mode: "canary", Percentage: 5}
	next := previous
	next.Percentage = 1
	view := auth.PoolSchedulingView{}
	if !poolCanaryEvidenceReady(previous, next, view) {
		t.Fatal("reducing traffic required expired evidence")
	}
	next.Percentage = 25
	if poolCanaryEvidenceReady(previous, next, view) {
		t.Fatal("advancement accepted without actual candidate evidence")
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	view.ExperimentMetrics[2].Attempts = 20
	view.ExperimentMetrics[2].WindowStart = start
	view.ExperimentMetrics[2].WindowEnd = start.Add(time.Minute)
	if !poolCanaryEvidenceReady(previous, next, view) {
		t.Fatal("valid canary evidence rejected because shadow window expired")
	}
	previous.Mode = "shadow"
	if poolCanaryEvidenceReady(previous, next, view) {
		t.Fatal("first canary skipped shadow evidence")
	}
}

func TestPoolSchedulingOperationDoesNotConfirmSameRevisionDrift(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	key := uuid.NewString()
	response := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, h.authManager.LegacyPoolPolicy("alpha")), read.Header().Get("ETag"), key)
	if response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	cfg, p, raw, err := h.readPoolConfig("alpha")
	if err != nil {
		t.Fatal(err)
	}
	p.Scheduling.ActivePolicy.Selection.Algorithm = "fill-first"
	data, next, err := poolConfigBytes(raw, "alpha", *p.Scheduling)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(h.configFilePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	next.Home = cfg.Home
	h.authManager.SetConfig(next)
	response = poolSchedulingRequest(t, r, "GET", "/pools/alpha/operations/"+key, nil, "", "")
	if response.Code != 409 || ojson.GetBytes(response.Body.Bytes(), "state").String() != "not_committed" {
		t.Fatalf("drift falsely confirmed: %d %s", response.Code, response.Body.String())
	}
}

func TestPoolSchedulingPublishGPTRPMGuardAndExperimentRateLimitCheck(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	r.POST("/pools/:id/policy/validate", h.ValidatePoolScheduling)

	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	if read.Code != 200 {
		t.Fatal(read.Body.String())
	}

	// Preset gpt-rpm-guard with zero per-account-rpm must be rejected.
	invalid := h.authManager.LegacyPoolPolicy("alpha")
	invalid.RulePreset = config.PoolRulePresetGPTRPMGuard
	invalid.RateLimit = config.PoolRateLimitPolicy{PerAccountRPM: 0, MaxQueued: 64, MaxWait: "15s"}
	badResp := poolSchedulingRequest(t, r, "POST", "/pools/alpha/policy/validate", policyBody(t, invalid), "", "")
	if badResp.Code != 422 {
		t.Fatalf("expected 422 for zero RPM with gpt-rpm-guard, got %d %s", badResp.Code, badResp.Body.String())
	}

	// Burst exceeding per-account-rpm must be rejected with 422.
	invalidBurst := h.authManager.LegacyPoolPolicy("alpha")
	invalidBurst.RulePreset = config.PoolRulePresetGPTRPMGuard
	invalidBurst.RateLimit = config.PoolRateLimitPolicy{PerAccountRPM: 8, Burst: 9, MaxQueued: 64, MaxWait: "15s", AffinityWait: "3s"}
	badBurstResp := poolSchedulingRequest(t, r, "POST", "/pools/alpha/policy/validate", policyBody(t, invalidBurst), "", "")
	if badBurstResp.Code != 422 {
		t.Fatalf("expected 422 for burst > per-account-rpm, got %d %s", badBurstResp.Code, badBurstResp.Body.String())
	}

	// Valid gpt-rpm-guard with burst and affinity-wait publishes durably and surfaces rpm_limit in workspace members.
	valid := h.authManager.LegacyPoolPolicy("alpha")
	valid.RulePreset = config.PoolRulePresetGPTRPMGuard
	valid.RateLimit = config.PoolRateLimitPolicy{PerAccountRPM: 8, Burst: 2, MaxQueued: 64, MaxWait: "15s", AffinityWait: "3s"}
	published := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, valid), read.Header().Get("ETag"), uuid.NewString())
	if published.Code != 200 || ojson.GetBytes(published.Body.Bytes(), "state").String() != "effective" {
		t.Fatalf("publish gpt-rpm-guard: %d %s", published.Code, published.Body.String())
	}

	loaded, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	alpha, _ := loaded.AccountPool("alpha")
	if alpha.Scheduling == nil ||
		alpha.Scheduling.ActivePolicy.RulePreset != config.PoolRulePresetGPTRPMGuard ||
		alpha.Scheduling.ActivePolicy.RateLimit.PerAccountRPM != 8 ||
		alpha.Scheduling.ActivePolicy.RateLimit.Burst != 2 ||
		alpha.Scheduling.ActivePolicy.RateLimit.AffinityWait != "3s" {
		t.Fatalf("rate limit not persisted: %+v", alpha.Scheduling)
	}

	afterRead := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	if afterRead.Code != 200 {
		t.Fatal(afterRead.Body.String())
	}
	if gotLimit := ojson.GetBytes(afterRead.Body.Bytes(), "workspace.members.0.rpm_limit").Int(); gotLimit != 8 {
		t.Fatalf("expected member rpm_limit=8, got %d (%s)", gotLimit, afterRead.Body.String())
	}

	// Candidate policy during shadow experiment cannot diverge on rate-limit.
	candidate := valid.Clone()
	candidate.RateLimit = config.PoolRateLimitPolicy{}
	candidate.RulePreset = ""
	expDoc := ojson.NewDocString("{}")
	_ = expDoc.Set("experiment", config.PoolExperiment{
		Mode:            "shadow",
		CandidatePolicy: &candidate,
	})
	expResp := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/experiment", expDoc.Bytes(), afterRead.Header().Get("ETag"), uuid.NewString())
	if expResp.Code != 422 || ojson.GetBytes(expResp.Body.Bytes(), "error").String() != "experiment_admission_mismatch" {
		t.Fatalf("expected experiment_admission_mismatch for diverging rate-limit, got %d %s", expResp.Code, expResp.Body.String())
	}
}

func TestPoolSchedulingSaveGuardsAndErrorMessages(t *testing.T) {
	h, r := poolSchedulingHandlerFixture(t)
	r.POST("/pools/:id/policy/validate", h.ValidatePoolScheduling)
	r.GET("/config", h.ConfigV8)
	r.GET("/account-pools/credentials", h.ListPoolCredentials)

	// 1. Validate returns a descriptive error message when a field is invalid.
	bad := h.authManager.LegacyPoolPolicy("alpha")
	bad.Affinity.TTL = "invalid-duration"
	badResp := poolSchedulingRequest(t, r, "POST", "/pools/alpha/policy/validate", policyBody(t, bad), "", "")
	if badResp.Code != 422 || !strings.Contains(ojson.GetBytes(badResp.Body.Bytes(), "message").String(), "affinity.ttl") {
		t.Fatalf("expected descriptive validation message, got %d %s", badResp.Code, badResp.Body.String())
	}

	// 2. Direct quota-aware publish without promotion returns quota_requires_experiment.
	read := poolSchedulingRequest(t, r, "GET", "/pools/alpha/workspace", nil, "", "")
	quotaPolicy := h.authManager.LegacyPoolPolicy("alpha")
	quotaPolicy.Selection = config.PoolSelectionPolicy{
		Algorithm:         "quota-aware",
		FallbackAlgorithm: "round-robin",
		SoftLimitPercent:  90,
		MaxQuotaAge:       "5m",
	}
	quotaResp := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, quotaPolicy), read.Header().Get("ETag"), uuid.NewString())
	if quotaResp.Code != 409 || ojson.GetBytes(quotaResp.Body.Bytes(), "error").String() != "quota_requires_experiment" {
		t.Fatalf("expected quota_requires_experiment, got %d %s", quotaResp.Code, quotaResp.Body.String())
	}

	// 3. Publish a policy with an empty tier (members: []) and verify PATCH /config round-trip succeeds without false 409.
	p := h.authManager.LegacyPoolPolicy("alpha")
	p.Tiers = append(p.Tiers, config.PoolTier{ID: "backup", Priority: 0, Members: []config.PoolTierMember{}})
	pub := poolSchedulingRequest(t, r, "PUT", "/pools/alpha/policy", policyBody(t, p), read.Header().Get("ETag"), uuid.NewString())
	if pub.Code != 200 {
		t.Fatalf("publish with empty tier failed: %d %s", pub.Code, pub.Body.String())
	}

	readConfig := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/config", nil))
		return w
	}
	cfgResp := readConfig()
	if cfgResp.Code != 200 {
		t.Fatalf("get config failed: %d", cfgResp.Code)
	}
	poolsRaw := ojson.GetBytes(cfgResp.Body.Bytes(), "routing.account-pools.pools").Raw
	doc := ojson.NewDocString(`{"routing":{"account-pools":{"enabled":true}}}`)
	_ = doc.SetRaw("routing.account-pools.pools", poolsRaw)
	_ = doc.Set("routing.account-pools.pools.0.name", "Alpha Renamed")
	patchResp := poolSchedulingRequest(t, r, "PATCH", "/config", doc.Bytes(), cfgResp.Header().Get("ETag"), "")
	if patchResp.Code != 200 {
		t.Fatalf("expected PATCH /config round-trip with migrated pool to succeed, got %d %s", patchResp.Code, patchResp.Body.String())
	}

	// 4. Publishing a policy while global account-pools isolation is disabled returns saved_disabled (not stuck pending).
	cfgResp2 := readConfig()
	disableDoc := ojson.NewDocString(`{"routing":{"account-pools":{"enabled":false}}}`)
	if resp := poolSchedulingRequest(t, r, "PATCH", "/config", disableDoc.Bytes(), cfgResp2.Header().Get("ETag"), ""); resp.Code != 200 {
		t.Fatalf("disable isolation: %d %s", resp.Code, resp.Body.String())
	}
	h.authManager.SetConfig(h.cfg)
	readBeta := poolSchedulingRequest(t, r, "GET", "/pools/beta/workspace", nil, "", "")
	if ojson.GetBytes(readBeta.Body.Bytes(), "workspace.isolation_enabled").Bool() {
		t.Fatalf("expected isolation_enabled=false, got %s", readBeta.Body.String())
	}
	betaPub := poolSchedulingRequest(t, r, "PUT", "/pools/beta/policy", policyBody(t, h.authManager.LegacyPoolPolicy("beta")), readBeta.Header().Get("ETag"), uuid.NewString())
	if betaPub.Code != 200 || ojson.GetBytes(betaPub.Body.Bytes(), "state").String() != "saved_disabled" {
		t.Fatalf("expected 200 saved_disabled when global isolation is off, got %d %s", betaPub.Code, betaPub.Body.String())
	}

	// 5. ListPoolCredentials exposes RPM and in_flight fields.
	creds := poolSchedulingRequest(t, r, "GET", "/account-pools/credentials", nil, "", "")
	if creds.Code != 200 || !ojson.GetBytes(creds.Body.Bytes(), "items.0.rpm_used").Exists() || !ojson.GetBytes(creds.Body.Bytes(), "items.0.rpm_limit").Exists() {
		t.Fatalf("expected RPM fields in ListPoolCredentials, got %d %s", creds.Code, creds.Body.String())
	}
}
