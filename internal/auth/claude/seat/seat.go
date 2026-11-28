// Package seat classifies the organization seat reported by a Claude OAuth profile.
package seat

import "strings"

const (
	MetadataKey   = "claude_seat_tier"
	FableOverride = "claude_fable_enabled"
	Premium       = "premium"
	Standard      = "standard"
	Unknown       = "unknown"
)

// Raw admits bounded enum tokens, including future values, but never grants access.
func Raw(value any) string {
	s, _ := value.(string)
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 64 {
		return ""
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return ""
		}
	}
	return s
}

// Class is intentionally an exact allowlist; unknown values are not Standard seats.
func Class(value any) string {
	switch Raw(value) {
	case "team_tier_1", "team_bendep_nonprofit_premium", "team_labs_premium":
		return Premium
	case "team_standard", "team_bendep_nonprofit_standard", "team_labs_standard":
		return Standard
	default:
		return Unknown
	}
}

// Identity scopes a seat to a member of one organization, not just a local file.
type Identity struct{ Account, Org string }

func IdentityOf(metadata map[string]any) Identity {
	account, _ := metadata["account_uuid"].(string)
	org, _ := metadata["organization_uuid"].(string)
	return Identity{strings.TrimSpace(account), strings.TrimSpace(org)}
}

func (id Identity) Bound() bool { return id.Account != "" && id.Org != "" }

// Conflicts reports positive evidence of a different account or organization.
func (id Identity) Conflicts(other Identity) bool {
	return (id.Account != "" && other.Account != "" && id.Account != other.Account) ||
		(id.Org != "" && other.Org != "" && id.Org != other.Org)
}

// Classification ignores unbound tiers, including partially imported credentials.
func Classification(metadata map[string]any) string {
	if !IdentityOf(metadata).Bound() {
		return Unknown
	}
	return Class(metadata[MetadataKey])
}
