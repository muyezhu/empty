package middleware

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/policy"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/resilience"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (brokenReader) Close() error             { return nil }

func newTestInterceptor(t *testing.T, upstreamURL string, mutate func(*config.Config)) (*Interceptor, *policy.Engine, *telemetry.Collector) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.UpstreamURL = upstreamURL
	cfg.MaxPayloadBytes = 128
	cfg.RateLimit = config.RateLimitConfig{RequestsPerSecond: 1000, Burst: 100}
	if mutate != nil {
		mutate(&cfg)
	}
	enforcer := residency.NewEnforcer(cfg.Region, cfg.AllowedRegions, cfg.DataResidency)
	collector := telemetry.NewCollector(enforcer, 200)
	engine := policy.NewEngine(enforcer, collector, nil)
	limiter := resilience.NewRateLimiter(cfg.RateLimit)
	breaker := resilience.NewCircuitBreaker(cfg.CircuitBreaker)
	exec := resilience.NewExecutor(&http.Client{Timeout: time.Second}, cfg.Retry, breaker, cfg.FallbackURL, collector)
	return NewInterceptor(cfg, engine, limiter, exec, collector), engine, collector
}

func TestInterceptorSuccessAndFailurePaths(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Path", r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"result":"ok"}`))
	}))
	defer upstream.Close()

	ic, engine, col := newTestInterceptor(t, upstream.URL, nil)
	_, err := engine.UpsertPolicy(policy.Policy{
		ID:           "p-block-shell",
		Name:         "Block Shell",
		TenantID:     "*",
		Enabled:      true,
		Priority:     10,
		BlockedTools: []string{"shell_exec"},
	})
	if err != nil {
		t.Fatalf("unexpected upsert error: %v", err)
	}

	// 1. Transparent backward-compatible allow
	req := httptest.NewRequest(http.MethodPost, "/v1/agent?mode=sync", bytes.NewBufferString(`{"tool":"search"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ic.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Header().Get("X-Backend-Path") != "/v1/agent?mode=sync" || rec.Header().Get("X-Governance-Decision") != "ALLOW" {
		t.Fatalf("expected transparent 201 passthrough, got code=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}

	// 2. Policy denial
	reqDeny := httptest.NewRequest(http.MethodPost, "/v1/agent", bytes.NewBufferString(`{"tool":"shell_exec"}`))
	reqDeny.Header.Set("Content-Type", "application/json")
	recDeny := httptest.NewRecorder()
	ic.ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden || recDeny.Header().Get("X-Governance-Policy-ID") != "p-block-shell" {
		t.Fatalf("expected 403 policy denial, got code=%d body=%s", recDeny.Code, recDeny.Body.String())
	}

	// 3. Oversized payload rejected with 413
	bigBody := strings.Repeat("a", 256)
	reqBig := httptest.NewRequest(http.MethodPost, "/v1/agent", bytes.NewBufferString(bigBody))
	recBig := httptest.NewRecorder()
	ic.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized payload, got %d", recBig.Code)
	}

	// 4. Body read error rejected with 400
	reqBroken := httptest.NewRequest(http.MethodPost, "/v1/agent", nil)
	reqBroken.Body = brokenReader{}
	recBroken := httptest.NewRecorder()
	ic.ServeHTTP(recBroken, reqBroken)
	if recBroken.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for body read error, got %d", recBroken.Code)
	}

	// 5. Rate-limit exceeded returns 429
	icLimited, _, _ := newTestInterceptor(t, upstream.URL, func(c *config.Config) {
		c.RateLimit = config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1}
	})
	rec1 := httptest.NewRecorder()
	icLimited.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	rec2 := httptest.NewRecorder()
	icLimited.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if rec1.Code != http.StatusCreated || rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected first 201 and second 429, got %d and %d", rec1.Code, rec2.Code)
	}

	// 6. Panic recovery ensures zero unhandled operational errors
	icPanic := &Interceptor{
		cfg:       config.DefaultConfig(),
		collector: col,
		// nil limiter intentionally triggers a panic inside ServeHTTP
	}
	recPanic := httptest.NewRecorder()
	icPanic.ServeHTTP(recPanic, httptest.NewRequest(http.MethodGet, "/v1/panic", nil))
	if recPanic.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after panic recovery, got %d", recPanic.Code)
	}
	if col.Snapshot().RecoveredPanics != 1 || col.Snapshot().UnhandledErrors != 0 {
		t.Fatalf("expected 1 recovered panic and 0 unhandled errors, got %+v", col.Snapshot())
	}
}
