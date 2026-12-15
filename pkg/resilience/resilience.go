package resilience

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

// ErrCircuitOpen is returned when the circuit breaker is open and fast-failing requests.
var ErrCircuitOpen = errors.New("circuit breaker is open")

// CircuitState represents the current state of the circuit breaker.
type CircuitState string

const (
	StateClosed   CircuitState = "CLOSED"
	StateOpen     CircuitState = "OPEN"
	StateHalfOpen CircuitState = "HALF_OPEN"
)

// RateLimiter implements a thread-safe token bucket limiter.
type RateLimiter struct {
	mu         sync.Mutex
	rate       float64
	burst      float64
	tokens     float64
	lastRefill time.Time
	nowFunc    func() time.Time
}

// NewRateLimiter creates a token-bucket RateLimiter with the given RPS and burst capacity.
func NewRateLimiter(cfg config.RateLimitConfig) *RateLimiter {
	return &RateLimiter{
		rate:       cfg.RequestsPerSecond,
		burst:      float64(cfg.Burst),
		tokens:     float64(cfg.Burst),
		lastRefill: time.Now(),
		nowFunc:    time.Now,
	}
}

// Allow consumes one token if available, returning true if the request is permitted.
func (rl *RateLimiter) Allow() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.nowFunc()
	elapsed := now.Sub(rl.lastRefill).Seconds()
	if elapsed > 0 {
		rl.tokens += elapsed * rl.rate
		if rl.tokens > rl.burst {
			rl.tokens = rl.burst
		}
		rl.lastRefill = now
	}
	if rl.tokens < 1.0 {
		return false
	}
	rl.tokens -= 1.0
	return true
}

// CircuitBreaker isolates unhealthy upstream services to prevent cascading failures.
type CircuitBreaker struct {
	mu               sync.Mutex
	state            CircuitState
	consecutiveFails int
	failureThreshold int
	recoveryTimeout  time.Duration
	openedAt         time.Time
	nowFunc          func() time.Time
}

// NewCircuitBreaker constructs a three-state CircuitBreaker.
func NewCircuitBreaker(cfg config.CircuitBreakerConfig) *CircuitBreaker {
	return &CircuitBreaker{
		state:            StateClosed,
		failureThreshold: cfg.FailureThreshold,
		recoveryTimeout:  cfg.RecoveryTimeout,
		nowFunc:          time.Now,
	}
}

// Allow reports whether a request is permitted to attempt upstream execution.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == StateOpen {
		if cb.nowFunc().Sub(cb.openedAt) >= cb.recoveryTimeout {
			cb.state = StateHalfOpen
			return true
		}
		return false
	}
	return true
}

// RecordSuccess resets the circuit breaker to Closed state.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.consecutiveFails = 0
	cb.state = StateClosed
}

// RecordFailure increments failure count and trips the circuit breaker to Open
// when the threshold is reached (or immediately from Half-Open).
// Returns true if this failure caused a transition to Open.
func (cb *CircuitBreaker) RecordFailure() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.consecutiveFails++
	if cb.state == StateHalfOpen || cb.consecutiveFails >= cb.failureThreshold {
		cb.state = StateOpen
		cb.openedAt = cb.nowFunc()
		return true
	}
	return false
}

// State returns the current circuit breaker state.
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// UpstreamResult holds the HTTP response returned by either the primary upstream,
// the secondary fallback upstream, or the automated graceful degradation handler.
type UpstreamResult struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	Fallback   bool
	Degraded   bool
	Attempts   int
}

// Executor coordinates retries, circuit breaking, and automated fallback/graceful
// degradation when invoking upstream backend services.
type Executor struct {
	client      *http.Client
	retryCfg    config.RetryConfig
	breaker     *CircuitBreaker
	fallbackURL string
	collector   *telemetry.Collector
	sleepFunc   func(context.Context, time.Duration) error
}

// NewExecutor creates a resilience Executor for upstream HTTP requests.
func NewExecutor(
	client *http.Client,
	retryCfg config.RetryConfig,
	breaker *CircuitBreaker,
	fallbackURL string,
	collector *telemetry.Collector,
) *Executor {
	return &Executor{
		client:      client,
		retryCfg:    retryCfg,
		breaker:     breaker,
		fallbackURL: fallbackURL,
		collector:   collector,
		sleepFunc:   sleepWithContext,
	}
}

// Do invokes primaryURL with retries on retryable upstream failures (HTTP 429, 5xx,
// network/timeout errors). If retries are exhausted or the circuit breaker is open,
// it triggers immediate automated fallback to fallbackURL (if configured) or returns
// a backward-compatible graceful degradation response.
func (e *Executor) Do(
	ctx context.Context,
	tenantID string,
	region string,
	method string,
	primaryURL string,
	fallbackPath string,
	headers http.Header,
	body []byte,
) UpstreamResult {
	if !e.breaker.Allow() {
		return e.executeFallback(ctx, tenantID, region, method, fallbackPath, headers, body, 0, ErrCircuitOpen.Error())
	}

	var lastReason string
	attempts := 0
	maxAttempts := e.retryCfg.MaxRetries + 1

	for attempt := 0; attempt < maxAttempts; attempt++ {
		attempts++
		res, retryable, reason := e.invokeOnce(ctx, method, primaryURL, headers, body)
		if !retryable {
			e.breaker.RecordSuccess()
			res.Attempts = attempts
			return res
		}

		lastReason = reason
		tripped := e.breaker.RecordFailure()
		if tripped {
			e.collector.RecordCircuitTrip()
			_ = e.collector.Emit(telemetry.AuditEvent{
				Type:     telemetry.EventCircuitState,
				TenantID: tenantID,
				Region:   region,
				Action:   "CIRCUIT_BREAKER_OPEN",
				Outcome:  string(StateOpen),
				Reason:   reason,
			})
			break
		}

		if attempt < maxAttempts-1 {
			e.collector.RecordRetry()
			_ = e.collector.Emit(telemetry.AuditEvent{
				Type:     telemetry.EventRetryTriggered,
				TenantID: tenantID,
				Region:   region,
				Action:   method + " " + fallbackPath,
				Outcome:  "RETRYING",
				Reason:   reason,
				Metadata: map[string]string{
					"attempt": fmt.Sprintf("%d", attempt+1),
				},
			})
			backoff := e.backoffDuration(attempt)
			if err := e.sleepFunc(ctx, backoff); err != nil {
				lastReason = err.Error()
				break
			}
		}
	}

	return e.executeFallback(ctx, tenantID, region, method, fallbackPath, headers, body, attempts, lastReason)
}

func (e *Executor) invokeOnce(
	ctx context.Context,
	method string,
	targetURL string,
	headers http.Header,
	body []byte,
) (UpstreamResult, bool, string) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bytes.NewReader(body))
	if err != nil {
		return UpstreamResult{}, true, fmt.Sprintf("build upstream request: %v", err)
	}
	copyHeaders(req.Header, headers)

	resp, err := e.client.Do(req)
	if err != nil {
		return UpstreamResult{}, true, fmt.Sprintf("upstream transport error: %v", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return UpstreamResult{}, true, fmt.Sprintf("read upstream response: %v", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return UpstreamResult{}, true, fmt.Sprintf("upstream returned status %d", resp.StatusCode)
	}

	return UpstreamResult{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header.Clone(),
		Body:       respBody,
	}, false, ""
}

func (e *Executor) executeFallback(
	ctx context.Context,
	tenantID string,
	region string,
	method string,
	pathAndQuery string,
	headers http.Header,
	body []byte,
	attempts int,
	reason string,
) UpstreamResult {
	e.collector.RecordFallback()
	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     telemetry.EventFallbackTriggered,
		TenantID: tenantID,
		Region:   region,
		Action:   method + " " + pathAndQuery,
		Outcome:  "FALLBACK",
		Reason:   reason,
	})

	if e.fallbackURL != "" {
		fbTarget := e.fallbackURL + pathAndQuery
		fbRes, retryable, _ := e.invokeOnce(ctx, method, fbTarget, headers, body)
		if !retryable {
			fbRes.Fallback = true
			fbRes.Attempts = attempts
			fbRes.Headers.Set("X-Governance-Fallback", "secondary-upstream")
			return fbRes
		}
	}

	degradedPayload, _ := json.Marshal(map[string]any{
		"status":   "degraded",
		"fallback": true,
		"region":   region,
		"message":  "upstream unavailable; served graceful degradation response by fleet governance control plane",
		"reason":   reason,
	})
	hdrs := make(http.Header)
	hdrs.Set("Content-Type", "application/json")
	hdrs.Set("X-Governance-Fallback", "graceful-degradation")
	return UpstreamResult{
		StatusCode: http.StatusOK,
		Headers:    hdrs,
		Body:       degradedPayload,
		Fallback:   true,
		Degraded:   true,
		Attempts:   attempts,
	}
}

func (e *Executor) backoffDuration(attempt int) time.Duration {
	d := e.retryCfg.BaseBackoff << attempt
	if d > e.retryCfg.MaxBackoff {
		return e.retryCfg.MaxBackoff
	}
	return d
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		if isHopByHopHeader(k) {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func isHopByHopHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailers", "Transfer-Encoding", "Upgrade":
		return true
	default:
		return false
	}
}
