package auth

import (
	"context"
	"sync"
	"time"

	config "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/pool"
)

type poolWaiter struct {
	ready     chan struct{}
	principal string
	granted   bool
	err       error
}
type poolCapacity struct {
	mu            sync.Mutex
	limits        config.PoolAdmissionPolicy
	active        int
	closed        bool
	queue         []*poolWaiter
	lastPrincipal string
}

func newPoolCapacity(limits config.PoolAdmissionPolicy) *poolCapacity {
	return &poolCapacity{limits: limits}
}
func (p *poolCapacity) update(limits config.PoolAdmissionPolicy) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limits = limits
	p.wakeLocked()
}
func (p *poolCapacity) wakeLocked() {
	if p.closed {
		return
	}
	for len(p.queue) > 0 && (p.limits.MaxInFlight == 0 || p.active < p.limits.MaxInFlight) {
		i := 0
		for j, w := range p.queue {
			if w.principal != p.lastPrincipal {
				i = j
				break
			}
		}
		w := p.queue[i]
		p.queue = append(p.queue[:i], p.queue[i+1:]...)
		p.active++
		w.granted = true
		p.lastPrincipal = w.principal
		close(w.ready)
	}
}
func (p *poolCapacity) release() { p.mu.Lock(); defer p.mu.Unlock(); p.active--; p.wakeLocked() }
func (p *poolCapacity) acquire(ctx context.Context, wait time.Duration) (func(), error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, &poolError{"pool_disabled", 503}
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	if len(p.queue) == 0 && (p.limits.MaxInFlight == 0 || p.active < p.limits.MaxInFlight) {
		p.active++
		p.mu.Unlock()
		return p.onceRelease(), nil
	}
	if len(p.queue) >= p.limits.MaxQueued || wait <= 0 {
		p.mu.Unlock()
		return nil, &poolError{"pool_capacity_exhausted", 429}
	}
	w := &poolWaiter{ready: make(chan struct{}), principal: pool.Namespace(ctx, "admission")}
	p.queue = append(p.queue, w)
	p.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
		if w.err != nil {
			return nil, w.err
		}
		return p.onceRelease(), nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = &poolError{"pool_acquire_timeout", 429}
	}
	p.mu.Lock()
	if w.granted {
		p.active--
	} else {
		for i, item := range p.queue {
			if item == w {
				p.queue = append(p.queue[:i], p.queue[i+1:]...)
				break
			}
		}
	}
	p.wakeLocked()
	p.mu.Unlock()
	return nil, err
}
func (p *poolCapacity) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, w := range p.queue {
		w.err = &poolError{"pool_disabled", 503}
		close(w.ready)
	}
	p.queue = nil
}
func (p *poolCapacity) onceRelease() func() { var once sync.Once; return func() { once.Do(p.release) } }
func (p *poolCapacity) snapshot() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active, len(p.queue)
}

func (m *Manager) acquireScheduledPool(ctx context.Context) (func(), error) {
	state := scheduledRequest(ctx)
	if state == nil {
		return func() {}, nil
	}
	if state.attempts.Load() >= int64(state.policy.Retry.MaxAttemptsTotal) {
		return nil, &poolError{"pool_attempt_budget_exhausted", 503}
	}
	wait, _ := time.ParseDuration(state.policy.Retry.MaxAcquireWait)
	return state.runtime.capacity.acquire(ctx, wait)
}

// PoolDecisionCandidate is a secret-free per-account evaluation snapshot for one decision.
type PoolDecisionCandidate struct {
	Ref             string `json:"ref"`
	Status          string `json:"status"`
	TierID          string `json:"tier_id,omitempty"`
	Priority        int    `json:"priority"`
	Weight          int    `json:"weight"`
	RPMUsed         int    `json:"rpm_used"`
	RPMLimit        int    `json:"rpm_limit"`
	InFlight        int    `json:"in_flight"`
	CooldownSeconds int    `json:"cooldown_seconds,omitempty"`
}

// PoolDecisionDetail explains why a routed request went to its target account.
type PoolDecisionDetail struct {
	Algorithm           string                  `json:"algorithm"`
	EffectiveAlgorithm  string                  `json:"effective_algorithm,omitempty"`
	SelectionMode       string                  `json:"selection_mode"`
	Affinity            string                  `json:"affinity"`
	BoundRef            string                  `json:"bound_ref,omitempty"`
	TierID              string                  `json:"tier_id,omitempty"`
	Priority            int                     `json:"priority"`
	Weight              int                     `json:"weight"`
	RPMUsed             int                     `json:"rpm_used"`
	RPMLimit            int                     `json:"rpm_limit"`
	InFlight            int                     `json:"in_flight"`
	QueuedMs            int64                   `json:"queued_ms,omitempty"`
	TriedCount          int                     `json:"tried_count,omitempty"`
	TotalMembers        int                     `json:"total_members"`
	EligibleInTier      int                     `json:"eligible_in_tier"`
	ExcludedSummary     map[string]int          `json:"excluded_summary,omitempty"`
	Candidates          []PoolDecisionCandidate `json:"candidates,omitempty"`
	CandidatesTruncated bool                    `json:"candidates_truncated,omitempty"`
}

// PoolDecision is a bounded secret-free decision projection, never a request log.
type PoolDecision struct {
	ID             uint64              `json:"id"`
	Timestamp      time.Time           `json:"timestamp"`
	Model          string              `json:"model"`
	PolicyRevision uint64              `json:"policy_revision"`
	ExperimentID   string              `json:"experiment_id,omitempty"`
	Arm            string              `json:"arm"`
	Actual         string              `json:"actual,omitempty"`
	Shadow         string              `json:"shadow,omitempty"`
	Comparable     bool                `json:"comparable"`
	Candidates     int                 `json:"candidates"`
	Reason         string              `json:"reason"`
	Detail         *PoolDecisionDetail `json:"detail,omitempty"`
}
type PoolCounters struct {
	Selections    uint64 `json:"selections"`
	Comparable    uint64 `json:"comparable"`
	Agreements    uint64 `json:"agreements"`
	Differences   uint64 `json:"differences"`
	Attempts      uint64 `json:"attempts"`
	Successes     uint64 `json:"successful_attempts"`
	Failures      uint64 `json:"failed_attempts"`
	QuotaFallback uint64 `json:"quota_fallback"`
	RPMRejected   uint64 `json:"rpm_rejected"`
}

func (c *PoolCounters) add(other PoolCounters) {
	c.Selections += other.Selections
	c.Comparable += other.Comparable
	c.Agreements += other.Agreements
	c.Differences += other.Differences
	c.Attempts += other.Attempts
	c.Successes += other.Successes
	c.Failures += other.Failures
	c.QuotaFallback += other.QuotaFallback
	c.RPMRejected += other.RPMRejected
}

type PoolMetrics struct {
	PoolCounters
	Since            time.Time `json:"since"`
	WindowStart      time.Time `json:"window_start"`
	WindowEnd        time.Time `json:"window_end"`
	InFlight         int       `json:"in_flight"`
	Queued           int       `json:"queued"`
	RPMQueued        int       `json:"rpm_queued"`
	RPMUsedTotal     int       `json:"rpm_used_total"`
	RPMCapacityTotal int       `json:"rpm_capacity_total"`
	Scope            string    `json:"scope"`
}
type poolSchedulingStats struct {
	mu        sync.Mutex
	since     time.Time
	first     time.Time
	lastPrune int64
	sequence  uint64
	buckets   map[int64]PoolCounters
	recent    []PoolDecision
}

func newPoolSchedulingStats() *poolSchedulingStats {
	return &poolSchedulingStats{since: time.Now(), buckets: map[int64]PoolCounters{}, recent: []PoolDecision{}}
}
func (s *poolSchedulingStats) addLocked(now time.Time, delta PoolCounters) {
	second := now.Unix()
	if s.first.IsZero() {
		s.first = now
	}
	bucket := s.buckets[second]
	bucket.add(delta)
	s.buckets[second] = bucket
	if second > s.lastPrune {
		s.lastPrune = second
		for key := range s.buckets {
			if key < second-900 {
				delete(s.buckets, key)
			}
		}
	}
}
func (s *poolSchedulingStats) recordDecision(d PoolDecision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sequence++
	d.ID = s.sequence
	delta := PoolCounters{Selections: 1}
	if d.Comparable {
		delta.Comparable = 1
		if d.Actual == d.Shadow {
			delta.Agreements = 1
		} else {
			delta.Differences = 1
		}
	}
	if d.Reason == "quota_data_incomplete" {
		delta.QuotaFallback = 1
	}
	if d.Reason == "rpm_queue_full" || d.Reason == "rpm_wait_timeout" {
		delta.RPMRejected = 1
	}
	s.addLocked(d.Timestamp, delta)
	if len(s.recent) == 200 {
		copy(s.recent, s.recent[1:])
		s.recent[len(s.recent)-1] = d
	} else {
		s.recent = append(s.recent, d)
	}
}
func (s *poolSchedulingStats) result(success bool, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delta := PoolCounters{Attempts: 1}
	if success {
		delta.Successes = 1
	} else {
		delta.Failures = 1
	}
	s.addLocked(now, delta)
}
func (s *poolSchedulingStats) snapshot(now time.Time) (PoolMetrics, []PoolDecision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := now.Add(-15 * time.Minute).Truncate(time.Second)
	if s.since.After(start) {
		start = s.since
	}
	if s.first.After(start) {
		start = s.first
	}
	metrics := PoolMetrics{Since: s.since, WindowStart: start, WindowEnd: now, Scope: "current_policy_revision"}
	for key, value := range s.buckets {
		if key >= start.Unix() && key <= now.Unix() {
			metrics.PoolCounters.add(value)
		}
	}
	return metrics, append([]PoolDecision{}, s.recent...)
}

func (m *Manager) recordScheduledPoolResult(ctx context.Context, result Result, now time.Time) {
	if state := scheduledRequest(ctx); state != nil {
		// Local pre-upstream request-scoped rejections never contacted upstream
		// and must not skew pool upstream failure metrics or canary stats.
		if !result.Success && !executor.UpstreamAttempted(ctx) && result.Error != nil && result.Error.IsRequestScoped() {
			return
		}
		state.runtime.stats.result(result.Success, now)
		if state.runtime.config.Experiment.Mode == "canary" {
			index := 1
			if state.arm == "candidate" {
				index = 2
			}
			state.runtime.experimentStats[index].result(result.Success, now)
		}
	}
}

// Arm assignments are bounded, process-local and private. Percentage changes do
// not reshuffle existing sessions; restart resets both affinity and assignments.
type poolArmAssignment struct {
	arm     string
	expires time.Time
}
type poolArmAssignments struct {
	mu      sync.Mutex
	entries map[string]poolArmAssignment
}

func newPoolArmAssignments() *poolArmAssignments {
	return &poolArmAssignments{entries: map[string]poolArmAssignment{}}
}
func (p *poolArmAssignments) get(key string, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	item := p.entries[key]
	if !now.Before(item.expires) {
		delete(p.entries, key)
		return ""
	}
	return item.arm
}
func (p *poolArmAssignments) bind(key, arm string, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if current, ok := p.entries[key]; ok && now.Before(current.expires) {
		current.expires = now.Add(7 * 24 * time.Hour)
		p.entries[key] = current
		return current.arm
	}
	if len(p.entries) >= defaultMaxSessionEntries {
		for k, entry := range p.entries {
			if !now.Before(entry.expires) {
				delete(p.entries, k)
			}
		}
		if len(p.entries) >= defaultMaxSessionEntries {
			// Avoid evicting a valid assignment and splitting a live conversation.
			return "baseline"
		}
	}
	p.entries[key] = poolArmAssignment{arm: arm, expires: now.Add(7 * 24 * time.Hour)}
	return arm
}
func poolSessionIdentity(ctx context.Context, id string) string {
	if _, scoped := pool.FromContext(ctx); scoped {
		return pool.Namespace(ctx, id)
	}
	return id
}
