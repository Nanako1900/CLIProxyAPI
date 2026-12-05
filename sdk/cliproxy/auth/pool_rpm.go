package auth

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	config "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

const (
	// ErrorCodePoolRPMQueueFull indicates the pool RPM wait queue has reached its capacity.
	ErrorCodePoolRPMQueueFull = "pool_rpm_queue_full"
	// ErrorCodePoolRPMWaitTimeout indicates waiting for an RPM slot would exceed or exceeded max-wait.
	ErrorCodePoolRPMWaitTimeout = "pool_rpm_wait_timeout"

	poolRPMWindow = time.Minute
)

type poolRPMError struct {
	code       string
	message    string
	status     int
	retryAfter time.Duration
}

func newPoolRPMQueueFullError(retryAfter time.Duration) *poolRPMError {
	return &poolRPMError{
		code:       ErrorCodePoolRPMQueueFull,
		message:    "Account pool RPM wait queue is full; please retry later.",
		status:     http.StatusTooManyRequests,
		retryAfter: retryAfter,
	}
}

func newPoolRPMWaitTimeoutError(retryAfter time.Duration) *poolRPMError {
	return &poolRPMError{
		code:       ErrorCodePoolRPMWaitTimeout,
		message:    "Account pool RPM queue wait time exceeded limit; please retry later.",
		status:     http.StatusTooManyRequests,
		retryAfter: retryAfter,
	}
}

func (e *poolRPMError) Code() string          { return e.code }
func (e *poolRPMError) StatusCode() int       { return e.status }
func (e *poolRPMError) IsRequestScoped() bool { return true }
func (e *poolRPMError) IsRequestStop() bool   { return true }

func (e *poolRPMError) retryAfterSeconds() int64 {
	if e == nil || e.retryAfter <= 0 {
		return 0
	}
	seconds := int64(math.Ceil(e.retryAfter.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

func (e *poolRPMError) SafeResponseHeaders() http.Header {
	seconds := e.retryAfterSeconds()
	if seconds <= 0 {
		return nil
	}
	headers := make(http.Header, 1)
	headers.Set("Retry-After", strconv.FormatInt(seconds, 10))
	return headers
}

func (e *poolRPMError) Error() string {
	doc := ojson.NewDocString("{}")
	_ = doc.Set("error.message", e.message)
	_ = doc.Set("error.type", "rate_limit_error")
	_ = doc.Set("error.code", e.code)
	if seconds := e.retryAfterSeconds(); seconds > 0 {
		_ = doc.Set("error.retry_after_seconds", seconds)
	}
	return doc.String()
}

type poolRPMEntry struct {
	at    time.Time
	token uint64
}

// poolRPMReservation tracks one reserved per-account RPM slot until it is committed
// at upstream dispatch or refunded if execution aborts before contacting upstream.
type poolRPMReservation struct {
	limiter   *poolRPMLimiter
	authID    string
	token     uint64
	once      sync.Once
	committed atomic.Bool
}

func (r *poolRPMReservation) commit() {
	if r == nil {
		return
	}
	r.committed.Store(true)
	r.once.Do(func() {})
}

func (r *poolRPMReservation) refund() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.committed.Load() || r.limiter == nil {
			return
		}
		r.limiter.refund(r.authID, r.token)
	})
}

type poolRPMWaitOptions struct {
	tierPriority map[string]int
	preferredID  string
	recheckAt    time.Time
	strictPinned bool
}

type poolRPMWaiter struct {
	ready        chan struct{}
	principal    string
	eligibleIDs  []string
	tierPriority map[string]int
	preferredID  string
	recheckAt    time.Time
	strictPinned bool
	granted      bool
	recheck      bool
	grantedAuth  string
	reservation  *poolRPMReservation
	err          error
}

// poolRPMLimiter enforces a per-account 60-second sliding-window RPM limit with optional
// GCRA burst smoothing for one pool and manages a fair, timer-driven wait queue when
// every eligible account is saturated.
type poolRPMLimiter struct {
	mu           sync.Mutex
	policy       config.PoolRateLimitPolicy
	closed       bool
	nextToken    uint64
	dispatchSeq  uint64
	windows      map[string][]poolRPMEntry
	principalSeq map[string]uint64
	queue        []*poolRPMWaiter
	wakeTimer    *time.Timer
	wakeGen      uint64
	nowFunc      func() time.Time
	afterFunc    func(time.Duration, func()) *time.Timer
	timerFunc    func(time.Duration) (<-chan time.Time, func())
	onEnqueue    func()
}

func newPoolRPMLimiter(policy config.PoolRateLimitPolicy) *poolRPMLimiter {
	return &poolRPMLimiter{
		policy:       policy,
		windows:      make(map[string][]poolRPMEntry),
		principalSeq: make(map[string]uint64),
		nowFunc:      time.Now,
		afterFunc:    time.AfterFunc,
	}
}

func (p *poolRPMLimiter) now() time.Time {
	if p != nil && p.nowFunc != nil {
		return p.nowFunc()
	}
	return time.Now()
}

func (p *poolRPMLimiter) enabled() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	enabled := p.policy.Enabled()
	p.mu.Unlock()
	return enabled
}

func (p *poolRPMLimiter) update(policy config.PoolRateLimitPolicy) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.policy = policy
	p.dispatchLocked(p.now())
}

func (p *poolRPMLimiter) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.stopWakeTimerLocked()
	for _, w := range p.queue {
		w.err = &poolError{"pool_disabled", http.StatusServiceUnavailable}
		close(w.ready)
	}
	p.queue = nil
	clear(p.principalSeq)
}

func (p *poolRPMLimiter) stopWakeTimerLocked() {
	p.wakeGen++
	if p.wakeTimer != nil {
		p.wakeTimer.Stop()
		p.wakeTimer = nil
	}
}

func (p *poolRPMLimiter) pruneLocked(authID string, now time.Time) []poolRPMEntry {
	entries := p.windows[authID]
	if len(entries) == 0 {
		return nil
	}
	cutoff := now.Add(-poolRPMWindow)
	drop := 0
	for drop < len(entries) && !entries[drop].at.After(cutoff) {
		drop++
	}
	if drop > 0 {
		if drop >= len(entries) {
			delete(p.windows, authID)
			return nil
		}
		remaining := make([]poolRPMEntry, len(entries)-drop)
		copy(remaining, entries[drop:])
		p.windows[authID] = remaining
		entries = remaining
	}
	return entries
}

func (p *poolRPMLimiter) pruneAllIdleLocked(now time.Time) {
	if len(p.windows) <= 1024 {
		return
	}
	for authID := range p.windows {
		p.pruneLocked(authID, now)
	}
}

// pacingAllowAtForTimes computes the earliest instant GCRA burst smoothing permits
// another request given an account's recent request timestamps. Recomputing directly
// from active entries keeps refund() and live Burst/RPM updates exact without drift.
func pacingAllowAtForTimes(times []time.Time, limit, burst int, now time.Time) time.Time {
	if limit <= 0 || burst <= 0 || len(times) == 0 {
		return time.Time{}
	}
	emission := poolRPMWindow / time.Duration(limit)
	if emission <= 0 {
		return time.Time{}
	}
	var tat time.Time
	for _, at := range times {
		if at.After(tat) {
			tat = at.Add(emission)
		} else {
			tat = tat.Add(emission)
		}
	}
	tau := time.Duration(burst-1) * emission
	allowAt := tat.Add(-tau)
	if allowAt.After(now) {
		return allowAt
	}
	return time.Time{}
}

func (p *poolRPMLimiter) pacingAllowAtLocked(entries []poolRPMEntry, now time.Time) time.Time {
	burst := p.policy.EffectiveBurst()
	if burst <= 0 || len(entries) == 0 || p.policy.PerAccountRPM <= 0 {
		return time.Time{}
	}
	emission := poolRPMWindow / time.Duration(p.policy.PerAccountRPM)
	if emission <= 0 {
		return time.Time{}
	}
	var tat time.Time
	for _, entry := range entries {
		if entry.at.After(tat) {
			tat = entry.at.Add(emission)
		} else {
			tat = tat.Add(emission)
		}
	}
	tau := time.Duration(burst-1) * emission
	allowAt := tat.Add(-tau)
	if allowAt.After(now) {
		return allowAt
	}
	return time.Time{}
}

// nextReadyAtLocked returns the earliest instant authID can accept another request
// under both the 60-second sliding window and optional GCRA burst smoothing.
// A zero or non-future time means authID is ready immediately.
func (p *poolRPMLimiter) nextReadyAtLocked(authID string, now time.Time) (time.Time, int) {
	entries := p.pruneLocked(authID, now)
	used := len(entries)
	limit := p.policy.PerAccountRPM
	if limit <= 0 {
		return time.Time{}, used
	}
	var readyAt time.Time
	if used >= limit {
		excess := used - limit
		if winReady := entries[excess].at.Add(poolRPMWindow); winReady.After(now) {
			readyAt = winReady
		}
	}
	if paceReady := p.pacingAllowAtLocked(entries, now); paceReady.After(readyAt) {
		readyAt = paceReady
	}
	return readyAt, used
}

func (p *poolRPMLimiter) isReadyLocked(authID string, now time.Time) (bool, int) {
	readyAt, used := p.nextReadyAtLocked(authID, now)
	return readyAt.IsZero() || !readyAt.After(now), used
}

func (p *poolRPMLimiter) recordLocked(authID string, now time.Time) *poolRPMReservation {
	p.nextToken++
	token := p.nextToken
	entries := p.pruneLocked(authID, now)
	p.windows[authID] = append(entries, poolRPMEntry{at: now, token: token})
	p.pruneAllIdleLocked(now)
	return &poolRPMReservation{
		limiter: p,
		authID:  authID,
		token:   token,
	}
}

// recordBypass records a committed upstream retry (e.g. 401 token refresh retry or
// 501 fallback on the same credential) so the 60s window and pacing stay accurate
// without aborting an active recovery.
func (p *poolRPMLimiter) recordBypass(authID string, now time.Time) {
	if p == nil || authID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !p.policy.Enabled() {
		return
	}
	res := p.recordLocked(authID, now)
	res.commit()
}

// filterReady splits candidates into accounts with immediate RPM+pacing headroom and saturated accounts.
func (p *poolRPMLimiter) filterReady(candidates []*Auth, now time.Time) (ready []*Auth, saturated map[string]struct{}, limit int) {
	if p == nil || len(candidates) == 0 {
		return candidates, nil, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.policy.Enabled() {
		return candidates, nil, 0
	}
	limit = p.policy.PerAccountRPM
	ready = make([]*Auth, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		if ok, _ := p.isReadyLocked(candidate.ID, now); ok {
			ready = append(ready, candidate)
		} else {
			if saturated == nil {
				saturated = make(map[string]struct{})
			}
			saturated[candidate.ID] = struct{}{}
		}
	}
	return ready, saturated, limit
}

// tryReserve atomically claims one RPM slot on authID if both window and pacing headroom remain.
func (p *poolRPMLimiter) tryReserve(authID string, now time.Time) (*poolRPMReservation, bool) {
	if p == nil {
		return nil, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false
	}
	if !p.policy.Enabled() {
		return nil, true
	}
	if ok, _ := p.isReadyLocked(authID, now); !ok {
		return nil, false
	}
	return p.recordLocked(authID, now), true
}

func (p *poolRPMLimiter) refund(authID string, token uint64) {
	if p == nil || authID == "" || token == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.windows[authID]
	removed := false
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].token == token {
			entries = append(entries[:i], entries[i+1:]...)
			removed = true
			break
		}
	}
	if len(entries) == 0 {
		delete(p.windows, authID)
	} else {
		p.windows[authID] = entries
	}
	if removed {
		p.dispatchLocked(p.now())
	}
}

func (p *poolRPMLimiter) usedForAuth(authID string, now time.Time) int {
	if p == nil || authID == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.policy.Enabled() {
		return 0
	}
	return len(p.pruneLocked(authID, now))
}

func (p *poolRPMLimiter) nextSlotSeconds(authID string, now time.Time) int {
	if p == nil || authID == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.policy.Enabled() {
		return 0
	}
	return p.nextSlotSecondsLocked(authID, now)
}

func (p *poolRPMLimiter) nextSlotSecondsLocked(authID string, now time.Time) int {
	readyAt, _ := p.nextReadyAtLocked(authID, now)
	if readyAt.IsZero() || !readyAt.After(now) {
		return 0
	}
	wait := readyAt.Sub(now)
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

// isSaturated reports whether authID is currently blocked by either the 60s cap or GCRA pacing.
func (p *poolRPMLimiter) isSaturated(authID string, now time.Time) bool {
	if p == nil || authID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.policy.Enabled() {
		return false
	}
	ok, _ := p.isReadyLocked(authID, now)
	return !ok
}

// nextReadyDelay returns the predicted wait until authID can accept another request,
// taking into account existing queued waiters ahead of it.
func (p *poolRPMLimiter) nextReadyDelay(authID string, now time.Time) (time.Duration, bool) {
	if p == nil || authID == "" {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.policy.Enabled() {
		return 0, true
	}
	predicted, _, ok := p.predictWaitLocked([]string{authID}, now)
	return predicted, ok
}

func (p *poolRPMLimiter) snapshot(now time.Time) (queued int, limit int, usedByAuth map[string]int) {
	queued, limit, usedByAuth, _ = p.snapshotDetailed(now)
	return queued, limit, usedByAuth
}

func (p *poolRPMLimiter) snapshotDetailed(now time.Time) (queued int, limit int, usedByAuth map[string]int, resetSecondsByAuth map[string]int) {
	if p == nil {
		return 0, 0, nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	queued = len(p.queue)
	limit = p.policy.PerAccountRPM
	if !p.policy.Enabled() {
		return queued, 0, nil, nil
	}
	usedByAuth = make(map[string]int, len(p.windows))
	for authID := range p.windows {
		readyAt, used := p.nextReadyAtLocked(authID, now)
		if used > 0 {
			usedByAuth[authID] = used
		}
		if !readyAt.IsZero() && readyAt.After(now) {
			if resetSecondsByAuth == nil {
				resetSecondsByAuth = make(map[string]int)
			}
			seconds := int(math.Ceil(readyAt.Sub(now).Seconds()))
			if seconds < 1 {
				seconds = 1
			}
			resetSecondsByAuth[authID] = seconds
		}
	}
	return queued, limit, usedByAuth, resetSecondsByAuth
}

// authRPMTracker observes 60-second sliding-window request counts per credential
// regardless of whether a pool configures a hard per-account RPM cap.
type authRPMTracker struct {
	mu        sync.Mutex
	nextToken uint64
	windows   map[string][]poolRPMEntry
}

func newAuthRPMTracker() *authRPMTracker {
	return &authRPMTracker{windows: make(map[string][]poolRPMEntry)}
}

func (t *authRPMTracker) pruneLocked(authID string, now time.Time) []poolRPMEntry {
	entries := t.windows[authID]
	if len(entries) == 0 {
		return nil
	}
	cutoff := now.Add(-poolRPMWindow)
	drop := 0
	for drop < len(entries) && !entries[drop].at.After(cutoff) {
		drop++
	}
	if drop > 0 {
		if drop >= len(entries) {
			delete(t.windows, authID)
			return nil
		}
		remaining := make([]poolRPMEntry, len(entries)-drop)
		copy(remaining, entries[drop:])
		t.windows[authID] = remaining
		entries = remaining
	}
	return entries
}

func (t *authRPMTracker) record(authID string, now time.Time) uint64 {
	if t == nil || authID == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextToken++
	token := t.nextToken
	entries := t.pruneLocked(authID, now)
	t.windows[authID] = append(entries, poolRPMEntry{at: now, token: token})
	if len(t.windows) > 1024 {
		for id := range t.windows {
			t.pruneLocked(id, now)
		}
	}
	return token
}

func (t *authRPMTracker) refund(authID string, token uint64) {
	if t == nil || authID == "" || token == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entries := t.windows[authID]
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].token == token {
			entries = append(entries[:i], entries[i+1:]...)
			break
		}
	}
	if len(entries) == 0 {
		delete(t.windows, authID)
	} else {
		t.windows[authID] = entries
	}
}

func (t *authRPMTracker) usedForAuth(authID string, now time.Time) int {
	if t == nil || authID == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pruneLocked(authID, now))
}

func (t *authRPMTracker) snapshot(now time.Time) map[string]int {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]int, len(t.windows))
	for authID := range t.windows {
		if count := len(t.pruneLocked(authID, now)); count > 0 {
			out[authID] = count
		}
	}
	return out
}

// wakeForReeval nudges non-pinned queued waiters to re-evaluate pool membership/health
// when a cooling account recovers or a new healthy account joins the pool.
func (p *poolRPMLimiter) wakeForReeval() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.queue) == 0 {
		return
	}
	remaining := p.queue[:0]
	woke := false
	for _, w := range p.queue {
		if w.strictPinned {
			remaining = append(remaining, w)
			continue
		}
		w.recheck = true
		close(w.ready)
		woke = true
	}
	p.queue = remaining
	if woke {
		p.armWakeTimerLocked(p.now())
	}
}

func uniqueOrderedIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func pruneSimTimes(times []time.Time, at time.Time) []time.Time {
	cutoff := at.Add(-poolRPMWindow)
	drop := 0
	for drop < len(times) && !times[drop].After(cutoff) {
		drop++
	}
	if drop > 0 {
		return times[drop:]
	}
	return times
}

func simNextSlotTime(times []time.Time, limit, burst int, from time.Time) time.Time {
	active := pruneSimTimes(times, from)
	slot := from
	if len(active) >= limit {
		if winReady := active[len(active)-limit].Add(poolRPMWindow); winReady.After(slot) {
			slot = winReady
		}
	}
	if paceReady := pacingAllowAtForTimes(active, limit, burst, from); paceReady.After(slot) {
		slot = paceReady
	}
	return slot
}

func (p *poolRPMLimiter) earliestReleaseLocked(orderedIDs []string, now time.Time) (time.Duration, bool) {
	limit := p.policy.PerAccountRPM
	if limit <= 0 || len(orderedIDs) == 0 {
		return 0, false
	}
	var earliestAt time.Time
	for _, authID := range orderedIDs {
		readyAt, _ := p.nextReadyAtLocked(authID, now)
		if readyAt.IsZero() || !readyAt.After(now) {
			return 0, true
		}
		if earliestAt.IsZero() || readyAt.Before(earliestAt) {
			earliestAt = readyAt
		}
	}
	if earliestAt.IsZero() {
		return 0, false
	}
	d := earliestAt.Sub(now)
	if d < 0 {
		d = 0
	}
	return d, true
}

// predictWaitLocked simulates existing queued waiters against per-account 60s windows
// and GCRA pacing so pinned/disjoint waiters do not inflate wait estimates for sibling accounts.
func (p *poolRPMLimiter) predictWaitLocked(orderedIDs []string, now time.Time) (predicted time.Duration, earliest time.Duration, ok bool) {
	limit := p.policy.PerAccountRPM
	if limit <= 0 || len(orderedIDs) == 0 {
		return 0, 0, false
	}
	burst := p.policy.EffectiveBurst()
	earliest, okEarliest := p.earliestReleaseLocked(orderedIDs, now)
	if !okEarliest {
		return 0, 0, false
	}
	if len(p.queue) == 0 {
		return earliest, earliest, true
	}

	sim := make(map[string][]time.Time, len(orderedIDs)+len(p.queue))
	ensureSim := func(authID string) []time.Time {
		if times, exists := sim[authID]; exists {
			return times
		}
		entries := p.pruneLocked(authID, now)
		times := make([]time.Time, len(entries), len(entries)+4)
		for i, e := range entries {
			times[i] = e.at
		}
		sim[authID] = times
		return times
	}

	for _, w := range p.queue {
		bestID := ""
		var bestSlot time.Time
		for _, id := range w.eligibleIDs {
			slot := simNextSlotTime(ensureSim(id), limit, burst, now)
			if bestID == "" || slot.Before(bestSlot) {
				bestID = id
				bestSlot = slot
			}
		}
		if bestID != "" {
			updated := append(pruneSimTimes(sim[bestID], bestSlot), bestSlot)
			sim[bestID] = updated
		}
	}

	var predictedAt time.Time
	for _, id := range orderedIDs {
		slot := simNextSlotTime(ensureSim(id), limit, burst, now)
		if predictedAt.IsZero() || slot.Before(predictedAt) {
			predictedAt = slot
		}
	}
	if predictedAt.IsZero() {
		return 0, earliest, false
	}
	predicted = predictedAt.Sub(now)
	if predicted < 0 {
		predicted = 0
	}
	return predicted, earliest, true
}

func (p *poolRPMLimiter) wait(ctx context.Context, eligibleIDs []string, deadline time.Time) (string, *poolRPMReservation, error) {
	return p.waitWithOptions(ctx, eligibleIDs, deadline, poolRPMWaitOptions{})
}

func (p *poolRPMLimiter) waitWithOptions(ctx context.Context, eligibleIDs []string, deadline time.Time, opts poolRPMWaitOptions) (string, *poolRPMReservation, error) {
	if p == nil {
		return "", nil, nil
	}
	orderedIDs := uniqueOrderedIDs(eligibleIDs)
	if len(orderedIDs) == 0 {
		return "", nil, &poolError{"pool_no_eligible_accounts", http.StatusServiceUnavailable}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return "", nil, &poolError{"pool_disabled", http.StatusServiceUnavailable}
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return "", nil, err
	}
	now := p.now()
	if !p.policy.Enabled() {
		p.mu.Unlock()
		return "", nil, nil
	}
	// Re-check immediately under lock in case a slot opened before entering the queue.
	if authID, ok := p.bestReadyAuthLocked(orderedIDs, opts.tierPriority, opts.preferredID, now); ok {
		res := p.recordLocked(authID, now)
		p.mu.Unlock()
		return authID, res, nil
	}
	if p.policy.MaxQueued <= 0 || len(p.queue) >= p.policy.MaxQueued {
		earliest, _ := p.earliestReleaseLocked(orderedIDs, now)
		p.mu.Unlock()
		return "", nil, newPoolRPMQueueFullError(earliest)
	}
	predicted, earliest, okPredict := p.predictWaitLocked(orderedIDs, now)
	remaining := deadline.Sub(now)
	hasEarlierRecheck := !opts.recheckAt.IsZero() && opts.recheckAt.After(now) && opts.recheckAt.Before(deadline)
	if remaining <= 0 || (okPredict && predicted > remaining && !hasEarlierRecheck) {
		retryHint := predicted
		if retryHint <= 0 {
			retryHint = earliest
		}
		p.mu.Unlock()
		return "", nil, newPoolRPMWaitTimeoutError(retryHint)
	}

	w := &poolRPMWaiter{
		ready:        make(chan struct{}),
		principal:    pool.Namespace(ctx, "rpm"),
		eligibleIDs:  orderedIDs,
		tierPriority: opts.tierPriority,
		preferredID:  opts.preferredID,
		recheckAt:    opts.recheckAt,
		strictPinned: opts.strictPinned,
	}
	p.queue = append(p.queue, w)
	p.armWakeTimerLocked(now)
	onEnqueue := p.onEnqueue
	p.mu.Unlock()
	if onEnqueue != nil {
		onEnqueue()
	}

	var (
		timeoutCh <-chan time.Time
		stopTimer func()
	)
	if p.timerFunc != nil {
		timeoutCh, stopTimer = p.timerFunc(remaining)
	} else {
		timer := time.NewTimer(remaining)
		timeoutCh = timer.C
		stopTimer = func() { timer.Stop() }
	}
	defer stopTimer()
	select {
	case <-w.ready:
		if w.err != nil {
			return "", nil, w.err
		}
		if w.recheck {
			return "", nil, nil
		}
		if err := ctx.Err(); err != nil {
			w.reservation.refund()
			return "", nil, err
		}
		return w.grantedAuth, w.reservation, nil
	case <-ctx.Done():
		return "", nil, p.cancelWaiter(w, ctx.Err())
	case <-timeoutCh:
		p.mu.Lock()
		retryHint, _ := p.earliestReleaseLocked(orderedIDs, p.now())
		p.mu.Unlock()
		return "", nil, p.cancelWaiter(w, newPoolRPMWaitTimeoutError(retryHint))
	}
}

func (p *poolRPMLimiter) cancelWaiter(w *poolRPMWaiter, fallbackErr error) error {
	p.mu.Lock()
	if w.granted {
		res := w.reservation
		p.mu.Unlock()
		res.refund()
		return fallbackErr
	}
	for i, item := range p.queue {
		if item == w {
			p.queue = append(p.queue[:i], p.queue[i+1:]...)
			break
		}
	}
	p.armWakeTimerLocked(p.now())
	p.mu.Unlock()
	return fallbackErr
}

// bestReadyAuthLocked selects the best ready account from eligibleIDs:
// an established session binding (preferredID) wins when ready, otherwise highest
// priority tier first, then lowest active 60s RPM count (preserving eligibleIDs order on ties).
func (p *poolRPMLimiter) bestReadyAuthLocked(eligibleIDs []string, tierPriority map[string]int, preferredID string, now time.Time) (string, bool) {
	if preferredID != "" {
		for _, authID := range eligibleIDs {
			if authID == preferredID {
				if ok, _ := p.isReadyLocked(authID, now); ok {
					return authID, true
				}
				break
			}
		}
	}
	bestID := ""
	bestPriority := math.MinInt
	bestUsed := math.MaxInt
	for _, authID := range eligibleIDs {
		ok, used := p.isReadyLocked(authID, now)
		if !ok {
			continue
		}
		priority := 0
		if tierPriority != nil {
			priority = tierPriority[authID]
		}
		if bestID == "" || priority > bestPriority || (priority == bestPriority && used < bestUsed) {
			bestID = authID
			bestPriority = priority
			bestUsed = used
		}
	}
	return bestID, bestID != ""
}

func (p *poolRPMLimiter) dispatchLocked(now time.Time) {
	if p.closed {
		return
	}
	if !p.policy.Enabled() {
		p.stopWakeTimerLocked()
		for _, w := range p.queue {
			w.granted = true
			close(w.ready)
		}
		p.queue = nil
		clear(p.principalSeq)
		return
	}
	for len(p.queue) > 0 {
		chosenIdx := -1
		chosenAuth := ""
		var bestPrincipalSeq uint64 = math.MaxUint64
		for i, w := range p.queue {
			authID, ok := p.bestReadyAuthLocked(w.eligibleIDs, w.tierPriority, w.preferredID, now)
			if !ok {
				continue
			}
			seq := p.principalSeq[w.principal]
			if chosenIdx < 0 || seq < bestPrincipalSeq {
				chosenIdx = i
				chosenAuth = authID
				bestPrincipalSeq = seq
				if seq == 0 {
					// First-seen principal in FIFO order cannot be beaten.
					break
				}
			}
		}
		if chosenIdx < 0 {
			break
		}
		w := p.queue[chosenIdx]
		p.queue = append(p.queue[:chosenIdx], p.queue[chosenIdx+1:]...)
		w.granted = true
		w.grantedAuth = chosenAuth
		w.reservation = p.recordLocked(chosenAuth, now)
		p.dispatchSeq++
		p.principalSeq[w.principal] = p.dispatchSeq
		close(w.ready)
	}
	if len(p.queue) > 0 {
		remaining := p.queue[:0]
		for _, w := range p.queue {
			if !w.recheckAt.IsZero() && !w.recheckAt.After(now) {
				w.recheck = true
				close(w.ready)
				continue
			}
			remaining = append(remaining, w)
		}
		p.queue = remaining
	}
	if len(p.queue) == 0 && len(p.principalSeq) > 256 {
		clear(p.principalSeq)
	}
	p.armWakeTimerLocked(now)
}

func (p *poolRPMLimiter) armWakeTimerLocked(now time.Time) {
	p.stopWakeTimerLocked()
	if p.closed || !p.policy.Enabled() || len(p.queue) == 0 {
		return
	}
	var earliest time.Time
	seen := make(map[string]struct{})
	for _, w := range p.queue {
		if !w.recheckAt.IsZero() && (earliest.IsZero() || w.recheckAt.Before(earliest)) {
			earliest = w.recheckAt
		}
		for _, authID := range w.eligibleIDs {
			if _, ok := seen[authID]; ok {
				continue
			}
			seen[authID] = struct{}{}
			candidateAt, _ := p.nextReadyAtLocked(authID, now)
			if candidateAt.IsZero() || !candidateAt.After(now) {
				earliest = now
				break
			}
			if earliest.IsZero() || candidateAt.Before(earliest) {
				earliest = candidateAt
			}
		}
		if !earliest.IsZero() && !earliest.After(now) {
			break
		}
	}
	if earliest.IsZero() {
		return
	}
	delay := earliest.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	gen := p.wakeGen
	after := p.afterFunc
	if after == nil {
		after = time.AfterFunc
	}
	p.wakeTimer = after(delay, func() {
		p.onWakeTimer(gen)
	})
}

func (p *poolRPMLimiter) onWakeTimer(gen uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.wakeGen != gen {
		return
	}
	p.dispatchLocked(p.now())
}
