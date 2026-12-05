package config

import (
	"fmt"
	"math"
	"time"
)

// PoolScheduling is a self-contained policy. It never inherits mutable global settings.
type PoolScheduling struct {
	SchemaVersion  int            `yaml:"schema-version" json:"schema-version"`
	InstanceID     string         `yaml:"instance-id" json:"instance-id"`
	Revision       uint64         `yaml:"revision" json:"revision"`
	PolicyRevision uint64         `yaml:"policy-revision" json:"policy-revision"`
	ActivePolicy   PoolPolicy     `yaml:"active-policy" json:"active-policy"`
	Experiment     PoolExperiment `yaml:"experiment" json:"experiment"`
}

const (
	// PoolRulePresetDefault uses standard pool selection without a specialized rule template.
	PoolRulePresetDefault = "default"
	// PoolRulePresetGPTRPMGuard applies per-account sliding-window RPM capping and queueing for GPT pools.
	PoolRulePresetGPTRPMGuard = "gpt-rpm-guard"
)

type PoolPolicy struct {
	RulePreset      string              `yaml:"rule-preset,omitempty" json:"rule-preset,omitempty"`
	Selection       PoolSelectionPolicy `yaml:"selection" json:"selection"`
	Affinity        PoolAffinityPolicy  `yaml:"affinity" json:"affinity"`
	Retry           PoolRetryPolicy     `yaml:"retry" json:"retry"`
	Admission       PoolAdmissionPolicy `yaml:"admission" json:"admission"`
	RateLimit       PoolRateLimitPolicy `yaml:"rate-limit,omitempty" json:"rate-limit,omitempty"`
	Tiers           []PoolTier          `yaml:"tiers" json:"tiers"`
	UnlistedMembers string              `yaml:"unlisted-members" json:"unlisted-members"`
}

// PoolRateLimitPolicy enforces a per-account 60-second sliding-window RPM limit,
// optional GCRA burst smoothing, short session-affinity wait, and a fair wait queue.
type PoolRateLimitPolicy struct {
	PerAccountRPM int    `yaml:"per-account-rpm" json:"per-account-rpm"`
	Burst         int    `yaml:"burst,omitempty" json:"burst,omitempty"`
	MaxQueued     int    `yaml:"max-queued" json:"max-queued"`
	MaxWait       string `yaml:"max-wait,omitempty" json:"max-wait,omitempty"`
	AffinityWait  string `yaml:"affinity-wait,omitempty" json:"affinity-wait,omitempty"`
}

// Enabled reports whether per-account RPM rate limiting is active for this policy.
func (r PoolRateLimitPolicy) Enabled() bool {
	return r.PerAccountRPM > 0
}

// EffectiveBurst returns the active GCRA burst cap (0 disables pacing smoothing).
func (r PoolRateLimitPolicy) EffectiveBurst() int {
	if !r.Enabled() || r.Burst <= 0 {
		return 0
	}
	if r.Burst > r.PerAccountRPM {
		return r.PerAccountRPM
	}
	return r.Burst
}

// EffectiveMaxWait returns the parsed queue wait ceiling, or zero when unset/invalid.
func (r PoolRateLimitPolicy) EffectiveMaxWait() time.Duration {
	if r.MaxWait == "" {
		return 0
	}
	wait, err := time.ParseDuration(r.MaxWait)
	if err != nil || wait < 0 {
		return 0
	}
	return wait
}

// EffectiveAffinityWait returns the short grace period to wait for a session's bound
// account to regain RPM headroom before spilling over to an idle sibling account.
func (r PoolRateLimitPolicy) EffectiveAffinityWait() time.Duration {
	if r.AffinityWait == "" {
		return 0
	}
	wait, err := time.ParseDuration(r.AffinityWait)
	if err != nil || wait < 0 {
		return 0
	}
	return wait
}

type PoolSelectionPolicy struct {
	Algorithm         string  `yaml:"algorithm" json:"algorithm"`
	FallbackAlgorithm string  `yaml:"fallback-algorithm,omitempty" json:"fallback-algorithm,omitempty"`
	SoftLimitPercent  float64 `yaml:"soft-limit-percent,omitempty" json:"soft-limit-percent,omitempty"`
	MaxQuotaAge       string  `yaml:"max-quota-age,omitempty" json:"max-quota-age,omitempty"`
}

type PoolAffinityPolicy struct {
	Enabled   bool   `yaml:"enabled" json:"enabled"`
	TTL       string `yaml:"ttl" json:"ttl"`
	Subagents bool   `yaml:"subagents" json:"subagents"`
	RebindOn  string `yaml:"rebind-on" json:"rebind-on"`
}

type PoolRetryPolicy struct {
	ExtraRounds            int    `yaml:"extra-rounds" json:"extra-rounds"`
	MaxCredentialsPerRound int    `yaml:"max-credentials-per-round" json:"max-credentials-per-round"`
	MaxAttemptsTotal       int    `yaml:"max-attempts-total" json:"max-attempts-total"`
	MaxAcquireWait         string `yaml:"max-acquire-wait" json:"max-acquire-wait"`
}

type PoolAdmissionPolicy struct {
	MaxInFlight int `yaml:"max-in-flight" json:"max-in-flight"`
	MaxQueued   int `yaml:"max-queued" json:"max-queued"`
}

type PoolTier struct {
	ID       string           `yaml:"id" json:"id"`
	Priority int              `yaml:"priority" json:"priority"`
	Members  []PoolTierMember `yaml:"members" json:"members"`
}

type PoolTierMember struct {
	CredentialRef string `yaml:"credential-ref" json:"credential-ref"`
	Weight        int    `yaml:"weight" json:"weight"`
}

type PoolExperiment struct {
	ID               string      `yaml:"id,omitempty" json:"id,omitempty"`
	Mode             string      `yaml:"mode" json:"mode"`
	BaselineRevision uint64      `yaml:"baseline-revision,omitempty" json:"baseline-revision,omitempty"`
	CandidatePolicy  *PoolPolicy `yaml:"candidate-policy,omitempty" json:"candidate-policy,omitempty"`
	Percentage       int         `yaml:"percentage,omitempty" json:"percentage,omitempty"`
	MinSamples       int         `yaml:"min-samples,omitempty" json:"min-samples,omitempty"`
	MinObservation   string      `yaml:"min-observation,omitempty" json:"min-observation,omitempty"`
}

// Clone returns an independent policy suitable for immutable runtime snapshots.
func (p PoolPolicy) Clone() PoolPolicy {
	if p.Tiers != nil {
		tiers := make([]PoolTier, len(p.Tiers))
		copy(tiers, p.Tiers)
		for i := range tiers {
			if p.Tiers[i].Members != nil {
				tiers[i].Members = append([]PoolTierMember{}, p.Tiers[i].Members...)
			}
		}
		p.Tiers = tiers
	}
	return p
}

// Clone prevents callers from mutating a published scheduling snapshot.
func (s PoolScheduling) Clone() PoolScheduling {
	s.ActivePolicy = s.ActivePolicy.Clone()
	if s.Experiment.CandidatePolicy != nil {
		candidate := s.Experiment.CandidatePolicy.Clone()
		s.Experiment.CandidatePolicy = &candidate
	}
	return s
}

func basicPoolAlgorithm(value string) bool {
	return value == "round-robin" || value == "weighted-round-robin" || value == "fill-first"
}

func (p PoolPolicy) Validate() error {
	switch p.RulePreset {
	case "", PoolRulePresetDefault, PoolRulePresetGPTRPMGuard:
	default:
		return fmt.Errorf("invalid rule-preset")
	}
	s := p.Selection
	if !basicPoolAlgorithm(s.Algorithm) && s.Algorithm != "quota-aware" {
		return fmt.Errorf("invalid selection.algorithm")
	}
	if s.Algorithm == "quota-aware" {
		if !basicPoolAlgorithm(s.FallbackAlgorithm) || math.IsNaN(s.SoftLimitPercent) || math.IsInf(s.SoftLimitPercent, 0) || s.SoftLimitPercent <= 0 || s.SoftLimitPercent > 100 {
			return fmt.Errorf("invalid quota fallback or soft limit")
		}
		age, err := time.ParseDuration(s.MaxQuotaAge)
		if err != nil || age <= 0 || age > 24*time.Hour {
			return fmt.Errorf("invalid selection.max-quota-age")
		}
	}
	ttl, errTTL := time.ParseDuration(p.Affinity.TTL)
	if errTTL != nil || ttl <= 0 || ttl > 7*24*time.Hour {
		return fmt.Errorf("affinity.ttl must be between 0 and 168h")
	}
	if p.Affinity.RebindOn != "any" && p.Affinity.RebindOn != "quota" && p.Affinity.RebindOn != "never" {
		return fmt.Errorf("invalid affinity.rebind-on")
	}
	r := p.Retry
	wait, errWait := time.ParseDuration(r.MaxAcquireWait)
	if r.ExtraRounds < 0 || r.ExtraRounds > 100 || r.MaxCredentialsPerRound < 0 || r.MaxCredentialsPerRound > 10000 || r.MaxAttemptsTotal < 1 || r.MaxAttemptsTotal > 10000 || errWait != nil || wait < 0 || wait > 5*time.Minute {
		return fmt.Errorf("invalid retry policy")
	}
	if p.Admission.MaxInFlight < 0 || p.Admission.MaxInFlight > 100000 || p.Admission.MaxQueued < 0 || p.Admission.MaxQueued > 10000 {
		return fmt.Errorf("invalid admission policy")
	}
	rl := p.RateLimit
	if rl.PerAccountRPM < 0 || rl.PerAccountRPM > 100000 || rl.Burst < 0 || rl.Burst > 100000 || rl.MaxQueued < 0 || rl.MaxQueued > 10000 {
		return fmt.Errorf("invalid rate-limit policy")
	}
	if rl.Burst > 0 && (rl.PerAccountRPM <= 0 || rl.Burst > rl.PerAccountRPM) {
		return fmt.Errorf("rate-limit.burst must be between 1 and rate-limit.per-account-rpm")
	}
	if rl.MaxWait != "" {
		maxWait, errMaxWait := time.ParseDuration(rl.MaxWait)
		if errMaxWait != nil || maxWait < 0 || maxWait > 5*time.Minute {
			return fmt.Errorf("invalid rate-limit.max-wait")
		}
	}
	if rl.AffinityWait != "" {
		affinityWait, errAffWait := time.ParseDuration(rl.AffinityWait)
		if errAffWait != nil || affinityWait < 0 || affinityWait > 30*time.Second {
			return fmt.Errorf("invalid rate-limit.affinity-wait")
		}
	}
	if p.RulePreset == PoolRulePresetGPTRPMGuard && rl.PerAccountRPM <= 0 {
		return fmt.Errorf("gpt-rpm-guard preset requires positive rate-limit.per-account-rpm")
	}
	if p.UnlistedMembers != "disabled" && p.UnlistedMembers != "fallback" {
		return fmt.Errorf("invalid unlisted-members policy")
	}
	if len(p.Tiers) > 128 {
		return fmt.Errorf("too many tiers")
	}
	tiers, refs := make(map[string]bool), make(map[string]bool)
	for _, tier := range p.Tiers {
		if !ValidPoolID(tier.ID) || tiers[tier.ID] || tier.Priority < -1000000 || tier.Priority > 1000000 {
			return fmt.Errorf("invalid or duplicate tier")
		}
		tiers[tier.ID] = true
		for _, member := range tier.Members {
			if member.CredentialRef == "" || len(member.CredentialRef) > 128 || refs[member.CredentialRef] || member.Weight < 0 || member.Weight > 1000000 {
				return fmt.Errorf("invalid or duplicate tier member")
			}
			refs[member.CredentialRef] = true
		}
	}
	if len(refs) > 10000 {
		return fmt.Errorf("too many tier members")
	}
	return nil
}

func (s PoolScheduling) Validate() error {
	if s.SchemaVersion != 1 || !ValidPoolID(s.InstanceID) || s.Revision == 0 || s.PolicyRevision == 0 || s.PolicyRevision > s.Revision {
		return fmt.Errorf("invalid scheduling schema, instance or revision")
	}
	if err := s.ActivePolicy.Validate(); err != nil {
		return err
	}
	e := s.Experiment
	if e.MinSamples < 0 || e.MinSamples > 1000000 {
		return fmt.Errorf("invalid experiment minimum samples")
	}
	if e.MinObservation != "" {
		d, err := time.ParseDuration(e.MinObservation)
		if err != nil || d < time.Minute || d > 15*time.Minute {
			return fmt.Errorf("invalid experiment observation window")
		}
	}
	switch e.Mode {
	case "off":
		if e.Percentage != 0 {
			return fmt.Errorf("inactive experiment cannot split traffic")
		}
	case "shadow", "canary":
		if !ValidPoolID(e.ID) || e.BaselineRevision != s.PolicyRevision || e.CandidatePolicy == nil {
			return fmt.Errorf("experiment requires an ID, baseline and complete candidate")
		}
		if e.Mode == "shadow" && e.Percentage != 0 || e.Mode == "canary" && (e.Percentage < 1 || e.Percentage > 100) {
			return fmt.Errorf("invalid experiment traffic percentage")
		}
	default:
		return fmt.Errorf("invalid experiment mode")
	}
	if e.CandidatePolicy != nil {
		return e.CandidatePolicy.Validate()
	}
	return nil
}

// EvidenceRequirements defaults are fixed before collecting experiment evidence.
func (e PoolExperiment) EvidenceRequirements() (uint64, time.Duration) {
	samples := e.MinSamples
	if samples == 0 {
		samples = 20
	}
	window := time.Minute
	if e.MinObservation != "" {
		window, _ = time.ParseDuration(e.MinObservation)
	}
	return uint64(samples), window
}
