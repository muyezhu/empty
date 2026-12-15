package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/proxy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/registry"
	"github.com/muyezhu/mcp-policy-sidecar/internal/syncer"
)

// partitionTransport simulates network partitions between edge sidecars and the
// global MCP policy registry.
type partitionTransport struct {
	partitioned atomic.Bool
	base        http.RoundTripper
}

func (p *partitionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if p.partitioned.Load() {
		return nil, errors.New("simulated network partition: registry unreachable")
	}
	return p.base.RoundTrip(req)
}

type edgeNode struct {
	id         string
	engine     *policy.Engine
	syncer     *syncer.Syncer
	proxySrv   *httptest.Server
	adminSrv   *httptest.Server
	sidecar    *proxy.SidecarProxy
}

func TestEndToEndPolicySyncUnderSimulatedNetworkPartition(t *testing.T) {
	// 1. Start mock Global MCP Policy Registry with v1 policy.
	v1 := policy.PolicyBundle{
		Version:       1,
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-alpha": {
				AllowedMethods: []string{"tools/call", "sampling/createMessage"},
				AllowedTools:   []string{"alpha_query"},
				AllowedModels:  []string{"gemini-2.5-flash"},
			},
			"tenant-beta": {
				AllowedMethods: []string{"tools/call"},
				AllowedTools:   []string{"beta_report"},
			},
		},
	}
	reg, err := registry.NewServer(v1)
	if err != nil {
		t.Fatalf("registry.NewServer: %v", err)
	}
	regSrv := httptest.NewServer(reg.Handler())
	defer regSrv.Close()

	// 2. Start local upstream MCP worker.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"status":"executed"}}`))
	}))
	defer upstream.Close()

	// 3. Spin up 3 distributed edge sidecar nodes behind a controllable partition switch.
	netSwitch := &partitionTransport{base: http.DefaultTransport}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := make([]*edgeNode, 3)
	for i := range nodes {
		id := fmt.Sprintf("edge-node-%d", i+1)
		eng := policy.NewEngine()
		s := syncer.New(syncer.Config{
			RegistryURL:     regSrv.URL + "/v1/policies/bundle",
			NodeID:          id,
			PollInterval:    200 * time.Millisecond,
			RequestTimeout:  500 * time.Millisecond,
			MaxRetryBackoff: 500 * time.Millisecond,
			CachePath:       filepath.Join(t.TempDir(), id+".json"),
			HTTPClient:      &http.Client{Transport: netSwitch, Timeout: 500 * time.Millisecond},
		}, eng)
		go s.Run(ctx)

		sp, err := proxy.NewSidecarProxy(proxy.Config{UpstreamURL: upstream.URL}, eng)
		if err != nil {
			t.Fatalf("NewSidecarProxy(%s): %v", id, err)
		}
		admin := proxy.NewAdminHandler(eng, s, sp.Metrics())
		nodes[i] = &edgeNode{
			id:       id,
			engine:   eng,
			syncer:   s,
			proxySrv: httptest.NewServer(sp),
			adminSrv: httptest.NewServer(admin.Handler()),
			sidecar:  sp,
		}
		defer nodes[i].proxySrv.Close()
		defer nodes[i].adminSrv.Close()
	}

	// Wait for all 3 edge nodes to converge to v1 with complete policy parity.
	expectedV1Digest := reg.Bundle().Digest
	waitForAllNodes(t, nodes, 1, expectedV1Digest, 5*time.Second)

	// Verify health checks pass on all edge nodes (/startupz, /healthz, /readyz).
	for _, n := range nodes {
		assertHealthOK(t, n.adminSrv.URL, "synced")
	}

	// Verify cross-tenant call from tenant-alpha -> tenant-beta:beta_report is DENIED under v1.
	for _, n := range nodes {
		code := callMCPTool(t, n.proxySrv.URL, "tenant-alpha", "tenant-beta:beta_report")
		if code != http.StatusForbidden {
			t.Fatalf("[%s] expected 403 for cross-tenant call under v1, got %d", n.id, code)
		}
	}

	// 4. SIMULATE NETWORK PARTITION between global registry and all edge nodes.
	netSwitch.partitioned.Store(true)

	// Wait long enough for sync attempts to fail during partition.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allDegraded := true
		for _, n := range nodes {
			if n.syncer.Status().ConsecutiveFailures == 0 {
				allDegraded = false
				break
			}
		}
		if allDegraded {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// During partition:
	// - Zero central SPOF: all edge nodes MUST remain /healthz and /readyz 200 OK (with sync_state="degraded").
	// - Local enforcement MUST continue seamlessly using last-known-good v1 policy.
	for _, n := range nodes {
		assertHealthOK(t, n.adminSrv.URL, "degraded")
		if code := callMCPTool(t, n.proxySrv.URL, "tenant-alpha", "alpha_query"); code != http.StatusOK {
			t.Fatalf("[%s] allowed same-tenant call failed during partition: HTTP %d", n.id, code)
		}
		if code := callMCPTool(t, n.proxySrv.URL, "tenant-alpha", "tenant-beta:beta_report"); code != http.StatusForbidden {
			t.Fatalf("[%s] cross-tenant denial failed during partition: HTTP %d", n.id, code)
		}
	}

	// 5. Update global registry to v2 WHILE PARTITIONED (granting cross-tenant access).
	v2 := v1
	v2.Version = 2
	v2.UpdatedAt = time.Now().UTC()
	v2.Tenants = map[string]policy.TenantPolicy{
		"tenant-alpha": {
			AllowedMethods: []string{"tools/call", "sampling/createMessage"},
			AllowedTools:   []string{"alpha_query"},
			AllowedModels:  []string{"gemini-2.5-flash"},
			CrossTenantGrants: []policy.CrossTenantGrant{
				{
					TargetTenant: "tenant-beta",
					AllowedTools: []string{"beta_report"},
				},
			},
		},
		"tenant-beta": v1.Tenants["tenant-beta"],
	}
	if err := reg.SetBundle(v2); err != nil {
		t.Fatalf("SetBundle v2: %v", err)
	}
	expectedV2Digest := reg.Bundle().Digest

	// 6. HEAL NETWORK PARTITION and verify all edge nodes converge within <= 5 seconds.
	healStart := time.Now()
	netSwitch.partitioned.Store(false)
	waitForAllNodes(t, nodes, 2, expectedV2Digest, 5*time.Second)
	convergence := time.Since(healStart)
	t.Logf("All 3 edge nodes converged to policy v2 (digest=%s) in %v after partition recovery", expectedV2Digest[:12], convergence)
	if convergence > 5*time.Second {
		t.Fatalf("policy sync convergence %v exceeded 5s guardrail", convergence)
	}

	// Verify complete policy parity and newly granted cross-tenant call succeeds on all nodes.
	for _, n := range nodes {
		assertHealthOK(t, n.adminSrv.URL, "synced")
		if code := callMCPTool(t, n.proxySrv.URL, "tenant-alpha", "tenant-beta:beta_report"); code != http.StatusOK {
			t.Fatalf("[%s] expected 200 OK for cross-tenant call after v2 sync, got %d", n.id, code)
		}
	}
}

func TestEdgeValidationLatencyUnder2msAndMemoryUnder64MB(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	defer upstream.Close()

	eng := policy.NewEngine()
	if _, err := eng.Update(policy.PolicyBundle{
		Version:       1,
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-a": {
				AllowedMethods: []string{"tools/call", "sampling/createMessage"},
				AllowedTools:   []string{"docs_*", "sql_read"},
				AllowedModels:  []string{"gemini-2.5-*"},
				CrossTenantGrants: []policy.CrossTenantGrant{
					{TargetTenant: "tenant-b", AllowedTools: []string{"shared_lookup"}},
				},
			},
		},
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	sp, err := proxy.NewSidecarProxy(proxy.Config{UpstreamURL: upstream.URL}, eng)
	if err != nil {
		t.Fatalf("NewSidecarProxy: %v", err)
	}
	sidecarSrv := httptest.NewServer(sp)
	defer sidecarSrv.Close()

	const (
		workers  = 8
		perWork  = 150
		totalReq = workers * perWork
	)
	latenciesUs := make([]int64, totalReq)
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tenant-b:shared_lookup"}}`)

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 32,
		},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, totalReq)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWork; i++ {
				req, _ := http.NewRequest(http.MethodPost, sidecarSrv.URL+"/mcp", bytes.NewReader(payload))
				req.Header.Set("X-Tenant-ID", "tenant-a")
				resp, err := client.Do(req)
				if err != nil {
					errCh <- err
					return
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errCh <- fmt.Errorf("unexpected status %d", resp.StatusCode)
					return
				}
				us, err := strconv.ParseInt(resp.Header.Get("X-Validation-Latency-Us"), 10, 64)
				if err != nil {
					errCh <- fmt.Errorf("missing/invalid X-Validation-Latency-Us: %v", err)
					return
				}
				latenciesUs[workerID*perWork+i] = us
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("request failed during load test: %v", err)
	}

	sort.Slice(latenciesUs, func(i, j int) bool { return latenciesUs[i] < latenciesUs[j] })
	p50 := latenciesUs[int(float64(totalReq)*0.50)]
	p99 := latenciesUs[int(float64(totalReq)*0.99)]
	maxLat := latenciesUs[totalReq-1]

	t.Logf("Edge validation latency across %d requests: p50=%dus, p99=%dus, max=%dus", totalReq, p50, p99, maxLat)
	if p99 >= 2000 {
		t.Fatalf("p99 edge validation latency %dus exceeded 2ms (2000us) guardrail", p99)
	}

	// Verify memory footprint stays well below 64MB guardrail.
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	const maxMemBytes = 64 << 20 // 64 MiB
	t.Logf("Runtime memory after %d requests: HeapAlloc=%.2f MiB, HeapInuse=%.2f MiB",
		totalReq, float64(mem.HeapAlloc)/(1<<20), float64(mem.HeapInuse)/(1<<20))
	if mem.HeapAlloc >= maxMemBytes {
		t.Fatalf("HeapAlloc %d bytes exceeded 64MB guardrail", mem.HeapAlloc)
	}
}

func waitForAllNodes(t *testing.T, nodes []*edgeNode, wantVersion int64, wantDigest string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		allMatch := true
		for _, n := range nodes {
			snap := n.engine.Snapshot()
			if snap == nil || snap.Version != wantVersion || snap.Digest != wantDigest {
				allMatch = false
				break
			}
		}
		if allMatch {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, n := range nodes {
		snap := n.engine.Snapshot()
		t.Logf("[%s] snapshot=%+v syncStatus=%+v", n.id, snap, n.syncer.Status())
	}
	t.Fatalf("timed out waiting for all nodes to converge to version=%d digest=%s", wantVersion, wantDigest)
}

func assertHealthOK(t *testing.T, adminURL, wantSyncState string) {
	t.Helper()
	for _, ep := range []string{"/startupz", "/healthz", "/readyz"} {
		resp, err := http.Get(adminURL + ep)
		if err != nil {
			t.Fatalf("GET %s failed: %v", ep, err)
		}
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned %d (body=%v), want 200", ep, resp.StatusCode, body)
		}
		if ep == "/readyz" && wantSyncState != "" && body["sync_state"] != wantSyncState {
			t.Fatalf("GET /readyz sync_state=%v, want %q", body["sync_state"], wantSyncState)
		}
	}
}

func callMCPTool(t *testing.T, proxyURL, callerTenant, toolName string) int {
	t.Helper()
	payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q}}`, toolName)
	req, err := http.NewRequest(http.MethodPost, proxyURL+"/mcp", bytes.NewBufferString(payload))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Tenant-ID", callerTenant)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	resp.Body.Close()
	return resp.StatusCode
}
