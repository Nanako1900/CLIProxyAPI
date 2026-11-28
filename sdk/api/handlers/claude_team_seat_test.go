package handlers

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

func TestClaudeTeamSeatScopedModelList(t *testing.T) {
	const model = "claude-fable-5-2"
	m := coreauth.NewManager(nil, nil, nil)
	t.Cleanup(m.StopAutoRefresh)
	h := &BaseAPIHandler{AuthManager: m}
	reg := registry.GetGlobalRegistry()
	for _, tc := range []struct{ id, pool, tier string }{
		{"model-seat-a", "one", "team_standard"},
		{"model-seat-b", "two", "team_tier_1"},
		{"model-seat-c", "one", ""},
	} {
		a := &coreauth.Auth{
			ID: tc.id, Provider: "claude", Status: coreauth.StatusActive, PoolID: tc.pool,
			Metadata: map[string]any{"pool_id": tc.pool, "plan_type": "team", "account_uuid": tc.id, "organization_uuid": "org", "claude_seat_tier": tc.tier},
		}
		if _, err := m.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		reg.RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	}
	for _, tc := range []struct {
		id    string
		count int
	}{{"one", 0}, {"two", 1}} {
		ctx := pool.WithScope(t.Context(), pool.Scope{ID: tc.id})
		if got := h.filterPoolModelsContext(ctx, []map[string]any{{"id": model}}); len(got) != tc.count {
			t.Fatalf("pool %s advertises %v", tc.id, got)
		}
	}
}
