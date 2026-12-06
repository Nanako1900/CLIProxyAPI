package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

type fakeRPMClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []func()
}

func newFakeRPMClock(start time.Time) *fakeRPMClock {
	return &fakeRPMClock{now: start}
}

func (c *fakeRPMClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeRPMClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	callbacks := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, fn := range callbacks {
		fn()
	}
}

func (c *fakeRPMClock) AfterFunc(_ time.Duration, fn func()) *time.Timer {
	c.mu.Lock()
	c.pending = append(c.pending, fn)
	c.mu.Unlock()
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

func configurePoolRPM(m *Manager, cfg *config.Config, poolIndex int, rl config.PoolRateLimitPolicy, mutate func(*config.PoolPolicy)) {
	p := cfg.AccountPools.Pools[poolIndex].Scheduling
	p.ActivePolicy.RulePreset = ""
	if rl.PerAccountRPM > 0 {
		p.ActivePolicy.RulePreset = config.PoolRulePresetGPTRPMGuard
	}
	p.ActivePolicy.RateLimit = rl
	if mutate != nil {
		mutate(&p.ActivePolicy)
	}
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)
}

func TestPoolRPMSlidingWindowAndSpillover(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 2, MaxQueued: 0, MaxWait: "0s"}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "fill-first"
		p.Retry.ExtraRounds = 5
	})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 10, 0, 55, 0, time.UTC))
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	// Fill-first sends first 2 to pool-a1, then spills next 2 to pool-a2.
	var picks []string
	for i := 0; i < 4; i++ {
		pick, err := scheduledCall(m, e, "basic", executor.Options{})
		if err != nil {
			t.Fatalf("call %d failed: %v", i+1, err)
		}
		picks = append(picks, pick)
	}
	if picks[0] != "pool-a1" || picks[1] != "pool-a1" || picks[2] != "pool-a2" || picks[3] != "pool-a2" {
		t.Fatalf("expected fill-first spillover [a1 a1 a2 a2], got %v", picks)
	}

	// Advancing only 5s crosses the minute boundary (10:01:00) but must NOT reset the 60s sliding window.
	clock.Advance(5 * time.Second)
	_, err := scheduledCall(m, e, "basic", executor.Options{})
	if err == nil {
		t.Fatal("expected 5th call to be rejected across minute boundary within 60s window")
	}
	var rpmErr *poolRPMError
	if !errors.As(err, &rpmErr) || rpmErr.Code() != ErrorCodePoolRPMQueueFull || rpmErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("unexpected error: %v", err)
	}
	if retryAfter := SafeResponseHeaders(err).Get("Retry-After"); retryAfter != "55" {
		t.Fatalf("expected Retry-After=55, got %q", retryAfter)
	}
	if ojson.Get(err.Error(), "error.code").String() != ErrorCodePoolRPMQueueFull {
		t.Fatalf("unexpected JSON error payload: %s", err.Error())
	}
	// Extra retry rounds must not amplify upstream calls or cool down credentials.
	if len(e.calls) != 4 {
		t.Fatalf("expected 4 upstream calls, got %d", len(e.calls))
	}
	for _, id := range []string{"pool-a1", "pool-a2"} {
		a, _ := m.GetByID(id)
		if a.Unavailable || a.Quota.Exceeded {
			t.Fatalf("credential %s was unexpectedly cooled down", id)
		}
	}

	// Premium pool remains completely unaffected by basic pool RPM exhaustion.
	if pick, errOther := scheduledCall(m, e, "premium", executor.Options{}); errOther != nil || pick != "pool-b1" {
		t.Fatalf("premium pool affected: %q %v", pick, errOther)
	}

	// Advancing another 55s (total 60s since initial calls) frees the sliding window.
	clock.Advance(55 * time.Second)
	pick, err := scheduledCall(m, e, "basic", executor.Options{})
	if err != nil || pick != "pool-a1" {
		t.Fatalf("expected recovery after 60s sliding window, got %q %v", pick, err)
	}
}

func TestPoolRPMFastFailWhenPredictedWaitExceedsMaxWait(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	a1, _ := m.GetByID("pool-a1")
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 2, MaxQueued: 10, MaxWait: "15s"}, func(p *config.PoolPolicy) {
		p.Tiers = []config.PoolTier{{ID: "only-a1", Priority: 10, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a1), Weight: 1}}}}
	})
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	clock := newFakeRPMClock(base)
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	// Fill slot 1 at t=0s (frees at t=60s) and slot 2 at t=20s (frees at t=80s).
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(20 * time.Second)
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil {
		t.Fatal(err)
	}

	// At t=50s: slot 1 frees in 10s (<= 15s max-wait), slot 2 frees in 30s (> 15s max-wait).
	clock.Advance(30 * time.Second)

	// Waiter 1 should enter the queue (predicted wait = 10s <= 15s).
	enqueued := make(chan struct{}, 1)
	r.rpm.onEnqueue = func() {
		select {
		case enqueued <- struct{}{}:
		default:
		}
	}
	waiter1Done := make(chan error, 1)
	go func() {
		_, err := scheduledCall(m, e, "basic", executor.Options{})
		waiter1Done <- err
	}()
	<-enqueued

	// Waiter 2 sees queue position 1 -> predicted wait is 30s (> 15s max-wait) -> fast-fail immediately!
	_, errFastFail := scheduledCall(m, e, "basic", executor.Options{})
	var rpmErr *poolRPMError
	if !errors.As(errFastFail, &rpmErr) || rpmErr.Code() != ErrorCodePoolRPMWaitTimeout || rpmErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("expected immediate pool_rpm_wait_timeout, got %v", errFastFail)
	}
	if retryAfter := SafeResponseHeaders(errFastFail).Get("Retry-After"); retryAfter != "30" {
		t.Fatalf("expected Retry-After=30, got %q", retryAfter)
	}

	// Advancing clock by 10s to t=60s fires the wake timer and unblocks waiter 1 cleanly.
	clock.Advance(10 * time.Second)
	if err := <-waiter1Done; err != nil {
		t.Fatalf("waiter 1 should have succeeded after slot expiry: %v", err)
	}

	view, ok := m.PoolSchedulingView("basic")
	if !ok {
		t.Fatal("missing pool view")
	}
	if view.Metrics.RPMRejected != 1 || view.Metrics.RPMQueued != 0 {
		t.Fatalf("unexpected rpm metrics: %+v", view.Metrics)
	}
}

func TestPoolRPMSessionAffinitySpillsOverToIdleAccount(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 4, MaxWait: "10s"}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "fill-first"
		p.Affinity = config.PoolAffinityPolicy{Enabled: true, TTL: "1h", Subagents: true, RebindOn: "quota"}
	})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC))
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"gpt-sticky-session"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil || first != "pool-a1" {
		t.Fatalf("first=%q err=%v", first, err)
	}

	// Bound account pool-a1 is at 1/1 RPM, so the next turn spills over to pool-a2 without blocking.
	second, err := scheduledCall(m, e, "basic", opts)
	if err != nil || second != "pool-a2" {
		t.Fatalf("expected spillover to pool-a2, got %q err=%v", second, err)
	}

	// Under rebind-on: quota, once pool-a1's 60s window expires, the original binding returns to pool-a1.
	clock.Advance(61 * time.Second)
	third, err := scheduledCall(m, e, "basic", opts)
	if err != nil || third != "pool-a1" {
		t.Fatalf("expected binding preserved on pool-a1, got %q err=%v", third, err)
	}
}

func TestPoolRPMTierSpilloverAndExplainView(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	a1, _ := m.GetByID("pool-a1")
	a2, _ := m.GetByID("pool-a2")
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 0, MaxWait: "0s"}, func(p *config.PoolPolicy) {
		p.Tiers = []config.PoolTier{
			{ID: "tier-1", Priority: 100, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a1), Weight: 1}}},
			{ID: "tier-2", Priority: 10, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a2), Weight: 1}}},
		}
	})
	// 1st request takes Tier 1 (pool-a1).
	pick1, err := scheduledCall(m, e, "basic", executor.Options{})
	if err != nil || pick1 != "pool-a1" {
		t.Fatalf("pick1=%q %v", pick1, err)
	}

	// Explain now shows pool-a1 rpm_limited and would select pool-a2.
	preview, err := m.ExplainPool("basic", "pool-test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if preview.WouldSelect != PoolCredentialRef(a2) {
		t.Fatalf("expected explain to select a2, got %+v", preview)
	}
	foundLimited := false
	for _, c := range preview.Candidates {
		if c.Ref == PoolCredentialRef(a1) && c.Reason == "rpm_limited" {
			foundLimited = true
		}
	}
	if !foundLimited {
		t.Fatalf("expected a1 marked rpm_limited in explain: %+v", preview.Candidates)
	}

	// 2nd request spills to Tier 2 (pool-a2).
	pick2, err := scheduledCall(m, e, "basic", executor.Options{})
	if err != nil || pick2 != "pool-a2" {
		t.Fatalf("pick2=%q %v", pick2, err)
	}

	// Now Explain reports pool-wide rpm_limited.
	allLimited, err := m.ExplainPool("basic", "pool-test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if allLimited.Reason != "rpm_limited" || allLimited.WouldSelect != "" {
		t.Fatalf("expected explain reason rpm_limited, got %+v", allLimited)
	}

	view, ok := m.PoolSchedulingView("basic")
	if !ok {
		t.Fatal("missing pool view")
	}
	for _, member := range view.Members {
		if member.RPMLimit != 1 || member.RPMUsed != 1 {
			t.Fatalf("expected member RPM 1/1, got %+v", member)
		}
	}
}

func TestPoolRPMPreUpstreamAbortRefundsSlotAndWakesWaiter(t *testing.T) {
	limiter := newPoolRPMLimiter(config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 2, MaxWait: "15s"})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	limiter.nowFunc = clock.Now
	limiter.afterFunc = clock.AfterFunc

	res, ok := limiter.tryReserve("acc-1", clock.Now())
	if !ok || res == nil {
		t.Fatal("initial reservation failed")
	}
	// Advance 50s so predicted wait is 10s <= 15s.
	clock.Advance(50 * time.Second)
	enqueued := make(chan struct{}, 1)
	limiter.onEnqueue = func() {
		select {
		case enqueued <- struct{}{}:
		default:
		}
	}
	waiterCh := make(chan string, 1)
	go func() {
		id, r2, err := limiter.wait(context.Background(), []string{"acc-1"}, clock.Now().Add(15*time.Second))
		if err != nil {
			waiterCh <- "err:" + err.Error()
			return
		}
		r2.commit()
		waiterCh <- id
	}()
	<-enqueued
	// Refunding the uncommitted reservation wakes the queued waiter immediately!
	res.refund()
	if got := <-waiterCh; got != "acc-1" {
		t.Fatalf("expected refunded slot to grant acc-1 immediately, got %q", got)
	}
	if used := limiter.usedForAuth("acc-1", clock.Now()); used != 1 {
		t.Fatalf("expected 1 committed slot after refund+grant, got %d", used)
	}
}

func TestPoolRPMMidQueueTimeoutAndClose(t *testing.T) {
	limiter := newPoolRPMLimiter(config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 2, MaxWait: "15s"})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC))
	limiter.nowFunc = clock.Now
	limiter.afterFunc = clock.AfterFunc

	timeoutCh := make(chan time.Time, 1)
	limiter.timerFunc = func(time.Duration) (<-chan time.Time, func()) {
		return timeoutCh, func() {}
	}
	enqueued := make(chan struct{}, 2)
	limiter.onEnqueue = func() {
		enqueued <- struct{}{}
	}

	res, ok := limiter.tryReserve("acc-1", clock.Now())
	if !ok {
		t.Fatal("initial reserve failed")
	}
	res.commit()
	clock.Advance(50 * time.Second) // predicted wait = 10s <= 15s

	errCh := make(chan error, 1)
	go func() {
		_, _, err := limiter.wait(context.Background(), []string{"acc-1"}, clock.Now().Add(15*time.Second))
		errCh <- err
	}()
	<-enqueued
	// Trigger mid-queue deadline timeout deterministically.
	timeoutCh <- clock.Now().Add(15 * time.Second)
	err := <-errCh
	var rpmErr *poolRPMError
	if !errors.As(err, &rpmErr) || rpmErr.Code() != ErrorCodePoolRPMWaitTimeout || rpmErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("expected mid-queue pool_rpm_wait_timeout, got %v", err)
	}
	if queued, _, _ := limiter.snapshot(clock.Now()); queued != 0 {
		t.Fatalf("expected empty queue after timeout, got %d", queued)
	}

	// Enqueue another waiter and verify limiter.close() fails it with pool_disabled (503).
	limiter.timerFunc = func(time.Duration) (<-chan time.Time, func()) {
		return make(chan time.Time), func() {}
	}
	errCloseCh := make(chan error, 1)
	go func() {
		_, _, err := limiter.wait(context.Background(), []string{"acc-1"}, clock.Now().Add(15*time.Second))
		errCloseCh <- err
	}()
	<-enqueued
	limiter.close()
	errClose := <-errCloseCh
	var pErr *poolError
	if !errors.As(errClose, &pErr) || pErr.code != "pool_disabled" || pErr.status != http.StatusServiceUnavailable {
		t.Fatalf("expected pool_disabled on close, got %v", errClose)
	}
}

func TestPoolRPMShadowDoesNotConsumeSlotsAndReloadPreservesWindow(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 2, MaxQueued: 0, MaxWait: "0s"}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "round-robin"
	})
	p := cfg.AccountPools.Pools[0].Scheduling
	candidate := p.ActivePolicy.Clone()
	candidate.Selection.Algorithm = "fill-first"
	p.Revision++
	p.Experiment = config.PoolExperiment{ID: "rpm-shadow", Mode: "shadow", BaselineRevision: p.PolicyRevision, CandidatePolicy: &candidate}
	m.SetConfig(cfg)

	for i := 0; i < 4; i++ {
		if _, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil {
			t.Fatalf("call %d failed (shadow may have consumed RPM slots): %v", i+1, err)
		}
	}
	// Reload policy on the same InstanceID: existing RPM window must be preserved (5th call still rejected).
	p.Revision++
	p.PolicyRevision++
	p.Experiment = config.PoolExperiment{Mode: "off"}
	m.SetConfig(cfg)

	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err == nil || !strings.Contains(err.Error(), ErrorCodePoolRPMQueueFull) {
		t.Fatalf("expected preserved RPM window after reload, got %v", err)
	}

	// Raising per-account-rpm on live reload immediately opens capacity.
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 3, MaxQueued: 0, MaxWait: "0s"}, nil)
	if _, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil {
		t.Fatalf("expected capacity after raising per-account-rpm: %v", err)
	}
}

func TestPoolRPMConcurrentBurstStrictlyRespectsPerAccountCap(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 4, MaxQueued: 0, MaxWait: "0s"}, nil)

	const total = 30
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		counts   = map[string]int{}
		rejected atomic.Int32
	)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pick, err := scheduledCall(m, e, "basic", executor.Options{})
			if err != nil {
				var rpmErr *poolRPMError
				if !errors.As(err, &rpmErr) || rpmErr.StatusCode() != http.StatusTooManyRequests {
					t.Errorf("unexpected error under concurrent burst: %v", err)
				}
				rejected.Add(1)
				return
			}
			mu.Lock()
			counts[pick]++
			mu.Unlock()
		}()
	}
	wg.Wait()

	if counts["pool-a1"] != 4 || counts["pool-a2"] != 4 {
		t.Fatalf("per-account RPM cap violated: %+v", counts)
	}
	if rejected.Load() != total-8 {
		t.Fatalf("expected %d rejected, got %d", total-8, rejected.Load())
	}
}

type localPreflightRejectError struct{}

func (localPreflightRejectError) Error() string {
	return "messages.1.content.0: Invalid `signature` in `thinking` block"
}
func (localPreflightRejectError) StatusCode() int       { return http.StatusBadRequest }
func (localPreflightRejectError) IsRequestScoped() bool { return true }
func (localPreflightRejectError) IsRequestStop() bool   { return true }

type poolRPMPreflightTestExecutor struct {
	mu               sync.Mutex
	mode             string // "local_reject", "upstream_reject", "ok"
	upstreamAttempts int
}

func (*poolRPMPreflightTestExecutor) Identifier() string { return "pool-test" }
func (e *poolRPMPreflightTestExecutor) Execute(ctx context.Context, a *Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	e.mu.Lock()
	mode := e.mode
	e.mu.Unlock()
	switch mode {
	case "local_reject":
		// Mimics ClaudePreflightError: returns request-scoped 400 before MarkUpstreamAttempt.
		return executor.Response{}, localPreflightRejectError{}
	case "upstream_reject":
		executor.MarkUpstreamAttempt(ctx)
		e.mu.Lock()
		e.upstreamAttempts++
		e.mu.Unlock()
		return executor.Response{}, localPreflightRejectError{}
	default:
		executor.MarkUpstreamAttempt(ctx)
		e.mu.Lock()
		e.upstreamAttempts++
		e.mu.Unlock()
		return executor.Response{Payload: []byte(a.ID)}, nil
	}
}
func (e *poolRPMPreflightTestExecutor) CountTokens(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (executor.Response, error) {
	return e.Execute(ctx, a, r, o)
}
func (e *poolRPMPreflightTestExecutor) ExecuteStream(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (*executor.StreamResult, error) {
	if _, err := e.Execute(ctx, a, r, o); err != nil {
		return nil, err
	}
	ch := make(chan executor.StreamChunk, 1)
	ch <- executor.StreamChunk{Payload: []byte(a.ID)}
	close(ch)
	return &executor.StreamResult{Chunks: ch}, nil
}
func (*poolRPMPreflightTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	return a, nil
}
func (*poolRPMPreflightTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected direct execution")
}

func TestPoolRPMRefundsOnLocalPreUpstreamRequestScopedRejection(t *testing.T) {
	m, _, cfg := scheduledTestManager(t)
	a1, _ := m.GetByID("pool-a1")
	preflightExec := &poolRPMPreflightTestExecutor{mode: "local_reject"}
	m.RegisterExecutor(preflightExec)

	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 0, MaxWait: "0s"}, func(p *config.PoolPolicy) {
		p.Tiers = []config.PoolTier{{ID: "only-a1", Priority: 10, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a1), Weight: 1}}}}
	})

	// Repeated local preflight 400 rejections across execute, stream, and count paths
	// must NOT consume the account's 1 RPM slot or pollute pool upstream failure stats.
	for i := 0; i < 3; i++ {
		if _, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); !errors.As(err, new(localPreflightRejectError)) {
			t.Fatalf("execute local reject %d got err = %v", i, err)
		}
		if _, err := m.ExecuteStream(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); !errors.As(err, new(localPreflightRejectError)) {
			t.Fatalf("stream local reject %d got err = %v", i, err)
		}
		if _, err := m.ExecuteCount(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); !errors.As(err, new(localPreflightRejectError)) {
			t.Fatalf("count local reject %d got err = %v", i, err)
		}
	}

	viewBefore, ok := m.PoolSchedulingView("basic")
	if !ok {
		t.Fatal("missing pool scheduling view")
	}
	if viewBefore.Metrics.Failures != 0 || viewBefore.Metrics.RPMRejected != 0 {
		t.Fatalf("local preflight rejections polluted pool metrics: %+v", viewBefore.Metrics)
	}

	// Next valid request must still immediately get the unconsumed 1/1 RPM slot.
	preflightExec.mode = "ok"
	resp, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{})
	if err != nil || string(resp.Payload) != "pool-a1" {
		t.Fatalf("valid call after refunded local rejections failed: payload=%q err=%v", string(resp.Payload), err)
	}

	// Now the 1/1 RPM slot IS consumed by the real upstream call, so another call hits 429.
	if _, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); err == nil || !strings.Contains(err.Error(), ErrorCodePoolRPMQueueFull) {
		t.Fatalf("expected pool_rpm_queue_full after real upstream call, got %v", err)
	}

	// Confirm that an error AFTER MarkUpstreamAttempt DOES commit the RPM slot.
	clock := newFakeRPMClock(time.Now().Add(2 * time.Minute))
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	preflightExec.mode = "upstream_reject"
	if _, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); !errors.As(err, new(localPreflightRejectError)) {
		t.Fatalf("expected upstream_reject error, got %v", err)
	}
	preflightExec.mode = "ok"
	if _, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{}); err == nil || !strings.Contains(err.Error(), ErrorCodePoolRPMQueueFull) {
		t.Fatalf("upstream-attempted error should have committed RPM slot, got %v", err)
	}
}

func TestPoolObservedRPMWithoutCapAndDecisionTrace(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	a1, _ := m.GetByID("pool-a1")
	a2, _ := m.GetByID("pool-a2")
	p := cfg.AccountPools.Pools[0].Scheduling
	p.ActivePolicy.Selection.Algorithm = "round-robin"
	p.ActivePolicy.Affinity = config.PoolAffinityPolicy{Enabled: true, TTL: "1h", Subagents: true, RebindOn: "quota"}
	p.ActivePolicy.RateLimit = config.PoolRateLimitPolicy{}
	p.ActivePolicy.Tiers = []config.PoolTier{
		{
			ID:       "primary",
			Priority: 100,
			Members: []config.PoolTierMember{
				{CredentialRef: PoolCredentialRef(a1), Weight: 1},
				{CredentialRef: PoolCredentialRef(a2), Weight: 1},
			},
		},
	}
	p.Revision++
	p.PolicyRevision++
	m.SetConfig(cfg)

	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"trace-session"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil || first != "pool-a1" {
		t.Fatalf("first=%q err=%v", first, err)
	}
	second, err := scheduledCall(m, e, "basic", opts)
	if err != nil || second != "pool-a1" {
		t.Fatalf("second=%q err=%v", second, err)
	}

	view, ok := m.PoolSchedulingView("basic")
	if !ok {
		t.Fatal("missing view")
	}
	if view.Metrics.RPMUsedTotal != 2 || view.Metrics.RPMCapacityTotal != 0 {
		t.Fatalf("expected observed RPMUsedTotal=2 without cap, got %+v", view.Metrics)
	}
	memberRPM := map[string]int{}
	for _, member := range view.Members {
		memberRPM[member.ID] = member.RPMUsed
		if member.RPMLimit != 0 {
			t.Fatalf("expected RPMLimit=0, got %+v", member)
		}
	}
	if memberRPM["pool-a1"] != 2 || memberRPM["pool-a2"] != 0 {
		t.Fatalf("unexpected uncapped member RPM: %+v", memberRPM)
	}
	metricsSnap := m.AccountRuntimeMetricsSnapshot()
	if metricsSnap["pool-a1"].RPMUsed != 2 {
		t.Fatalf("expected AccountRuntimeMetricsSnapshot RPMUsed=2, got %+v", metricsSnap["pool-a1"])
	}
	if len(view.Recent) < 2 {
		t.Fatalf("expected 2 recent decisions, got %d", len(view.Recent))
	}
	d1, d2 := view.Recent[0].Detail, view.Recent[1].Detail
	if d1 == nil || d1.SelectionMode != "policy_algorithm" || d1.TierID != "primary" || d1.EligibleInTier != 2 {
		t.Fatalf("unexpected first decision detail: %+v", d1)
	}
	if d2 == nil || d2.SelectionMode != "affinity_hit" || d2.Affinity != "hit" || d2.BoundRef != PoolCredentialRef(a1) {
		t.Fatalf("unexpected second decision detail: %+v", d2)
	}
	if len(d2.Candidates) != 2 || d2.Candidates[0].Status != "selected" || d2.Candidates[1].Status != "runner_up" {
		t.Fatalf("unexpected candidates in decision detail: %+v", d2.Candidates)
	}

	// Enable 1 RPM cap and verify spillover trace records bound_ref + rpm_limited candidate + explain metadata.
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{PerAccountRPM: 1, MaxQueued: 0, MaxWait: "0s"}, func(pol *config.PoolPolicy) {
		pol.Selection.Algorithm = "round-robin"
		pol.Affinity = config.PoolAffinityPolicy{Enabled: true, TTL: "1h", Subagents: true, RebindOn: "quota"}
	})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC))
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	if _, err := scheduledCall(m, e, "basic", opts); err != nil {
		t.Fatal(err)
	}
	spilloverPick, err := scheduledCall(m, e, "basic", opts)
	if err != nil || spilloverPick != "pool-a2" {
		t.Fatalf("expected spillover to pool-a2, got %q err=%v", spilloverPick, err)
	}
	viewCapped, _ := m.PoolSchedulingView("basic")
	last := viewCapped.Recent[len(viewCapped.Recent)-1]
	if last.Detail == nil || last.Detail.SelectionMode != "affinity_spillover" || last.Detail.BoundRef != PoolCredentialRef(a1) || last.Detail.ExcludedSummary["rpm_limited"] != 1 {
		t.Fatalf("expected affinity_spillover detail, got %+v", last.Detail)
	}
	if viewCapped.Metrics.RPMCapacityTotal != 2 || viewCapped.Metrics.RPMUsedTotal != 2 {
		t.Fatalf("expected capped pool totals 2/2, got %+v", viewCapped.Metrics)
	}
	for _, member := range viewCapped.Members {
		if member.RPMUsed != 1 || member.RPMLimit != 1 || member.RPMResetSeconds <= 0 {
			t.Fatalf("expected saturated member with reset seconds, got %+v", member)
		}
	}
	explain, err := m.ExplainPool("basic", "pool-test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if explain.SelectionMode != "rejected" || explain.ExcludedSummary["rpm_limited"] != 2 {
		t.Fatalf("unexpected saturated explain: %+v", explain)
	}
}

func TestPoolRPMGCRABurstSmoothingAndPacingRecovery(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
		PerAccountRPM: 8,
		Burst:         2,
		MaxQueued:     4,
		MaxWait:       "15s",
	}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "fill-first"
	})
	base := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	clock := newFakeRPMClock(base)
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	// With 8 RPM (7.5s emission interval) and burst=2:
	// First 2 rapid calls hit pool-a1, then GCRA pacing spills calls 3-4 to pool-a2.
	var picks []string
	for i := 0; i < 4; i++ {
		pick, err := scheduledCall(m, e, "basic", executor.Options{})
		if err != nil {
			t.Fatalf("call %d failed: %v", i+1, err)
		}
		picks = append(picks, pick)
	}
	if picks[0] != "pool-a1" || picks[1] != "pool-a1" || picks[2] != "pool-a2" || picks[3] != "pool-a2" {
		t.Fatalf("expected GCRA burst spillover [a1 a1 a2 a2], got %v", picks)
	}

	// ExplainPool must mark both pacing-cooled accounts as rpm_limited even though 60s window is only 2/8.
	preview, err := m.ExplainPool("basic", "pool-test-model", nil)
	if err != nil {
		t.Fatalf("explain failed: %v", err)
	}
	if preview.Reason != "rpm_limited" || preview.WouldSelect != "" {
		t.Fatalf("expected pacing-cooled explain rpm_limited, got %+v", preview)
	}

	// 5th call queues with predicted pacing wait = 7.5s (<= 15s max-wait), NOT 60s.
	enqueued := make(chan struct{}, 1)
	r.rpm.onEnqueue = func() {
		select {
		case enqueued <- struct{}{}:
		default:
		}
	}
	waiterPick := make(chan string, 1)
	waiterErr := make(chan error, 1)
	go func() {
		pick, errCall := scheduledCall(m, e, "basic", executor.Options{})
		waiterPick <- pick
		waiterErr <- errCall
	}()
	<-enqueued

	// Advancing by 7.5s clears pacing on both accounts and unblocks waiter 5 cleanly.
	clock.Advance(7500 * time.Millisecond)
	if errCall := <-waiterErr; errCall != nil {
		t.Fatalf("5th call should recover after 7.5s pacing interval: %v", errCall)
	}
	if got := <-waiterPick; got != "pool-a1" && got != "pool-a2" {
		t.Fatalf("unexpected 5th pick: %q", got)
	}

	// Verify refund() restores GCRA pacing headroom immediately without drift.
	limiter := newPoolRPMLimiter(config.PoolRateLimitPolicy{PerAccountRPM: 8, Burst: 1, MaxQueued: 0, MaxWait: "0s"})
	res, ok := limiter.tryReserve("acc-1", base)
	if !ok || res == nil {
		t.Fatal("initial GCRA reserve failed")
	}
	if _, ok2 := limiter.tryReserve("acc-1", base); ok2 {
		t.Fatal("burst=1 should pace-limit immediate 2nd call")
	}
	res.refund()
	if _, ok3 := limiter.tryReserve("acc-1", base); !ok3 {
		t.Fatal("refund() should immediately clear GCRA pacing block")
	}
}

func TestPoolRPMLoadAwareSpreadingPrefersIdleAccount(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
		PerAccountRPM: 8,
		Burst:         0,
		MaxQueued:     0,
		MaxWait:       "0s",
	}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "round-robin"
		p.Affinity = config.PoolAffinityPolicy{Enabled: true, TTL: "1h", Subagents: true, RebindOn: "quota"}
	})
	clock := newFakeRPMClock(time.Date(2026, 12, 5, 14, 10, 0, 0, time.UTC))
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	// Sticky session puts 4 rapid requests onto its bound account (pool-a1).
	stickyOpts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"heavy-codex-session"}}}
	boundID, err := scheduledCall(m, e, "basic", stickyOpts)
	if err != nil {
		t.Fatalf("initial sticky call failed: %v", err)
	}
	for i := 0; i < 3; i++ {
		got, errSticky := scheduledCall(m, e, "basic", stickyOpts)
		if errSticky != nil || got != boundID {
			t.Fatalf("sticky turn %d expected %q, got %q (%v)", i+2, boundID, got, errSticky)
		}
	}
	otherID := "pool-a2"
	if boundID == "pool-a2" {
		otherID = "pool-a1"
	}

	// Next 4 unbound requests must all route to the idle account (0/8 -> 4/8) instead of blind RR.
	for i := 0; i < 4; i++ {
		got, errUnbound := scheduledCall(m, e, "basic", executor.Options{})
		if errUnbound != nil || got != otherID {
			t.Fatalf("unbound call %d expected idle account %q, got %q (%v)", i+1, otherID, got, errUnbound)
		}
	}

	// Bound sticky session still preserves prompt-cache affinity on its original account.
	gotSticky, err := scheduledCall(m, e, "basic", stickyOpts)
	if err != nil || gotSticky != boundID {
		t.Fatalf("sticky session should still stick to %q, got %q (%v)", boundID, gotSticky, err)
	}
}

func TestPoolRPMSoftAffinityWaitPreservesPromptCacheAndSpillsOnTimeout(t *testing.T) {
	m, e, cfg := scheduledTestManager(t)
	configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
		PerAccountRPM: 8,
		Burst:         1,
		MaxQueued:     4,
		MaxWait:       "15s",
		AffinityWait:  "3s",
	}, func(p *config.PoolPolicy) {
		p.Selection.Algorithm = "fill-first"
		p.Affinity = config.PoolAffinityPolicy{Enabled: true, TTL: "1h", Subagents: true, RebindOn: "quota"}
	})
	base := time.Date(2026, 12, 5, 14, 20, 0, 0, time.UTC)
	clock := newFakeRPMClock(base)
	r := m.runtimeForPool(poolTestContext("basic"))
	r.rpm.nowFunc = clock.Now
	r.rpm.afterFunc = clock.AfterFunc

	opts := executor.Options{Headers: http.Header{"X-Session-Id": []string{"codex-cache-session"}}}
	first, err := scheduledCall(m, e, "basic", opts)
	if err != nil || first != "pool-a1" {
		t.Fatalf("first=%q err=%v", first, err)
	}

	// Case A: pool-a1 pacing unlock is 7.5s away (> 3s affinity-wait) -> spill immediately to pool-a2 without blocking.
	clock.Advance(1 * time.Second) // 6.5s left on pool-a1
	second, err := scheduledCall(m, e, "basic", opts)
	if err != nil || second != "pool-a2" {
		t.Fatalf("case A expected immediate spillover to pool-a2, got %q (%v)", second, err)
	}

	// Case B: advance so pool-a1 unlocks in 2s (<= 3s affinity-wait) and pool-a2 is idle.
	// Wait briefly to keep prompt-cache affinity on pool-a1!
	clock.Advance(4500 * time.Millisecond) // t=5.5s: pool-a1 unlocks at t=7.5s (2s away); pool-a2 unlocks at t=8.5s
	// Make pool-a2 ready by resetting its pacing or advancing another account; use a fresh turn after pool-a2 clears:
	clock.Advance(55 * time.Second) // t=60.5s: both clear
	if _, err := scheduledCall(m, e, "basic", opts); err != nil {
		t.Fatalf("re-prime pool-a1 failed: %v", err)
	}
	clock.Advance(5500 * time.Millisecond) // pool-a1 unlocks in 2s (<= 3s), pool-a2 is immediately ready!

	enqueued := make(chan struct{}, 2)
	r.rpm.onEnqueue = func() {
		select {
		case enqueued <- struct{}{}:
		default:
		}
	}
	keptCh := make(chan string, 1)
	keptErr := make(chan error, 1)
	go func() {
		pick, errKeep := scheduledCall(m, e, "basic", opts)
		keptCh <- pick
		keptErr <- errKeep
	}()
	<-enqueued
	clock.Advance(2 * time.Second)
	if errKeep := <-keptErr; errKeep != nil {
		t.Fatalf("case B soft affinity wait failed: %v", errKeep)
	}
	if got := <-keptCh; got != "pool-a1" {
		t.Fatalf("case B expected preserved affinity on pool-a1, got %q", got)
	}

	// Case C: soft wait timer fires before pool-a1 frees -> must cleanly spill over to pool-a2 (NOT 429) and keep RPMRejected == 0.
	clock.Advance(5500 * time.Millisecond) // pool-a1 unlocks in 2s (<= 3s), pool-a2 is idle
	softTimeoutCh := make(chan time.Time, 1)
	r.rpm.timerFunc = func(time.Duration) (<-chan time.Time, func()) {
		return softTimeoutCh, func() {}
	}
	spillCh := make(chan string, 1)
	spillErr := make(chan error, 1)
	go func() {
		pick, errSpill := scheduledCall(m, e, "basic", opts)
		spillCh <- pick
		spillErr <- errSpill
	}()
	<-enqueued
	softTimeoutCh <- clock.Now().Add(3 * time.Second)
	if errSpill := <-spillErr; errSpill != nil {
		t.Fatalf("case C expected clean spillover after soft wait timeout, got %v", errSpill)
	}
	if got := <-spillCh; got != "pool-a2" {
		t.Fatalf("case C expected spillover to pool-a2, got %q", got)
	}
	view, _ := m.PoolSchedulingView("basic")
	if view.Metrics.RPMRejected != 0 {
		t.Fatalf("case C soft-affinity fallback should not count as RPMRejected, got %+v", view.Metrics)
	}
}

func TestPoolRPMPinnedWaitersDoNotFalseRejectSiblingRequests(t *testing.T) {
	limiter := newPoolRPMLimiter(config.PoolRateLimitPolicy{
		PerAccountRPM: 1,
		MaxQueued:     10,
		MaxWait:       "15s",
	})
	base := time.Date(2026, 12, 5, 14, 30, 0, 0, time.UTC)
	clock := newFakeRPMClock(base)
	limiter.nowFunc = clock.Now
	limiter.afterFunc = clock.AfterFunc

	// acc-1 filled at t=0 (unlocks at t=60s), acc-2 filled at t=3s (unlocks at t=63s).
	r1, ok := limiter.tryReserve("acc-1", clock.Now())
	if !ok {
		t.Fatal("reserve acc-1 failed")
	}
	r1.commit()
	clock.Advance(3 * time.Second)
	r2, ok := limiter.tryReserve("acc-2", clock.Now())
	if !ok {
		t.Fatal("reserve acc-2 failed")
	}
	r2.commit()

	// At t=55s: acc-1 unlocks in 5s, acc-2 unlocks in 8s.
	clock.Advance(52 * time.Second)
	enqueued := make(chan struct{}, 4)
	limiter.onEnqueue = func() {
		enqueued <- struct{}{}
	}

	// Enqueue 1 waiter strictly pinned to [acc-1] (takes acc-1's t=60s slot; next acc-1 slot is t=120s).
	ctxPinned := pool.WithScope(context.Background(), pool.Scope{ID: "basic", Principal: "pinned"})
	pinnedDone := make(chan string, 1)
	go func() {
		id, res, err := limiter.waitWithOptions(ctxPinned, []string{"acc-1"}, clock.Now().Add(15*time.Second), poolRPMWaitOptions{strictPinned: true})
		if err != nil {
			pinnedDone <- "err:" + err.Error()
			return
		}
		res.commit()
		pinnedDone <- id
	}()
	<-enqueued

	// A 2nd waiter pinned strictly to [acc-1] sees predicted wait 65s > 15s and fast-fails.
	if _, _, err := limiter.waitWithOptions(ctxPinned, []string{"acc-1"}, clock.Now().Add(15*time.Second), poolRPMWaitOptions{strictPinned: true}); err == nil {
		t.Fatal("expected 2nd pinned waiter on acc-1 to fast-fail")
	}

	// Incoming unpinned request eligible for [acc-1, acc-2] must NOT be falsely rejected:
	// per-account simulation sees acc-2 unlocks in 8s (<= 15s).
	ctxSibling := pool.WithScope(context.Background(), pool.Scope{ID: "basic", Principal: "sibling"})
	siblingDone := make(chan string, 1)
	go func() {
		id, res, err := limiter.waitWithOptions(ctxSibling, []string{"acc-1", "acc-2"}, clock.Now().Add(15*time.Second), poolRPMWaitOptions{})
		if err != nil {
			siblingDone <- "err:" + err.Error()
			return
		}
		res.commit()
		siblingDone <- id
	}()
	<-enqueued

	// Advance +5s (t=60s): acc-1 unlocks -> pinned waiter gets acc-1.
	clock.Advance(5 * time.Second)
	if got := <-pinnedDone; got != "acc-1" {
		t.Fatalf("expected pinned waiter to get acc-1, got %q", got)
	}
	// Advance +3s (t=63s): acc-2 unlocks -> sibling waiter gets acc-2.
	clock.Advance(3 * time.Second)
	if got := <-siblingDone; got != "acc-2" {
		t.Fatalf("expected sibling waiter to get acc-2, got %q", got)
	}
}

func TestPoolRPMMultiTenantThreePrincipalFairness(t *testing.T) {
	limiter := newPoolRPMLimiter(config.PoolRateLimitPolicy{
		PerAccountRPM: 1,
		MaxQueued:     10,
		MaxWait:       "10m",
	})
	base := time.Date(2026, 12, 5, 14, 40, 0, 0, time.UTC)
	clock := newFakeRPMClock(base)
	limiter.nowFunc = clock.Now
	limiter.afterFunc = clock.AfterFunc

	r0, ok := limiter.tryReserve("acc-1", clock.Now())
	if !ok {
		t.Fatal("initial reserve failed")
	}
	r0.commit()

	enqueued := make(chan struct{}, 10)
	limiter.onEnqueue = func() {
		enqueued <- struct{}{}
	}
	// Enqueue in skewed burst order: p1, p1, p2, p2, p3.
	orderSpec := []string{"p1", "p1", "p2", "p2", "p3"}
	granted := make(chan string, len(orderSpec))
	for _, principal := range orderSpec {
		p := principal
		go func() {
			ctx := pool.WithScope(context.Background(), pool.Scope{ID: "basic", Principal: p})
			_, res, err := limiter.wait(ctx, []string{"acc-1"}, clock.Now().Add(10*time.Minute))
			if err != nil {
				granted <- "err:" + err.Error()
				return
			}
			res.commit()
			granted <- p
		}()
		<-enqueued
	}

	// Release one slot every 60s and observe multi-tenant round-robin dispatch order.
	var actual []string
	for i := 0; i < len(orderSpec); i++ {
		clock.Advance(60 * time.Second)
		actual = append(actual, <-granted)
	}
	// First round must serve each distinct waiting principal once (p1, p2, p3), then second round (p1, p2).
	want := []string{"p1", "p2", "p3", "p1", "p2"}
	for i := range want {
		if actual[i] != want[i] {
			t.Fatalf("expected 3-principal fair order %v, got %v", want, actual)
		}
	}
}

func TestPoolRPMTopologyChangeAndCooldownRecoveryWakeWaiter(t *testing.T) {
	// Subtest A: re-enabling a disabled pool account via Manager.Update wakes queued waiter immediately.
	t.Run("topology-enable-wakes-waiter", func(t *testing.T) {
		m, e, cfg := scheduledTestManager(t)
		a2, _ := m.GetByID("pool-a2")
		a2.Disabled = true
		if _, err := m.Update(context.Background(), a2); err != nil {
			t.Fatal(err)
		}
		configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
			PerAccountRPM: 1,
			MaxQueued:     4,
			MaxWait:       "20s",
		}, nil)
		base := time.Date(2026, 12, 5, 14, 50, 0, 0, time.UTC)
		clock := newFakeRPMClock(base)
		r := m.runtimeForPool(poolTestContext("basic"))
		r.rpm.nowFunc = clock.Now
		r.rpm.afterFunc = clock.AfterFunc

		if pick, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil || pick != "pool-a1" {
			t.Fatalf("initial pick=%q err=%v", pick, err)
		}
		clock.Advance(50 * time.Second) // predicted wait on pool-a1 is 10s (<= 20s)

		enqueued := make(chan struct{}, 1)
		r.rpm.onEnqueue = func() {
			select {
			case enqueued <- struct{}{}:
			default:
			}
		}
		gotPick := make(chan string, 1)
		gotErr := make(chan error, 1)
		go func() {
			pick, err := scheduledCall(m, e, "basic", executor.Options{})
			gotPick <- pick
			gotErr <- err
		}()
		<-enqueued

		// Re-enable pool-a2 while waiter is blocked on pool-a1 -> must wake immediately and pick pool-a2!
		a2Live, _ := m.GetByID("pool-a2")
		a2Live.Disabled = false
		if _, err := m.Update(context.Background(), a2Live); err != nil {
			t.Fatal(err)
		}
		if err := <-gotErr; err != nil {
			t.Fatalf("waiter failed after enabling pool-a2: %v", err)
		}
		if pick := <-gotPick; pick != "pool-a2" {
			t.Fatalf("expected newly enabled pool-a2, got %q", pick)
		}
	})

	// Subtest B: timed cooldown recovery (recheckAt) wakes queued waiter before RPM slot expires.
	t.Run("cooldown-recovery-recheck-wakes-waiter", func(t *testing.T) {
		m, e, cfg := scheduledTestManager(t)
		configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
			PerAccountRPM: 1,
			MaxQueued:     4,
			MaxWait:       "20s",
		}, nil)
		base := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
		clock := newFakeRPMClock(base)
		r := m.runtimeForPool(poolTestContext("basic"))
		r.rpm.nowFunc = clock.Now
		r.rpm.afterFunc = clock.AfterFunc

		// Put pool-a2 in timed cooldown ending in 5s (< 20s max-wait), while pool-a1 is used at t=0 (unlocks in 60s > 20s).
		m.mu.Lock()
		m.auths["pool-a2"].Unavailable = true
		m.auths["pool-a2"].NextRetryAfter = time.Now().Add(5 * time.Second)
		m.mu.Unlock()

		if pick, err := scheduledCall(m, e, "basic", executor.Options{}); err != nil || pick != "pool-a1" {
			t.Fatalf("initial pick=%q err=%v", pick, err)
		}

		// Even though pool-a1 unlocks in 60s (> 20s max-wait), recheckAt at +5s allows queueing!
		enqueued := make(chan struct{}, 1)
		r.rpm.onEnqueue = func() {
			select {
			case enqueued <- struct{}{}:
			default:
			}
		}
		gotPick := make(chan string, 1)
		gotErr := make(chan error, 1)
		go func() {
			pick, err := scheduledCall(m, e, "basic", executor.Options{})
			gotPick <- pick
			gotErr <- err
		}()
		<-enqueued

		// Simulate pool-a2 cooldown expiring at +6s without calling m.Update (testing recheckAt wake path directly).
		m.mu.Lock()
		m.auths["pool-a2"].NextRetryAfter = time.Now().Add(-time.Second)
		m.mu.Unlock()
		clock.Advance(6 * time.Second)

		if err := <-gotErr; err != nil {
			t.Fatalf("waiter failed after cooldown recovery recheck: %v", err)
		}
		if pick := <-gotPick; pick != "pool-a2" {
			t.Fatalf("expected recovered pool-a2, got %q", pick)
		}
	})
}

type poolRPMBlockingRetryExecutor struct {
	mu       sync.Mutex
	started  chan struct{}
	release  chan struct{}
	calls    int
	failOnce bool
}

func (*poolRPMBlockingRetryExecutor) Identifier() string { return "pool-test" }
func (e *poolRPMBlockingRetryExecutor) Execute(ctx context.Context, a *Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	executor.MarkUpstreamAttempt(ctx)
	e.mu.Lock()
	e.calls++
	callNum := e.calls
	shouldFail := e.failOnce && callNum == 1
	started := e.started
	release := e.release
	e.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		<-release
	}
	if shouldFail {
		return executor.Response{}, &Error{HTTPStatus: http.StatusUnauthorized, Message: "expired token"}
	}
	return executor.Response{Payload: []byte(a.ID)}, nil
}
func (e *poolRPMBlockingRetryExecutor) CountTokens(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (executor.Response, error) {
	return e.Execute(ctx, a, r, o)
}
func (e *poolRPMBlockingRetryExecutor) ExecuteStream(ctx context.Context, a *Auth, r executor.Request, o executor.Options) (*executor.StreamResult, error) {
	if _, err := e.Execute(ctx, a, r, o); err != nil {
		return nil, err
	}
	ch := make(chan executor.StreamChunk, 1)
	ch <- executor.StreamChunk{Payload: []byte(a.ID)}
	close(ch)
	return &executor.StreamResult{Chunks: ch}, nil
}
func (*poolRPMBlockingRetryExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	return a, nil
}
func (*poolRPMBlockingRetryExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected direct execution")
}

func TestPoolRPMAdmissionBeforeRPMAndSameAuthRetryAccounting(t *testing.T) {
	// Part 1: Admission MaxInFlight rejection happens BEFORE consuming RPM slots.
	t.Run("admission-before-rpm", func(t *testing.T) {
		m, _, cfg := scheduledTestManager(t)
		blockingExec := &poolRPMBlockingRetryExecutor{
			started: make(chan struct{}, 1),
			release: make(chan struct{}),
		}
		m.RegisterExecutor(blockingExec)
		configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
			PerAccountRPM: 2,
			MaxQueued:     0,
			MaxWait:       "0s",
		}, func(p *config.PoolPolicy) {
			p.Admission = config.PoolAdmissionPolicy{MaxInFlight: 1, MaxQueued: 0}
		})
		clock := newFakeRPMClock(time.Date(2026, 12, 5, 15, 10, 0, 0, time.UTC))
		r := m.runtimeForPool(poolTestContext("basic"))
		r.rpm.nowFunc = clock.Now

		done1 := make(chan error, 1)
		go func() {
			_, err := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{})
			done1 <- err
		}()
		<-blockingExec.started

		// Second concurrent request must fail on admission capacity BEFORE consuming any RPM slot.
		_, err2 := m.Execute(poolTestContext("basic"), []string{"pool-test"}, executor.Request{Model: "pool-test-model"}, executor.Options{})
		var pErr *poolError
		if !errors.As(err2, &pErr) || pErr.code != "pool_capacity_exhausted" {
			t.Fatalf("expected pool_capacity_exhausted, got %v", err2)
		}
		_, _, usedByAuth := r.rpm.snapshot(clock.Now())
		totalUsed := 0
		for _, n := range usedByAuth {
			totalUsed += n
		}
		if totalUsed != 1 {
			t.Fatalf("admission-blocked request should not consume RPM slots: used=%+v", usedByAuth)
		}

		close(blockingExec.release)
		if err := <-done1; err != nil {
			t.Fatalf("first request failed: %v", err)
		}
	})

	// Part 2: Same-auth retry (e.g. 401 refresh retry calling executeInPool twice on same picked auth)
	// accounts for the extra upstream hit via recordBypass.
	t.Run("same-auth-retry-accounting", func(t *testing.T) {
		m, _, cfg := scheduledTestManager(t)
		a1, _ := m.GetByID("pool-a1")
		retryExec := &poolRPMBlockingRetryExecutor{failOnce: true}
		m.RegisterExecutor(retryExec)
		configurePoolRPM(m, cfg, 0, config.PoolRateLimitPolicy{
			PerAccountRPM: 5,
			MaxQueued:     0,
			MaxWait:       "0s",
		}, func(p *config.PoolPolicy) {
			p.Tiers = []config.PoolTier{{ID: "only-a1", Priority: 10, Members: []config.PoolTierMember{{CredentialRef: PoolCredentialRef(a1), Weight: 1}}}}
		})
		clock := newFakeRPMClock(time.Date(2026, 12, 5, 15, 20, 0, 0, time.UTC))
		r := m.runtimeForPool(poolTestContext("basic"))
		r.rpm.nowFunc = clock.Now

		ctx := m.beginPoolRequest(poolTestContext("basic"), "pool-test-model", executor.Options{})
		defer m.refundPendingPoolRPM(ctx)
		picked, target, _, err := m.pickScheduledPool(ctx, []string{"pool-test"}, "pool-test-model", executor.Options{}, map[string]struct{}{})
		if err != nil || picked == nil || picked.ID != "pool-a1" {
			t.Fatalf("pick failed: %v %v", picked, err)
		}
		// 1st upstream attempt fails with 401 -> commits the reserved slot (used = 1).
		if _, err1 := m.executeInPool(ctx, target, picked, executor.Request{Model: "pool-test-model"}, executor.Options{}); err1 == nil {
			t.Fatal("expected initial 401 error")
		}
		if used := r.rpm.usedForAuth("pool-a1", clock.Now()); used != 1 {
			t.Fatalf("expected 1 RPM slot after initial attempt, got %d", used)
		}
		// 2nd upstream attempt on the SAME picked auth (token-refresh retry) records bypass (used = 2).
		if _, err2 := m.executeInPool(ctx, target, picked, executor.Request{Model: "pool-test-model"}, executor.Options{}); err2 != nil {
			t.Fatalf("expected 2nd attempt to succeed, got %v", err2)
		}
		if used := r.rpm.usedForAuth("pool-a1", clock.Now()); used != 2 {
			t.Fatalf("expected 2 RPM slots after same-auth retry, got %d", used)
		}
	})
}
