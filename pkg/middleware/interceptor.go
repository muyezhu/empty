package middleware

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/policy"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/resilience"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

// Interceptor is the transparent HTTP data-plane middleware that intercepts,
// validates, rate-limits, audits, and resiliently proxies all agent traffic
// while maintaining full backward compatibility with existing API contracts.
type Interceptor struct {
	cfg       config.Config
	engine    *policy.Engine
	limiter   *resilience.RateLimiter
	executor  *resilience.Executor
	collector *telemetry.Collector
	upstream  string
}

// NewInterceptor builds a configured HTTP Interceptor.
func NewInterceptor(
	cfg config.Config,
	engine *policy.Engine,
	limiter *resilience.RateLimiter,
	executor *resilience.Executor,
	collector *telemetry.Collector,
) *Interceptor {
	return &Interceptor{
		cfg:       cfg,
		engine:    engine,
		limiter:   limiter,
		executor:  executor,
		collector: collector,
		upstream:  strings.TrimRight(cfg.UpstreamURL, "/"),
	}
}

// ServeHTTP intercepts every request, validates payloads and governance policies
// prior to backend execution, emits real-time telemetry/audit logs, and proxies
// transparently with automated retry and fallback.
func (i *Interceptor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	interceptStart := time.Now()
	tenantID := r.Header.Get("X-Tenant-ID")
	if strings.TrimSpace(tenantID) == "" {
		tenantID = "default"
	}
	region := r.Header.Get("X-Agent-Region")
	if strings.TrimSpace(region) == "" {
		region = i.cfg.Region
	}

	defer func() {
		if rec := recover(); rec != nil {
			i.collector.RecordPanicRecovered()
			_ = i.collector.Emit(telemetry.AuditEvent{
				Type:     telemetry.EventPanicRecovered,
				TenantID: tenantID,
				Region:   region,
				Action:   r.Method + " " + r.URL.Path,
				Outcome:  "RECOVERED",
				Reason:   fmt.Sprintf("recovered panic: %v", rec),
			})
			writeJSONError(w, http.StatusServiceUnavailable, "control plane recovered from an internal error")
		}
	}()

	// 1. Rate-limit check prior to body read or upstream execution.
	if !i.limiter.Allow() {
		elapsed := time.Since(interceptStart)
		i.collector.RecordRateLimited()
		i.collector.RecordRequest(false, elapsed)
		_ = i.collector.Emit(telemetry.AuditEvent{
			Type:          telemetry.EventRateLimited,
			TenantID:      tenantID,
			Region:        region,
			Action:        r.Method + " " + r.URL.Path,
			Outcome:       "RATE_LIMITED",
			Reason:        "global rate limit exceeded",
			LatencyMicros: elapsed.Microseconds(),
		})
		w.Header().Set("X-Governance-Decision", "RATE_LIMITED")
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusTooManyRequests, "rate limit exceeded by fleet governance control plane")
		return
	}

	// 2. Bounded payload interception (protects backend from oversized payloads).
	var payload []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, i.cfg.MaxPayloadBytes+1)
		var err error
		payload, err = io.ReadAll(limited)
		if err != nil {
			elapsed := time.Since(interceptStart)
			i.collector.RecordRequest(false, elapsed)
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("failed to read request payload: %v", err))
			return
		}
		if int64(len(payload)) > i.cfg.MaxPayloadBytes {
			elapsed := time.Since(interceptStart)
			i.collector.RecordRequest(false, elapsed)
			_ = i.collector.Emit(telemetry.AuditEvent{
				Type:          telemetry.EventPolicyDecision,
				TenantID:      tenantID,
				Region:        region,
				Action:        r.Method + " " + r.URL.Path,
				Outcome:       "DENY",
				Reason:        fmt.Sprintf("request payload exceeds maximum allowed size of %d bytes", i.cfg.MaxPayloadBytes),
				LatencyMicros: elapsed.Microseconds(),
			})
			w.Header().Set("X-Governance-Decision", "DENY")
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request payload exceeds configured governance limit")
			return
		}
	}

	// 3. Policy and payload validation before passing execution control to backend.
	decision := i.engine.Evaluate(policy.RequestContext{
		TenantID:    tenantID,
		AgentID:     r.Header.Get("X-Agent-ID"),
		Region:      region,
		Method:      r.Method,
		Path:        r.URL.Path,
		Headers:     r.Header,
		Payload:     payload,
		ContentType: r.Header.Get("Content-Type"),
	})

	interceptionLatency := time.Since(interceptStart)
	i.collector.RecordRequest(decision.Allowed, interceptionLatency)

	w.Header().Set("X-Governance-Region", i.cfg.Region)
	w.Header().Set("X-Governance-Latency-Us", fmt.Sprintf("%d", interceptionLatency.Microseconds()))

	if !decision.Allowed {
		w.Header().Set("X-Governance-Decision", "DENY")
		if decision.PolicyID != "" {
			w.Header().Set("X-Governance-Policy-ID", decision.PolicyID)
		}
		writeJSONError(w, http.StatusForbidden, decision.Reason)
		return
	}

	w.Header().Set("X-Governance-Decision", "ALLOW")

	// 4. Transparent upstream execution with automated retries, circuit breaking, and fallback.
	pathAndQuery := r.URL.RequestURI()
	targetURL := i.upstream + pathAndQuery
	res := i.executor.Do(r.Context(), tenantID, region, r.Method, targetURL, pathAndQuery, r.Header, payload)

	for k, vals := range res.Headers {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(res.Body)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":  msg,
		"status": status,
	})
}
