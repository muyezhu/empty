package proxy_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/proxy"
)

func setupProxyTest(t *testing.T) (*proxy.SidecarProxy, *proxy.AdminHandler, *policy.Engine, *atomic.Int64) {
	t.Helper()
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	t.Cleanup(upstream.Close)

	eng := policy.NewEngine()
	if _, err := eng.Update(policy.PolicyBundle{
		Version:       1,
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-a": {
				AllowedMethods: []string{"tools/call", "sampling/createMessage", "model/invoke"},
				AllowedTools:   []string{"docs_search"},
				AllowedModels:  []string{"gemini-2.5-flash"},
				CrossTenantGrants: []policy.CrossTenantGrant{
					{
						TargetTenant: "tenant-b",
						AllowedTools: []string{"public_catalog"},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("Update policy failed: %v", err)
	}

	sp, err := proxy.NewSidecarProxy(proxy.Config{
		UpstreamURL: upstream.URL,
	}, eng)
	if err != nil {
		t.Fatalf("NewSidecarProxy failed: %v", err)
	}
	admin := proxy.NewAdminHandler(eng, nil, sp.Metrics())
	return sp, admin, eng, &upstreamHits
}

func TestSidecarInterceptsMCPToolAndModelCalls(t *testing.T) {
	sp, _, _, upstreamHits := setupProxyTest(t)

	// 1. Allowed same-tenant MCP JSON-RPC tools/call.
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"docs_search","arguments":{"q":"mcp"}}}`,
	))
	req.Header.Set("X-Tenant-ID", "tenant-a")
	rr := httptest.NewRecorder()
	sp.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for allowed tool call, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-Policy-Decision") != "allow" {
		t.Errorf("expected X-Policy-Decision=allow, got %q", rr.Header().Get("X-Policy-Decision"))
	}
	if upstreamHits.Load() != 1 {
		t.Errorf("expected upstream hit count 1, got %d", upstreamHits.Load())
	}

	// 2. Cross-tenant namespaced tool call WITHOUT grant must be denied locally (upstream NOT hit).
	reqDenied := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tenant-b:secret_export"}}`,
	))
	reqDenied.Header.Set("X-Tenant-ID", "tenant-a")
	rrDenied := httptest.NewRecorder()
	sp.ServeHTTP(rrDenied, reqDenied)

	if rrDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for cross-tenant denied tool, got %d: %s", rrDenied.Code, rrDenied.Body.String())
	}
	if upstreamHits.Load() != 1 {
		t.Errorf("denied request must not reach upstream; hits=%d", upstreamHits.Load())
	}
	var rpcErr map[string]any
	if err := json.Unmarshal(rrDenied.Body.Bytes(), &rpcErr); err != nil {
		t.Fatalf("expected JSON-RPC error response: %v", err)
	}
	if rpcErr["jsonrpc"] != "2.0" || rpcErr["error"] == nil {
		t.Fatalf("unexpected JSON-RPC error payload: %v", rpcErr)
	}

	// 3. Cross-tenant namespaced tool call WITH explicit grant must be allowed.
	reqGranted := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tenant-b:public_catalog"}}`,
	))
	reqGranted.Header.Set("X-Tenant-ID", "tenant-a")
	rrGranted := httptest.NewRecorder()
	sp.ServeHTTP(rrGranted, reqGranted)

	if rrGranted.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for granted cross-tenant tool, got %d: %s", rrGranted.Code, rrGranted.Body.String())
	}
	if upstreamHits.Load() != 2 {
		t.Errorf("expected upstream hit count 2, got %d", upstreamHits.Load())
	}

	// 4. JSON-RPC batch containing one allowed + one denied call must be denied (prevents batch bypass).
	reqBatch := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(
		`[{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"docs_search"}},{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"tenant-b:secret_export"}}]`,
	))
	reqBatch.Header.Set("X-Tenant-ID", "tenant-a")
	rrBatch := httptest.NewRecorder()
	sp.ServeHTTP(rrBatch, reqBatch)

	if rrBatch.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for batch with denied item, got %d", rrBatch.Code)
	}
	if upstreamHits.Load() != 2 {
		t.Errorf("denied batch must not reach upstream; hits=%d", upstreamHits.Load())
	}

	// 5. REST model invocation check.
	reqModel := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(
		`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`,
	))
	reqModel.Header.Set("X-Tenant-ID", "tenant-a")
	rrModel := httptest.NewRecorder()
	sp.ServeHTTP(rrModel, reqModel)

	if rrModel.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for allowed REST model call, got %d: %s", rrModel.Code, rrModel.Body.String())
	}
}

func TestHealthProbesAndMetrics(t *testing.T) {
	_, admin, _, _ := setupProxyTest(t)
	h := admin.Handler()

	for _, path := range []string{"/startupz", "/healthz", "/readyz"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Errorf("%s returned %d, want 200: %s", path, rr.Code, rr.Body.String())
		}
	}

	// Verify Prometheus metrics output.
	rrMetrics := httptest.NewRecorder()
	h.ServeHTTP(rrMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rrMetrics.Code != http.StatusOK {
		t.Fatalf("/metrics returned %d", rrMetrics.Code)
	}
	if !strings.Contains(rrMetrics.Body.String(), "mcp_sidecar_policy_version 1") {
		t.Errorf("expected policy version metric in /metrics output, got:\n%s", rrMetrics.Body.String())
	}

	// Verify graceful shutdown transitions probes to 503.
	admin.SetShuttingDown()
	for _, path := range []string{"/startupz", "/healthz", "/readyz"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("%s during shutdown returned %d, want 503", path, rr.Code)
		}
	}
}

func BenchmarkSidecarServeHTTPDeniedLocally(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	eng := policy.NewEngine()
	_, _ = eng.Update(policy.PolicyBundle{
		Version:       1,
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-a": {AllowedTools: []string{"docs_search"}},
		},
	})
	sp, _ := proxy.NewSidecarProxy(proxy.Config{UpstreamURL: upstream.URL}, eng)
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tenant-b:secret_tool"}}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
		req.Header.Set("X-Tenant-ID", "tenant-a")
		rr := httptest.NewRecorder()
		sp.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			b.Fatalf("expected 403, got %d", rr.Code)
		}
	}
}
