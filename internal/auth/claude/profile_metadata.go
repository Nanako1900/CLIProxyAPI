package claude

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude/seat"
)

// ApplyProfileMetadata atomically updates the identity and entitlement facts on
// the credential. A failed lookup must not undo a successful token rotation.
func (data *ClaudeTokenData) ApplyProfileMetadata(metadata *map[string]any) {
	claudeDevicePoolMu.Lock()
	defer claudeDevicePoolMu.Unlock()
	if *metadata == nil {
		*metadata = make(map[string]any)
	}
	m := *metadata
	previous := seat.IdentityOf(m)
	incoming := seat.Identity{Account: strings.TrimSpace(data.AccountUUID), Org: strings.TrimSpace(data.OrganizationUUID)}
	if !previous.Bound() || previous.Conflicts(incoming) {
		delete(m, seat.MetadataKey)
	}
	if previous.Conflicts(incoming) {
		delete(m, seat.FableOverride)
		delete(m, "organization_type")
		delete(m, "rate_limit_tier")
		// Explicit empties also mask any previous typed storage fields when flattened.
		m["account_uuid"], m["organization_uuid"] = "", ""
		m["organization_name"], m["email"] = "", ""
		// Do not fall back to a legacy plan belonging to the old identity.
		m["plan_type"] = "unknown"
	}
	if data.SeatTier != nil {
		if tier := seat.Raw(*data.SeatTier); data.PlanType == "team" && incoming.Bound() && tier != "" {
			m[seat.MetadataKey] = tier
		} else {
			delete(m, seat.MetadataKey)
		}
	}
	for key, value := range map[string]string{
		"account_uuid": incoming.Account, "organization_uuid": incoming.Org,
		"organization_name": data.OrganizationName, "email": data.Email, "plan_type": data.PlanType,
	} {
		if value = strings.TrimSpace(value); value != "" {
			m[key] = value
		}
	}
	orgType := strings.TrimSpace(data.OrganizationType)
	rateLimitTier := strings.TrimSpace(data.RateLimitTier)
	if data.ProfileResolved {
		if orgType != "" {
			m["organization_type"] = orgType
		} else {
			delete(m, "organization_type")
		}
		if rateLimitTier != "" {
			m["rate_limit_tier"] = rateLimitTier
		} else {
			delete(m, "rate_limit_tier")
		}
	} else {
		prevOrgType := ""
		if rawPrev, ok := m["organization_type"].(string); ok {
			prevOrgType = strings.TrimSpace(rawPrev)
		}
		if orgType != "" {
			m["organization_type"] = orgType
		}
		if rateLimitTier != "" {
			m["rate_limit_tier"] = rateLimitTier
		} else if orgType != "" && prevOrgType != "" && orgType != prevOrgType {
			delete(m, "rate_limit_tier")
		}
	}
}

// StoreFallbackAccountUUID supplies a request identity only. It must not bind an
// orphaned seat to a generated UUID or replace a concurrent real profile.
func StoreFallbackAccountUUID(metadata *map[string]any, uuid string) {
	claudeDevicePoolMu.Lock()
	defer claudeDevicePoolMu.Unlock()
	if *metadata == nil {
		*metadata = make(map[string]any)
	}
	if seat.IdentityOf(*metadata).Account == "" {
		delete(*metadata, seat.MetadataKey)
		(*metadata)["account_uuid"] = uuid
	}
}
