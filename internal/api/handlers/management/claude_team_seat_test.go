package management

import (
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestV8ClaudeTeamSeatProjection(t *testing.T) {
	h := new(Handler)
	for _, tc := range []struct{ plan, tier, want string }{
		{"team", "team_tier_1", "premium"}, {"team", "team_standard", "standard"},
		{"team", "team_future_premium", "unknown"}, {"team", "", "unknown"}, {"max", "team_tier_1", ""},
	} {
		a := &coreauth.Auth{
			ID: "fixture", Provider: "claude", Attributes: map[string]string{"runtime_only": "true"},
			Metadata: map[string]any{"plan_type": tc.plan, "account_uuid": "account", "organization_uuid": "org", "claude_seat_tier": tc.tier, "access_token": "fixture"},
		}
		for _, v8 := range []bool{true, false} {
			entry := h.buildAuthFileEntry(a, authFileQuotaContext{v8: v8})
			got, ok := entry["claude_team_seat"]
			if ok != (v8 && tc.want != "") || ok && got != tc.want {
				t.Fatalf("v8=%v plan=%s tier=%q projection=%v", v8, tc.plan, tc.tier, got)
			}
			for _, key := range []string{"claude_seat_tier", "access_token", "profile", "organization_uuid", "account_uuid"} {
				if _, leaked := entry[key]; leaked {
					t.Errorf("unexpected %s", key)
				}
			}
		}
	}
}
