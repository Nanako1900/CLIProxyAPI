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
