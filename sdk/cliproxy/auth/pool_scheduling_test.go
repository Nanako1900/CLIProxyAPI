package auth

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

func scheduledTestManager(t *testing.T) (*Manager, *poolTestExecutor, *config.Config) {
	t.Helper()
	m, e := newPoolTestManager(t)
	cfg := poolTestConfig()
	for i := range cfg.AccountPools.Pools {
		p := &cfg.AccountPools.Pools[i]
		p.Scheduling = &config.PoolScheduling{SchemaVersion: 1, InstanceID: "instance-" + p.ID, Revision: 1, PolicyRevision: 1, ActivePolicy: m.LegacyPoolPolicy(p.ID), Experiment: config.PoolExperiment{Mode: "off"}}
	}
	m.SetConfig(cfg)
	return m, e, cfg
}

func scheduledCall(m *Manager, e *poolTestExecutor, id string, opts executor.Options) (string, error) {
	response, err := m.Execute(poolTestContext(id), []string{e.Identifier()}, executor.Request{Model: "pool-test-model"}, opts)
	return string(response.Payload), err
}

func TestPoolSchedulingIndependentStateAndReload(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	pick, err := scheduledCall(m, e, "basic", executor.Options{})
	if err != nil || pick != "pool-a1" {
		t.Fatalf("first=%q %v", pick, err)
	}
	before := m.runtimeForPool(poolTestContext("basic"))
	cfg.Routing.QuotaShadow.SoftLimitPercent = 80
	cfg.AccountPools.Pools[1].Scheduling.ActivePolicy.Selection.Algorithm = "fill-first"
	cfg.AccountPools.Pools[1].Scheduling.Revision++
	cfg.AccountPools.Pools[1].Scheduling.PolicyRevision++
	m.SetConfig(cfg)
	after := m.runtimeForPool(poolTestContext("basic"))
	if before.selector != after.selector || before.stats != after.stats {
		t.Fatal("another pool/global observation reset local state")
	}
	if _, err = scheduledCall(m, e, "premium", executor.Options{}); err != nil {
		t.Fatal(err)
	}
	pick, err = scheduledCall(m, e, "basic", executor.Options{})
	if err != nil || pick != "pool-a2" {
		t.Fatalf("next=%q %v", pick, err)
	}
}

func TestPoolSchedulingTierReferencesCannotGrantMembership(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	other, _ := m.GetByID("pool-b1")
	cfg.AccountPools.Pools[0].Scheduling.Revision++
	cfg.AccountPools.Pools[0].Scheduling.PolicyRevision++
	cfg.AccountPools.Pools[0].Scheduling.ActivePolicy.Tiers = []config.PoolTier{{ID: "primary", Priority: 100, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(other), Weight: 1}}}}
	m.SetConfig(cfg)
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err == nil {
		t.Fatal("foreign tier reference was executed")
	}
	if len(e.calls) != 0 {
		t.Fatalf("unexpected dispatches: %v", e.calls)
	}
}

func TestPoolSchedulingAffinitySurvivesAlgorithmChange(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Affinity.Enabled = true
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)
	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"same-session"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil {
		t.Fatal(err)
	}
	old := m.runtimeForPool(poolTestContext("basic")).selector.(*SessionAffinitySelector)
	p.ActivePolicy.Selection.Algorithm = "weighted-round-robin"
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)
	current := m.runtimeForPool(poolTestContext("basic")).selector.(*SessionAffinitySelector)
	if old.cache != current.cache || old.matcher != current.matcher {
		t.Fatal("healthy affinity state was replaced")
	}
	second, err := scheduledCall(m, e, "basic", opts)
	if err != nil || second != first {
		t.Fatalf("binding changed: %q -> %q (%v)", first, second, err)
	}
}

func TestPoolSchedulingShadowDoesNotAdvanceOnlineRotation(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	candidate := p.ActivePolicy
	candidate.Selection.Algorithm = "fill-first"
	p.Revision++
	p.Experiment = config.PoolExperiment{ID: "experiment-test", Mode: "shadow", BaselineRevision: 1, CandidatePolicy: &candidate}
	m.SetConfig(cfg)
	var picks []string
	for range 4 {
		pick, err := scheduledCall(m, e, "basic", executor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		picks = append(picks, pick)
	}
	if !reflect.DeepEqual(picks, []string{"pool-a1", "pool-a2", "pool-a1", "pool-a2"}) || len(e.calls) != 4 {
		t.Fatalf("shadow changed dispatch: %v %v", picks, e.calls)
	}
	r := m.runtimeForPool(poolTestContext("basic"))
	metrics, _ := r.stats.snapshot(time.Now())
	if metrics.Selections != 4 || metrics.Comparable != 4 || metrics.Differences != 2 {
		t.Fatalf("metrics=%+v", metrics)
	}
	other, _ := m.runtimeForPool(poolTestContext("premium")).stats.snapshot(time.Now())
	if other.Selections != 0 {
		t.Fatalf("cross-pool metrics: %+v", other)
	}
}

func TestPoolSchedulingAttemptBudgetAppliesToCountAndStream(t *testing.T) {
	for _, mode := range []string{"execute", "count", "stream"} {
		t.Run(mode, func(t *testing.T) {
			m, e, cfg := scheduledTestManager(t)
			e.fail = true
			cfg.AccountPools.Pools[0].Scheduling.Revision++
			cfg.AccountPools.Pools[0].Scheduling.PolicyRevision++
			cfg.AccountPools.Pools[0].Scheduling.ActivePolicy.Retry = config.PoolRetryPolicy{ExtraRounds: 5, MaxAttemptsTotal: 1, MaxAcquireWait: "0s"}
			m.SetConfig(cfg)
			ctx := poolTestContext("basic")
			req := executor.Request{Model: "pool-test-model"}
			var err error
			switch mode {
			case "execute":
				_, err = m.Execute(ctx, []string{e.Identifier()}, req, executor.Options{})
			case "count":
				_, err = m.ExecuteCount(ctx, []string{e.Identifier()}, req, executor.Options{})
			case "stream":
				_, err = m.ExecuteStream(ctx, []string{e.Identifier()}, req, executor.Options{})
			}
			if err == nil || len(e.calls) != 1 {
				t.Fatalf("budget violated: %v %v", e.calls, err)
			}
		})
	}
}

func TestPoolQuotaUnknownAndExpiredRemainConservative(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	p := config.PoolSelectionPolicy{Algorithm: "quota-aware", FallbackAlgorithm: "round-robin", SoftLimitPercent: 90, MaxQuotaAge: "5m"}
	a := &Auth{ID: "known", Provider: "codex", Quota: QuotaState{ObservedAt: now, Signals: map[string]string{"X-Codex-Primary-Used-Percent": "40", "X-Codex-Primary-Reset-At": "1794704400"}}}
	unknown := &Auth{ID: "kiro", Provider: "kiro4cpa"}
	if _, ok := poolQuotaCandidates([]*Auth{a, unknown}, p, now); ok {
		t.Fatal("plugin quota was treated as fresh")
	}
	a.Quota.ObservedAt = now.Add(-6 * time.Minute)
	if _, ok := poolQuotaCandidates([]*Auth{a}, p, now); ok {
		t.Fatal("stale data participated in quota sorting")
	}
}

func TestPoolMetricsAreNotComputedFromRecentRing(t *testing.T) {
	s := newPoolSchedulingStats()
	now := time.Now()
	for i := 0; i < 450; i++ {
		s.recordDecision(PoolDecision{Timestamp: now, Comparable: true, Actual: "a", Shadow: "a"})
	}
	metrics, recent := s.snapshot(now)
	if metrics.Selections != 450 || metrics.Comparable != 450 || len(recent) != 200 {
		t.Fatalf("metrics=%+v recent=%d", metrics, len(recent))
	}
}

func TestPoolCapacityCancellationAndIndependentLimits(t *testing.T) {
	a := newPoolCapacity(config.PoolAdmissionPolicy{MaxInFlight: 1, MaxQueued: 1})
	b := newPoolCapacity(config.PoolAdmissionPolicy{MaxInFlight: 1})
	release, err := a.acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = a.acquire(ctx, time.Minute); err == nil {
		t.Fatal("canceled queue acquired capacity")
	}
	if active, queued := a.snapshot(); active != 1 || queued != 0 {
		t.Fatalf("capacity leaked: %d %d", active, queued)
	}
	other, err := b.acquire(context.Background(), 0)
	if err != nil {
		t.Fatal("pool A exhausted pool B", err)
	}
	other()
	release()
	release()
	if active, queued := a.snapshot(); active != 0 || queued != 0 {
		t.Fatalf("release not idempotent: %d %d", active, queued)
	}
}

func TestPoolSchedulingExplainPreservesNextSelection(t *testing.T) {
	for _, algorithm := range []string{"round-robin", "weighted-round-robin", "fill-first"} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-affinity-%v", algorithm, affinity), func(t *testing.T) {
				m, e, cfg := scheduledTestManager(t)
				p := cfg.AccountPools.Pools[0].Scheduling
				p.ActivePolicy.Selection.Algorithm = algorithm
				p.ActivePolicy.Affinity.Enabled = affinity
				p.Revision++
				p.PolicyRevision++
				m.SetConfig(cfg)
				for range 5 {
					preview, err := m.ExplainPool("basic", "pool-test-model", nil)
					if err != nil {
						t.Fatal(err)
					}
					second, err := m.ExplainPool("basic", "pool-test-model", nil)
					if err != nil || second.WouldSelect != preview.WouldSelect {
						t.Fatalf("preview mutated cursor: %+v %+v %v", preview, second, err)
					}
					picked, err := scheduledCall(m, e, "basic", executor.Options{})
					if err != nil {
						t.Fatal(err)
					}
					a, _ := m.GetByID(picked)
					if preview.WouldSelect != PoolCredentialRef(a) {
						t.Fatalf("preview=%s actual=%s", preview.WouldSelect, picked)
					}
				}
			})
		}
	}
}
func TestPoolSchedulingCanaryPreservesAssignmentsAndBaselineBindings(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Affinity.Enabled = true
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)
	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"existing"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil {
		t.Fatal(err)
	}
	candidate := p.ActivePolicy
	candidate.Selection.Algorithm = "fill-first"
	p.Revision++
	p.Experiment = config.PoolExperiment{ID: "trial-test", Mode: "canary", BaselineRevision: p.PolicyRevision, CandidatePolicy: &candidate, Percentage: 100}
	m.SetConfig(cfg)
	ctx := m.beginPoolRequest(poolTestContext("basic"), "pool-test-model", opts)
	if scheduledRequest(ctx).arm != "baseline" {
		t.Fatal("existing binding entered canary")
	}
	if next, err := scheduledCall(m, e, "basic", opts); err != nil || first != next {
		t.Fatalf("baseline binding lost: %s %v", next, err)
	}
	newOpts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"new-session"}}}
	ctx = m.beginPoolRequest(poolTestContext("basic"), "pool-test-model", newOpts)
	if scheduledRequest(ctx).arm != "candidate" {
		t.Fatal("100 percent canary did not assign a new session")
	}
	before := m.runtimeForPool(ctx)
	if _, err := scheduledCall(m, e, "basic", newOpts); err != nil {
		t.Fatal(err)
	}
	p.Revision++
	p.Experiment.Percentage = 1
	m.SetConfig(cfg)
	current := m.runtimeForPool(poolTestContext("basic"))
	if current.candidate != before.candidate || current.assignments != before.assignments {
		t.Fatal("percentage update reset experiment state")
	}
	ctx = m.beginPoolRequest(poolTestContext("basic"), "pool-test-model", newOpts)
	if scheduledRequest(ctx).arm != "candidate" {
		t.Fatal("percentage update reassigned an existing session")
	}
}
func TestPoolSchedulingPrincipalBindingsAndResultsAreIsolated(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	cfg.PoolClients = append(cfg.PoolClients, config.PoolClient{ID: "second", APIKey: "second-key", AllowedPools: []string{"basic"}})
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Affinity.Enabled = true
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)
	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"shared"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil {
		t.Fatal(err)
	}
	otherCtx := pool.WithScope(context.Background(), pool.Scope{ID: "basic", Provider: "config-inline", Principal: "second-key"})
	response, err := m.Execute(otherCtx, []string{e.Identifier()}, executor.Request{Model: "pool-test-model"}, opts)
	if err != nil || string(response.Payload) == first {
		t.Fatalf("principal binding was shared: %s %v", response.Payload, err)
	}
	affinity := m.runtimeForPool(poolTestContext("basic")).selector.(*SessionAffinitySelector)
	primary, _ := extractExplicitSessionIDs(opts.Headers, nil, nil)
	key := poolAffinityKey(poolTestContext("basic"), "mixed", primary, "pool-test-model")
	if got, ok := affinity.cache.Get(key); !ok || got != first {
		t.Fatal("missing first binding")
	}
	affinity.OnResultContext(poolTestContext("basic"), Result{AuthID: first, Provider: "mixed", Model: "pool-test-model", Options: opts, Error: &Error{HTTPStatus: 401}})
	if _, ok := affinity.cache.Get(key); ok {
		t.Fatal("failed scoped binding was not invalidated")
	}
	if got, ok := affinity.cache.Get(poolAffinityKey(otherCtx, "mixed", primary, "pool-test-model")); !ok || got != string(response.Payload) {
		t.Fatal("another principal's binding was invalidated")
	}
}
func TestPoolSchedulingQuotaShadowUnknownIsNotComparable(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	candidate := p.ActivePolicy
	candidate.Selection = config.PoolSelectionPolicy{Algorithm: "quota-aware", FallbackAlgorithm: "round-robin", SoftLimitPercent: 90, MaxQuotaAge: "5m"}
	p.Revision++
	p.Experiment = config.PoolExperiment{ID: "trial-unknown", Mode: "shadow", BaselineRevision: p.PolicyRevision, CandidatePolicy: &candidate}
	m.SetConfig(cfg)
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil {
		t.Fatal(err)
	}
	view, _ := m.PoolSchedulingView("basic")
	if view.ExperimentMetrics[0].Comparable != 0 || view.Recent[0].Reason != "quota_data_incomplete" || len(e.calls) != 1 {
		t.Fatalf("misleading shadow evidence: %+v", view.ExperimentMetrics[0])
	}
}
func TestPoolSchedulingExternalSameRevisionEditFailsClosed(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	cfg.AccountPools.Pools[0].Scheduling.ActivePolicy.Selection.Algorithm = "fill-first"
	m.SetConfig(cfg)
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err == nil || len(e.calls) != 0 {
		t.Fatalf("drift executed: %v", err)
	}
	view, _ := m.PoolSchedulingView("basic")
	if !view.Drift {
		t.Fatal("drift not surfaced")
	}
}
func TestPoolQuotaRejectsNonFiniteSignals(t *testing.T) {
	now := time.Now()
	p := config.PoolSelectionPolicy{Algorithm: "quota-aware", FallbackAlgorithm: "round-robin", MaxQuotaAge: "5m", SoftLimitPercent: 90}
	for _, value := range []float64{math.NaN(), math.Inf(1), -1, 101} {
		a := &Auth{Provider: "codex", Quota: QuotaState{ObservedAt: now, Signals: map[string]string{"X-Codex-Primary-Used-Percent": fmt.Sprint(value)}}}
		if _, ok := poolQuotaCandidates([]*Auth{a}, p, now); ok {
			t.Fatalf("accepted non-finite or out-of-range quota: %v", value)
		}
	}
}
func TestPoolCapacityDisableWakesQueuedAcquisitions(t *testing.T) {
	capacity := newPoolCapacity(config.PoolAdmissionPolicy{MaxInFlight: 1, MaxQueued: 1})
	release, err := capacity.acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	waiter := &poolWaiter{ready: make(chan struct{}), principal: "test"}
	capacity.mu.Lock()
	capacity.queue = append(capacity.queue, waiter)
	capacity.mu.Unlock()
	capacity.close()
	<-waiter.ready
	if waiter.err == nil || waiter.granted {
		t.Fatal("disabled pool granted a queued request")
	}
	release()
	if active, queued := capacity.snapshot(); active != 0 || queued != 0 {
		t.Fatal("disabled pool leaked capacity")
	}
	if _, err := capacity.acquire(context.Background(), 0); err == nil {
		t.Fatal("disabled capacity admitted a request")
	}
}

func TestPoolSchedulingViewOwnsSnapshotsAndDisabledPolicy(t *testing.T) {
	m, _, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Selection.Algorithm = "fill-first"
	p.Revision++
	p.PolicyRevision++
	candidate := p.ActivePolicy.Clone()
	p.Experiment = config.PoolExperiment{ID: "test-experiment", Mode: "shadow", BaselineRevision: p.PolicyRevision, CandidatePolicy: &candidate}
	m.SetConfig(cfg)
	view, _ := m.PoolSchedulingView("basic")
	if len(view.SuggestedPolicy.Tiers) == 0 || len(view.SuggestedPolicy.Tiers[0].Members) == 0 {
		t.Fatal("fixture requires tier members")
	}
	view.SuggestedPolicy.Tiers[0].Members[0].Weight = 99
	view.Scheduling.ActivePolicy.Tiers[0].Members[0].Weight = 98
	view.Scheduling.Experiment.CandidatePolicy.Tiers[0].Members[0].Weight = 97
	again, _ := m.PoolSchedulingView("basic")
	if !reflect.DeepEqual(again.Scheduling, p) || !reflect.DeepEqual(again.SuggestedPolicy, p.ActivePolicy) {
		t.Fatal("view mutated runtime")
	}
	disabled := false
	cfg.AccountPools.Pools[0].Enabled = &disabled
	m.SetConfig(cfg)
	saved, _ := m.PoolSchedulingView("basic")
	if saved.EffectiveRevision != 0 || saved.Enabled || saved.Scheduling == nil || !reflect.DeepEqual(saved.SuggestedPolicy, p.ActivePolicy) {
		t.Fatalf("disabled policy lost: %+v", saved)
	}
}

func TestPoolSchedulingArmCapacityPreservesExistingConversation(t *testing.T) {
	assignments := newPoolArmAssignments()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < defaultMaxSessionEntries; i++ {
		assignments.bind(fmt.Sprint(i), "candidate", now)
	}
	if got := assignments.bind("0", "baseline", now.Add(time.Hour)); got != "candidate" {
		t.Fatalf("existing session moved: %s", got)
	}
	if got := assignments.bind("new", "candidate", now.Add(time.Hour)); got != "baseline" {
		t.Fatalf("capacity overflow: %s", got)
	}
	if got := assignments.get("0", now.Add(7*24*time.Hour)); got != "candidate" {
		t.Fatalf("binding TTL was not refreshed: %s", got)
	}
}

func TestPoolSchedulingCompiledCacheTracksIdentityAndStaysBounded(t *testing.T) {
	a := &Auth{ID: "account", Provider: "codex", Metadata: map[string]any{"scheduling_id": "stable-original"}}
	policy := config.PoolPolicy{Selection: config.PoolSelectionPolicy{Algorithm: "weighted-round-robin"}, UnlistedMembers: "disabled", Tiers: []config.PoolTier{{ID: "tier", Priority: 7, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a), Weight: 3}}}}}
	compiled := compilePoolPolicy(policy)
	if rule, ok := compiled.rule(a); !ok || rule.weight != 3 {
		t.Fatal("missing rule")
	}
	rotated := a.Clone()
	rotated.ID = "rotated-account"
	if _, ok := compiled.rule(rotated); !ok {
		t.Fatal("rotation broke stable identity")
	}
	rotated.Metadata["scheduling_id"] = "new-identity"
	if _, ok := compiled.rule(rotated); ok {
		t.Fatal("cache gave new identity an old rule")
	}
	for i := 0; i < 10100; i++ {
		compiled.rule(&Auth{ID: fmt.Sprint(i), Provider: "codex"})
	}
	if compiled.cached.Load() > 10000 {
		t.Fatal("unbounded rule cache")
	}
	projected := compiled.apply(a)
	if authPriority(projected) != 7 || authWeight(projected) != 3 || authPriority(a) != 0 || authWeight(a) != 1 {
		t.Fatal("projection mutated physical scheduling attributes")
	}
}

func TestPoolSchedulingPromotionKeepsCandidateAffinity(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Affinity.Enabled = true
	p.Revision++
	p.PolicyRevision++
	candidate := p.ActivePolicy.Clone()
	candidate.Selection.Algorithm = "weighted-round-robin"
	p.Experiment = config.PoolExperiment{ID: "promote-trial", Mode: "canary", BaselineRevision: p.PolicyRevision, CandidatePolicy: &candidate, Percentage: 100}
	m.SetConfig(cfg)
	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"promoted-session"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil {
		t.Fatal(err)
	}
	p.ActivePolicy = candidate
	p.Experiment = config.PoolExperiment{Mode: "off"}
	p.Revision++
	p.PolicyRevision = p.Revision
	m.SetConfig(cfg)
	next, err := scheduledCall(m, e, "basic", opts)
	if err != nil || next != first {
		t.Fatalf("promotion lost candidate binding: %q -> %q (%v)", first, next, err)
	}
}

func TestPoolQuotaCodexDualWindowCoarseBandAndPerish(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	p := config.PoolSelectionPolicy{
		Algorithm:         "quota-aware",
		FallbackAlgorithm: "round-robin",
		SoftLimitPercent:  90,
		MaxQuotaAge:       "5m",
	}
	codexAuth := func(id string, observed time.Time, signals map[string]string) *Auth {
		return &Auth{
			ID:       id,
			Provider: "codex",
			Quota:    QuotaState{ObservedAt: observed, Signals: signals},
		}
	}
	idsOf := func(auths []*Auth) []string {
		out := make([]string, len(auths))
		for i, a := range auths {
			out[i] = a.ID
		}
		return out
	}

	// 1. Coarse 5% top band: 92% remaining and 89% remaining (3% apart) must BOTH stay in top band
	// so load spreads instead of hammering a single account, while 60% remaining is excluded.
	a92 := codexAuth("a92", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "8",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "10000",
		"X-Codex-Secondary-Used-Percent":        "8",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	a89 := codexAuth("a89", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "11",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "10000",
		"X-Codex-Secondary-Used-Percent":        "11",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	a60 := codexAuth("a60", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "40",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "10000",
		"X-Codex-Secondary-Used-Percent":        "40",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	band, complete := poolQuotaCandidates([]*Auth{a92, a89, a60}, p, now)
	if !complete || !reflect.DeepEqual(idsOf(band), []string{"a92", "a89"}) {
		t.Fatalf("expected 5%% top band [a92 a89] complete=true, got %v complete=%v", idsOf(band), complete)
	}

	// 2. Dual-window balance: weekly 80% remaining + 5h 80% remaining beats weekly 90% + 5h 15% (about to hit 5h wall).
	balanced := codexAuth("balanced", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "20",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "14400",
		"X-Codex-Secondary-Used-Percent":        "20",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	shortTight := codexAuth("short-tight", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "85",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "14400",
		"X-Codex-Secondary-Used-Percent":        "10",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	dualPick, complete := poolQuotaCandidates([]*Auth{balanced, shortTight}, p, now)
	if !complete || !reflect.DeepEqual(idsOf(dualPick), []string{"balanced"}) {
		t.Fatalf("expected balanced dual-window account to beat tight 5h account, got %v complete=%v", idsOf(dualPick), complete)
	}

	// 3. Perish bonus: account with 60% weekly quota expiring in 1 day beats equal-remaining account with 6 days left.
	expiring := codexAuth("expiring", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "40",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "14400",
		"X-Codex-Secondary-Used-Percent":        "40",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "86400", // 1 day left -> ~45.7% perishing
	})
	plentyTime := codexAuth("plenty-time", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "40",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "14400",
		"X-Codex-Secondary-Used-Percent":        "40",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "518400", // 6 days left -> 0% perishing
	})
	perishPick, complete := poolQuotaCandidates([]*Auth{plentyTime, expiring}, p, now)
	if !complete || !reflect.DeepEqual(idsOf(perishPick), []string{"expiring"}) {
		t.Fatalf("expected expiring-quota account to win via perish bonus, got %v complete=%v", idsOf(perishPick), complete)
	}

	// 4. x-codex-limit-reached: true marks the account soft-limited even when used-percent < 90%.
	limitReached := codexAuth("limit-reached", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "50",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "10000",
		"X-Codex-Secondary-Used-Percent":        "50",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
		"X-Codex-Limit-Reached":                 "true",
	})
	limitPick, complete := poolQuotaCandidates([]*Auth{limitReached, a60}, p, now)
	if !complete || !reflect.DeepEqual(idsOf(limitPick), []string{"a60"}) {
		t.Fatalf("expected limit-reached account excluded in favor of a60, got %v complete=%v", idsOf(limitPick), complete)
	}

	// 5. Expired 5h short window inside a fresh active 7d snapshot stays fresh (shortRem = 1.0).
	rolledShort := codexAuth("rolled-short", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "88",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-At":              fmt.Sprint(now.Add(-10 * time.Second).Unix()),
		"X-Codex-Secondary-Used-Percent":        "20",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	rolledPick, complete := poolQuotaCandidates([]*Auth{rolledShort, a60}, p, now)
	if !complete || !reflect.DeepEqual(idsOf(rolledPick), []string{"rolled-short"}) {
		t.Fatalf("expected rolled 5h window inside fresh 7d snapshot to stay fresh and win, got %v complete=%v", idsOf(rolledPick), complete)
	}

	// 6. Partial freshness: soft-limited fresh account is protected while stale/unobserved supported account rotates in,
	// and complete stays false so shadow/readiness semantics stay conservative.
	softFresh := codexAuth("soft-fresh", now, map[string]string{
		"X-Codex-Primary-Used-Percent":          "95",
		"X-Codex-Primary-Window-Minutes":        "300",
		"X-Codex-Primary-Reset-After-Seconds":   "10000",
		"X-Codex-Secondary-Used-Percent":        "95",
		"X-Codex-Secondary-Window-Minutes":      "10080",
		"X-Codex-Secondary-Reset-After-Seconds": "500000",
	})
	unobserved := &Auth{ID: "unobserved", Provider: "codex"}
	partialPick, complete := poolQuotaCandidates([]*Auth{softFresh, unobserved}, p, now)
	if complete || !reflect.DeepEqual(idsOf(partialPick), []string{"unobserved"}) {
		t.Fatalf("expected partial freshness to protect softFresh and rotate unobserved with complete=false, got %v complete=%v", idsOf(partialPick), complete)
	}
	partialWithHealthy, complete := poolQuotaCandidates([]*Auth{softFresh, a92, unobserved}, p, now)
	if complete || !reflect.DeepEqual(idsOf(partialWithHealthy), []string{"a92", "unobserved"}) {
		t.Fatalf("expected partial freshness to include [a92 unobserved] and protect softFresh, got %v complete=%v", idsOf(partialWithHealthy), complete)
	}
}

type codexPoolTestExecutor struct {
	mu    sync.Mutex
	calls []string
}

func (*codexPoolTestExecutor) Identifier() string { return "codex" }
func (e *codexPoolTestExecutor) Execute(_ context.Context, a *Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, a.ID)
	e.mu.Unlock()
	return executor.Response{Payload: []byte(a.ID)}, nil
}
func (e *codexPoolTestExecutor) CountTokens(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (executor.Response, error) {
	return e.Execute(ctx, a, r, o)
}
func (e *codexPoolTestExecutor) ExecuteStream(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (*executor.StreamResult, error) {
	if _, err := e.Execute(ctx, a, r, o); err != nil {
		return nil, err
	}
	ch := make(chan executor.StreamChunk, 1)
	ch <- executor.StreamChunk{Payload: []byte(a.ID)}
	close(ch)
	return &executor.StreamResult{Chunks: ch}, nil
}
func (*codexPoolTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) { return a, nil }
func (*codexPoolTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("unexpected direct execution")
}

func TestPoolSchedulingPrefersCodexWebsocketAuths(t *testing.T) {
	for _, alg := range []string{"round-robin", "weighted-round-robin", "fill-first", "quota-aware"} {
		t.Run(alg, func(t *testing.T) {
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			t.Cleanup(m.StopAutoRefresh)
			exec := &codexPoolTestExecutor{}
			m.RegisterExecutor(exec)

			enabled := true
			cfg := &config.Config{SDKConfig: config.SDKConfig{
				AccountPools: config.AccountPoolsConfig{
					Enabled: true,
					Pools:   []config.AccountPool{{ID: "codex-pool", Name: "Codex Pool", Enabled: &enabled}},
				},
				PoolClients: []config.PoolClient{{ID: "client", APIKey: "test-key", AllowedPools: []string{"*"}}},
			}}
			m.SetConfig(cfg)
			m.SetRetryConfig(0, 0, 0)

			now := time.Now()
			wsOff := &Auth{
				ID:       "codex-ws-off",
				Provider: "codex",
				PoolID:   "codex-pool",
				Status:   StatusActive,
				Metadata: map[string]any{"pool_id": "codex-pool", "websockets": false},
				Quota: QuotaState{ObservedAt: now, Signals: map[string]string{
					"X-Codex-Primary-Used-Percent":          "10",
					"X-Codex-Primary-Window-Minutes":        "300",
					"X-Codex-Primary-Reset-After-Seconds":   "10000",
					"X-Codex-Secondary-Used-Percent":        "10",
					"X-Codex-Secondary-Window-Minutes":      "10080",
					"X-Codex-Secondary-Reset-After-Seconds": "500000",
				}},
			}
			wsOn := &Auth{
				ID:       "codex-ws-on",
				Provider: "codex",
				PoolID:   "codex-pool",
				Status:   StatusActive,
				Metadata: map[string]any{"pool_id": "codex-pool", "websockets": true},
				Quota: QuotaState{ObservedAt: now, Signals: map[string]string{
					"X-Codex-Primary-Used-Percent":          "12",
					"X-Codex-Primary-Window-Minutes":        "300",
					"X-Codex-Primary-Reset-After-Seconds":   "10000",
					"X-Codex-Secondary-Used-Percent":        "12",
					"X-Codex-Secondary-Window-Minutes":      "10080",
					"X-Codex-Secondary-Reset-After-Seconds": "500000",
				}},
			}
			for _, a := range []*Auth{wsOff, wsOn} {
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.4", Object: "model"}})
				id := a.ID
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}

			policy := m.LegacyPoolPolicy("codex-pool")
			policy.RulePreset = config.PoolRulePresetGPTRPMGuard
			policy.RateLimit = config.PoolRateLimitPolicy{PerAccountRPM: 2, Burst: 0, MaxQueued: 0, MaxWait: "0s"}
			policy.Selection = config.PoolSelectionPolicy{
				Algorithm:         alg,
				FallbackAlgorithm: "round-robin",
				SoftLimitPercent:  90,
				MaxQuotaAge:       "5m",
			}
			cfg.AccountPools.Pools[0].Scheduling = &config.PoolScheduling{
				SchemaVersion:  1,
				InstanceID:     "instance-codex-pool",
				Revision:       1,
				PolicyRevision: 1,
				ActivePolicy:   policy,
				Experiment:     config.PoolExperiment{Mode: "off"},
			}
			m.SetConfig(cfg)

			wsCtx := executor.WithDownstreamWebsocket(poolTestContext("codex-pool"))
			// First 2 WS requests must prefer codex-ws-on despite codex-ws-off sorting earlier and having 2% more quota.
			for i := 0; i < 2; i++ {
				resp, err := m.Execute(wsCtx, []string{"codex"}, executor.Request{Model: "gpt-5.4"}, executor.Options{})
				if err != nil || string(resp.Payload) != "codex-ws-on" {
					t.Fatalf("ws call %d expected codex-ws-on, got %q (%v)", i+1, string(resp.Payload), err)
				}
			}
			// Once codex-ws-on hits 2/2 RPM, 3rd WS request spills over to codex-ws-off instead of failing.
			resp3, err := m.Execute(wsCtx, []string{"codex"}, executor.Request{Model: "gpt-5.4"}, executor.Options{})
			if err != nil || string(resp3.Payload) != "codex-ws-off" {
				t.Fatalf("3rd ws call expected spillover to codex-ws-off, got %q (%v)", string(resp3.Payload), err)
			}
		})
	}
}
