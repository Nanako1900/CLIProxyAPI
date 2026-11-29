package claude

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude/seat"
)

func TestOAuthTeamSeatLoginRefreshAndStorage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wire       any
		raw, class string
	}{
		{"premium", "team_tier_1", "team_tier_1", seat.Premium},
		{"nonprofit premium", "team_bendep_nonprofit_premium", "team_bendep_nonprofit_premium", seat.Premium},
		{"labs premium", "team_labs_premium", "team_labs_premium", seat.Premium},
		{"standard", "team_standard", "team_standard", seat.Standard},
		{"nonprofit standard", "team_bendep_nonprofit_standard", "team_bendep_nonprofit_standard", seat.Standard},
		{"labs standard", "team_labs_standard", "team_labs_standard", seat.Standard},
		{"future enum", "team_future_premium", "team_future_premium", seat.Unknown},
		{"invalid type", 17, "", seat.Unknown}, {"missing", nil, "", seat.Unknown}, {"null", nil, "", seat.Unknown},
		{"too long", strings.Repeat("a", 65), "", seat.Unknown}, {"invalid token", "team premium", "", seat.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := ojson.NewDocString(`{"account":{"uuid":"account-a","has_claude_max":true},"organization":{"uuid":"org-a","organization_type":"claude_team","rate_limit_tier":"default_claude_max_5x"}}`)
			if tc.name != "missing" {
				if err := profile.Set("organization.seat_tier", tc.wire); err != nil {
					t.Fatal(err)
				}
			}
			body := profile.String()
			svc := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case TokenURL:
					return jsonResponse(r, `{"access_token":"fixture-access","refresh_token":"fixture-next","expires_in":3600}`), nil
				case ProfileURL:
					return jsonResponse(r, body), nil
				case RolesURL:
					return jsonResponse(r, `{}`), nil
				default:
					return nil, errors.New("unexpected mock request")
				}
			})}}
			login, err := svc.ExchangeCodeForTokens(t.Context(), "fixture-code", "fixture-state", &PKCECodes{CodeVerifier: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			storage := svc.CreateTokenStorage(login)
			file := filepath.Join(t.TempDir(), "fixture.json")
			check := func() {
				t.Helper()
				if err := storage.SaveTokenToFile(file); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				doc := ojson.NewDoc(b)
				field := doc.Get(seat.MetadataKey)
				if doc.Get("plan_type").String() != "team" || field.String() != tc.raw || field.Exists() != (tc.raw != "") || seat.Class(field.String()) != tc.class || doc.Get(seat.FableOverride).Exists() {
					t.Fatalf("plan=%q seat=%q present=%v", doc.Get("plan_type").String(), field.String(), field.Exists())
				}
			}
			check()
			// Seed old Premium so an omitted, invalid, or downgraded seat must replace it.
			storage.Metadata[seat.MetadataKey] = "team_tier_1"
			refreshed, err := svc.RefreshTokens(t.Context(), "fixture-"+tc.name)
			if err != nil {
				t.Fatal(err)
			}
			svc.UpdateTokenStorage(storage, refreshed)
			check()
		})
	}
}

func TestClaudeSeatFailedAndUnboundProfiles(t *testing.T) {
	for _, tc := range []struct {
		name, token, profile string
		wantSeat, wantPlan   string
		keepOverride         bool
	}{
		{"lookup fails", `{}`, "failure", "team_tier_1", "team", true},
		{"organization changed during rotation", `{"organization":{"uuid":"org-b"}}`, "failure", "", "unknown", false},
		{"no account in response", `{}`, `{"organization":{"organization_type":"claude_team","uuid":"org-a","seat_tier":"team_tier_1"}}`, "", "team", true},
		{"no bound organization", `{}`, `{"account":{"uuid":"account-a"},"organization":{"organization_type":"claude_team","seat_tier":"team_tier_1"}}`, "", "team", true},
		{"explicit Ultra", `{}`, `{"account":{"uuid":"account-a","has_claude_pro":true},"organization":{"uuid":"org-a","organization_type":"claude_ultra","seat_tier":"team_tier_1"}}`, "", "ultra", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == TokenURL {
					d := ojson.NewDocString(tc.token)
					if err := d.Set("access_token", "rotated"); err != nil {
						return nil, err
					}
					return jsonResponse(r, d.String()), nil
				}
				if tc.profile == "failure" {
					return nil, errors.New("profile unavailable")
				}
				return jsonResponse(r, tc.profile), nil
			})}}
			data, err := svc.RefreshTokens(context.Background(), "fixture-"+tc.name)
			if err != nil || data.AccessToken != "rotated" {
				t.Fatalf("rotation failed: %v", err)
			}
			m := map[string]any{"account_uuid": "account-a", "organization_uuid": "org-a", "plan_type": "team", seat.MetadataKey: "team_tier_1", seat.FableOverride: false}
			data.ApplyProfileMetadata(&m)
			if seat.Raw(m[seat.MetadataKey]) != tc.wantSeat || m["plan_type"] != tc.wantPlan {
				t.Errorf("seat=%v, plan=%v", m[seat.MetadataKey], m["plan_type"])
			}
			if value, ok := m[seat.FableOverride]; ok != tc.keepOverride || ok && value != false {
				t.Errorf("override=%v, present=%v", value, ok)
			}
		})
	}
}

func TestClaudeSeatIdentityChangeClearsTypedStorage(t *testing.T) {
	s := &ClaudeTokenStorage{AccountUUID: "account", OrganizationUUID: "org",
		Email: "old@example.invalid", OrganizationName: "old org", PlanType: "team",
		Metadata: map[string]any{seat.MetadataKey: "team_tier_1", seat.FableOverride: true}}
	new(ClaudeAuth).UpdateTokenStorage(s, &ClaudeTokenData{AccountUUID: "replacement", AccessToken: "rotated"})
	if s.Email != "" || s.OrganizationName != "" || s.OrganizationUUID != "" || s.PlanType != "unknown" || s.AccountUUID != "replacement" || s.AccessToken != "rotated" {
		t.Fatal("typed storage retained the old identity or discarded the rotated token")
	}
	if _, ok := s.Metadata[seat.MetadataKey]; ok || s.Metadata[seat.FableOverride] != nil {
		t.Fatal("stale entitlement survived the switch")
	}
}
