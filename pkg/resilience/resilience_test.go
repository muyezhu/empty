package resilience

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

func newTestCollector() *telemetry.Collector {
	enforcer := residency.NewEnforcer("us-central1", []string{"us-central1"}, config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1"},
	})
	return telemetry.NewCollector(enforcer, 100)
}

func TestRateLimiterTokenBucket(t *testing.T) {
	now := time.Now()
	rl := NewRateLimiter(config.RateLimitConfig{RequestsPerSecond: 10, Burst: 2})
	rl.lastRefill = now
	rl.nowFunc = func() time.Time { return now }

	if !rl.Allow() || !rl.Allow() {
		t.Fatal("expected initial burst of 2 to be allowed")
	}
	if rl.Allow() {
		t.Fatal("expected 3rd immediate request to be rate-limited")
	}

	// Advance clock by 1 second -> refills and caps at burst (2)
	now = now.Add(time.Second)
	if !rl.Allow() || !rl.Allow() {
		t.Fatal("expected refilled burst of 2 to be allowed")
	}
	if rl.Allow() {
		t.Fatal("expected bucket to be capped at burst=2")
	}
}

func TestCircuitBreakerStateMachine(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(config.CircuitBreakerConfig{
		FailureThreshold: 2,
		RecoveryTimeout:  5 * time.Second,
	})
	cb.nowFunc = func() time.Time { return now }

	if cb.State() != StateClosed || !cb.Allow() {
		t.Fatal("expected initial Closed state")
	}
	if tripped := cb.RecordFailure(); tripped || cb.State() != StateClosed {
		t.Fatal("first failure should not trip breaker")
	}
	if tripped := cb.RecordFailure(); !tripped || cb.State() != StateOpen {
		t.Fatal("second failure should trip breaker to Open")
	}
	if cb.Allow() {
		t.Fatal("Open breaker should reject before recovery timeout")
	}

	// Advance past recovery timeout -> Half-Open
	now = now.Add(6 * time.Second)
	if !cb.Allow() || cb.State() != StateHalfOpen {
		t.Fatal("expected Half-Open after recovery timeout")
	}

	// Failure in Half-Open trips immediately back to Open
	if tripped := cb.RecordFailure(); !tripped || cb.State() != StateOpen {
		t.Fatal("failure in Half-Open should immediately re-open breaker")
	}

	// Recover again and record success -> Closed
	now = now.Add(6 * time.Second)
	if !cb.Allow() || cb.State() != StateHalfOpen {
		t.Fatal("expected Half-Open on second recovery")
	}
	cb.RecordSuccess()
	if cb.State() != StateClosed {
		t.Fatal("expected Closed after RecordSuccess")
	}
}

type failingBodyRoundTripper struct{}

func (failingBodyRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(errReader{}),
	}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("simulated stream reset") }

func TestExecutorAllFailureAndFallbackPaths(t *testing.T) {
	t.Run("retries on 429 and succeeds on second attempt", func(t *testing.T) {
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Connection") != "" {
				t.Errorf("hop-by-hop header should not be forwarded")
			}
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("X-Upstream-OK", "true")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()

		col := newTestCollector()
		cb := NewCircuitBreaker(config.CircuitBreakerConfig{FailureThreshold: 5, RecoveryTimeout: time.Second})
		exec := NewExecutor(upstream.Client(), config.RetryConfig{
			MaxRetries:  2,
			BaseBackoff: time.Millisecond,
			MaxBackoff:  2 * time.Millisecond,
		}, cb, "", col)

		hdrs := http.Header{
			"X-Custom":   []string{"preserve-me"},
			"Connection": []string{"keep-alive"},
		}
		res := exec.Do(context.Background(), "t1", "us-central1", http.MethodPost, upstream.URL+"/v1/run", "/v1/run", hdrs, []byte(`{}`))
		if res.StatusCode != http.StatusOK || res.Fallback || res.Attempts != 2 {
			t.Fatalf("expected success after 2 attempts, got: %+v", res)
		}
		if col.Snapshot().RetryAttempts != 1 {
			t.Fatalf("expected 1 retry recorded, got %d", col.Snapshot().RetryAttempts)
		}
	})

	t.Run("upstream 503 trips circuit breaker and falls back to secondary upstream", func(t *testing.T) {
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer primary.Close()

		secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"served_by":"secondary"}`))
		}))
		defer secondary.Close()

		col := newTestCollector()
		cb := NewCircuitBreaker(config.CircuitBreakerConfig{FailureThreshold: 1, RecoveryTimeout: time.Minute})
		exec := NewExecutor(primary.Client(), config.RetryConfig{
			MaxRetries:  2,
			BaseBackoff: time.Millisecond,
			MaxBackoff:  5 * time.Millisecond,
		}, cb, secondary.URL, col)

		// First call fails primary, trips breaker, falls back to secondary
		res := exec.Do(context.Background(), "t1", "us-central1", http.MethodPost, primary.URL+"/v1/run", "/v1/run", http.Header{}, []byte(`{}`))
		if !res.Fallback || res.Degraded || res.StatusCode != http.StatusOK || res.Headers.Get("X-Governance-Fallback") != "secondary-upstream" {
			t.Fatalf("expected secondary upstream fallback, got: %+v", res)
		}

		// Second call sees open circuit breaker immediately and routes to secondary
		res2 := exec.Do(context.Background(), "t1", "us-central1", http.MethodPost, primary.URL+"/v1/run", "/v1/run", http.Header{}, []byte(`{}`))
		if !res2.Fallback || res2.Attempts != 0 {
			t.Fatalf("expected fast circuit-open fallback, got: %+v", res2)
		}
		if col.Snapshot().CircuitBreakerTrips != 1 || col.Snapshot().FallbackRequests != 2 {
			t.Fatalf("unexpected telemetry counters: %+v", col.Snapshot())
		}
	})

	t.Run("transport error + failing secondary upstream triggers graceful degradation", func(t *testing.T) {
		failingSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer failingSecondary.Close()

		col := newTestCollector()
		cb := NewCircuitBreaker(config.CircuitBreakerConfig{FailureThreshold: 10, RecoveryTimeout: time.Minute})
		exec := NewExecutor(&http.Client{Timeout: 50 * time.Millisecond}, config.RetryConfig{
			MaxRetries:  2,
			BaseBackoff: time.Millisecond,
			MaxBackoff:  time.Millisecond, // exercises MaxBackoff capping
		}, cb, failingSecondary.URL, col)

		// Unreachable port triggers transport error
		res := exec.Do(context.Background(), "t1", "us-central1", http.MethodGet, "http://127.0.0.1:1/v1/run", "/v1/run", http.Header{}, nil)
		if !res.Fallback || !res.Degraded || res.StatusCode != http.StatusOK || !strings.Contains(string(res.Body), "degraded") {
			t.Fatalf("expected graceful degradation response, got: %+v (%s)", res, string(res.Body))
		}
	})

	t.Run("invalid target URL and response body read error fall back cleanly", func(t *testing.T) {
		col := newTestCollector()
		cb := NewCircuitBreaker(config.CircuitBreakerConfig{FailureThreshold: 10, RecoveryTimeout: time.Minute})

		// Bad URL error path
		execBadURL := NewExecutor(&http.Client{}, config.RetryConfig{
			MaxRetries:  0,
			BaseBackoff: time.Millisecond,
			MaxBackoff:  time.Millisecond,
		}, cb, "", col)
		res := execBadURL.Do(context.Background(), "t1", "us-central1", http.MethodGet, "://bad-url", "/bad", http.Header{}, nil)
		if !res.Degraded || !strings.Contains(string(res.Body), "build upstream request") {
			t.Fatalf("expected degraded response for invalid URL, got: %+v (%s)", res, string(res.Body))
		}

		// Body read error path
		execReadErr := NewExecutor(&http.Client{Transport: failingBodyRoundTripper{}}, config.RetryConfig{
			MaxRetries:  0,
			BaseBackoff: time.Millisecond,
			MaxBackoff:  time.Millisecond,
		}, cb, "", col)
		res2 := execReadErr.Do(context.Background(), "t1", "us-central1", http.MethodGet, "http://example.internal/v1", "/v1", http.Header{}, nil)
		if !res2.Degraded || !strings.Contains(string(res2.Body), "read upstream response") {
			t.Fatalf("expected degraded response for body read error, got: %+v (%s)", res2, string(res2.Body))
		}
	})

	t.Run("context cancellation during retry backoff aborts retries and falls back", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer upstream.Close()

		ctx, cancel := context.WithCancel(context.Background())
		col := newTestCollector()
		cb := NewCircuitBreaker(config.CircuitBreakerConfig{FailureThreshold: 10, RecoveryTimeout: time.Minute})
		exec := NewExecutor(upstream.Client(), config.RetryConfig{
			MaxRetries:  3,
			BaseBackoff: 5 * time.Second,
			MaxBackoff:  10 * time.Second,
		}, cb, "", col)

		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()

		res := exec.Do(ctx, "t1", "us-central1", http.MethodGet, upstream.URL+"/v1", "/v1", http.Header{}, nil)
		if !res.Degraded || res.Attempts != 1 {
			t.Fatalf("expected single attempt then degraded fallback on context cancel, got: %+v", res)
		}
	})
}
