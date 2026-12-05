package auth

import (
	"context"
	"fmt"
	"maps"
	"math"
	"sort"
	"time"

	config "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

type PoolSchedulingMember struct {
	Ref             string    `json:"ref"`
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Provider        string    `json:"provider"`
	Source          string    `json:"source"`
	Disabled        bool      `json:"disabled"`
	Unavailable     bool      `json:"unavailable"`
	CooldownSeconds int       `json:"cooldown_seconds,omitempty"`
	TierID          string    `json:"tier_id,omitempty"`
	Priority        int       `json:"priority"`
	Weight          int       `json:"weight"`
	QuotaState      string    `json:"quota_state"`
	QuotaObservedAt time.Time `json:"quota_observed_at,omitempty"`
	InFlight        int       `json:"in_flight"`
	RPMUsed         int       `json:"rpm_used"`
	RPMLimit        int       `json:"rpm_limit"`
	RPMResetSeconds int       `json:"rpm_reset_seconds,omitempty"`
}
type PoolSchedulingView struct {
	StorageWritable   bool                   `json:"storage_writable"`
	Drift             bool                   `json:"drift"`
	IsolationEnabled  bool                   `json:"isolation_enabled"`
	ID                string                 `json:"id"`
	Name              string                 `json:"name"`
	Enabled           bool                   `json:"enabled"`
	Legacy            bool                   `json:"legacy"`
	EffectiveRevision uint64                 `json:"effective_revision"`
	Scheduling        *config.PoolScheduling `json:"scheduling"`
	SuggestedPolicy   config.PoolPolicy      `json:"suggested_policy"`
	Members           []PoolSchedulingMember `json:"members"`
	Models            []string               `json:"models"`
	Metrics           PoolMetrics            `json:"metrics"`
	ExperimentMetrics [3]PoolMetrics         `json:"experiment_metrics"`
	Recent            []PoolDecision         `json:"recent"`
}

func authCredentialCooldown(a *Auth, now time.Time) (unavailable bool, cooldownSeconds int) {
	if a == nil {
		return false, 0
	}
	var until time.Time
	if a.NextRetryAfter.After(now) {
		until = a.NextRetryAfter
	}
	if a.Quota.Exceeded && a.Quota.NextRecoverAt.After(until) {
		until = a.Quota.NextRecoverAt
	}
	if until.After(now) {
		secs := int(math.Ceil(until.Sub(now).Seconds()))
		if secs < 1 {
			secs = 1
		}
		return true, secs
	}
	return a.Unavailable, 0
}

// AccountRuntimeMetric exposes secret-free live RPM, in-flight, and cooldown stats per auth ID.
type AccountRuntimeMetric struct {
	InFlight        int
	RPMUsed         int
	RPMLimit        int
	RPMResetSeconds int
	Unavailable     bool
	CooldownSeconds int
}

// AccountRuntimeMetricsSnapshot returns live RPM, in-flight, and cooldown status for all known credentials.
func (m *Manager) AccountRuntimeMetricsSnapshot() map[string]AccountRuntimeMetric {
	if m == nil {
		return nil
	}
	now := time.Now()
	observedRPM := m.accountRPM.snapshot(now)
	m.mu.RLock()
	active := maps.Clone(m.poolActive)
	runtimes := make(map[string]*PoolRuntime, len(m.poolRuntimes))
	for k, v := range m.poolRuntimes {
		runtimes[k] = v
	}
	auths := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		if a != nil {
			auths = append(auths, a.Clone())
		}
	}
	m.mu.RUnlock()

	type rpmSnap struct {
		limit int
		used  map[string]int
		reset map[string]int
	}
	poolRPM := make(map[string]rpmSnap, len(runtimes))
	for poolID, r := range runtimes {
		if r != nil && r.rpm != nil {
			_, limit, used, reset := r.rpm.snapshotDetailed(r.rpm.now())
			if limit > 0 {
				poolRPM[poolID] = rpmSnap{limit: limit, used: used, reset: reset}
			}
		}
	}

	out := make(map[string]AccountRuntimeMetric, len(auths))
	for _, a := range auths {
		unavail, cd := authCredentialCooldown(a, now)
		metric := AccountRuntimeMetric{
			InFlight:        active[a.ID],
			RPMUsed:         observedRPM[a.ID],
			Unavailable:     unavail,
			CooldownSeconds: cd,
		}
		if snap, ok := poolRPM[a.AccountPoolID()]; ok {
			metric.RPMLimit = snap.limit
			metric.RPMUsed = snap.used[a.ID]
			metric.RPMResetSeconds = snap.reset[a.ID]
		}
		out[a.ID] = metric
	}
	return out
}

func (m *Manager) PoolSchedulingView(id string) (PoolSchedulingView, bool) {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil {
		return PoolSchedulingView{}, false
	}
	p, exists := cfg.AccountPool(id)
	if !exists {
		return PoolSchedulingView{}, false
	}
	view := PoolSchedulingView{ID: id, Name: p.Name, Enabled: p.IsEnabled(), IsolationEnabled: cfg.AccountPools.Enabled, Legacy: p.Scheduling == nil, Members: []PoolSchedulingMember{}, Models: []string{}, Recent: []PoolDecision{}, SuggestedPolicy: m.LegacyPoolPolicy(id)}
	if p.Scheduling != nil {
		saved := p.Scheduling.Clone()
		view.Scheduling = &saved
		view.SuggestedPolicy = saved.ActivePolicy.Clone()
	}
	m.mu.RLock()
	r := m.poolRuntimes[id]
	active := maps.Clone(m.poolActive)
	m.mu.RUnlock()
	var (
		rpmLimit       int
		rpmUsedByAuth  map[string]int
		rpmResetByAuth map[string]int
	)
	now := time.Now()
	if r != nil {
		effective := r.config.Clone()
		view.Scheduling = &effective
		view.Drift = p.Scheduling == nil || p.Scheduling != r.source
		view.EffectiveRevision = r.config.Revision
		view.SuggestedPolicy = effective.ActivePolicy.Clone()
		view.Metrics, view.Recent = r.stats.snapshot(now)
		view.Metrics.InFlight, view.Metrics.Queued = r.capacity.snapshot()
		if r.rpm != nil {
			view.Metrics.RPMQueued, rpmLimit, rpmUsedByAuth, rpmResetByAuth = r.rpm.snapshotDetailed(r.rpm.now())
		}
		for i, stats := range r.experimentStats {
			view.ExperimentMetrics[i], _ = stats.snapshot(now)
		}
	}
	observedRPM := m.accountRPM.snapshot(now)
	compiled := compilePoolPolicy(view.SuggestedPolicy)
	models := map[string]bool{}
	for _, a := range m.List() {
		if a.AccountPoolID() != id {
			continue
		}
		name := a.Label
		if name == "" {
			name = a.FileName
		}
		if name == "" {
			name = a.ID
		}
		source := "credential"
		if IsConfigAPIKeyAuth(a) {
			source = "config"
		} else if IsPluginVirtualAuth(a) {
			source = "plugin"
		}
		quota := "unsupported"
		if ProviderSupportsQuotaObservation(a.Provider) {
			quota = "unknown"
			if !a.Quota.ObservedAt.IsZero() {
				quota = "stale"
				if _, fresh := poolQuotaCandidates([]*Auth{a}, config.PoolSelectionPolicy{MaxQuotaAge: "5m", SoftLimitPercent: 90}, now); fresh {
					quota = "fresh"
				}
			}
		}
		rpmUsed := observedRPM[a.ID]
		rpmReset := 0
		if rpmLimit > 0 {
			rpmUsed = rpmUsedByAuth[a.ID]
			rpmReset = rpmResetByAuth[a.ID]
		}
		unavail, cd := authCredentialCooldown(a, now)
		rule, allowed := compiled.rule(a)
		tierID := ""
		prio := 0
		weight := 0
		if allowed {
			tierID = rule.tierID
			prio = rule.priority
			weight = rule.weight
		}
		view.Metrics.RPMUsedTotal += rpmUsed
		if !a.Disabled && rpmLimit > 0 {
			view.Metrics.RPMCapacityTotal += rpmLimit
		}
		view.Members = append(view.Members, PoolSchedulingMember{
			Ref:             PoolCredentialRef(a),
			ID:              a.ID,
			Name:            name,
			Provider:        a.Provider,
			Source:          source,
			Disabled:        a.Disabled,
			Unavailable:     unavail,
			CooldownSeconds: cd,
			TierID:          tierID,
			Priority:        prio,
			Weight:          weight,
			QuotaState:      quota,
			QuotaObservedAt: a.Quota.ObservedAt,
			InFlight:        active[a.ID],
			RPMUsed:         rpmUsed,
			RPMLimit:        rpmLimit,
			RPMResetSeconds: rpmReset,
		})
		for _, model := range registry.GetGlobalRegistry().GetModelsForClient(a.ID) {
			if model != nil {
				models[model.ID] = true
			}
		}
	}
	sort.Slice(view.Members, func(i, j int) bool { return view.Members[i].Ref < view.Members[j].Ref })
	for model := range models {
		view.Models = append(view.Models, model)
	}
	sort.Strings(view.Models)
	return view, true
}

func (m *Manager) ValidatePoolPolicy(id string, policy config.PoolPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	refs := map[string]bool{}
	for _, a := range m.List() {
		if a.AccountPoolID() == id {
			refs[PoolCredentialRef(a)] = true
		}
	}
	for _, tier := range policy.Tiers {
		for _, member := range tier.Members {
			if !refs[member.CredentialRef] {
				return fmt.Errorf("policy references a credential outside the current membership")
			}
		}
	}
	return nil
}

type PoolExplainCandidate struct {
	Ref             string `json:"ref"`
	Reason          string `json:"reason"`
	Status          string `json:"status,omitempty"`
	TierID          string `json:"tier_id,omitempty"`
	Priority        int    `json:"priority"`
	Weight          int64  `json:"weight"`
	RPMUsed         int    `json:"rpm_used"`
	RPMLimit        int    `json:"rpm_limit"`
	RPMResetSeconds int    `json:"rpm_reset_seconds,omitempty"`
	InFlight        int    `json:"in_flight"`
	CooldownSeconds int    `json:"cooldown_seconds,omitempty"`
	QuotaState      string `json:"quota_state,omitempty"`
	Selected        bool   `json:"selected,omitempty"`
}
type PoolExplanation struct {
	PoolID             string                 `json:"pool_id"`
	PolicyRevision     uint64                 `json:"policy_revision"`
	SnapshotAt         time.Time              `json:"snapshot_at"`
	Model              string                 `json:"model"`
	Advisory           bool                   `json:"advisory"`
	Algorithm          string                 `json:"algorithm,omitempty"`
	EffectiveAlgorithm string                 `json:"effective_algorithm,omitempty"`
	SelectionMode      string                 `json:"selection_mode,omitempty"`
	WouldSelect        string                 `json:"would_select,omitempty"`
	SelectedTierID     string                 `json:"selected_tier_id,omitempty"`
	SelectedPriority   int                    `json:"selected_priority,omitempty"`
	SelectedWeight     int64                  `json:"selected_weight,omitempty"`
	SelectedRPMUsed    int                    `json:"selected_rpm_used,omitempty"`
	SelectedRPMLimit   int                    `json:"selected_rpm_limit,omitempty"`
	EligibleInTier     int                    `json:"eligible_in_tier,omitempty"`
	TotalMembers       int                    `json:"total_members"`
	ExcludedSummary    map[string]int         `json:"excluded_summary,omitempty"`
	Reason             string                 `json:"reason"`
	Candidates         []PoolExplainCandidate `json:"candidates"`
	CandidateCount     int                    `json:"candidate_count"`
	Truncated          bool                   `json:"truncated"`
}

// ExplainPool uses copies of selector state, so preview never advances live cursors.
func (m *Manager) ExplainPool(id, model string, draft *config.PoolPolicy) (PoolExplanation, error) {
	view, ok := m.PoolSchedulingView(id)
	if !ok {
		return PoolExplanation{}, &poolError{"pool_not_found", 404}
	}
	policy := view.SuggestedPolicy
	ctx := pool.WithScope(context.Background(), pool.Scope{ID: id})
	r := m.runtimeForPool(ctx)
	var selector Selector
	if draft != nil {
		policy = *draft
		if err := m.ValidatePoolPolicy(id, policy); err != nil {
			return PoolExplanation{}, err
		}
	} else if r != nil {
		selector = previewPoolSelector(r.selector)
	}
	if selector == nil {
		var loadLookup poolLoadLookupFunc
		if r != nil && r.rpm != nil {
			loadLookup = m.poolLoadLookup(r.rpm)
		}
		selector = poolPolicySelector(policy, nil, nil, loadLookup)
	}
	defer func() {
		if stoppable, ok := selector.(StoppableSelector); ok {
			stoppable.Stop()
		}
	}()
	now := time.Now()
	result := PoolExplanation{
		PoolID:             id,
		SnapshotAt:         now,
		Model:              model,
		Advisory:           true,
		Algorithm:          policy.Selection.Algorithm,
		EffectiveAlgorithm: policy.Selection.Algorithm,
		Reason:             "no_eligible_accounts",
		Candidates:         []PoolExplainCandidate{},
	}
	if r != nil {
		result.PolicyRevision = r.config.PolicyRevision
	}
	rpmLimit := policy.RateLimit.PerAccountRPM
	var rpmUsedMap, rpmResetMap map[string]int
	if r != nil && r.rpm != nil && policy.RateLimit.Enabled() {
		_, _, rpmUsedMap, rpmResetMap = r.rpm.snapshotDetailed(r.rpm.now())
	}
	observedRPM := m.accountRPM.snapshot(now)
	m.mu.RLock()
	active := maps.Clone(m.poolActive)
	m.mu.RUnlock()

	auths := []*Auth{}
	rpmLimitedCount := 0
	compiled := compilePoolPolicy(policy)
	excludedSummary := map[string]int{}
	for _, a := range m.List() {
		if a.AccountPoolID() != id {
			continue
		}
		result.TotalMembers++
		rpmUsed := observedRPM[a.ID]
		rpmReset := 0
		if policy.RateLimit.Enabled() && r != nil && r.rpm != nil {
			rpmUsed = rpmUsedMap[a.ID]
			rpmReset = rpmResetMap[a.ID]
		}
		quota := "unsupported"
		if ProviderSupportsQuotaObservation(a.Provider) {
			quota = "unknown"
			if !a.Quota.ObservedAt.IsZero() {
				quota = "stale"
				if _, fresh := poolQuotaCandidates([]*Auth{a}, config.PoolSelectionPolicy{MaxQuotaAge: "5m", SoftLimitPercent: 90}, now); fresh {
					quota = "fresh"
				}
			}
		}
		item := PoolExplainCandidate{
			Ref:             PoolCredentialRef(a),
			Reason:          "eligible",
			Status:          "eligible",
			RPMUsed:         rpmUsed,
			RPMLimit:        rpmLimit,
			RPMResetSeconds: rpmReset,
			InFlight:        active[a.ID],
			QuotaState:      quota,
		}
		rule, allowed := compiled.rule(a)
		candidate := compiled.apply(a)
		switch {
		case a.Disabled:
			item.Reason = "disabled"
			item.Status = "disabled"
		case candidate == nil || !allowed:
			item.Reason = "not_in_policy"
			item.Status = "not_in_policy"
		default:
			item.TierID = rule.tierID
			item.Priority, item.Weight = authPriority(candidate), authWeight(candidate)
			m.mu.RLock()
			_, hasExecutor := m.executorLocked(executorKeyFromAuth(a))
			supports := m.authSupportsRouteModel(registry.GetGlobalRegistry(), a, model)
			checkModel := m.selectionModelForAuth(a, model)
			blocked, blockWhy, nextRecover := isAuthBlockedForModelForRequest(ctx, a, checkModel, now)
			m.mu.RUnlock()
			if !hasExecutor {
				item.Reason = "executor_unavailable"
				item.Status = "executor_unavailable"
			} else if !supports {
				item.Reason = "model_unsupported"
				item.Status = "model_unsupported"
			} else if !m.ClaudePlanAllowsModel(a, model) {
				item.Reason = "model_unsupported"
				item.Status = "plan_excluded"
			} else if blocked {
				item.Reason = "unavailable"
				item.Status = "unavailable"
				if blockWhy == blockReasonCooldown && nextRecover.After(now) {
					item.Status = "cooldown"
					secs := int(math.Ceil(nextRecover.Sub(now).Seconds()))
					if secs < 1 {
						secs = 1
					}
					item.CooldownSeconds = secs
				}
			} else if policy.RateLimit.Enabled() && r != nil && r.rpm != nil && r.rpm.isSaturated(a.ID, r.rpm.now()) {
				item.Reason = "rpm_limited"
				item.Status = "rpm_limited"
				rpmLimitedCount++
			} else {
				auths = append(auths, candidate)
			}
		}
		if item.Reason != "eligible" {
			excludedSummary[item.Status]++
		}
		if len(result.Candidates) < 200 {
			result.Candidates = append(result.Candidates, item)
		} else {
			result.Truncated = true
		}
	}
	result.CandidateCount = len(auths)
	if len(auths) == 0 && rpmLimitedCount > 0 {
		result.Reason = "rpm_limited"
		result.SelectionMode = "rejected"
	} else if len(auths) == 0 {
		result.SelectionMode = "rejected"
	}
	if len(auths) > 0 {
		topAuths := highestPriorityAuths(auths)
		result.EligibleInTier = len(topAuths)
		topPriority := authPriority(topAuths[0])
		topRefs := make(map[string]struct{}, len(topAuths))
		for _, a := range topAuths {
			topRefs[PoolCredentialRef(a)] = struct{}{}
		}
		m.mu.RLock()
		_, available, err := m.availableAuthsForSelector(ctx, selector, auths, "mixed", model, now, false)
		m.mu.RUnlock()
		if err == nil {
			explainCtx := withPoolTransportProvider(selectorContextForAvailableAuths(ctx, selector, model), singleSchedulingProvider(nil, available))
			picked, errPick := selector.Pick(explainCtx, "mixed", selectionArgForSelector(selector, model), executor.Options{}, available)
			if errPick == nil && picked != nil {
				result.WouldSelect = PoolCredentialRef(picked)
				result.Reason = "policy_pick"
			}
		}
		quotaIncomplete := false
		if policy.Selection.Algorithm == "quota-aware" {
			if _, fresh := poolQuotaCandidates(topAuths, policy.Selection, now); !fresh {
				quotaIncomplete = true
				result.Reason = "quota_data_incomplete"
				if policy.Selection.FallbackAlgorithm != "" {
					result.EffectiveAlgorithm = policy.Selection.FallbackAlgorithm
				}
			}
		}
		if result.WouldSelect != "" {
			switch {
			case rpmLimitedCount > 0:
				result.SelectionMode = "rpm_spillover"
			case policy.Selection.Algorithm == "quota-aware" && quotaIncomplete:
				result.SelectionMode = "quota_fallback"
			case policy.Selection.Algorithm == "quota-aware":
				result.SelectionMode = "quota_best"
			case len(topAuths) == 1:
				result.SelectionMode = "only_candidate"
			default:
				result.SelectionMode = "policy_algorithm"
			}
		}
		for i := range result.Candidates {
			c := &result.Candidates[i]
			if c.Reason != "eligible" {
				continue
			}
			if c.Ref == result.WouldSelect {
				c.Selected = true
				c.Status = "selected"
				result.SelectedTierID = c.TierID
				result.SelectedPriority = c.Priority
				result.SelectedWeight = c.Weight
				result.SelectedRPMUsed = c.RPMUsed
				result.SelectedRPMLimit = c.RPMLimit
			} else if _, inTop := topRefs[c.Ref]; inTop || c.Priority >= topPriority {
				c.Status = "runner_up"
				excludedSummary["runner_up"]++
			} else {
				c.Status = "lower_tier"
				excludedSummary["lower_tier"]++
			}
		}
	}
	if len(excludedSummary) > 0 {
		result.ExcludedSummary = excludedSummary
	}
	sort.Slice(result.Candidates, func(i, j int) bool {
		ri, rj := decisionStatusRank(result.Candidates[i].Status), decisionStatusRank(result.Candidates[j].Status)
		if ri != rj {
			return ri < rj
		}
		if result.Candidates[i].Priority != result.Candidates[j].Priority {
			return result.Candidates[i].Priority > result.Candidates[j].Priority
		}
		return result.Candidates[i].Ref < result.Candidates[j].Ref
	})
	return result, nil
}

func previewPoolSelector(selector Selector) Selector {
	switch s := selector.(type) {
	case *SessionAffinitySelector:
		// No session is supplied to this endpoint: preview the new-binding path.
		clone := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: previewPoolSelector(s.fallback)})
		return clone
	case *RoundRobinSelector:
		s.mu.Lock()
		defer s.mu.Unlock()
		return &RoundRobinSelector{lastPicked: maps.Clone(s.lastPicked), maxKeys: s.maxKeys}
	case *FillFirstSelector:
		return &FillFirstSelector{}
	case *poolQuotaSelector:
		return &poolQuotaSelector{fallback: previewPoolSelector(s.fallback), policy: s.policy}
	case *poolLoadBalancedSelector:
		return &poolLoadBalancedSelector{fallback: previewPoolSelector(s.fallback), weighted: s.weighted, loadOf: s.loadOf}
	case *WeightedRoundRobinSelector:
		s.mu.Lock()
		defer s.mu.Unlock()
		clone := &WeightedRoundRobinSelector{stateCount: s.stateCount, maxKeys: s.maxKeys, states: map[[32]byte]*weightedPoolState{}, largeStates: map[string]*weightedPoolState{}, largeOrder: append([]string{}, s.largeOrder...)}
		var copyState func(*weightedPoolState) *weightedPoolState
		copyState = func(state *weightedPoolState) *weightedPoolState {
			if state == nil {
				return nil
			}
			copy := *state
			copy.members = append([]weightedPoolMember{}, state.members...)
			copy.lastActiveIDs = append([]string{}, state.lastActiveIDs...)
			copy.next = copyState(state.next)
			return &copy
		}
		for k, v := range s.states {
			clone.states[k] = copyState(v)
		}
		for k, v := range s.largeStates {
			clone.largeStates[k] = copyState(v)
		}
		return clone
	default:
		return nil
	}
}

// PoolQuotaPolicyReady checks every selectable member using the candidate's
// freshness contract. Unsupported plugin snapshots cannot pass this gate.
func (m *Manager) PoolQuotaPolicyReady(id string, policy config.PoolPolicy) bool {
	if policy.Selection.Algorithm != "quota-aware" {
		return true
	}
	found := false
	compiled := compilePoolPolicy(policy)
	for _, a := range m.List() {
		if a.AccountPoolID() != id || a.Disabled || compiled.apply(a) == nil {
			continue
		}
		found = true
		if _, ready := poolQuotaCandidates([]*Auth{a}, policy.Selection, time.Now()); !ready {
			return false
		}
	}
	return found
}
