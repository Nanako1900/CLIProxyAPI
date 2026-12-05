package synthesizer

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"testing"
	"time"
)

func TestPoolSchedulingIdentitySurvivesAPIKeyRotation(t *testing.T) {
	cfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "fixture-old", SchedulingID: "host-stable", PoolID: "alpha"}}}
	synth := func() *auth.Auth {
		entries, err := NewConfigSynthesizer().Synthesize(&SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: NewStableIDGenerator()})
		if err != nil || len(entries) != 1 {
			t.Fatalf("synthesize: %v %d", err, len(entries))
		}
		return entries[0]
	}
	before := synth()
	cfg.CodexKey[0].APIKey = "fixture-new"
	after := synth()
	if before.ID == after.ID || auth.PoolCredentialRef(before) != auth.PoolCredentialRef(after) {
		t.Fatal("key rotation changed host scheduling identity")
	}
}
