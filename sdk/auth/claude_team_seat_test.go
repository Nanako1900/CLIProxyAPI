package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude/seat"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeTeamSeatFileReloadAndRelogin(t *testing.T) {
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	svc := new(claude.ClaudeAuth)
	login := func(org string, observed bool, tier any) *coreauth.Auth {
		data := claude.ClaudeTokenData{AccountUUID: "account", OrganizationUUID: org, AccessToken: "fixture"}
		if observed {
			p := new(claude.OAuthProfile)
			p.Account.UUID = "account"
			p.Organization.UUID = org
			p.Organization.OrganizationType = "claude_team"
			p.Organization.SeatTier = tier
			p.ApplyTo(&data)
		}
		s := svc.CreateTokenStorage(&claude.ClaudeAuthBundle{TokenData: data})
		return &coreauth.Auth{ID: "seat.json", FileName: "seat.json", Provider: "claude", Storage: s, Metadata: s.Metadata}
	}
	readback := func(a *coreauth.Auth, want string) *coreauth.Auth {
		t.Helper()
		if _, err := store.Save(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		rows, err := store.List(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("reload: count=%d err=%v", len(rows), err)
		}
		if got := rows[0].ClaudeTeamSeat(); got != want {
			t.Fatalf("reload seat=%q, want %q", got, want)
		}
		return rows[0]
	}
	original := login("org-a", true, "team_tier_1")
	original.Metadata[seat.FableOverride] = false
	old := readback(original, seat.Premium)
	retry := login("org-a", false, nil)
	coreauth.MergeExistingAuthMetadata(retry, old.Metadata)
	old = readback(retry, seat.Premium)
	clear := login("org-a", true, nil)
	coreauth.MergeExistingAuthMetadata(clear, old.Metadata)
	saved := readback(clear, seat.Unknown)
	if _, ok := saved.Metadata[seat.MetadataKey]; ok || saved.Metadata[seat.FableOverride] != false {
		t.Fatal("cleared seat was restored or same-identity opt-out lost")
	}
	other := login("org-b", true, "team_standard")
	coreauth.MergeExistingAuthMetadata(other, old.Metadata)
	saved = readback(other, seat.Standard)
	if _, exists := saved.Metadata[seat.FableOverride]; exists {
		t.Fatal("old identity override leaked")
	}
}
