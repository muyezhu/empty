package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/controlplane"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/policy"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

func policyConfigForLoad(i int) policy.Policy {
	return policy.Policy{
		ID:              fmt.Sprintf("pol-load-%02d", i),
		Name:            fmt.Sprintf("Enterprise Guardrail %02d", i),
		TenantID:        "*",
		Enabled:         true,
		Priority:        100 - i,
		AllowedRegions:  []string{"us-central1", "us-east1"},
		MaxPayloadBytes: 65536,
		BlockedTools:    []string{"shell_exec", "drop_table"},
		BlockedPatterns: []string{"exfiltrate_secret", "bypass_audit"},
		AllowedModels:   []string{"gemini-2.5-pro", "gemini-2.5-flash"},
	}
}

func TestEndToEndControlPlaneLifecycleAndFailureHandling(t *testing.T) {
	// 1. Pre-runtime validation rejects invalid config
	invalidCfg := config.DefaultConfig()
	invalidCfg.UpstreamURL = ""
	if _, err := controlplane.New(invalidCfg); err == nil {
		t.Fatal("expected controlplane.New to fail with invalid configuration")
	}

	// 2. Spin up primary and secondary mock agent backends
	var primaryMode atomic.Int32 // 0=healthy, 1=429 rate-limited, 2=503 error
	primaryUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch primaryMode.Load() {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Backend-Contract", "v1-compat")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer primaryUpstream.Close()

	var secondaryHealthy atomic.Bool
	secondaryHealthy.Store(true)
	secondaryUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !secondaryHealthy.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","served_by":"fallback-cluster"}`))
	}))
	defer secondaryUpstream.Close()

	cfg := config.DefaultConfig()
	cfg.UpstreamURL = primaryUpstream.URL
	cfg.FallbackURL = secondaryUpstream.URL
	cfg.Retry = config.RetryConfig{
		MaxRetries:  1,
		BaseBackoff: time.Millisecond,
		MaxBackoff:  2 * time.Millisecond,
	}
	cfg.CircuitBreaker = config.CircuitBreakerConfig{
		FailureThreshold: 2,
		RecoveryTimeout:  50 * time.Millisecond,
	}

	cp, err := controlplane.New(cfg)
	if err != nil {
		t.Fatalf("failed to create control plane: %v", err)
	}

	dataServer := httptest.NewServer(cp.Interceptor)
	defer dataServer.Close()
	adminServer := httptest.NewServer(cp.AdminServer)
	defer adminServer.Close()

	// 3. Enterprise Admin creates a global policy via Admin REST API -> immediate enforcement
	polPayload := `{"id":"pol-enterprise","name":"Enterprise Tool Guard","tenant_id":"*","enabled":true,"priority":100,"blocked_tools":["delete_cluster"],"allowed_models":["gemini-2.5-pro"]}`
	resp, err := http.Post(adminServer.URL+"/api/v1/policies", "application/json", bytes.NewBufferString(polPayload))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("failed to create policy via admin API: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 4. Developer executes compliant workflow -> backward-compatible passthrough
	validReqBody := `{"model":"gemini-2.5-pro","tool":"query_bigquery","query":"SELECT 1"}`
	resp, err = http.Post(dataServer.URL+"/v1/agents/execute", "application/json", bytes.NewBufferString(validReqBody))
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend-Contract") != "v1-compat" || string(gotBody) != validReqBody {
		t.Fatalf("expected transparent passthrough, got status=%d body=%s", resp.StatusCode, string(gotBody))
	}

	// 5. Blocked tool is intercepted and rejected before reaching backend
	blockedReqBody := `{"model":"gemini-2.5-pro","tool":"delete_cluster"}`
	resp, err = http.Post(dataServer.URL+"/v1/agents/execute", "application/json", bytes.NewBufferString(blockedReqBody))
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for blocked tool, got %d", resp.StatusCode)
	}

	// 6. Primary returns 429 rate limit -> automated retry + fallback to secondary upstream
	primaryMode.Store(1)
	resp, err = http.Post(dataServer.URL+"/v1/agents/execute", "application/json", bytes.NewBufferString(validReqBody))
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	fbBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Governance-Fallback") != "secondary-upstream" {
		t.Fatalf("expected secondary-upstream fallback on 429, got status=%d headers=%v body=%s", resp.StatusCode, resp.Header, string(fbBody))
	}

	// 7. Both primary (503) and secondary (502) fail -> graceful degradation JSON response
	primaryMode.Store(2)
	secondaryHealthy.Store(false)
	resp, err = http.Post(dataServer.URL+"/v1/agents/execute", "application/json", bytes.NewBufferString(validReqBody))
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	degBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Governance-Fallback") != "graceful-degradation" {
		t.Fatalf("expected graceful-degradation fallback, got status=%d headers=%v body=%s", resp.StatusCode, resp.Header, string(degBody))
	}

	// 8. Verify telemetry via Admin API: 100% compliance coverage, 0 unhandled errors, <5ms p99 latency
	telResp, err := http.Get(adminServer.URL + "/api/v1/telemetry")
	if err != nil {
		t.Fatalf("failed to fetch telemetry: %v", err)
	}
	var snap telemetry.Snapshot
	if err := json.NewDecoder(telResp.Body).Decode(&snap); err != nil {
		t.Fatalf("failed to decode telemetry: %v", err)
	}
	telResp.Body.Close()

	if snap.UnhandledErrors != 0 {
		t.Fatalf("expected 0 unhandled errors, got %d", snap.UnhandledErrors)
	}
	if snap.ComplianceCoveragePct != 100.0 {
		t.Fatalf("expected 100%% compliance coverage, got %.2f%%", snap.ComplianceCoveragePct)
	}
	if snap.InterceptionP99Micros >= 5000 {
		t.Fatalf("interception p99 latency %dµs exceeded 5000µs budget", snap.InterceptionP99Micros)
	}
	if snap.FallbackRequests < 2 {
		t.Fatalf("expected at least 2 fallback events, got %d", snap.FallbackRequests)
	}
}

func TestPeakLoadSub5msInterceptionOverhead(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	cfg := config.DefaultConfig()
	cfg.UpstreamURL = upstream.URL
	cfg.RateLimit = config.RateLimitConfig{RequestsPerSecond: 100000, Burst: 10000}

	cp, err := controlplane.New(cfg)
	if err != nil {
		t.Fatalf("controlplane.New failed: %v", err)
	}

	// Load 10 active enterprise policies to simulate realistic production policy evaluation
	for i := 0; i < 10; i++ {
		_, err := cp.Engine.UpsertPolicy(policyConfigForLoad(i))
		if err != nil {
			t.Fatalf("upsert policy %d failed: %v", i, err)
		}
	}

	payload := []byte(`{"model":"gemini-2.5-pro","tool":"search_docs","prompt":"generate quarterly summary"}`)
	const workers = 16
	const reqsPerWorker = 100

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < reqsPerWorker; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/agents/run", bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Tenant-ID", "enterprise-tenant")
				rec := httptest.NewRecorder()
				cp.Interceptor.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("unexpected status %d", rec.Code)
				}
			}
		}()
	}
	wg.Wait()

	snap := cp.Collector.Snapshot()
	t.Logf("Peak load (%d requests across %d workers): p50=%dµs p95=%dµs p99=%dµs max=%dµs",
		snap.TotalRequests, workers, snap.InterceptionP50Micros, snap.InterceptionP95Micros, snap.InterceptionP99Micros, snap.InterceptionMaxMicros)

	if snap.InterceptionP99Micros >= 5000 {
		t.Fatalf("p99 interception latency %dµs exceeded 5ms (5000µs) constraint", snap.InterceptionP99Micros)
	}
}

func BenchmarkInterceptionOverhead(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := config.DefaultConfig()
	cfg.UpstreamURL = upstream.URL
	cfg.RateLimit = config.RateLimitConfig{RequestsPerSecond: 1000000, Burst: 1000000}

	cp, err := controlplane.New(cfg)
	if err != nil {
		b.Fatalf("controlplane.New failed: %v", err)
	}
	for i := 0; i < 10; i++ {
		_, _ = cp.Engine.UpsertPolicy(policyConfigForLoad(i))
	}

	payload := []byte(`{"model":"gemini-2.5-pro","tool":"search_docs","prompt":"benchmark payload"}`)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, "/v1/agents/run", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Tenant-ID", "bench-tenant")
			rec := httptest.NewRecorder()
			cp.Interceptor.ServeHTTP(rec, req)
		}
	})
	b.StopTimer()

	snap := cp.Collector.Snapshot()
	b.ReportMetric(float64(snap.InterceptionP99Micros), "p99_intercept_us")
	if snap.InterceptionP99Micros >= 5000 {
		b.Fatalf("benchmark p99 interception latency %dµs exceeded 5ms budget", snap.InterceptionP99Micros)
	}
}
