package auth

import (
	"context"
	"fmt"
	"maps"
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
	QuotaState      string    `json:"quota_state"`
	QuotaObservedAt time.Time `json:"quota_observed_at,omitempty"`
	InFlight        int       `json:"in_flight"`
	RPMUsed         int       `json:"rpm_used"`
	RPMLimit        int       `json:"rpm_limit"`
}
type PoolSchedulingView struct {
	StorageWritable   bool                   `json:"storage_writable"`
	Drift             bool                   `json:"drift"`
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

func (m *Manager) PoolSchedulingView(id string) (PoolSchedulingView, bool) {
	cfg, _ := m.runtimeConfig.Load().(*config.Config)
	if cfg == nil {
		return PoolSchedulingView{}, false
	}
	p, exists := cfg.AccountPool(id)
	if !exists {
		return PoolSchedulingView{}, false
	}
	view := PoolSchedulingView{ID: id, Name: p.Name, Enabled: p.IsEnabled(), Legacy: p.Scheduling == nil, Members: []PoolSchedulingMember{}, Models: []string{}, Recent: []PoolDecision{}, SuggestedPolicy: m.LegacyPoolPolicy(id)}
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
		rpmLimit      int
		rpmUsedByAuth map[string]int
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
			view.Metrics.RPMQueued, rpmLimit, rpmUsedByAuth = r.rpm.snapshot(r.rpm.now())
		}
		for i, stats := range r.experimentStats {
			view.ExperimentMetrics[i], _ = stats.snapshot(now)
		}
	}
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
				if _, fresh := poolQuotaCandidates([]*Auth{a}, config.PoolSelectionPolicy{MaxQuotaAge: "5m", SoftLimitPercent: 90}, time.Now()); fresh {
					quota = "fresh"
				}
			}
		}
		view.Members = append(view.Members, PoolSchedulingMember{Ref: PoolCredentialRef(a), ID: a.ID, Name: name, Provider: a.Provider, Source: source, Disabled: a.Disabled, QuotaState: quota, QuotaObservedAt: a.Quota.ObservedAt, InFlight: active[a.ID], RPMUsed: rpmUsedByAuth[a.ID], RPMLimit: rpmLimit})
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
	Ref      string `json:"ref"`
	Reason   string `json:"reason"`
	Priority int    `json:"priority"`
	Weight   int64  `json:"weight"`
}
type PoolExplanation struct {
	PoolID         string                 `json:"pool_id"`
	PolicyRevision uint64                 `json:"policy_revision"`
	SnapshotAt     time.Time              `json:"snapshot_at"`
	Model          string                 `json:"model"`
	Advisory       bool                   `json:"advisory"`
	WouldSelect    string                 `json:"would_select,omitempty"`
	Reason         string                 `json:"reason"`
	Candidates     []PoolExplainCandidate `json:"candidates"`
	CandidateCount int                    `json:"candidate_count"`
	Truncated      bool                   `json:"truncated"`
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
	result := PoolExplanation{PoolID: id, SnapshotAt: now, Model: model, Advisory: true, Reason: "no_eligible_accounts", Candidates: []PoolExplainCandidate{}}
	if r != nil {
		result.PolicyRevision = r.config.PolicyRevision
	}
	auths := []*Auth{}
	rpmLimitedCount := 0
	compiled := compilePoolPolicy(policy)
	for _, a := range m.List() {
		if a.AccountPoolID() != id {
			continue
		}
		item := PoolExplainCandidate{Ref: PoolCredentialRef(a), Reason: "eligible"}
		candidate := compiled.apply(a)
		switch {
		case a.Disabled:
			item.Reason = "disabled"
		case candidate == nil:
			item.Reason = "not_in_policy"
		default:
			item.Priority, item.Weight = authPriority(candidate), authWeight(candidate)
			m.mu.RLock()
			_, hasExecutor := m.executorLocked(executorKeyFromAuth(a))
			supports := m.authSupportsRouteModel(registry.GetGlobalRegistry(), a, model)
			checkModel := m.selectionModelForAuth(a, model)
			blocked, _, _ := isAuthBlockedForModelForRequest(ctx, a, checkModel, now)
			m.mu.RUnlock()
			if !hasExecutor {
				item.Reason = "executor_unavailable"
			} else if !supports {
				item.Reason = "model_unsupported"
			} else if blocked {
				item.Reason = "unavailable"
			} else if policy.RateLimit.Enabled() && r != nil && r.rpm != nil && r.rpm.isSaturated(a.ID, r.rpm.now()) {
				item.Reason = "rpm_limited"
				rpmLimitedCount++
			} else {
				auths = append(auths, candidate)
			}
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
	}
	if len(auths) > 0 {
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
		if policy.Selection.Algorithm == "quota-aware" {
			if _, fresh := poolQuotaCandidates(highestPriorityAuths(auths), policy.Selection, now); !fresh {
				result.Reason = "quota_data_incomplete"
			}
		}
	}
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
