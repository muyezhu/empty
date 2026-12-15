package policy

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

var (
	ErrNoPolicyLoaded = errors.New("no policy snapshot loaded")
	ErrDigestMismatch = errors.New("policy bundle digest mismatch")
	ErrStaleVersion   = errors.New("policy bundle version is older than active snapshot")
)

// patternMatcher holds pre-split exact matches and prefix wildcards for fast,
// allocation-free hot-path evaluation.
type patternMatcher struct {
	matchAll bool
	exact    map[string]struct{}
	prefixes []string
}

func compilePatterns(patterns []string) patternMatcher {
	pm := patternMatcher{}
	if len(patterns) == 0 {
		return pm
	}
	pm.exact = make(map[string]struct{}, len(patterns))
	for _, p := range patterns {
		if p == "*" {
			pm.matchAll = true
			continue
		}
		if strings.HasSuffix(p, "*") {
			pm.prefixes = append(pm.prefixes, strings.TrimSuffix(p, "*"))
		} else {
			pm.exact[p] = struct{}{}
		}
	}
	return pm
}

func (pm *patternMatcher) empty() bool {
	return !pm.matchAll && len(pm.exact) == 0 && len(pm.prefixes) == 0
}

func (pm *patternMatcher) matches(val string) bool {
	if pm.matchAll {
		return true
	}
	if _, ok := pm.exact[val]; ok {
		return true
	}
	for _, pref := range pm.prefixes {
		if strings.HasPrefix(val, pref) {
			return true
		}
	}
	return false
}

type compiledGrant struct {
	allowedTools  patternMatcher
	allowedModels patternMatcher
}

type compiledTenant struct {
	allowedMethods  patternMatcher
	deniedMethods   patternMatcher
	allowedTools    patternMatcher
	deniedTools     patternMatcher
	allowedModels   patternMatcher
	deniedModels    patternMatcher
	crossGrants     map[string]compiledGrant
	maxPayloadBytes int64
}

// Snapshot is an immutable, pre-compiled policy table safe for concurrent
// lock-free reads.
type Snapshot struct {
	Version       int64
	UpdatedAt     time.Time
	Digest        string
	DefaultAction Action
	Tenants       map[string]*compiledTenant
}

// Compile validates and pre-compiles a PolicyBundle into an immutable Snapshot.
func Compile(bundle PolicyBundle) (*Snapshot, error) {
	if bundle.Version < 0 {
		return nil, fmt.Errorf("invalid policy version: %d", bundle.Version)
	}
	if bundle.DefaultAction == "" {
		bundle.DefaultAction = ActionDeny
	}
	if bundle.DefaultAction != ActionAllow && bundle.DefaultAction != ActionDeny {
		return nil, fmt.Errorf("invalid default_action: %q", bundle.DefaultAction)
	}

	computedDigest, err := bundle.ComputeDigest()
	if err != nil {
		return nil, err
	}
	if bundle.Digest != "" && bundle.Digest != computedDigest {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrDigestMismatch, computedDigest, bundle.Digest)
	}

	tenants := make(map[string]*compiledTenant, len(bundle.Tenants))
	for tenantID, tp := range bundle.Tenants {
		ct := &compiledTenant{
			allowedMethods:  compilePatterns(tp.AllowedMethods),
			deniedMethods:   compilePatterns(tp.DeniedMethods),
			allowedTools:    compilePatterns(tp.AllowedTools),
			deniedTools:     compilePatterns(tp.DeniedTools),
			allowedModels:   compilePatterns(tp.AllowedModels),
			deniedModels:    compilePatterns(tp.DeniedModels),
			maxPayloadBytes: tp.MaxPayloadBytes,
		}
		if len(tp.CrossTenantGrants) > 0 {
			ct.crossGrants = make(map[string]compiledGrant, len(tp.CrossTenantGrants))
			for _, g := range tp.CrossTenantGrants {
				ct.crossGrants[g.TargetTenant] = compiledGrant{
					allowedTools:  compilePatterns(g.AllowedTools),
					allowedModels: compilePatterns(g.AllowedModels),
				}
			}
		}
		tenants[tenantID] = ct
	}

	return &Snapshot{
		Version:       bundle.Version,
		UpdatedAt:     bundle.UpdatedAt.UTC(),
		Digest:        computedDigest,
		DefaultAction: bundle.DefaultAction,
		Tenants:       tenants,
	}, nil
}

// Engine evaluates MCP tool and model requests against the currently active
// policy Snapshot using lock-free atomic pointer reads.
type Engine struct {
	snapshot atomic.Pointer[Snapshot]
}

// NewEngine creates an Engine with no active policy loaded yet.
func NewEngine() *Engine {
	return &Engine{}
}

// Update compiles and atomically swaps in a new PolicyBundle.
// Bundles with a version strictly lower than the active version are rejected
// to prevent stale policy rollbacks from lagging replicas.
func (e *Engine) Update(bundle PolicyBundle) (*Snapshot, error) {
	snap, err := Compile(bundle)
	if err != nil {
		return nil, err
	}
	if cur := e.snapshot.Load(); cur != nil {
		if snap.Version < cur.Version {
			return nil, fmt.Errorf("%w: incoming=%d active=%d", ErrStaleVersion, snap.Version, cur.Version)
		}
		if snap.Version == cur.Version && snap.Digest == cur.Digest {
			return cur, nil
		}
	}
	e.snapshot.Store(snap)
	return snap, nil
}

// Snapshot returns the currently active policy Snapshot, or nil if none is loaded.
func (e *Engine) Snapshot() *Snapshot {
	return e.snapshot.Load()
}

// HasPolicy reports whether at least one valid policy snapshot is loaded.
func (e *Engine) HasPolicy() bool {
	return e.snapshot.Load() != nil
}

// Evaluate enforces tenant and cross-tenant MCP policies locally in memory.
func (e *Engine) Evaluate(req RequestContext) Decision {
	start := time.Now()
	snap := e.snapshot.Load()
	if snap == nil {
		return Decision{
			Allowed: false,
			Action:  ActionDeny,
			Reason:  "no policy snapshot loaded (fail-closed)",
			Latency: time.Since(start),
		}
	}

	makeDecision := func(allowed bool, reason string) Decision {
		act := ActionDeny
		if allowed {
			act = ActionAllow
		}
		return Decision{
			Allowed:       allowed,
			Action:        act,
			Reason:        reason,
			PolicyVersion: snap.Version,
			PolicyDigest:  snap.Digest,
			Latency:       time.Since(start),
		}
	}

	if req.CallerTenantID == "" {
		return makeDecision(false, "missing caller tenant_id")
	}

	tenant, ok := snap.Tenants[req.CallerTenantID]
	if !ok {
		if snap.DefaultAction == ActionAllow {
			return makeDecision(true, "unknown tenant allowed by default_action")
		}
		return makeDecision(false, fmt.Sprintf("unknown tenant %q denied by default policy", req.CallerTenantID))
	}

	// Payload size guardrail.
	if tenant.maxPayloadBytes > 0 && req.PayloadBytes > tenant.maxPayloadBytes {
		return makeDecision(false, fmt.Sprintf("payload size %d exceeds tenant limit %d", req.PayloadBytes, tenant.maxPayloadBytes))
	}

	// Method-level deny/allow check.
	if req.Method != "" {
		if tenant.deniedMethods.matches(req.Method) {
			return makeDecision(false, fmt.Sprintf("method %q explicitly denied for tenant %q", req.Method, req.CallerTenantID))
		}
		if !tenant.allowedMethods.empty() && !tenant.allowedMethods.matches(req.Method) {
			return makeDecision(false, fmt.Sprintf("method %q not in allowed_methods for tenant %q", req.Method, req.CallerTenantID))
		}
	}

	// Determine whether this is a cross-tenant call.
	isCrossTenant := req.TargetTenantID != "" && req.TargetTenantID != req.CallerTenantID

	// Explicit deny rules always take precedence (even for cross-tenant calls).
	if req.ToolName != "" && tenant.deniedTools.matches(req.ToolName) {
		return makeDecision(false, fmt.Sprintf("tool %q explicitly denied for tenant %q", req.ToolName, req.CallerTenantID))
	}
	if req.ModelName != "" && tenant.deniedModels.matches(req.ModelName) {
		return makeDecision(false, fmt.Sprintf("model %q explicitly denied for tenant %q", req.ModelName, req.CallerTenantID))
	}

	if isCrossTenant {
		grant, hasGrant := tenant.crossGrants[req.TargetTenantID]
		if !hasGrant {
			return makeDecision(false, fmt.Sprintf("cross-tenant access from %q to %q denied: no grant", req.CallerTenantID, req.TargetTenantID))
		}
		if req.ToolName != "" && !grant.allowedTools.matches(req.ToolName) {
			return makeDecision(false, fmt.Sprintf("cross-tenant tool %q on %q not permitted for tenant %q", req.ToolName, req.TargetTenantID, req.CallerTenantID))
		}
		if req.ModelName != "" && !grant.allowedModels.matches(req.ModelName) {
			return makeDecision(false, fmt.Sprintf("cross-tenant model %q on %q not permitted for tenant %q", req.ModelName, req.TargetTenantID, req.CallerTenantID))
		}
		if req.ToolName == "" && req.ModelName == "" {
			return makeDecision(false, fmt.Sprintf("cross-tenant request from %q to %q requires explicit tool or model target", req.CallerTenantID, req.TargetTenantID))
		}
		return makeDecision(true, fmt.Sprintf("cross-tenant access from %q to %q allowed by explicit grant", req.CallerTenantID, req.TargetTenantID))
	}

	// Same-tenant tool and model allow-list enforcement.
	if req.ToolName != "" {
		if tenant.allowedTools.empty() || !tenant.allowedTools.matches(req.ToolName) {
			return makeDecision(false, fmt.Sprintf("tool %q not allowed for tenant %q", req.ToolName, req.CallerTenantID))
		}
	}
	if req.ModelName != "" {
		if tenant.allowedModels.empty() || !tenant.allowedModels.matches(req.ModelName) {
			return makeDecision(false, fmt.Sprintf("model %q not allowed for tenant %q", req.ModelName, req.CallerTenantID))
		}
	}

	return makeDecision(true, "allowed by tenant policy")
}
