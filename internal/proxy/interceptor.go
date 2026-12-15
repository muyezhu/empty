package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
)

const (
	defaultMaxInspectBytes = 1 << 20 // 1 MiB body inspection cap to protect 64MB memory budget
)

// Config configures the local MCP sidecar intercepting proxy.
type Config struct {
	UpstreamURL     string
	MaxInspectBytes int64
	Transport       http.RoundTripper
}

// Metrics tracks lightweight, lock-free operational counters for the sidecar.
type Metrics struct {
	RequestsTotal     atomic.Int64
	AllowedTotal      atomic.Int64
	DeniedTotal       atomic.Int64
	LastLatencyUs     atomic.Int64
	MaxLatencyUs      atomic.Int64
	TotalLatencyUs    atomic.Int64
}

// SidecarProxy intercepts incoming MCP JSON-RPC 2.0 tool/model calls and REST
// model/tool calls, enforces local cross-tenant policies, and forwards allowed
// traffic to the local upstream worker.
type SidecarProxy struct {
	engine          *policy.Engine
	upstream        *httputil.ReverseProxy
	maxInspectBytes int64
	metrics         *Metrics
}

// NewSidecarProxy constructs a SidecarProxy backed by the given policy Engine.
func NewSidecarProxy(cfg Config, engine *policy.Engine) (*SidecarProxy, error) {
	if cfg.UpstreamURL == "" {
		return nil, errors.New("upstream URL is required")
	}
	target, err := url.Parse(cfg.UpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("parse upstream URL: %w", err)
	}
	maxInspect := cfg.MaxInspectBytes
	if maxInspect <= 0 {
		maxInspect = defaultMaxInspectBytes
	}

	rp := httputil.NewSingleHostReverseProxy(target)
	if cfg.Transport != nil {
		rp.Transport = cfg.Transport
	} else {
		rp.Transport = &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     60 * time.Second,
		}
	}

	return &SidecarProxy{
		engine:          engine,
		upstream:        rp,
		maxInspectBytes: maxInspect,
		metrics:         &Metrics{},
	}, nil
}

// Metrics returns the sidecar's live atomic metrics counters.
func (p *SidecarProxy) Metrics() *Metrics {
	return p.metrics
}

// ServeHTTP intercepts every request, extracts MCP tool/model context, evaluates
// local policy, and either rejects locally or forwards to upstream.
func (p *SidecarProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.metrics.RequestsTotal.Add(1)

	// Read bounded body for inspection (if present).
	var body []byte
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		if r.ContentLength > p.maxInspectBytes {
			p.metrics.DeniedTotal.Add(1)
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request payload exceeds sidecar inspection limit", nil, false)
			return
		}
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, p.maxInspectBytes+1))
		_ = r.Body.Close()
		if err != nil {
			p.metrics.DeniedTotal.Add(1)
			writeJSONError(w, http.StatusBadRequest, "failed to read request body", nil, false)
			return
		}
		if int64(len(body)) > p.maxInspectBytes {
			p.metrics.DeniedTotal.Add(1)
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request payload exceeds sidecar inspection limit", nil, false)
			return
		}
		// Restore body so ReverseProxy forwards the exact payload to upstream.
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}

	contexts, isJSONRPC, firstID, parseErr := extractRequestContexts(r, body)
	if parseErr != nil {
		p.metrics.DeniedTotal.Add(1)
		writeJSONError(w, http.StatusBadRequest, parseErr.Error(), firstID, isJSONRPC)
		return
	}

	var (
		totalLatency time.Duration
		lastDecision policy.Decision
	)
	for _, rc := range contexts {
		dec := p.engine.Evaluate(rc)
		totalLatency += dec.Latency
		lastDecision = dec
		if !dec.Allowed {
			p.recordLatency(totalLatency)
			p.metrics.DeniedTotal.Add(1)
			setDecisionHeaders(w.Header(), dec, totalLatency)
			writeJSONError(w, http.StatusForbidden, dec.Reason, firstID, isJSONRPC)
			return
		}
	}

	p.recordLatency(totalLatency)
	p.metrics.AllowedTotal.Add(1)

	// Propagate policy decision metadata to both upstream and caller.
	setDecisionHeaders(r.Header, lastDecision, totalLatency)
	setDecisionHeaders(w.Header(), lastDecision, totalLatency)

	p.upstream.ServeHTTP(w, r)
}

func (p *SidecarProxy) recordLatency(d time.Duration) {
	us := d.Microseconds()
	p.metrics.LastLatencyUs.Store(us)
	p.metrics.TotalLatencyUs.Add(us)
	for {
		cur := p.metrics.MaxLatencyUs.Load()
		if us <= cur || p.metrics.MaxLatencyUs.CompareAndSwap(cur, us) {
			break
		}
	}
}

func setDecisionHeaders(h http.Header, dec policy.Decision, latency time.Duration) {
	h.Set("X-Policy-Decision", string(dec.Action))
	h.Set("X-Policy-Version", strconv.FormatInt(dec.PolicyVersion, 10))
	if dec.PolicyDigest != "" {
		h.Set("X-Policy-Digest", dec.PolicyDigest)
	}
	h.Set("X-Validation-Latency-Us", strconv.FormatInt(latency.Microseconds(), 10))
}

type jsonRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpParams struct {
	Name  string `json:"name,omitempty"`  // tools/call, prompts/get
	URI   string `json:"uri,omitempty"`   // resources/read
	Model string `json:"model,omitempty"` // sampling/createMessage or model calls
	ModelPreferences *struct {
		Hints []struct {
			Name string `json:"name"`
		} `json:"hints"`
	} `json:"modelPreferences,omitempty"`
	Meta *struct {
		TenantID       string `json:"tenant_id,omitempty"`
		TargetTenantID string `json:"target_tenant_id,omitempty"`
	} `json:"_meta,omitempty"`
}

type restModelPayload struct {
	Model          string `json:"model,omitempty"`
	Tool           string `json:"tool,omitempty"`
	TenantID       string `json:"tenant_id,omitempty"`
	TargetTenantID string `json:"target_tenant_id,omitempty"`
}

// extractRequestContexts parses MCP JSON-RPC 2.0 (single or batch) or REST
// tool/model requests into one or more policy.RequestContext entries.
func extractRequestContexts(r *http.Request, body []byte) ([]policy.RequestContext, bool, json.RawMessage, error) {
	headerCaller := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	headerTarget := strings.TrimSpace(r.Header.Get("X-Target-Tenant-ID"))
	payloadLen := int64(len(body))

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		// Handle JSON-RPC 2.0 batch requests safely (validate every item).
		if trimmed[0] == '[' {
			var batch []jsonRPCEnvelope
			if err := json.Unmarshal(trimmed, &batch); err != nil {
				return nil, true, nil, fmt.Errorf("invalid JSON-RPC batch payload: %w", err)
			}
			if len(batch) == 0 {
				return nil, true, nil, errors.New("empty JSON-RPC batch payload")
			}
			ctxs := make([]policy.RequestContext, 0, len(batch))
			for _, item := range batch {
				rc := buildJSONRPCContext(item, headerCaller, headerTarget, payloadLen)
				ctxs = append(ctxs, rc)
			}
			return ctxs, true, batch[0].ID, nil
		}

		// Handle single JSON object (JSON-RPC 2.0 or REST model/tool call).
		if trimmed[0] == '{' {
			var env jsonRPCEnvelope
			if err := json.Unmarshal(trimmed, &env); err == nil && (env.JSONRPC == "2.0" || env.Method != "") {
				rc := buildJSONRPCContext(env, headerCaller, headerTarget, payloadLen)
				return []policy.RequestContext{rc}, true, env.ID, nil
			}

			var rest restModelPayload
			if err := json.Unmarshal(trimmed, &rest); err != nil {
				return nil, false, nil, fmt.Errorf("invalid JSON request payload: %w", err)
			}
			caller := firstNonEmpty(headerCaller, rest.TenantID)
			target := firstNonEmpty(headerTarget, rest.TargetTenantID)
			toolName := rest.Tool
			modelName := rest.Model
			if nsTarget, stripped := splitTenantNamespace(toolName); nsTarget != "" {
				if target == "" {
					target = nsTarget
				}
				toolName = stripped
			}
			if nsTarget, stripped := splitTenantNamespace(modelName); nsTarget != "" {
				if target == "" {
					target = nsTarget
				}
				modelName = stripped
			}
			return []policy.RequestContext{{
				CallerTenantID: caller,
				TargetTenantID: target,
				Method:         inferRESTMethod(r.URL.Path, toolName, modelName),
				ToolName:       toolName,
				ModelName:      modelName,
				PayloadBytes:   payloadLen,
			}}, false, nil, nil
		}
	}

	// Fallback for header/path-only requests (e.g., GET /v1/models/<name>).
	toolName := strings.TrimSpace(r.Header.Get("X-MCP-Tool"))
	modelName := strings.TrimSpace(r.Header.Get("X-MCP-Model"))
	if modelName == "" && strings.HasPrefix(r.URL.Path, "/v1/models/") {
		modelName = strings.TrimPrefix(r.URL.Path, "/v1/models/")
	}
	if toolName == "" && strings.HasPrefix(r.URL.Path, "/v1/tools/") {
		toolName = strings.TrimPrefix(r.URL.Path, "/v1/tools/")
	}
	if nsTarget, stripped := splitTenantNamespace(toolName); nsTarget != "" {
		if headerTarget == "" {
			headerTarget = nsTarget
		}
		toolName = stripped
	}
	if nsTarget, stripped := splitTenantNamespace(modelName); nsTarget != "" {
		if headerTarget == "" {
			headerTarget = nsTarget
		}
		modelName = stripped
	}
	return []policy.RequestContext{{
		CallerTenantID: headerCaller,
		TargetTenantID: headerTarget,
		Method:         inferRESTMethod(r.URL.Path, toolName, modelName),
		ToolName:       toolName,
		ModelName:      modelName,
		PayloadBytes:   payloadLen,
	}}, false, nil, nil
}

func buildJSONRPCContext(env jsonRPCEnvelope, headerCaller, headerTarget string, payloadLen int64) policy.RequestContext {
	var params mcpParams
	if len(env.Params) > 0 {
		_ = json.Unmarshal(env.Params, &params)
	}

	caller := headerCaller
	target := headerTarget
	if params.Meta != nil {
		caller = firstNonEmpty(caller, params.Meta.TenantID)
		target = firstNonEmpty(target, params.Meta.TargetTenantID)
	}

	var toolName, modelName string
	switch env.Method {
	case "tools/call":
		toolName = params.Name
	case "sampling/createMessage", "model/invoke":
		modelName = params.Model
		if modelName == "" && params.ModelPreferences != nil && len(params.ModelPreferences.Hints) > 0 {
			modelName = params.ModelPreferences.Hints[0].Name
		}
	default:
		if params.Name != "" && strings.HasPrefix(env.Method, "tools/") {
			toolName = params.Name
		}
		if params.Model != "" {
			modelName = params.Model
		}
	}

	if nsTarget, stripped := splitTenantNamespace(toolName); nsTarget != "" {
		if target == "" {
			target = nsTarget
		}
		toolName = stripped
	}
	if nsTarget, stripped := splitTenantNamespace(modelName); nsTarget != "" {
		if target == "" {
			target = nsTarget
		}
		modelName = stripped
	}

	return policy.RequestContext{
		CallerTenantID: caller,
		TargetTenantID: target,
		Method:         env.Method,
		ToolName:       toolName,
		ModelName:      modelName,
		PayloadBytes:   payloadLen,
	}
}

// splitTenantNamespace splits a namespaced identifier like "tenant-b:billing_tool"
// into ("tenant-b", "billing_tool"). Returns ("", resource) if not namespaced.
func splitTenantNamespace(resource string) (string, string) {
	if idx := strings.IndexByte(resource, ':'); idx > 0 && idx < len(resource)-1 {
		return resource[:idx], resource[idx+1:]
	}
	return "", resource
}

func inferRESTMethod(path, toolName, modelName string) string {
	if toolName != "" || strings.HasPrefix(path, "/v1/tools") {
		return "tools/call"
	}
	if modelName != "" || strings.HasPrefix(path, "/v1/models") || strings.HasPrefix(path, "/v1/chat") {
		return "model/invoke"
	}
	return path
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func writeJSONError(w http.ResponseWriter, statusCode int, msg string, id json.RawMessage, isJSONRPC bool) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if isJSONRPC {
		rpcID := id
		if len(rpcID) == 0 {
			rpcID = json.RawMessage("null")
		}
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcID,
			"error": map[string]any{
				"code":    -32003,
				"message": "policy denied: " + msg,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":   "policy_denied",
		"message": msg,
	})
}
