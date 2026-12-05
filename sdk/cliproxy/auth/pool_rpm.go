package auth

import (
	"context"
	"math"
	"net/http"
	"sort"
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

type poolRPMWaiter struct {
	ready       chan struct{}
	principal   string
	eligibleIDs []string
	eligibleSet map[string]struct{}
	granted     bool
	grantedAuth string
	reservation *poolRPMReservation
	err         error
}

// poolRPMLimiter enforces a per-account 60-second sliding-window RPM limit for one pool
// and manages a fair, timer-driven wait queue when every eligible account is saturated.
type poolRPMLimiter struct {
	mu            sync.Mutex
	policy        config.PoolRateLimitPolicy
	closed        bool
	nextToken     uint64
	windows       map[string][]poolRPMEntry
	queue         []*poolRPMWaiter
	lastPrincipal string
	wakeTimer     *time.Timer
	wakeGen       uint64
	nowFunc       func() time.Time
	afterFunc     func(time.Duration, func()) *time.Timer
	timerFunc     func(time.Duration) (<-chan time.Time, func())
	onEnqueue     func()
}

func newPoolRPMLimiter(policy config.PoolRateLimitPolicy) *poolRPMLimiter {
	return &poolRPMLimiter{
		policy:    policy,
		windows:   make(map[string][]poolRPMEntry),
		nowFunc:   time.Now,
		afterFunc: time.AfterFunc,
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

// filterReady splits candidates into accounts with immediate RPM headroom and saturated accounts.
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
		if len(p.pruneLocked(candidate.ID, now)) < limit {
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

// tryReserve atomically claims one RPM slot on authID if headroom remains in the active window.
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
	if len(p.pruneLocked(authID, now)) >= p.policy.PerAccountRPM {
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
	limit := p.policy.PerAccountRPM
	if limit <= 0 {
		return 0
	}
	entries := p.pruneLocked(authID, now)
	if len(entries) < limit {
		return 0
	}
	excess := len(entries) - limit
	wait := entries[excess].at.Add(poolRPMWindow).Sub(now)
	if wait <= 0 {
		return 0
	}
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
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
		if entries := p.pruneLocked(authID, now); len(entries) > 0 {
			usedByAuth[authID] = len(entries)
			if len(entries) >= limit {
				excess := len(entries) - limit
				wait := entries[excess].at.Add(poolRPMWindow).Sub(now)
				if wait > 0 {
					if resetSecondsByAuth == nil {
						resetSecondsByAuth = make(map[string]int)
					}
					seconds := int(math.Ceil(wait.Seconds()))
					if seconds < 1 {
						seconds = 1
					}
					resetSecondsByAuth[authID] = seconds
				}
			}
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

func uniqueOrderedIDs(ids []string) ([]string, map[string]struct{}) {
	if len(ids) == 0 {
		return nil, nil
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
	return out, seen
}

func (p *poolRPMLimiter) contendingWaitersLocked(eligibleSet map[string]struct{}) int {
	count := 0
	for _, w := range p.queue {
		for id := range eligibleSet {
			if _, overlap := w.eligibleSet[id]; overlap {
				count++
				break
			}
		}
	}
	return count
}

// predictWaitLocked estimates when the (queuePos+1)-th slot across eligibleIDs will open.
func (p *poolRPMLimiter) predictWaitLocked(eligibleIDs []string, queuePos int, now time.Time) (predicted time.Duration, earliest time.Duration, ok bool) {
	limit := p.policy.PerAccountRPM
	if limit <= 0 || len(eligibleIDs) == 0 {
		return 0, 0, false
	}
	releaseTimes := make([]time.Time, 0, len(eligibleIDs)*limit)
	for _, authID := range eligibleIDs {
		entries := p.pruneLocked(authID, now)
		if len(entries) < limit {
			return 0, 0, true
		}
		excess := len(entries) - limit
		for _, entry := range entries[excess:] {
			releaseTimes = append(releaseTimes, entry.at.Add(poolRPMWindow))
		}
	}
	if len(releaseTimes) == 0 {
		return 0, 0, false
	}
	sort.Slice(releaseTimes, func(i, j int) bool { return releaseTimes[i].Before(releaseTimes[j]) })
	earliest = releaseTimes[0].Sub(now)
	if earliest < 0 {
		earliest = 0
	}
	if queuePos < 0 {
		queuePos = 0
	}
	cycleCap := len(releaseTimes)
	fullCycles := queuePos / cycleCap
	rem := queuePos % cycleCap
	predictedAt := releaseTimes[rem].Add(time.Duration(fullCycles) * poolRPMWindow)
	predicted = predictedAt.Sub(now)
	if predicted < 0 {
		predicted = 0
	}
	return predicted, earliest, true
}

func (p *poolRPMLimiter) wait(ctx context.Context, eligibleIDs []string, deadline time.Time) (string, *poolRPMReservation, error) {
	if p == nil {
		return "", nil, nil
	}
	orderedIDs, eligibleSet := uniqueOrderedIDs(eligibleIDs)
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
	for _, authID := range orderedIDs {
		if len(p.pruneLocked(authID, now)) < p.policy.PerAccountRPM {
			res := p.recordLocked(authID, now)
			p.mu.Unlock()
			return authID, res, nil
		}
	}
	contending := p.contendingWaitersLocked(eligibleSet)
	predicted, earliest, okPredict := p.predictWaitLocked(orderedIDs, contending, now)
	if p.policy.MaxQueued <= 0 || len(p.queue) >= p.policy.MaxQueued {
		p.mu.Unlock()
		return "", nil, newPoolRPMQueueFullError(earliest)
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 || (okPredict && predicted > remaining) {
		retryHint := predicted
		if retryHint <= 0 {
			retryHint = earliest
		}
		p.mu.Unlock()
		return "", nil, newPoolRPMWaitTimeoutError(retryHint)
	}

	w := &poolRPMWaiter{
		ready:       make(chan struct{}),
		principal:   pool.Namespace(ctx, "rpm"),
		eligibleIDs: orderedIDs,
		eligibleSet: eligibleSet,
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
		if err := ctx.Err(); err != nil {
			w.reservation.refund()
			return "", nil, err
		}
		return w.grantedAuth, w.reservation, nil
	case <-ctx.Done():
		return "", nil, p.cancelWaiter(w, ctx.Err())
	case <-timeoutCh:
		p.mu.Lock()
		_, retryHint, _ := p.predictWaitLocked(orderedIDs, 0, p.now())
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

func (p *poolRPMLimiter) firstReadyAuthLocked(eligibleIDs []string, now time.Time) (string, bool) {
	limit := p.policy.PerAccountRPM
	for _, authID := range eligibleIDs {
		if len(p.pruneLocked(authID, now)) < limit {
			return authID, true
		}
	}
	return "", false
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
		return
	}
	for len(p.queue) > 0 {
		chosenIdx := -1
		chosenAuth := ""
		// Prefer a waiter from a different principal first for queue fairness.
		for pass := 0; pass < 2 && chosenIdx < 0; pass++ {
			for i, w := range p.queue {
				if pass == 0 && w.principal == p.lastPrincipal {
					continue
				}
				if authID, ok := p.firstReadyAuthLocked(w.eligibleIDs, now); ok {
					chosenIdx = i
					chosenAuth = authID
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
		p.lastPrincipal = w.principal
		close(w.ready)
	}
	p.armWakeTimerLocked(now)
}

func (p *poolRPMLimiter) armWakeTimerLocked(now time.Time) {
	p.stopWakeTimerLocked()
	if p.closed || !p.policy.Enabled() || len(p.queue) == 0 {
		return
	}
	limit := p.policy.PerAccountRPM
	var earliest time.Time
	seen := make(map[string]struct{})
	for _, w := range p.queue {
		for _, authID := range w.eligibleIDs {
			if _, ok := seen[authID]; ok {
				continue
			}
			seen[authID] = struct{}{}
			entries := p.pruneLocked(authID, now)
			if len(entries) < limit {
				earliest = now
				break
			}
			excess := len(entries) - limit
			candidateAt := entries[excess].at.Add(poolRPMWindow)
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
