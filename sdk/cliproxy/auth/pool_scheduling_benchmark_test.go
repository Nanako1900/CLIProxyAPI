package auth

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// BenchmarkPoolScheduling measures selection plus final admission without an
// upstream. Registry and credentials are populated outside the timed region.
func BenchmarkPoolScheduling(b *testing.B) {
	for _, size := range []struct{ accounts, pools int }{{100, 1}, {1000, 10}, {10000, 100}, {10000, 1}} {
		b.Run(fmt.Sprintf("accounts=%d/pools=%d", size.accounts, size.pools), func(b *testing.B) {
			for _, mode := range []string{"legacy", "scheduled", "shadow"} {
				b.Run(mode, func(b *testing.B) {
					m := NewManager(nil, &RoundRobinSelector{}, nil)
					defer m.StopAutoRefresh()
					cfg := poolTestConfig()
					cfg.AccountPools.Pools = nil
					enabled := true
					for i := 0; i < size.pools; i++ {
						cfg.AccountPools.Pools = append(cfg.AccountPools.Pools, config.AccountPool{ID: fmt.Sprintf("bench-%d", i), Name: "Benchmark", Enabled: &enabled})
					}
					e := &poolTestExecutor{}
					m.RegisterExecutor(e)
					reg := registry.GetGlobalRegistry()
					for i := 0; i < size.accounts; i++ {
						id := fmt.Sprintf("bench-account-%d", i)
						poolID := fmt.Sprintf("bench-%d", i%size.pools)
						m.auths[id] = &Auth{ID: id, Provider: e.Identifier(), PoolID: poolID, Status: StatusActive, RegistrationEpoch: 1, Metadata: map[string]any{"pool_id": poolID}}
						reg.RegisterClient(id, e.Identifier(), []*registry.ModelInfo{{ID: "pool-test-model", Object: "model"}})
					}
					defer func() {
						for i := 0; i < size.accounts; i++ {
							reg.UnregisterClient(fmt.Sprintf("bench-account-%d", i))
						}
					}()
					m.SetConfig(cfg)
					if mode != "legacy" {
						for i := range cfg.AccountPools.Pools {
							p := &cfg.AccountPools.Pools[i]
							policy := m.LegacyPoolPolicy(p.ID)
							policy.Affinity.Enabled = false
							p.Scheduling = &config.PoolScheduling{SchemaVersion: 1, InstanceID: "instance-" + p.ID, Revision: 1, PolicyRevision: 1, ActivePolicy: policy, Experiment: config.PoolExperiment{Mode: "off"}}
							if mode == "shadow" {
								candidate := policy.Clone()
								candidate.Selection.Algorithm = "weighted-round-robin"
								p.Scheduling.Experiment = config.PoolExperiment{ID: "bench-trial", Mode: "shadow", BaselineRevision: 1, CandidatePolicy: &candidate}
							}
						}
						m.SetConfig(cfg)
					}
					latencies := make([]int64, 0, b.N)
					b.ReportAllocs()
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						start := time.Now()
						ctx := poolTestContext(fmt.Sprintf("bench-%d", n%size.pools))
						opts := executor.Options{Metadata: map[string]any{}}
						ctx = m.beginPoolRequest(ctx, "pool-test-model", opts)
						a, _, _, err := m.pickNextMixed(ctx, []string{e.Identifier()}, "pool-test-model", opts, nil)
						if err != nil {
							b.Fatal(err)
						}
						release, err := m.admitPool(ctx, a, "pool-test-model")
						if err != nil {
							b.Fatal(err)
						}
						release()
						latencies = append(latencies, time.Since(start).Nanoseconds())
					}
					b.StopTimer()
					sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
					if len(latencies) > 0 {
						b.ReportMetric(float64(latencies[(len(latencies)-1)*99/100]), "p99-ns")
					}
				})
			}
		})
	}
}
