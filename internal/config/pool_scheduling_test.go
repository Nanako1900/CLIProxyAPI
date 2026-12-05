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
	validGuard.RateLimit = PoolRateLimitPolicy{PerAccountRPM: 8, MaxQueued: 64, MaxWait: "15s"}
	if err := validGuard.Validate(); err != nil {
		t.Fatalf("expected gpt-rpm-guard policy to validate: %v", err)
	}
	if !validGuard.RateLimit.Enabled() || validGuard.RateLimit.EffectiveMaxWait().Seconds() != 15 {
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
