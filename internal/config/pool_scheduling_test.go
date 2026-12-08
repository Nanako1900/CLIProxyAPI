package config

import "testing"

func TestPoolPolicyRateLimitAndRulePresetValidation(t *testing.T) {
	base := func() PoolPolicy {
		return PoolPolicy{
			Selection:       PoolSelectionPolicy{Algorithm: "round-robin"},
			Affinity:        PoolAffinityPolicy{Enabled: false, TTL: "1h", RebindOn: "any", Subagents: true},
			Retry:           PoolRetryPolicy{ExtraRounds: 1, MaxCredentialsPerRound: 0, MaxAttemptsTotal: 10, MaxAcquireWait: "0s"},
			Admission:       PoolAdmissionPolicy{MaxInFlight: 0, MaxQueued: 0},
			UnlistedMembers: "disabled",
		}
	}

	validDefault := base()
	if err := validDefault.Validate(); err != nil {
		t.Fatalf("expected legacy default policy to validate: %v", err)
	}

	validGuard := base()
	validGuard.RulePreset = PoolRulePresetGPTRPMGuard
	validGuard.RateLimit = PoolRateLimitPolicy{PerAccountRPM: 8, Burst: 2, MaxQueued: 64, MaxWait: "15s", AffinityWait: "3s"}
	if err := validGuard.Validate(); err != nil {
		t.Fatalf("expected gpt-rpm-guard policy to validate: %v", err)
	}
	if !validGuard.RateLimit.Enabled() ||
		validGuard.RateLimit.EffectiveBurst() != 2 ||
		validGuard.RateLimit.EffectiveMaxWait().Seconds() != 15 ||
		validGuard.RateLimit.EffectiveAffinityWait().Seconds() != 3 {
		t.Fatalf("unexpected rate limit helpers: %+v", validGuard.RateLimit)
	}

	cases := map[string]func(*PoolPolicy){
		"unknown rule preset": func(p *PoolPolicy) {
			p.RulePreset = "unknown-preset"
		},
		"gpt-rpm-guard with zero rpm": func(p *PoolPolicy) {
			p.RulePreset = PoolRulePresetGPTRPMGuard
			p.RateLimit.PerAccountRPM = 0
		},
		"negative per-account rpm": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = -1
		},
		"excessive per-account rpm": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 100001
		},
		"negative max-queued": func(p *PoolPolicy) {
			p.RateLimit.MaxQueued = -1
		},
		"excessive max-queued": func(p *PoolPolicy) {
			p.RateLimit.MaxQueued = 10001
		},
		"invalid max-wait duration": func(p *PoolPolicy) {
			p.RateLimit.MaxWait = "not-a-duration"
		},
		"negative max-wait": func(p *PoolPolicy) {
			p.RateLimit.MaxWait = "-5s"
		},
		"max-wait exceeds 5m": func(p *PoolPolicy) {
			p.RateLimit.MaxWait = "6m"
		},
		"negative burst": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 8
			p.RateLimit.Burst = -1
		},
		"burst exceeds per-account rpm": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 8
			p.RateLimit.Burst = 9
		},
		"burst without per-account rpm": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 0
			p.RateLimit.Burst = 2
		},
		"invalid affinity-wait duration": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 8
			p.RateLimit.AffinityWait = "invalid"
		},
		"negative affinity-wait": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 8
			p.RateLimit.AffinityWait = "-1s"
		},
		"affinity-wait exceeds 30s": func(p *PoolPolicy) {
			p.RateLimit.PerAccountRPM = 8
			p.RateLimit.AffinityWait = "31s"
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := base()
			mutate(&p)
			if err := p.Validate(); err == nil {
				t.Fatalf("expected validation failure for %s", name)
			}
		})
	}
}
