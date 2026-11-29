package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude/seat"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestClaudeTeamSeatFable52Routing(t *testing.T) {
	const model = "claude-fable-5-2"
	for _, mode := range []string{"pool", "unscoped"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			t.Cleanup(m.StopAutoRefresh)
			e := new(teamSeatTestExecutor)
			m.RegisterExecutor(e)
			cfg := poolTestConfig()
			cfg.AccountPools.Enabled = mode == "pool"
			m.SetConfig(cfg)
			m.SetRetryConfig(0, 0, 1)
			ctx := context.Background()
			if mode == "pool" {
				ctx = poolTestContext("basic")
			}
			m.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{"claude": {{Name: model, Alias: "fable5-2"}}})
			reg := registry.GetGlobalRegistry()
			register := func(id, pool, tier, priority string) {
				t.Helper()
				a := &Auth{
					ID: id, Provider: "claude", PoolID: pool, Status: StatusActive,
					Metadata:   map[string]any{"pool_id": pool, "plan_type": "team", "account_uuid": id, "organization_uuid": "org", seat.MetadataKey: tier},
					Attributes: map[string]string{"priority": priority},
				}
				if _, err := m.Register(ctx, a); err != nil {
					t.Fatal(err)
				}
				reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}, {ID: "fable5-2"}, {ID: testSonnet}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				m.ReconcileRegistryModelStates(ctx, id)
			}
			const high = "team52-premium"
			const standard = "team52-standard"
			register(high, "basic", "team_tier_1", "0")
			register(standard, "basic", "team_standard", "10")
			register("team52-unknown", "basic", "future_premium", "5")
			if mode == "pool" {
				register("team52-foreign", "premium", "team_tier_1", "20")
			}
			for _, name := range []string{model, "fable5-2(high)"} {
				for _, kind := range []string{"execute", "stream", "count"} {
					if err := callFableTestModel(ctx, m, kind, name, executor.Options{}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !slices.Equal(e.calls, []string{high, high, high, high, high, high}) {
				t.Fatalf("Fable dispatches = %v", e.calls)
			}
			if err := callFableTestModel(ctx, m, "execute", testSonnet, executor.Options{}); err != nil || e.calls[len(e.calls)-1] != standard {
				t.Fatalf("Sonnet dispatches=%v err=%v", e.calls, err)
			}
			current, _ := m.GetByID(high)
			delete(current.Metadata, seat.MetadataKey)
			if _, err := m.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"execute", "stream", "count"} {
				err := callFableTestModel(ctx, m, kind, "fable5-2(high)", executor.Options{})
				ae, ok := errors.AsType[*Error](err)
				if !ok || ae.Code != ErrorCodePoolModelNotSupported || ae.StatusCode() != http.StatusServiceUnavailable {
					t.Fatalf("%s: %v", kind, err)
				}
			}
			if len(e.calls) != 7 || !reg.IsModelSuspendedForClient(high, "fable5-2") {
				t.Fatalf("ineligible account dispatched or alias still available: %v", e.calls)
			}
			e.refreshedTier = "team_labs_premium"
			if _, err := m.ForceRefreshAuth(ctx, high); err != nil {
				t.Fatal(err)
			}
			if reg.IsModelSuspendedForClient(high, "fable5-2") {
				t.Fatal("refresh did not restore the registered alias")
			}
			if err := callFableTestModel(ctx, m, "execute", model, executor.Options{}); err != nil || e.calls[len(e.calls)-1] != high {
				t.Fatalf("upgrade did not restore routing: %v, %v", e.calls, err)
			}
		})
	}
}

func TestClaudeSeatIdentityMerges(t *testing.T) {
	a := &Auth{Provider: "claude", Metadata: map[string]any{"account_uuid": "a", "organization_uuid": "x", "plan_type": "team", seat.MetadataKey: "team_tier_1", seat.FableOverride: true, "note": "keep"}}
	for _, org := range []string{"x", "y", ""} {
		newLogin := &Auth{Provider: "claude", Metadata: map[string]any{"account_uuid": "a", "organization_uuid": org, "plan_type": "team"}}
		MergeExistingAuthMetadata(newLogin, a.Metadata)
		if _, ok := newLogin.Metadata[seat.MetadataKey]; ok {
			t.Fatal("old seat resurrected")
		}
		if _, ok := newLogin.Metadata[seat.FableOverride]; ok != (org == "x") || newLogin.Metadata["note"] != "keep" {
			t.Fatalf("wrong metadata after relogin: %v", newLogin.Metadata)
		}
	}
	newOrg := a.Clone()
	newOrg.Metadata["organization_uuid"] = "y"
	newOrg.Metadata[seat.MetadataKey] = "team_standard"
	delete(newOrg.Metadata, seat.FableOverride)
	stale := a.Clone()
	stale.Metadata[seat.MetadataKey] = "team_labs_premium"
	for _, merge := range []func(*Auth, *Auth, *Auth) *Auth{MergeRefreshedAuth, MergePreparedAuth} {
		if got := merge(a, newOrg, stale); got.ClaudeTeamSeat() != seat.Standard || got.Metadata["organization_uuid"] != "y" {
			t.Fatal("stale identity won the merge")
		}
		downgraded := a.Clone()
		delete(downgraded.Metadata, seat.MetadataKey)
		if got := merge(a, downgraded, stale); got.ClaudeTeamSeat() != seat.Unknown {
			t.Fatal("stale observation restored a concurrently revoked seat")
		}
		current := a.Clone()
		current.Metadata[seat.FableOverride] = false
		if got := merge(a, current, stale); claudeFableAllowed(got) || got.Metadata[seat.FableOverride] != false {
			t.Fatal("concurrent opt-out lost")
		}
		if got := merge(a, current, newOrg); got.Metadata[seat.FableOverride] != nil || got.ClaudeTeamSeat() != seat.Standard {
			t.Fatal("override crossed an identity change")
		}
	}
}

type teamSeatTestExecutor struct {
	fableRecordingExecutor
	upstreamStatus int
	refreshedTier  string
}

func (e *teamSeatTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	a.Metadata["access_token"] = "rotated-fixture"
	a.Metadata[seat.MetadataKey] = e.refreshedTier
	return a, nil
}

func (e *teamSeatTestExecutor) Execute(ctx context.Context, a *Auth, r executor.Request, opts executor.Options) (executor.Response, error) {
	resp, err := e.fableRecordingExecutor.Execute(ctx, a, r, opts)
	if e.upstreamStatus != 0 {
		return executor.Response{}, &Error{HTTPStatus: e.upstreamStatus, Code: "upstream_error", Message: "upstream fixture"}
	}
	return resp, err
}

func TestClaudeTeamSeatUpstreamErrors(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			t.Cleanup(m.StopAutoRefresh)
			e := &teamSeatTestExecutor{upstreamStatus: status}
			m.RegisterExecutor(e)
			m.SetConfig(poolTestConfig())
			m.SetRetryConfig(0, 0, 1)
			ctx := poolTestContext("basic")
			a := &Auth{ID: "upstream-seat", Provider: "claude", PoolID: "basic", Status: StatusActive,
				Metadata: map[string]any{"pool_id": "basic", "plan_type": "team", "account_uuid": "account", "organization_uuid": "org", seat.MetadataKey: "team_tier_1"}}
			if _, err := m.Register(ctx, a); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: testFable}})
			t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			err := callFableTestModel(ctx, m, "execute", testFable, executor.Options{})
			if statusCodeFromError(err) != status || !slices.Equal(e.calls, []string{a.ID}) {
				t.Fatalf("calls=%v, err=%v", e.calls, err)
			}
		})
	}
}
