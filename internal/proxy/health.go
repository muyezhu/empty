package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sync/atomic"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/syncer"
)

// AdminHandler exposes Kubernetes (GKE Autopilot) and Cloud Run health probes
// (/startupz, /healthz, /readyz) and lightweight Prometheus metrics (/metrics).
type AdminHandler struct {
	engine       *policy.Engine
	syncer       *syncer.Syncer
	metrics      *Metrics
	shuttingDown atomic.Bool
}

// NewAdminHandler creates an AdminHandler wired to the policy engine, syncer,
// and proxy metrics.
func NewAdminHandler(engine *policy.Engine, s *syncer.Syncer, m *Metrics) *AdminHandler {
	return &AdminHandler{
		engine:  engine,
		syncer:  s,
		metrics: m,
	}
}

// SetShuttingDown transitions health/readiness probes to draining (HTTP 503).
func (a *AdminHandler) SetShuttingDown() {
	a.shuttingDown.Store(true)
}

// Handler returns an http.Handler with /startupz, /healthz, /readyz, and /metrics.
func (a *AdminHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/startupz", a.handleStartup)
	mux.HandleFunc("/healthz", a.handleHealth)
	mux.HandleFunc("/readyz", a.handleReady)
	mux.HandleFunc("/metrics", a.handleMetrics)
	return mux
}

// handleStartup returns 200 OK once at least one valid policy snapshot is loaded
// (either from the global registry or local fallback cache).
func (a *AdminHandler) handleStartup(w http.ResponseWriter, _ *http.Request) {
	if a.shuttingDown.Load() || !a.engine.HasPolicy() {
		writeProbeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "starting",
			"ready":  false,
		})
		return
	}
	snap := a.engine.Snapshot()
	writeProbeJSON(w, http.StatusOK, map[string]any{
		"status":         "started",
		"policy_version": snap.Version,
		"policy_digest":  snap.Digest,
	})
}

// handleHealth is the liveness probe for GKE Autopilot and Cloud Run.
func (a *AdminHandler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if a.shuttingDown.Load() {
		writeProbeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "shutting_down",
		})
		return
	}
	writeProbeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

// handleReady is the readiness probe. Crucially, to ensure zero central control
// plane single-point-of-failure, the sidecar remains ready (HTTP 200) during
// registry network partitions as long as a valid last-known-good policy snapshot
// is active, while reporting sync_state="degraded" for observability.
func (a *AdminHandler) handleReady(w http.ResponseWriter, _ *http.Request) {
	if a.shuttingDown.Load() {
		writeProbeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "draining",
		})
		return
	}
	snap := a.engine.Snapshot()
	if snap == nil {
		writeProbeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready",
			"reason": "no policy snapshot loaded",
		})
		return
	}
	var st syncer.Status
	if a.syncer != nil {
		st = a.syncer.Status()
	}
	writeProbeJSON(w, http.StatusOK, map[string]any{
		"status":               "ready",
		"sync_state":           st.State,
		"policy_version":       snap.Version,
		"policy_digest":        snap.Digest,
		"consecutive_failures": st.ConsecutiveFailures,
	})
}

func (a *AdminHandler) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	var version int64
	if snap := a.engine.Snapshot(); snap != nil {
		version = snap.Version
	}

	var syncFailures, totalSyncs int64
	if a.syncer != nil {
		st := a.syncer.Status()
		syncFailures = st.TotalFailures
		totalSyncs = st.TotalSyncs
	}

	var reqTotal, allowTotal, denyTotal, lastLatUs, maxLatUs int64
	if a.metrics != nil {
		reqTotal = a.metrics.RequestsTotal.Load()
		allowTotal = a.metrics.AllowedTotal.Load()
		denyTotal = a.metrics.DeniedTotal.Load()
		lastLatUs = a.metrics.LastLatencyUs.Load()
		maxLatUs = a.metrics.MaxLatencyUs.Load()
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "# HELP mcp_sidecar_requests_total Total requests intercepted by the sidecar.\n")
	fmt.Fprintf(w, "# TYPE mcp_sidecar_requests_total counter\n")
	fmt.Fprintf(w, "mcp_sidecar_requests_total %d\n", reqTotal)
	fmt.Fprintf(w, "mcp_sidecar_requests_allowed_total %d\n", allowTotal)
	fmt.Fprintf(w, "mcp_sidecar_requests_denied_total %d\n", denyTotal)
	fmt.Fprintf(w, "mcp_sidecar_validation_latency_last_us %d\n", lastLatUs)
	fmt.Fprintf(w, "mcp_sidecar_validation_latency_max_us %d\n", maxLatUs)
	fmt.Fprintf(w, "mcp_sidecar_policy_version %d\n", version)
	fmt.Fprintf(w, "mcp_sidecar_policy_sync_success_total %d\n", totalSyncs)
	fmt.Fprintf(w, "mcp_sidecar_policy_sync_failures_total %d\n", syncFailures)
	fmt.Fprintf(w, "mcp_sidecar_memory_alloc_bytes %d\n", mem.Alloc)
	fmt.Fprintf(w, "mcp_sidecar_memory_sys_bytes %d\n", mem.Sys)
}

func writeProbeJSON(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
