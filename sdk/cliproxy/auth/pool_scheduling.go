package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	config "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

// PoolRuntime owns policy-specific state; credential health remains in Manager.
// Published fields are immutable. Mutable counters and capacity have their own locks.
type PoolRuntime struct {
	activePolicy    *compiledPoolPolicy
	candidatePolicy *compiledPoolPolicy
	config          config.PoolScheduling
	// source belongs to Manager's immutable configuration snapshot. Pointer equality
	// proves reconciliation accepted it without walking every tier on admission.
	source          *config.PoolScheduling
	selector        Selector
	candidate       Selector
	stats           *poolSchedulingStats
	capacity        *poolCapacity
	rpm             *poolRPMLimiter
	experimentStats [3]*poolSchedulingStats
	assignments     *poolArmAssignments
	salt            [32]byte
}

type poolRequestKey struct{}
type poolRequestState struct {
	model        string
	headers      http.Header
	compiled     *compiledPoolPolicy
	runtime      *PoolRuntime
	policy       config.PoolPolicy
	selector     Selector
	arm          string
	attempts     atomic.Int64
	pendingRPMMu sync.Mutex
	pendingRPM   *poolRPMReservation
	pendingCapMu sync.Mutex
	pendingCap   func()
}

func (s *poolRequestState) setPendingRPM(res *poolRPMReservation) {
	if s == nil {
		res.refund()
		return
	}
	s.pendingRPMMu.Lock()
	previous := s.pendingRPM
	s.pendingRPM = res
	s.pendingRPMMu.Unlock()
	if previous != nil && previous != res {
		previous.refund()
	}
}

func (s *poolRequestState) hasPendingRPM(authID string) bool {
	if s == nil || authID == "" {
		return false
	}
	s.pendingRPMMu.Lock()
	ok := s.pendingRPM != nil && s.pendingRPM.authID == authID
	s.pendingRPMMu.Unlock()
	return ok
}

func (s *poolRequestState) commitPendingRPM(authID string) bool {
	if s == nil {
		return false
	}
	s.pendingRPMMu.Lock()
	res := s.pendingRPM
	if res != nil && res.authID == authID {
		res.commit()
		s.pendingRPM = nil
		s.pendingRPMMu.Unlock()
		return true
	}
	s.pendingRPMMu.Unlock()
	return false
}

func (s *poolRequestState) refundPendingRPM() {
	if s == nil {
		return
	}
	s.pendingRPMMu.Lock()
	res := s.pendingRPM
	s.pendingRPM = nil
	s.pendingRPMMu.Unlock()
	res.refund()
}

func (s *poolRequestState) setPendingCapacity(release func()) {
	if s == nil {
		if release != nil {
			release()
		}
		return
	}
	s.pendingCapMu.Lock()
	previous := s.pendingCap
	s.pendingCap = release
	s.pendingCapMu.Unlock()
	if previous != nil {
		previous()
	}
}

func (s *poolRequestState) takePendingCapacity() func() {
	if s == nil {
		return nil
	}
	s.pendingCapMu.Lock()
	release := s.pendingCap
	s.pendingCap = nil
	s.pendingCapMu.Unlock()
	return release
}

func (s *poolRequestState) releasePendingCapacity() {
	if release := s.takePendingCapacity(); release != nil {
		release()
	}
}

func (m *Manager) refundPendingPoolRPM(ctx context.Context) {
	if state := scheduledRequest(ctx); state != nil {
		state.refundPendingRPM()
		state.releasePendingCapacity()
	}
}

func scheduledRequest(ctx context.Context) *poolRequestState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(poolRequestKey{}).(*poolRequestState)
	return state
}

func (m *Manager) poolSchedulingConfigured(ctx context.Context) bool {
	if scheduledRequest(ctx) != nil {
		return true
	}
	scope, ok := pool.FromContext(ctx)
	if !ok {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil {
		return false
	}
	p, exists := cfg.AccountPool(scope.ID)
	return exists && p.Scheduling != nil
}

func poolAffinityKey(ctx context.Context, provider, session, model string) string {
	if _, scoped := pool.FromContext(ctx); scoped {
		session = pool.Namespace(ctx, session)
	}
	return provider + "::" + session + "::" + model
}

// PoolCredentialRef is a non-secret reference to the host credential identity.
// Membership must always be checked independently of this reference.
func PoolCredentialRef(a *Auth) string {
	if a == nil {
		return ""
	}
	key := poolCredentialIdentity(a)
	sum := sha256.Sum256([]byte(key[0] + "\x00" + key[1]))
	ref := [37]byte{'c', 'r', 'e', 'd', '-'}
	hex.Encode(ref[5:], sum[:16])
	return string(ref[:])
}

func poolCredentialIdentity(a *Auth) [2]string {
	id := a.ID
	if stable, ok := a.Metadata["scheduling_id"].(string); ok && stable != "" {
		id = stable
	}
	return [2]string{a.Provider, id}
}

func poolBasicSelector(algorithm string) Selector {
	switch algorithm {
	case "weighted-round-robin":
		return &WeightedRoundRobinSelector{}
	case "fill-first":
		return &FillFirstSelector{}
	default:
		return &RoundRobinSelector{}
	}
}

type poolLoadLookupFunc func(authID string) (rpmUsed int, inFlight int)

// poolLoadBalancedSelector prefers the least-loaded ready accounts (lowest active
// RPM + in-flight count, normalized by weight for weighted-round-robin) before
// delegating ties to the underlying fallback selector. Placed inside SessionAffinitySelector
// so healthy bound sessions preserve prompt-cache affinity while new/spillover traffic spreads.
type poolLoadBalancedSelector struct {
	fallback Selector
	weighted bool
	loadOf   poolLoadLookupFunc
}

func (s *poolLoadBalancedSelector) Pick(ctx context.Context, provider, model string, opts executor.Options, auths []*Auth) (*Auth, error) {
	if len(auths) <= 1 || s.loadOf == nil {
		return s.fallback.Pick(ctx, provider, model, opts, auths)
	}
	candidates := preferCodexWebsocketAuths(ctx, provider, highestPriorityAuths(auths))
	if len(candidates) <= 1 {
		return s.fallback.Pick(ctx, provider, model, opts, candidates)
	}
	best := make([]*Auth, 0, len(candidates))
	if s.weighted {
		if positive := positiveWeightAuths(candidates); len(positive) > 0 {
			candidates = positive
		}
		minRatio := math.Inf(1)
		for _, a := range candidates {
			if a == nil {
				continue
			}
			rpmUsed, inFlight := s.loadOf(a.ID)
			w := authWeight(a)
			if w < 1 {
				w = 1
			}
			ratio := float64(rpmUsed+inFlight) / float64(w)
			if ratio < minRatio-1e-6 {
				minRatio = ratio
				best = []*Auth{a}
			} else if math.Abs(ratio-minRatio) <= 1e-6 {
				best = append(best, a)
			}
		}
	} else {
		minLoad := math.MaxInt
		for _, a := range candidates {
			if a == nil {
				continue
			}
			rpmUsed, inFlight := s.loadOf(a.ID)
			load := rpmUsed + inFlight
			if load < minLoad {
				minLoad = load
				best = []*Auth{a}
			} else if load == minLoad {
				best = append(best, a)
			}
		}
	}
	if len(best) == 0 {
		best = candidates
	}
	return s.fallback.Pick(ctx, provider, model, opts, best)
}

func (m *Manager) poolLoadLookup(rpm *poolRPMLimiter) poolLoadLookupFunc {
	return func(authID string) (int, int) {
		rpmUsed := 0
		if rpm != nil {
			rpmUsed = rpm.usedForAuth(authID, rpm.now())
		}
		inFlight := 0
		if m != nil {
			m.mu.RLock()
			inFlight = m.poolActive[authID]
			m.mu.RUnlock()
		}
		return rpmUsed, inFlight
	}
}

func poolPolicySelector(policy config.PoolPolicy, prior Selector, previous *config.PoolPolicy, loadOf ...poolLoadLookupFunc) Selector {
	algorithm := policy.Selection.Algorithm
	if algorithm == "quota-aware" {
		algorithm = policy.Selection.FallbackAlgorithm
	}
	var fallback Selector = poolBasicSelector(algorithm)
	var lookup poolLoadLookupFunc
	if len(loadOf) > 0 {
		lookup = loadOf[0]
	}
	if policy.RateLimit.Enabled() && algorithm != "fill-first" && lookup != nil {
		fallback = &poolLoadBalancedSelector{
			fallback: fallback,
			weighted: algorithm == "weighted-round-robin",
			loadOf:   lookup,
		}
	}
	if policy.Selection.Algorithm == "quota-aware" {
		fallback = &poolQuotaSelector{fallback: fallback, policy: policy.Selection}
	}
	if !policy.Affinity.Enabled {
		return fallback
	}
	if old, ok := prior.(*SessionAffinitySelector); ok && previous != nil && previous.Affinity == policy.Affinity {
		// Replacing weights or the fallback algorithm must not clear healthy bindings.
		return &SessionAffinitySelector{fallback: fallback, cache: old.cache, matcher: old.matcher,
			subagentAffinity: old.subagentAffinity, rebindOnQuotaOnly: old.rebindOnQuotaOnly, rebindOnNever: old.rebindOnNever}
	}
	ttl, _ := time.ParseDuration(policy.Affinity.TTL)
	subagents := policy.Affinity.Subagents
	return NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: fallback, TTL: ttl, SubagentAffinity: &subagents, RebindOn: policy.Affinity.RebindOn})
}

func samePoolSelection(a, b config.PoolPolicy) bool {
	return a.Selection == b.Selection && a.Affinity == b.Affinity && a.UnlistedMembers == b.UnlistedMembers && a.RateLimit.Enabled() == b.RateLimit.Enabled() && reflect.DeepEqual(a.Tiers, b.Tiers)
}

func (m *Manager) reconcilePoolRuntimesLocked(cfg *config.Config) {
	old := m.poolRuntimes
	next := make(map[string]*PoolRuntime)
	if cfg.AccountPools.Enabled {
		for _, p := range cfg.AccountPools.Pools {
			prior := old[p.ID]
			if p.IsEnabled() && prior != nil && (p.Scheduling == nil || p.Scheduling.InstanceID == prior.config.InstanceID && (p.Scheduling.Revision < prior.config.Revision || p.Scheduling.Revision == prior.config.Revision && !reflect.DeepEqual(*p.Scheduling, prior.config))) {
				next[p.ID] = prior
				continue
			}
			if !p.IsEnabled() || p.Scheduling == nil || p.Scheduling.Validate() != nil {
				continue
			}
			s := p.Scheduling.Clone()
			r := &PoolRuntime{config: s, source: p.Scheduling, stats: newPoolSchedulingStats(), capacity: newPoolCapacity(s.ActivePolicy.Admission), rpm: newPoolRPMLimiter(s.ActivePolicy.RateLimit), assignments: newPoolArmAssignments()}
			r.activePolicy = compilePoolPolicy(s.ActivePolicy)
			if s.Experiment.CandidatePolicy != nil {
				r.candidatePolicy = compilePoolPolicy(*s.Experiment.CandidatePolicy)
			}
			_, _ = rand.Read(r.salt[:])
			for i := range r.experimentStats {
				r.experimentStats[i] = newPoolSchedulingStats()
			}
			if prior != nil && prior.config.InstanceID == s.InstanceID {
				r.capacity, r.rpm, r.salt = prior.capacity, prior.rpm, prior.salt
				if r.rpm == nil {
					r.rpm = newPoolRPMLimiter(s.ActivePolicy.RateLimit)
				}
				if prior.config.PolicyRevision == s.PolicyRevision {
					r.stats = prior.stats
				}
				if samePoolExperiment(prior.config.Experiment, s.Experiment) {
					r.experimentStats, r.assignments = prior.experimentStats, prior.assignments
				}
				r.capacity.update(s.ActivePolicy.Admission)
				r.rpm.update(s.ActivePolicy.RateLimit)
				if prior.config.Experiment.Mode == "canary" && s.Experiment.Mode == "off" && prior.config.Experiment.CandidatePolicy != nil && reflect.DeepEqual(*prior.config.Experiment.CandidatePolicy, s.ActivePolicy) {
					mergePoolAffinityBindings(prior.selector, prior.candidate)
				}
				if samePoolSelection(prior.config.ActivePolicy, s.ActivePolicy) {
					r.selector = prior.selector
				}
			}
			loadLookup := m.poolLoadLookup(r.rpm)
			if r.selector == nil {
				if prior != nil && prior.config.InstanceID == s.InstanceID {
					r.selector = poolPolicySelector(s.ActivePolicy, prior.selector, &prior.config.ActivePolicy, loadLookup)
				} else {
					r.selector = poolPolicySelector(s.ActivePolicy, nil, nil, loadLookup)
				}
			}
			if s.Experiment.Mode != "off" && s.Experiment.CandidatePolicy != nil {
				if prior != nil && prior.config.InstanceID == s.InstanceID && samePoolExperiment(prior.config.Experiment, s.Experiment) && prior.config.Experiment.Mode == s.Experiment.Mode {
					r.candidate = prior.candidate
				}
				if r.candidate == nil {
					r.candidate = poolPolicySelector(*s.Experiment.CandidatePolicy, nil, nil, loadLookup)
				}
			}
			next[p.ID] = r
		}
	}
	m.poolRuntimes = next
	for id, previous := range old {
		if current := next[id]; current == nil || current.capacity != previous.capacity {
			previous.capacity.close()
		}
		if current := next[id]; current == nil || current.rpm != previous.rpm {
			previous.rpm.close()
		}
		for _, selector := range []Selector{previous.selector, previous.candidate} {
			retained := false
			// Selectors and affinity caches are never shared across pool instances.
			if current := next[id]; current != nil {
				for _, active := range []Selector{current.selector, current.candidate} {
					if selector == active {
						retained = true
						break
					}
					a, okA := selector.(*SessionAffinitySelector)
					b, okB := active.(*SessionAffinitySelector)
					if okA && okB && a.cache == b.cache {
						retained = true
						break
					}
				}
			}
			if !retained {
				if stoppable, ok := selector.(StoppableSelector); ok {
					stoppable.Stop()
				}
			}
		}
	}
}

func (m *Manager) runtimeForPool(ctx context.Context) *PoolRuntime {
	if state := scheduledRequest(ctx); state != nil {
		return state.runtime
	}
	scope, ok := pool.FromContext(ctx)
	if !ok {
		return nil
	}
	m.mu.RLock()
	r := m.poolRuntimes[scope.ID]
	m.mu.RUnlock()
	return r
}

func (m *Manager) beginPoolRequest(ctx context.Context, model string, opts executor.Options) context.Context {
	if scheduledRequest(ctx) != nil {
		return ctx
	}
	r := m.runtimeForPool(ctx)
	if r == nil {
		return ctx
	}
	state := &poolRequestState{model: model, headers: opts.Headers.Clone(), compiled: r.activePolicy, runtime: r, policy: r.config.ActivePolicy, selector: r.selector, arm: "baseline"}
	if r.config.Experiment.Mode == "canary" && r.candidate != nil {
		id, parent := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
		// LCP-only conversations remain on the baseline until their identity can
		// be resolved without mutating either arm's matcher.
		if id != "" || !state.policy.Affinity.Enabled {
			key := pool.Namespace(ctx, id)
			if id == "" {
				key = rand.Text()
			}
			arm := ""
			if id != "" {
				arm = r.assignments.get(key, time.Now())
				if arm == "" && parent != "" {
					arm = r.assignments.get(pool.Namespace(ctx, parent), time.Now())
				}
				if arm == "" && poolHasBinding(ctx, r.selector, id, model) {
					arm = "baseline"
				}
				if arm == "" && poolHasBinding(ctx, r.candidate, id, model) {
					arm = "candidate"
				}
				if arm == "" && parent != "" && poolHasBinding(ctx, r.selector, parent, model) {
					arm = "baseline"
				}
			}
			if arm == "" {
				hash := hmac.New(sha256.New, r.salt[:])
				_, _ = hash.Write([]byte(r.config.InstanceID + "\x00" + r.config.Experiment.ID + "\x00" + key))
				sum := hash.Sum(nil)
				arm = "baseline"
				if int(sum[0])*256+int(sum[1]) < r.config.Experiment.Percentage*65536/100 {
					arm = "candidate"
				}
			}
			if id != "" {
				arm = r.assignments.bind(key, arm, time.Now())
			}
			if arm == "candidate" {
				state.policy, state.selector, state.arm, state.compiled = *r.config.Experiment.CandidatePolicy, r.candidate, arm, r.candidatePolicy
			}
		}
	}
	return context.WithValue(ctx, poolRequestKey{}, state)
}

func samePoolExperiment(a, b config.PoolExperiment) bool {
	return a.ID != "" && a.ID == b.ID && a.BaselineRevision == b.BaselineRevision && a.MinSamples == b.MinSamples && a.MinObservation == b.MinObservation && reflect.DeepEqual(a.CandidatePolicy, b.CandidatePolicy)
}

func poolHasBinding(ctx context.Context, selector Selector, session, model string) bool {
	affinity, ok := selector.(*SessionAffinitySelector)
	if !ok {
		return false
	}
	// Pool selectors use the mixed provider namespace and route-model affinity.
	_, found := affinity.cache.Get(poolAffinityKey(ctx, "mixed", session, canonicalModelKey(model)))
	return found
}

func (m *Manager) retrySettingsForContext(ctx context.Context) (int, int, time.Duration) {
	if state := scheduledRequest(ctx); state != nil {
		p := state.policy.Retry
		wait, _ := time.ParseDuration(p.MaxAcquireWait)
		return p.ExtraRounds, p.MaxCredentialsPerRound, wait
	}
	return m.retrySettings()
}

type poolMemberRule struct {
	tierID   string
	priority int
	weight   int
}
type compiledPoolPolicy struct {
	policy   config.PoolPolicy
	members  map[string]poolMemberRule
	weighted bool
	cache    sync.Map
	cached   atomic.Int64
}

type cachedPoolRule struct {
	rule    poolMemberRule
	allowed bool
}

func compilePoolPolicy(policy config.PoolPolicy) *compiledPoolPolicy {
	c := &compiledPoolPolicy{policy: policy, members: map[string]poolMemberRule{}}
	algorithm := policy.Selection.Algorithm
	if algorithm == "quota-aware" {
		algorithm = policy.Selection.FallbackAlgorithm
	}
	c.weighted = algorithm == "weighted-round-robin"
	for _, tier := range policy.Tiers {
		for _, member := range tier.Members {
			c.members[member.CredentialRef] = poolMemberRule{tierID: tier.ID, priority: tier.Priority, weight: member.Weight}
		}
	}
	return c
}
func (c *compiledPoolPolicy) rule(a *Auth) (poolMemberRule, bool) {
	identity := poolCredentialIdentity(a)
	if cached, ok := c.cache.Load(identity); ok {
		entry := cached.(cachedPoolRule)
		return entry.rule, entry.allowed
	}
	rule, found := c.members[PoolCredentialRef(a)]
	if !found {
		rule = poolMemberRule{tierID: "unlisted", priority: -1000001, weight: 1}
		found = c.policy.UnlistedMembers == "fallback"
	}
	allowed := found && (!c.weighted || rule.weight > 0)
	// The immutable policy resolves a credential identity only once. Membership,
	// epoch and disabled state remain live checks outside this bounded cache.
	if c.cached.Add(1) <= 10000 {
		if _, loaded := c.cache.LoadOrStore(identity, cachedPoolRule{rule, allowed}); loaded {
			c.cached.Add(-1)
		}
	} else {
		c.cached.Add(-1)
	}
	return rule, allowed
}
func (c *compiledPoolPolicy) apply(a *Auth) *Auth {
	rule, eligible := c.rule(a)
	if !eligible {
		return nil
	}
	copy := a.Clone()
	applyPoolRule(copy, rule)
	return copy
}

func applyPoolRule(copy *Auth, rule poolMemberRule) {
	copy.poolPolicyApplied = true
	copy.poolPriority, copy.poolWeight = rule.priority, int64(rule.weight)
}
func poolPolicyAuth(a *Auth, policy config.PoolPolicy) *Auth {
	return compilePoolPolicy(policy).apply(a)
}

func (m *Manager) notifyPoolRPMTopologyChange(poolID string) {
	if m == nil || poolID == "" {
		return
	}
	m.mu.RLock()
	r := m.poolRuntimes[poolID]
	m.mu.RUnlock()
	if r != nil && r.rpm != nil {
		r.rpm.wakeForReeval()
	}
}

func singleSchedulingProvider(providers []string, candidates []*Auth) string {
	single := ""
	for _, a := range candidates {
		if a == nil {
			continue
		}
		p := canonicalSchedulingProvider(executorKeyFromAuth(a))
		if p == "" || p == "mixed" {
			continue
		}
		if single == "" {
			single = p
		} else if single != p {
			return ""
		}
	}
	if single != "" {
		return single
	}
	for _, raw := range providers {
		p := canonicalSchedulingProvider(raw)
		if p == "" || p == "mixed" {
			continue
		}
		if single == "" {
			single = p
		} else if single != p {
			return ""
		}
	}
	return single
}

func withPoolTransportProvider(ctx context.Context, singleProvider string) context.Context {
	if singleProvider == "" {
		return ctx
	}
	return context.WithValue(ctx, weightedTransportProviderKey{}, singleProvider)
}

func orderedWaitAuthIDs(ctx context.Context, auths []*Auth, boundID, singleProvider string, rpm *poolRPMLimiter, rpmNow time.Time, active map[string]int) ([]string, map[string]int) {
	if len(auths) == 0 {
		return nil, nil
	}
	ordered := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		if a != nil && a.ID != "" {
			ordered = append(ordered, a)
		}
	}
	preferWS := executor.DownstreamWebsocket(ctx) && singleProvider == "codex"
	rpmUsed := make(map[string]int, len(ordered))
	if rpm != nil {
		for _, a := range ordered {
			rpmUsed[a.ID] = rpm.usedForAuth(a.ID, rpmNow)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		ai, aj := ordered[i], ordered[j]
		pi, pj := authPriority(ai), authPriority(aj)
		if pi != pj {
			return pi > pj
		}
		if boundID != "" && (ai.ID == boundID) != (aj.ID == boundID) {
			return ai.ID == boundID
		}
		if preferWS && authWebsocketsEnabled(ai) != authWebsocketsEnabled(aj) {
			return authWebsocketsEnabled(ai)
		}
		li, lj := rpmUsed[ai.ID]+active[ai.ID], rpmUsed[aj.ID]+active[aj.ID]
		if li != lj {
			return li < lj
		}
		return ai.ID < aj.ID
	})
	ids := make([]string, len(ordered))
	tierPriority := make(map[string]int, len(ordered))
	for i, a := range ordered {
		ids[i] = a.ID
		tierPriority[a.ID] = authPriority(a)
	}
	return ids, tierPriority
}

func mergeTransientAuthIDs(selector Selector, base map[string]struct{}, extra map[string]struct{}) map[string]struct{} {
	if len(extra) == 0 {
		return base
	}
	affinity, ok := selector.(*SessionAffinitySelector)
	if !ok || affinity == nil || (!affinity.rebindOnQuotaOnly && !affinity.rebindOnNever) {
		return base
	}
	merged := make(map[string]struct{}, len(base)+len(extra))
	for id := range base {
		merged[id] = struct{}{}
	}
	for id := range extra {
		merged[id] = struct{}{}
	}
	return merged
}

// pickScheduledPool uses one credential snapshot for live and shadow decisions.
func (m *Manager) pickScheduledPool(ctx context.Context, providers []string, model string, opts executor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	opts.EnsureMetadata()
	ctx = m.beginPoolRequest(ctx, model, opts)
	state := scheduledRequest(ctx)
	if state == nil {
		return nil, nil, "", &poolError{"pool_state_unavailable", 503}
	}
	state.refundPendingRPM()
	state.releasePendingCapacity()
	if scheduler, _ := m.snapshotPluginScheduler(); pluginSchedulerIsActive(scheduler) {
		return nil, nil, "", &poolError{"pool_adapter_unsupported", 501}
	}
	scope, _ := pool.FromContext(ctx)
	eligible := authSelectionEligibilityForRequest(ctx, opts)
	eligible.poolPolicy = nil
	providerSet := map[string]bool{}
	for _, p := range providers {
		providerSet[canonicalSchedulingProvider(p)] = true
	}
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	const maxDecisionCandidates = 24
	const maxDetailedPoolSize = 256
	type poolCollectSnapshot struct {
		totalMembers     int
		inFlight         map[string]int
		excludedSummary  map[string]int
		preExcluded      []PoolDecisionCandidate
		preExcludedTrunc bool
	}
	addExcluded := func(snap *poolCollectSnapshot, status string, a *Auth, inFlight int) {
		if snap.excludedSummary == nil {
			snap.excludedSummary = make(map[string]int)
		}
		snap.excludedSummary[status]++
		if snap.totalMembers <= maxDetailedPoolSize && len(snap.preExcluded) < maxDecisionCandidates {
			snap.preExcluded = append(snap.preExcluded, PoolDecisionCandidate{
				Ref:      PoolCredentialRef(a),
				Status:   status,
				InFlight: inFlight,
			})
		} else {
			snap.preExcludedTrunc = true
		}
	}
	collectAll := func() ([]*Auth, poolCollectSnapshot) {
		out := []*Auth{}
		var snap poolCollectSnapshot
		m.mu.RLock()
		for _, a := range m.auths {
			if a == nil || a.AccountPoolID() != scope.ID {
				continue
			}
			snap.totalMembers++
			inFlight := m.poolActive[a.ID]
			if a.Disabled {
				addExcluded(&snap, "disabled", a, inFlight)
				continue
			}
			if !eligible.allows(a) {
				addExcluded(&snap, "unavailable", a, inFlight)
				continue
			}
			provider := canonicalSchedulingProvider(executorKeyFromAuth(a))
			if !providerSet[provider] {
				addExcluded(&snap, "model_unsupported", a, inFlight)
				continue
			}
			if _, ok := m.executorLocked(provider); !ok {
				addExcluded(&snap, "executor_unavailable", a, inFlight)
				continue
			}
			if pinned != "" && pinned != a.ID {
				continue
			}
			if model != "" && !m.authRegistersRouteModel(registry.GetGlobalRegistry(), a, model) {
				addExcluded(&snap, "model_unsupported", a, inFlight)
				continue
			}
			if inFlight > 0 {
				if snap.inFlight == nil {
					snap.inFlight = make(map[string]int)
				}
				snap.inFlight[a.ID] = inFlight
			}
			out = append(out, a.Clone())
		}
		m.mu.RUnlock()
		return out, snap
	}

	apply := func(all []*Auth, now time.Time, compiled *compiledPoolPolicy, selector Selector, options executor.Options, shadow bool, excludeSaturated map[string]struct{}, trace *sessionAffinityTrace) (*Auth, []*Auth, error) {
		var planExcluded planExcludedIDs
		candidates := make([]*Auth, 0, len(all))
		for _, a := range all {
			if rule, allowed := compiled.rule(a); allowed {
				if !m.ClaudePlanAllowsModel(a, model) {
					planExcluded.add(a.ID)
					continue
				}
				if _, used := tried[a.ID]; used {
					continue
				}
				candidate := a
				if shadow {
					// Health and credential data are immutable in this decision snapshot.
					// Only the scheduling attributes differ between experiment arms.
					projected := *a
					candidate = &projected
				}
				applyPoolRule(candidate, rule)
				candidates = append(candidates, candidate)
			}
		}
		if len(candidates) == 0 && len(planExcluded) > 0 && len(tried) == 0 {
			return nil, nil, noClaudeFableAccount()
		}
		m.mu.RLock()
		allHealthy, available, errAvailable := m.availableAuthsForSelectorSnapshot(ctx, selector, candidates, "mixed", model, now, len(excludeSaturated) > 0, true, opts.Headers)
		transient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, candidates, model, now, opts.Headers)
		m.mu.RUnlock()
		if errAvailable != nil {
			if affinity, ok := selector.(*SessionAffinitySelector); !ok || !affinity.rebindOnNever {
				return nil, available, errAvailable
			}
		}
		if len(excludeSaturated) > 0 && len(allHealthy) > 0 {
			filtered := make([]*Auth, 0, len(allHealthy))
			for _, candidate := range allHealthy {
				if _, sat := excludeSaturated[candidate.ID]; !sat {
					filtered = append(filtered, candidate)
				}
			}
			if _, isAffinity := selector.(*SessionAffinitySelector); isAffinity {
				available = filtered
			} else {
				available = highestPriorityAuths(filtered)
			}
			transient = mergeTransientAuthIDs(selector, transient, excludeSaturated)
		}
		pickCtx := selectorContextForAvailableAuths(planExcluded.withContext(ctx), selector, model)
		pickCtx = withPoolTransportProvider(pickCtx, singleSchedulingProvider(providers, available))
		pickCtx = withSessionAffinityTransientAuthIDs(pickCtx, transient)
		if !shadow && trace != nil {
			pickCtx = withSessionAffinityTrace(pickCtx, trace)
		}
		if !shadow && hasAccountSwitchCallback(options.Metadata) {
			pickCtx = withBoundAuthReasonLookup(pickCtx, m.boundAuthSwitchReasonLookup(ctx, model, tried, now))
		}
		if options.Metadata == nil {
			options.Metadata = map[string]any{}
		}
		options.Metadata[executor.SessionAffinityProviderMetadataKey] = "mixed"
		options.Metadata[executor.SessionAffinityModelMetadataKey] = selectionArgForSelector(selector, model)
		picked, errPick := selector.Pick(pickCtx, "mixed", selectionArgForSelector(selector, model), options, available)
		if len(planExcluded) != 0 && errAvailable != nil && isAuthNotFoundError(errPick) {
			return nil, available, errAvailable
		}
		return picked, available, errPick
	}

	shadowOpts := opts
	shadowOpts.Metadata = maps.Clone(opts.Metadata)
	delete(shadowOpts.Metadata, executor.AccountSwitchCallbackMetadataKey)

	var (
		all           []*Auth
		collectSnap   poolCollectSnapshot
		now           time.Time
		picked        *Auth
		available     []*Auth
		errPick       error
		rpmSaturated  map[string]struct{}
		affinityTrace sessionAffinityTrace
		rpmWaitMs     int64
	)

	rpmLimiter := state.runtime.rpm
	if rpmLimiter == nil || !rpmLimiter.enabled() {
		all, collectSnap = collectAll()
		now = time.Now()
		picked, available, errPick = apply(all, now, state.compiled, state.selector, opts, false, nil, &affinityTrace)
	} else {
		// Acquire pool-wide in-flight admission before reserving or queuing per-account RPM slots
		// so requests blocked on admission capacity do not hold or inflate RPM wait slots.
		if state.policy.Admission.MaxInFlight > 0 {
			state.releasePendingCapacity()
			capRelease, errCap := m.acquireScheduledPool(ctx)
			if errCap != nil {
				return nil, nil, "", errCap
			}
			state.setPendingCapacity(capRelease)
		}
		waitDeadline := rpmLimiter.now().Add(state.policy.RateLimit.EffectiveMaxWait())
		softAffinityTried := false
		for {
			all, collectSnap = collectAll()
			now = time.Now()
			rpmNow := rpmLimiter.now()
			var planExcluded planExcludedIDs
			candidates := make([]*Auth, 0, len(all))
			for _, a := range all {
				if rule, allowed := state.compiled.rule(a); allowed {
					if !m.ClaudePlanAllowsModel(a, model) {
						planExcluded.add(a.ID)
						continue
					}
					if _, used := tried[a.ID]; used {
						continue
					}
					applyPoolRule(a, rule)
					candidates = append(candidates, a)
				}
			}
			if len(candidates) == 0 && len(planExcluded) > 0 && len(tried) == 0 {
				picked, available, errPick = nil, nil, noClaudeFableAccount()
				break
			}
			m.mu.RLock()
			allHealthy, _, errAvailable := m.availableAuthsForSelectorSnapshot(ctx, state.selector, candidates, "mixed", model, now, true, true, opts.Headers)
			transient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, state.selector, candidates, model, now, opts.Headers)
			activeSnapshot := maps.Clone(m.poolActive)
			var earliestCooldownRecovery time.Time
			if len(allHealthy) < len(candidates) {
				healthySet := make(map[string]struct{}, len(allHealthy))
				for _, h := range allHealthy {
					if h != nil {
						healthySet[h.ID] = struct{}{}
					}
				}
				for _, c := range candidates {
					if c == nil {
						continue
					}
					if _, okHealthy := healthySet[c.ID]; okHealthy {
						continue
					}
					checkModel := m.selectionModelForAuth(c, model)
					if blocked, reason, next := isAuthBlockedForModelForRequest(ctx, c, checkModel, now, opts.Headers); blocked && reason != blockReasonDisabled && !next.IsZero() && next.After(now) {
						if earliestCooldownRecovery.IsZero() || next.Before(earliestCooldownRecovery) {
							earliestCooldownRecovery = next
						}
					}
				}
			}
			m.mu.RUnlock()
			if errAvailable != nil {
				if affinity, ok := state.selector.(*SessionAffinitySelector); !ok || !affinity.rebindOnNever {
					picked, available, errPick = nil, allHealthy, errAvailable
					break
				}
				picked, available, errPick = apply(all, now, state.compiled, state.selector, opts, false, nil, &affinityTrace)
				break
			}
			var rpmReady []*Auth
			rpmReady, rpmSaturated, _ = rpmLimiter.filterReady(allHealthy, rpmNow)

			// Resolve any existing session binding on an RPM-saturated healthy account.
			boundSaturatedID := ""
			strictBoundWaitID := ""
			if affinity, ok := state.selector.(*SessionAffinitySelector); ok && len(rpmSaturated) > 0 {
				if boundID, okBound := affinity.boundAuthForContext(ctx, providers, model, opts); okBound {
					if _, sat := rpmSaturated[boundID]; sat {
						boundSaturatedID = boundID
						if affinity.rebindOnNever {
							strictBoundWaitID = boundID
						}
					}
				}
			}

			// Soft affinity grace wait: when the bound account will regain RPM/pacing headroom
			// within affinity-wait (e.g. 2-3s), wait briefly to preserve prompt cache instead
			// of immediately thrashing to another account; on timeout, spill over cleanly.
			var (
				grantedID string
				res       *poolRPMReservation
				errWait   error
			)
			if len(rpmReady) > 0 && strictBoundWaitID == "" && boundSaturatedID != "" && !softAffinityTried {
				softBudget := state.policy.RateLimit.EffectiveAffinityWait()
				if rem := waitDeadline.Sub(rpmNow); rem < softBudget {
					softBudget = rem
				}
				if softBudget > 0 && state.policy.RateLimit.MaxQueued > 0 {
					if delay, okDelay := rpmLimiter.nextReadyDelay(boundSaturatedID, rpmNow); okDelay && delay > 0 && delay <= softBudget {
						softAffinityTried = true
						waitStarted := rpmLimiter.now()
						grantedID, res, errWait = rpmLimiter.waitWithOptions(ctx, []string{boundSaturatedID}, rpmNow.Add(softBudget), poolRPMWaitOptions{
							preferredID:  boundSaturatedID,
							strictPinned: true,
						})
						if errWait != nil {
							if ctx.Err() != nil {
								picked, available, errPick = nil, allHealthy, errWait
								break
							}
							// Soft wait expired or queue filled; fall through to spill over to idle accounts.
							continue
						}
						if elapsed := rpmLimiter.now().Sub(waitStarted); elapsed > 0 {
							rpmWaitMs += elapsed.Milliseconds()
							if rpmWaitMs == 0 {
								rpmWaitMs = 1
							}
						} else if grantedID != "" {
							rpmWaitMs = max(rpmWaitMs, 1)
						}
						if grantedID == "" {
							continue
						}
					}
				}
			}

			if grantedID == "" && len(rpmReady) > 0 && strictBoundWaitID == "" {
				var selectorInput []*Auth
				if _, isAffinity := state.selector.(*SessionAffinitySelector); isAffinity {
					selectorInput = rpmReady
				} else {
					selectorInput = highestPriorityAuths(rpmReady)
				}
				pickCtx := selectorContextForAvailableAuths(planExcluded.withContext(ctx), state.selector, model)
				pickCtx = withPoolTransportProvider(pickCtx, singleSchedulingProvider(providers, selectorInput))
				pickCtx = withSessionAffinityTransientAuthIDs(pickCtx, mergeTransientAuthIDs(state.selector, transient, rpmSaturated))
				pickCtx = withSessionAffinityTrace(pickCtx, &affinityTrace)
				if hasAccountSwitchCallback(opts.Metadata) {
					pickCtx = withBoundAuthReasonLookup(pickCtx, m.boundAuthSwitchReasonLookup(ctx, model, tried, now))
				}
				if opts.Metadata == nil {
					opts.Metadata = map[string]any{}
				}
				opts.Metadata[executor.SessionAffinityProviderMetadataKey] = "mixed"
				opts.Metadata[executor.SessionAffinityModelMetadataKey] = selectionArgForSelector(state.selector, model)
				candidate, errSelect := state.selector.Pick(pickCtx, "mixed", selectionArgForSelector(state.selector, model), opts, selectorInput)
				if errSelect != nil || candidate == nil {
					picked, available, errPick = candidate, selectorInput, errSelect
					break
				}
				res, reserved := rpmLimiter.tryReserve(candidate.ID, rpmNow)
				if !reserved {
					continue
				}
				state.setPendingRPM(res)
				picked, available, errPick = candidate, selectorInput, nil
				break
			}

			if grantedID == "" {
				singleProvider := singleSchedulingProvider(providers, allHealthy)
				eligibleWaitIDs, tierPriority := orderedWaitAuthIDs(ctx, allHealthy, boundSaturatedID, singleProvider, rpmLimiter, rpmNow, activeSnapshot)
				waitOpts := poolRPMWaitOptions{
					tierPriority: tierPriority,
					preferredID:  boundSaturatedID,
				}
				if strictBoundWaitID != "" {
					eligibleWaitIDs = []string{strictBoundWaitID}
					waitOpts = poolRPMWaitOptions{
						preferredID:  strictBoundWaitID,
						strictPinned: true,
					}
				} else if !earliestCooldownRecovery.IsZero() && earliestCooldownRecovery.After(now) {
					waitOpts.recheckAt = rpmNow.Add(earliestCooldownRecovery.Sub(now))
				}
				waitStarted := rpmLimiter.now()
				grantedID, res, errWait = rpmLimiter.waitWithOptions(ctx, eligibleWaitIDs, waitDeadline, waitOpts)
				if errWait != nil {
					picked, available, errPick = nil, allHealthy, errWait
					break
				}
				if elapsed := rpmLimiter.now().Sub(waitStarted); elapsed > 0 {
					rpmWaitMs += elapsed.Milliseconds()
					if rpmWaitMs == 0 {
						rpmWaitMs = 1
					}
				} else if grantedID != "" {
					rpmWaitMs = max(rpmWaitMs, 1)
				}
				if grantedID == "" {
					continue
				}
			}
			now = time.Now()
			var granted *Auth
			m.mu.RLock()
			if live := m.auths[grantedID]; live != nil && !live.Disabled && live.AccountPoolID() == scope.ID && eligible.allows(live) {
				provider := canonicalSchedulingProvider(executorKeyFromAuth(live))
				if _, used := tried[live.ID]; !used && providerSet[provider] {
					if _, hasExec := m.executorLocked(provider); hasExec && (pinned == "" || pinned == live.ID) &&
						(model == "" || m.authRegistersRouteModel(registry.GetGlobalRegistry(), live, model)) &&
						m.ClaudePlanAllowsModel(live, model) {
						if rule, allowed := state.compiled.rule(live); allowed {
							checkModel := m.selectionModelForAuth(live, model)
							if blocked, _, _ := isAuthBlockedForModelForRequest(ctx, live, checkModel, now, opts.Headers); !blocked {
								granted = live.Clone()
								applyPoolRule(granted, rule)
							}
						}
					}
				}
			}
			m.mu.RUnlock()
			if granted == nil {
				res.refund()
				continue
			}
			pickCtx := selectorContextForAvailableAuths(planExcluded.withContext(ctx), state.selector, model)
			pickCtx = withPoolTransportProvider(pickCtx, singleSchedulingProvider(providers, []*Auth{granted}))
			pickCtx = withSessionAffinityTransientAuthIDs(pickCtx, mergeTransientAuthIDs(state.selector, transient, rpmSaturated))
			pickCtx = withSessionAffinityTrace(pickCtx, &affinityTrace)
			if hasAccountSwitchCallback(opts.Metadata) {
				pickCtx = withBoundAuthReasonLookup(pickCtx, m.boundAuthSwitchReasonLookup(ctx, model, tried, now))
			}
			if opts.Metadata == nil {
				opts.Metadata = map[string]any{}
			}
			opts.Metadata[executor.SessionAffinityProviderMetadataKey] = "mixed"
			opts.Metadata[executor.SessionAffinityModelMetadataKey] = selectionArgForSelector(state.selector, model)
			selected, errSelect := state.selector.Pick(pickCtx, "mixed", selectionArgForSelector(state.selector, model), opts, []*Auth{granted})
			if errSelect != nil || selected == nil {
				res.refund()
				picked, available, errPick = selected, []*Auth{granted}, errSelect
				break
			}
			state.setPendingRPM(res)
			all, collectSnap = collectAll()
			picked, available, errPick = selected, []*Auth{granted}, nil
			break
		}
	}

	decision := PoolDecision{Timestamp: now, Model: model, PolicyRevision: state.runtime.config.PolicyRevision, Arm: state.arm, Candidates: len(available), Reason: "policy_pick"}
	if picked != nil {
		decision.Actual = PoolCredentialRef(picked)
	}
	if errPick != nil {
		decision.Reason = "no_eligible_accounts"
		var rpmErr *poolRPMError
		if errors.As(errPick, &rpmErr) && rpmErr != nil {
			switch rpmErr.Code() {
			case ErrorCodePoolRPMQueueFull:
				decision.Reason = "rpm_queue_full"
			case ErrorCodePoolRPMWaitTimeout:
				decision.Reason = "rpm_wait_timeout"
			}
		}
	}
	if state.runtime.config.Experiment.Mode == "shadow" && state.runtime.candidate != nil && errPick == nil {
		shadow, shadowAvailable, errShadow := apply(all, now, state.runtime.candidatePolicy, state.runtime.candidate, shadowOpts, true, rpmSaturated, nil)
		if shadow != nil {
			decision.Shadow = PoolCredentialRef(shadow)
		}
		decision.Comparable = errPick == nil && errShadow == nil && len(highestPriorityAuths(available)) > 1 && samePoolCandidateIDs(highestPriorityAuths(available), highestPriorityAuths(shadowAvailable)) && state.policy.Affinity == state.runtime.config.Experiment.CandidatePolicy.Affinity
		decision.ExperimentID = state.runtime.config.Experiment.ID
		if candidatePolicy := state.runtime.config.Experiment.CandidatePolicy; candidatePolicy.Selection.Algorithm == "quota-aware" {
			if _, fresh := poolQuotaCandidates(highestPriorityAuths(shadowAvailable), candidatePolicy.Selection, now); !fresh {
				decision.Comparable = false
				decision.Reason = "quota_data_incomplete"
			}
		}
	}
	quotaIncomplete := false
	if errPick == nil && state.policy.Selection.Algorithm == "quota-aware" {
		_, complete := poolQuotaCandidates(highestPriorityAuths(available), state.policy.Selection, now)
		if !complete {
			quotaIncomplete = true
			decision.Reason = "quota_data_incomplete"
			decision.Comparable = false
		}
	}
	decision.Detail = m.buildPoolDecisionDetail(
		ctx,
		state,
		model,
		opts.Headers,
		now,
		all,
		available,
		picked,
		errPick,
		tried,
		rpmSaturated,
		rpmWaitMs,
		affinityTrace,
		quotaIncomplete,
		collectSnap.totalMembers,
		collectSnap.inFlight,
		collectSnap.excludedSummary,
		collectSnap.preExcluded,
		collectSnap.preExcludedTrunc,
		maxDecisionCandidates,
		maxDetailedPoolSize,
	)
	state.runtime.stats.recordDecision(decision)
	if state.runtime.config.Experiment.Mode == "shadow" {
		state.runtime.experimentStats[0].recordDecision(decision)
	}
	if state.runtime.config.Experiment.Mode == "canary" {
		index := 1
		if state.arm == "candidate" {
			index = 2
		}
		decision.ExperimentID = state.runtime.config.Experiment.ID
		state.runtime.experimentStats[index].recordDecision(decision)
	}
	if errPick != nil {
		state.refundPendingRPM()
		state.releasePendingCapacity()
		return nil, nil, "", errPick
	}
	if picked == nil {
		state.refundPendingRPM()
		state.releasePendingCapacity()
		return nil, nil, "", poolNoCandidateError(ctx, pinned)
	}
	provider := executorKeyFromAuth(picked)
	target, ok := m.Executor(provider)
	if !ok {
		state.refundPendingRPM()
		state.releasePendingCapacity()
		return nil, nil, "", &poolError{"pool_adapter_unsupported", http.StatusNotImplemented}
	}
	return picked, target, provider, nil
}

func decisionStatusRank(status string) int {
	switch status {
	case "selected":
		return 0
	case "runner_up":
		return 1
	case "rpm_limited":
		return 2
	case "cooldown":
		return 3
	case "unavailable":
		return 4
	case "already_tried":
		return 5
	case "lower_tier":
		return 6
	case "plan_excluded":
		return 7
	case "not_in_policy":
		return 8
	case "model_unsupported":
		return 9
	case "executor_unavailable":
		return 10
	case "disabled":
		return 11
	default:
		return 12
	}
}

func (m *Manager) buildPoolDecisionDetail(
	ctx context.Context,
	state *poolRequestState,
	model string,
	headers http.Header,
	now time.Time,
	all []*Auth,
	available []*Auth,
	picked *Auth,
	errPick error,
	tried map[string]struct{},
	rpmSaturated map[string]struct{},
	rpmWaitMs int64,
	affinityTrace sessionAffinityTrace,
	quotaIncomplete bool,
	totalMembers int,
	inFlight map[string]int,
	preSummary map[string]int,
	preExcluded []PoolDecisionCandidate,
	preTrunc bool,
	maxCandidates int,
	maxDetailedPoolSize int,
) *PoolDecisionDetail {
	policy := state.policy
	alg := policy.Selection.Algorithm
	effAlg := alg
	if alg == "quota-aware" && quotaIncomplete && policy.Selection.FallbackAlgorithm != "" {
		effAlg = policy.Selection.FallbackAlgorithm
	}
	rpmLimit := 0
	rpmLimiter := state.runtime.rpm
	rpmEnabled := rpmLimiter != nil && rpmLimiter.enabled()
	var rpmNow time.Time
	if rpmEnabled {
		rpmLimit = policy.RateLimit.PerAccountRPM
		rpmNow = rpmLimiter.now()
	}
	rpmForAuth := func(authID string, isPicked bool) int {
		if rpmEnabled {
			return rpmLimiter.usedForAuth(authID, rpmNow)
		}
		used := m.accountRPM.usedForAuth(authID, now)
		if isPicked {
			return used + 1
		}
		return used
	}

	affinityState := "disabled"
	if policy.Affinity.Enabled {
		if affinityTrace.outcome != "" {
			affinityState = affinityTrace.outcome
		} else {
			affinityState = "no_session"
		}
	}

	boundRef := ""
	if affinityTrace.boundAuthID != "" {
		for _, a := range all {
			if a != nil && a.ID == affinityTrace.boundAuthID {
				boundRef = PoolCredentialRef(a)
				break
			}
		}
		if boundRef == "" {
			if b, ok := m.GetByID(affinityTrace.boundAuthID); ok && b != nil {
				boundRef = PoolCredentialRef(b)
			}
		}
	}

	availableSet := make(map[string]struct{}, len(available))
	for _, a := range available {
		if a != nil {
			availableSet[a.ID] = struct{}{}
		}
	}
	topAvailable := highestPriorityAuths(available)
	topSet := make(map[string]struct{}, len(topAvailable))
	for _, a := range topAvailable {
		if a != nil {
			topSet[a.ID] = struct{}{}
		}
	}

	detail := &PoolDecisionDetail{
		Algorithm:          alg,
		EffectiveAlgorithm: effAlg,
		Affinity:           affinityState,
		BoundRef:           boundRef,
		RPMLimit:           rpmLimit,
		QueuedMs:           rpmWaitMs,
		TriedCount:         len(tried),
		TotalMembers:       totalMembers,
		EligibleInTier:     len(topAvailable),
		ExcludedSummary:    preSummary,
	}

	if picked != nil {
		if rule, allowed := state.compiled.rule(picked); allowed {
			detail.TierID = rule.tierID
			detail.Priority = rule.priority
			detail.Weight = rule.weight
		}
		detail.RPMUsed = rpmForAuth(picked.ID, true)
		detail.InFlight = inFlight[picked.ID]
	}

	switch {
	case errPick != nil || picked == nil:
		detail.SelectionMode = "rejected"
	case rpmWaitMs > 0:
		detail.SelectionMode = "rpm_queue_granted"
	case affinityTrace.outcome == "hit" || affinityTrace.outcome == "hit_parent" || affinityTrace.outcome == "lcp_hit":
		detail.SelectionMode = "affinity_hit"
	case affinityTrace.outcome == "spillover":
		detail.SelectionMode = "affinity_spillover"
	case affinityTrace.outcome == "rebind":
		detail.SelectionMode = "affinity_rebind"
	case len(tried) > 0:
		detail.SelectionMode = "retry_failover"
	case len(rpmSaturated) > 0:
		detail.SelectionMode = "rpm_spillover"
	case alg == "quota-aware":
		if quotaIncomplete {
			detail.SelectionMode = "quota_fallback"
		} else {
			detail.SelectionMode = "quota_best"
		}
	case len(topAvailable) <= 1:
		detail.SelectionMode = "only_candidate"
	default:
		detail.SelectionMode = "policy_algorithm"
	}

	addSummary := func(status string) {
		if detail.ExcludedSummary == nil {
			detail.ExcludedSummary = make(map[string]int)
		}
		detail.ExcludedSummary[status]++
	}

	includeList := totalMembers <= maxDetailedPoolSize
	var candidates []PoolDecisionCandidate
	if includeList {
		candidates = make([]PoolDecisionCandidate, 0, min(len(all)+len(preExcluded), maxCandidates))
	} else {
		detail.CandidatesTruncated = totalMembers > 0
	}

	for _, a := range all {
		if a == nil {
			continue
		}
		rule, allowed := state.compiled.rule(a)
		isPicked := picked != nil && a.ID == picked.ID
		status := ""
		cooldownSec := 0
		switch {
		case isPicked:
			status = "selected"
		case !allowed:
			status = "not_in_policy"
		case !m.ClaudePlanAllowsModel(a, model):
			status = "plan_excluded"
		case tried != nil && func() bool { _, ok := tried[a.ID]; return ok }():
			status = "already_tried"
		case rpmSaturated != nil && func() bool { _, ok := rpmSaturated[a.ID]; return ok }():
			status = "rpm_limited"
		default:
			if _, inTop := topSet[a.ID]; inTop {
				status = "runner_up"
			} else if _, inAvail := availableSet[a.ID]; inAvail {
				status = "lower_tier"
			} else {
				checkModel := m.selectionModelForAuth(a, model)
				if blocked, reason, next := isAuthBlockedForModelForRequest(ctx, a, checkModel, now, headers); blocked {
					if reason == blockReasonCooldown && next.After(now) {
						status = "cooldown"
						cooldownSec = int(math.Ceil(next.Sub(now).Seconds()))
						if cooldownSec < 1 {
							cooldownSec = 1
						}
					} else {
						status = "unavailable"
					}
				} else if picked != nil && rule.priority < detail.Priority {
					status = "lower_tier"
				} else {
					status = "unavailable"
				}
			}
		}
		if status != "selected" {
			addSummary(status)
		}
		if includeList {
			tierID := ""
			prio := 0
			weight := 0
			if allowed {
				tierID = rule.tierID
				prio = rule.priority
				weight = rule.weight
			}
			candidates = append(candidates, PoolDecisionCandidate{
				Ref:             PoolCredentialRef(a),
				Status:          status,
				TierID:          tierID,
				Priority:        prio,
				Weight:          weight,
				RPMUsed:         rpmForAuth(a.ID, isPicked),
				RPMLimit:        rpmLimit,
				InFlight:        inFlight[a.ID],
				CooldownSeconds: cooldownSec,
			})
		}
	}

	if includeList {
		for _, item := range preExcluded {
			item.RPMLimit = rpmLimit
			candidates = append(candidates, item)
		}
		sort.Slice(candidates, func(i, j int) bool {
			ri, rj := decisionStatusRank(candidates[i].Status), decisionStatusRank(candidates[j].Status)
			if ri != rj {
				return ri < rj
			}
			if candidates[i].Priority != candidates[j].Priority {
				return candidates[i].Priority > candidates[j].Priority
			}
			return candidates[i].Ref < candidates[j].Ref
		})
		if len(candidates) > maxCandidates {
			candidates = candidates[:maxCandidates]
			detail.CandidatesTruncated = true
		} else if preTrunc {
			detail.CandidatesTruncated = true
		}
		detail.Candidates = candidates
	}
	return detail
}

func samePoolCandidateIDs(a, b []*Auth) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := make([]string, len(a)), make([]string, len(b))
	for i := range a {
		x[i] = a[i].ID
		y[i] = b[i].ID
	}
	sort.Strings(x)
	sort.Strings(y)
	return reflect.DeepEqual(x, y)
}

type poolQuotaSelector struct {
	fallback Selector
	policy   config.PoolSelectionPolicy
}

const (
	// poolQuotaTopBandWidth groups healthy accounts within 5 percentage points of
	// the top dual-window score so load spreads instead of hammering one account.
	poolQuotaTopBandWidth = 0.05
)

func (s *poolQuotaSelector) Pick(ctx context.Context, provider, model string, opts executor.Options, auths []*Auth) (*Auth, error) {
	best, _ := poolQuotaCandidates(highestPriorityAuths(auths), s.policy, time.Now())
	if len(best) == 0 {
		best = auths
	}
	return s.fallback.Pick(ctx, provider, model, opts, best)
}

// poolQuotaCandidates ranks credentials using dual-window headroom (5h short window
// + 7d weekly window + expiring-unused bonus), soft-limit protection, and a 5% top
// band so healthy peers spread load evenly. Unsupported providers, invalid/non-finite
// signals, or zero fresh candidates fall back conservatively (complete=false). When a
// supported pool has partial freshness, soft-limited accounts stay protected while
// stale/unobserved accounts remain eligible to rotate in and refresh their snapshots.
func poolQuotaCandidates(auths []*Auth, policy config.PoolSelectionPolicy, now time.Time) ([]*Auth, bool) {
	if len(auths) == 0 {
		return auths, false
	}
	maxAge, _ := time.ParseDuration(policy.MaxQuotaAge)
	softLimit := policy.SoftLimitPercent / 100
	if softLimit <= 0 || softLimit > 1 {
		softLimit = 0.9
	}

	type evaluated struct {
		auth        *Auth
		softLimited bool
		score       float64
	}
	fresh := make([]evaluated, 0, len(auths))
	staleSupported := make([]*Auth, 0)
	allFresh := true

	for _, a := range auths {
		if a == nil || !ProviderSupportsQuotaObservation(a.Provider) {
			return auths, false
		}
		if a.Quota.ObservedAt.IsZero() || a.Quota.ObservedAt.After(now) || (maxAge > 0 && now.Sub(a.Quota.ObservedAt) > maxAge) {
			allFresh = false
			staleSupported = append(staleSupported, a)
			continue
		}
		windows := ParseQuotaWindows(a.Provider, a.Quota)
		var (
			hasLong      bool
			hasShort     bool
			shortExpired bool
			longRem      = 1.0
			shortRem     = 1.0
			perishLong   = 0.0
			softLim      bool
			validWin     bool
			expiredAll   = true
		)
		for _, w := range windows {
			if w.Scope != "" {
				continue
			}
			if !w.HasUsed || math.IsNaN(w.UsedFraction) || math.IsInf(w.UsedFraction, 0) || w.UsedFraction < 0 || w.UsedFraction > 1 {
				return auths, false
			}
			validWin = true
			isLong := w.Duration > quotaShadowShortWindowCutoff
			if w.Expired(now) {
				if !isLong {
					shortExpired = true
				}
				continue
			}
			expiredAll = false
			rem := clampUnit(1 - w.UsedFraction)
			if isQuotaWindowRejected(w.Status) {
				rem = 0
				softLim = true
			}
			if rem <= 1-softLimit+1e-9 {
				softLim = true
			}
			if isLong {
				hasLong = true
				longRem = min(longRem, rem)
				if p := w.PerishAtFullPace(now); p > perishLong {
					perishLong = p
				}
			} else {
				hasShort = true
				shortRem = min(shortRem, rem)
			}
		}
		if !validWin || expiredAll {
			allFresh = false
			staleSupported = append(staleSupported, a)
			continue
		}
		if !hasLong {
			longRem = shortRem
		}
		if !hasShort {
			if shortExpired && hasLong {
				// Short 5h window rolled over inside a fresh active 7d snapshot.
				shortRem = 1.0
			} else {
				shortRem = longRem
			}
		}
		// Weighted dual-window score: 60% weekly headroom + 40% short-window headroom
		// + 25% expiring-unused bonus to spend paid quota before reset.
		score := 0.60*longRem + 0.40*shortRem + 0.25*perishLong
		fresh = append(fresh, evaluated{auth: a, softLimited: softLim, score: score})
	}

	if len(fresh) == 0 {
		return auths, false
	}

	maxNormal := math.Inf(-1)
	maxSoft := math.Inf(-1)
	for _, item := range fresh {
		if !item.softLimited {
			if item.score > maxNormal {
				maxNormal = item.score
			}
		} else if item.score > maxSoft {
			maxSoft = item.score
		}
	}

	bestNormal := make([]*Auth, 0, len(fresh))
	bestSoft := make([]*Auth, 0, len(fresh))
	for _, item := range fresh {
		if !item.softLimited {
			if item.score >= maxNormal-poolQuotaTopBandWidth-1e-9 {
				bestNormal = append(bestNormal, item.auth)
			}
		} else if item.score >= maxSoft-poolQuotaTopBandWidth-1e-9 {
			bestSoft = append(bestSoft, item.auth)
		}
	}

	if len(bestNormal) > 0 {
		if len(staleSupported) > 0 {
			combined := make([]*Auth, 0, len(bestNormal)+len(staleSupported))
			combined = append(combined, bestNormal...)
			combined = append(combined, staleSupported...)
			return combined, false
		}
		return bestNormal, allFresh
	}
	if len(staleSupported) > 0 {
		return staleSupported, false
	}
	return bestSoft, allFresh
}

// LegacyPoolPolicy freezes effective inherited values for an explicit migration.
func (m *Manager) LegacyPoolPolicy(id string) config.PoolPolicy {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	p := config.PoolPolicy{UnlistedMembers: "disabled", Affinity: config.PoolAffinityPolicy{TTL: "1h", RebindOn: "any", Subagents: true}, Retry: config.PoolRetryPolicy{MaxAttemptsTotal: 10000, MaxAcquireWait: "0s"}}
	if cfg == nil {
		p.Selection.Algorithm = "round-robin"
		return p
	}
	p.Selection.Algorithm = cfg.Routing.Strategy
	if pool, ok := cfg.AccountPool(id); ok && pool.Strategy != "" {
		p.Selection.Algorithm = pool.Strategy
	}
	switch p.Selection.Algorithm {
	case "round-robin", "weighted-round-robin", "fill-first":
	default:
		p.Selection.Algorithm = "round-robin"
	}
	p.Affinity.Enabled = cfg.Routing.SessionAffinity
	if cfg.Routing.SessionAffinityTTL != "" {
		p.Affinity.TTL = cfg.Routing.SessionAffinityTTL
	}
	if cfg.Routing.SessionAffinitySubagents != nil {
		p.Affinity.Subagents = *cfg.Routing.SessionAffinitySubagents
	}
	if cfg.Routing.SessionAffinityRebindOn != "" {
		p.Affinity.RebindOn = cfg.Routing.SessionAffinityRebindOn
	}
	p.Retry.ExtraRounds, p.Retry.MaxCredentialsPerRound = cfg.RequestRetry, cfg.MaxRetryCredentials
	p.Retry.MaxAcquireWait = (time.Duration(cfg.MaxRetryInterval) * time.Second).String()
	byPriority := map[int][]config.PoolTierMember{}
	for _, a := range m.List() {
		if a.AccountPoolID() == id {
			priority := authPriority(a)
			byPriority[priority] = append(byPriority[priority], config.PoolTierMember{CredentialRef: PoolCredentialRef(a), Weight: int(authWeight(a))})
		}
	}
	priorities := make([]int, 0, len(byPriority))
	for priority := range byPriority {
		priorities = append(priorities, priority)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(priorities)))
	for i, priority := range priorities {
		members := byPriority[priority]
		sort.Slice(members, func(i, j int) bool { return members[i].CredentialRef < members[j].CredentialRef })
		p.Tiers = append(p.Tiers, config.PoolTier{ID: "tier-" + strconv.Itoa(i+1), Priority: priority, Members: members})
	}
	return p
}

func poolSchedulingInstance(ctx context.Context) string {
	if state := scheduledRequest(ctx); state != nil {
		return state.runtime.config.InstanceID
	}
	return ""
}

// Promotion keeps baseline bindings and imports established explicit candidate
// bindings. LCP-only conversations never enter the candidate in this version.
func mergePoolAffinityBindings(baseline, candidate Selector) {
	target, ok := baseline.(*SessionAffinitySelector)
	source, sourceOK := candidate.(*SessionAffinitySelector)
	if !ok || !sourceOK || target.cache == source.cache {
		return
	}
	source.cache.mu.RLock()
	entries := make([]sessionEntry, 0, len(source.cache.groups))
	for _, entry := range source.cache.groups {
		entry.aliases = append([]string(nil), entry.aliases...)
		entries = append(entries, entry)
	}
	source.cache.mu.RUnlock()
	target.cache.mu.Lock()
	defer target.cache.mu.Unlock()
	target.cache.ensureInitializedLocked()
	now := time.Now()
	for _, entry := range entries {
		if !now.Before(entry.expiresAt) {
			continue
		}
		aliases := []string{}
		for _, key := range entry.aliases {
			if current, exists := target.cache.entries[key]; !exists || !now.Before(current.expiresAt) {
				aliases = append(aliases, key)
			}
		}
		if len(aliases) > 0 {
			target.cache.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, aliases, entry.binding)
		}
	}
}
