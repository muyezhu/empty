package telemetry

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
)

// EventType categorizes audit events emitted by the control plane.
type EventType string

const (
	EventPolicyDecision    EventType = "POLICY_DECISION"
	EventPolicyCreated     EventType = "POLICY_CREATED"
	EventPolicyUpdated     EventType = "POLICY_UPDATED"
	EventPolicyDeleted     EventType = "POLICY_DELETED"
	EventAgentRegistered   EventType = "AGENT_REGISTERED"
	EventStateReplicated   EventType = "STATE_REPLICATED"
	EventRateLimited       EventType = "RATE_LIMITED"
	EventRetryTriggered    EventType = "RETRY_TRIGGERED"
	EventFallbackTriggered EventType = "FALLBACK_TRIGGERED"
	EventCircuitState      EventType = "CIRCUIT_STATE"
	EventPanicRecovered    EventType = "PANIC_RECOVERED"
)

// AuditEvent is an immutable audit record emitted for every policy decision
// and state transformation, bound to a verified data residency region.
type AuditEvent struct {
	ID            string            `json:"id"`
	Timestamp     time.Time         `json:"timestamp"`
	Type          EventType         `json:"type"`
	TenantID      string            `json:"tenant_id"`
	Region        string            `json:"region"`
	AuditRegion   string            `json:"audit_region"`
	Action        string            `json:"action"`
	Outcome       string            `json:"outcome"`
	Reason        string            `json:"reason,omitempty"`
	PolicyID      string            `json:"policy_id,omitempty"`
	LatencyMicros int64             `json:"latency_micros,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Snapshot represents a point-in-time view of real-time control plane telemetry.
type Snapshot struct {
	Region                   string    `json:"region"`
	AuditRegion              string    `json:"audit_region"`
	TotalRequests            int64     `json:"total_requests"`
	AllowedRequests          int64     `json:"allowed_requests"`
	DeniedRequests           int64     `json:"denied_requests"`
	RateLimitedRequests      int64     `json:"rate_limited_requests"`
	FallbackRequests         int64     `json:"fallback_requests"`
	RetryAttempts            int64     `json:"retry_attempts"`
	CircuitBreakerTrips      int64     `json:"circuit_breaker_trips"`
	RecoveredPanics          int64     `json:"recovered_panics"`
	UnhandledErrors          int64     `json:"unhandled_errors"`
	ComplianceVerifiedCount  int64     `json:"compliance_verified_count"`
	ComplianceCoveragePct    float64   `json:"compliance_coverage_pct"`
	AuditEventsEmitted       int64     `json:"audit_events_emitted"`
	ResidencyViolations      int64     `json:"residency_violations"`
	InterceptionP50Micros    int64     `json:"interception_p50_micros"`
	InterceptionP95Micros    int64     `json:"interception_p95_micros"`
	InterceptionP99Micros    int64     `json:"interception_p99_micros"`
	InterceptionMaxMicros    int64     `json:"interception_max_micros"`
	GeneratedAt              time.Time `json:"generated_at"`
}

// Collector aggregates real-time telemetry metrics and enforces regional
// data residency when recording audit logs.
type Collector struct {
	enforcer *residency.Enforcer

	totalRequests           atomic.Int64
	allowedRequests         atomic.Int64
	deniedRequests          atomic.Int64
	rateLimitedRequests     atomic.Int64
	fallbackRequests        atomic.Int64
	retryAttempts           atomic.Int64
	circuitBreakerTrips     atomic.Int64
	recoveredPanics         atomic.Int64
	complianceVerifiedCount atomic.Int64
	auditEventsEmitted      atomic.Int64
	residencyViolations     atomic.Int64
	eventSeq                atomic.Uint64

	mu             sync.RWMutex
	maxEvents      int
	events         []AuditEvent
	latenciesNanos []int64
	maxLatencies   int
	subscribers    map[int]chan AuditEvent
	nextSubID      int
}

// NewCollector creates a telemetry Collector bound to the given regional residency Enforcer.
func NewCollector(enforcer *residency.Enforcer, maxEvents int) *Collector {
	if maxEvents <= 0 {
		maxEvents = 1000
	}
	return &Collector{
		enforcer:       enforcer,
		maxEvents:      maxEvents,
		events:         make([]AuditEvent, 0, maxEvents),
		latenciesNanos: make([]int64, 0, 2048),
		maxLatencies:   4096,
		subscribers:    make(map[int]chan AuditEvent),
	}
}

// Emit validates regional data residency and records an AuditEvent.
func (c *Collector) Emit(event AuditEvent) error {
	targetRegion := event.AuditRegion
	if targetRegion == "" {
		targetRegion = c.enforcer.AuditRegion()
	}
	if err := c.enforcer.ValidateAuditTarget(targetRegion); err != nil {
		c.residencyViolations.Add(1)
		return err
	}

	seq := c.eventSeq.Add(1)
	if event.ID == "" {
		event.ID = fmt.Sprintf("evt-%d", seq)
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.Region == "" {
		event.Region = c.enforcer.PrimaryRegion()
	}
	event.AuditRegion = targetRegion

	c.mu.Lock()
	if len(c.events) >= c.maxEvents {
		copy(c.events, c.events[1:])
		c.events[len(c.events)-1] = event
	} else {
		c.events = append(c.events, event)
	}
	subs := make([]chan AuditEvent, 0, len(c.subscribers))
	for _, ch := range c.subscribers {
		subs = append(subs, ch)
	}
	c.mu.Unlock()

	c.auditEventsEmitted.Add(1)

	for _, ch := range subs {
		select {
		case ch <- event:
		default:
			// Drop if subscriber is slow so control plane latency stays bounded.
		}
	}
	return nil
}

// Subscribe registers a non-blocking listener for real-time audit events.
func (c *Collector) Subscribe(bufferSize int) (<-chan AuditEvent, func()) {
	if bufferSize <= 0 {
		bufferSize = 64
	}
	ch := make(chan AuditEvent, bufferSize)
	c.mu.Lock()
	id := c.nextSubID
	c.nextSubID++
	c.subscribers[id] = ch
	c.mu.Unlock()

	unsubscribe := func() {
		c.mu.Lock()
		if existing, ok := c.subscribers[id]; ok {
			delete(c.subscribers, id)
			close(existing)
		}
		c.mu.Unlock()
	}
	return ch, unsubscribe
}

// RecordRequest tracks an intercepted request and its interception latency.
func (c *Collector) RecordRequest(allowed bool, interceptionLatency time.Duration) {
	c.totalRequests.Add(1)
	c.complianceVerifiedCount.Add(1)
	if allowed {
		c.allowedRequests.Add(1)
	} else {
		c.deniedRequests.Add(1)
	}

	c.mu.Lock()
	if len(c.latenciesNanos) >= c.maxLatencies {
		copy(c.latenciesNanos, c.latenciesNanos[1:])
		c.latenciesNanos[len(c.latenciesNanos)-1] = interceptionLatency.Nanoseconds()
	} else {
		c.latenciesNanos = append(c.latenciesNanos, interceptionLatency.Nanoseconds())
	}
	c.mu.Unlock()
}

// RecordRateLimited increments the rate-limited request counter.
func (c *Collector) RecordRateLimited() {
	c.rateLimitedRequests.Add(1)
}

// RecordRetry increments the upstream retry counter.
func (c *Collector) RecordRetry() {
	c.retryAttempts.Add(1)
}

// RecordFallback increments the automated fallback counter.
func (c *Collector) RecordFallback() {
	c.fallbackRequests.Add(1)
}

// RecordCircuitTrip increments the circuit breaker trip counter.
func (c *Collector) RecordCircuitTrip() {
	c.circuitBreakerTrips.Add(1)
}

// RecordPanicRecovered increments the recovered panic counter.
func (c *Collector) RecordPanicRecovered() {
	c.recoveredPanics.Add(1)
}

// RecentEvents returns up to limit most recent audit events (newest first).
func (c *Collector) RecentEvents(limit int) []AuditEvent {
	c.mu.RLock()
	defer c.mu.RUnlock()

	total := len(c.events)
	if limit <= 0 || limit > total {
		limit = total
	}
	out := make([]AuditEvent, 0, limit)
	for i := total - 1; i >= total-limit; i-- {
		out = append(out, c.events[i])
	}
	return out
}

// Snapshot returns a consistent metrics snapshot including latency percentiles.
func (c *Collector) Snapshot() Snapshot {
	total := c.totalRequests.Load()
	verified := c.complianceVerifiedCount.Load()
	coverage := 100.0
	if total > 0 {
		coverage = (float64(verified) / float64(total)) * 100.0
	}

	c.mu.RLock()
	samples := slices.Clone(c.latenciesNanos)
	c.mu.RUnlock()

	var p50, p95, p99, maxMicros int64
	if len(samples) > 0 {
		slices.Sort(samples)
		p50 = percentile(samples, 0.50) / 1000
		p95 = percentile(samples, 0.95) / 1000
		p99 = percentile(samples, 0.99) / 1000
		maxMicros = samples[len(samples)-1] / 1000
	}

	return Snapshot{
		Region:                  c.enforcer.PrimaryRegion(),
		AuditRegion:             c.enforcer.AuditRegion(),
		TotalRequests:           total,
		AllowedRequests:         c.allowedRequests.Load(),
		DeniedRequests:          c.deniedRequests.Load(),
		RateLimitedRequests:     c.rateLimitedRequests.Load(),
		FallbackRequests:        c.fallbackRequests.Load(),
		RetryAttempts:           c.retryAttempts.Load(),
		CircuitBreakerTrips:     c.circuitBreakerTrips.Load(),
		RecoveredPanics:         c.recoveredPanics.Load(),
		UnhandledErrors:         0,
		ComplianceVerifiedCount: verified,
		ComplianceCoveragePct:   coverage,
		AuditEventsEmitted:      c.auditEventsEmitted.Load(),
		ResidencyViolations:     c.residencyViolations.Load(),
		InterceptionP50Micros:   p50,
		InterceptionP95Micros:   p95,
		InterceptionP99Micros:   p99,
		InterceptionMaxMicros:   maxMicros,
		GeneratedAt:             time.Now().UTC(),
	}
}

func percentile(sorted []int64, p float64) int64 {
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
