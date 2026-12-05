package management

import (
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

// normalizePoolPolicyForCompare canonicalizes nil vs empty slices so JSON/YAML round-trips
// never falsely look like an unauthorized edit to a pool's scheduling subtree.
func normalizePoolPolicyForCompare(p config.PoolPolicy) config.PoolPolicy {
	out := p.Clone()
	if len(out.Tiers) == 0 {
		out.Tiers = nil
	} else {
		for i := range out.Tiers {
			if len(out.Tiers[i].Members) == 0 {
				out.Tiers[i].Members = nil
			}
		}
	}
	if out.RulePreset == config.PoolRulePresetDefault {
		out.RulePreset = ""
	}
	if !out.RateLimit.Enabled() && out.RateLimit.MaxQueued == 0 && (out.RateLimit.MaxWait == "" || out.RateLimit.MaxWait == "0s") {
		out.RateLimit = config.PoolRateLimitPolicy{}
	}
	return out
}

func poolSchedulingEqual(a, b *config.PoolScheduling) bool {
	if a == nil || b == nil {
		return a == b
	}
	na := a.Clone()
	nb := b.Clone()
	na.ActivePolicy = normalizePoolPolicyForCompare(na.ActivePolicy)
	nb.ActivePolicy = normalizePoolPolicyForCompare(nb.ActivePolicy)
	if na.Experiment.CandidatePolicy != nil {
		c := normalizePoolPolicyForCompare(*na.Experiment.CandidatePolicy)
		na.Experiment.CandidatePolicy = &c
	}
	if nb.Experiment.CandidatePolicy != nil {
		c := normalizePoolPolicyForCompare(*nb.Experiment.CandidatePolicy)
		nb.Experiment.CandidatePolicy = &c
	}
	return reflect.DeepEqual(na, nb)
}

func accountPoolEqualForGuard(a, b config.AccountPool) bool {
	if a.ID != b.ID || a.Name != b.Name || a.IsEnabled() != b.IsEnabled() || a.Strategy != b.Strategy {
		return false
	}
	return poolSchedulingEqual(a.Scheduling, b.Scheduling)
}

// The generic configuration editor must not bypass the pool publication ledger.
func (h *Handler) validatePoolSchedulingConfigEdit(c *gin.Context, before *yaml.Node, next *config.Config) bool {
	previous := map[string]*config.PoolScheduling{}
	definitions := map[string]config.AccountPool{}
	if pools := configV8Node(before, []string{"routing", "account-pools", "pools"}); pools != nil {
		for _, node := range pools.Content {
			var p config.AccountPool
			if node.Decode(&p) == nil {
				previous[p.ID] = p.Scheduling
				definitions[p.ID] = p
			}
		}
	}
	for _, p := range next.AccountPools.Pools {
		if _, existed := definitions[p.ID]; !existed {
			ops, err := h.poolOperations(p.ID)
			if err != nil {
				c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
				return false
			}
			if len(ops) > 0 {
				c.JSON(409, gin.H{"error": "pool_id_retired"})
				return false
			}
		}
		if old := definitions[p.ID]; old.Scheduling != nil && !accountPoolEqualForGuard(old, p) {
			version := strings.TrimSpace(c.GetHeader("If-Match"))
			if version == "" || version == "*" {
				c.JSON(428, gin.H{"error": "precondition_required"})
				return false
			}
		}
		if !poolSchedulingEqual(previous[p.ID], p.Scheduling) {
			c.JSON(409, gin.H{"error": "pool_policy_endpoint_required"})
			return false
		}
	}
	for id, old := range previous {
		if _, exists := next.AccountPool(id); !exists && old != nil {
			if old.Experiment.Mode != "off" {
				c.JSON(409, gin.H{"error": "pool_experiment_active"})
				return false
			}
			ops, err := h.poolOperations(id)
			if err != nil {
				c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
				return false
			}
			for _, op := range ops {
				if op.State == "prepared" {
					c.JSON(409, gin.H{"error": "policy_activation_pending", "operation_id": op.ID})
					return false
				}
			}
			if h.authManager != nil {
				if view, ok := h.authManager.PoolSchedulingView(id); ok && (view.Metrics.InFlight > 0 || view.Metrics.Queued > 0 || view.Metrics.RPMQueued > 0) {
					c.JSON(409, gin.H{"error": "credential_busy"})
					return false
				}
			}
		}
	}
	return true
}
