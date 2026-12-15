package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

var (
	// ErrPolicyNotFound indicates a requested policy ID does not exist.
	ErrPolicyNotFound = errors.New("policy not found")
	// ErrInvalidPolicy indicates a policy failed validation prior to storage.
	ErrInvalidPolicy = errors.New("invalid policy definition")
	// ErrInvalidAgent indicates an agent registration payload is invalid.
	ErrInvalidAgent = errors.New("invalid agent registration")
)

// Policy defines governance guardrails enforced globally across matching agent workloads.
type Policy struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	TenantID            string    `json:"tenant_id"` // "*" applies globally across all tenants
	Enabled             bool      `json:"enabled"`
	Priority            int       `json:"priority"`
	AllowedRegions      []string  `json:"allowed_regions,omitempty"`
	MaxPayloadBytes     int64     `json:"max_payload_bytes,omitempty"`
	BlockedTools        []string  `json:"blocked_tools,omitempty"`
	BlockedPatterns     []string  `json:"blocked_patterns,omitempty"`
	AllowedModels       []string  `json:"allowed_models,omitempty"`
	RequiredHeaders     []string  `json:"required_headers,omitempty"`
	Version             int       `json:"version"`
	UpdatedAt           time.Time `json:"updated_at"`
	normalizedTools     []string
	normalizedPatterns  []string
	normalizedModels    []string
}

// Validate checks that a policy definition is structurally valid.
func (p Policy) Validate() error {
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidPolicy)
	}
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidPolicy)
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return fmt.Errorf("%w: tenant_id is required (use \"*\" for global)", ErrInvalidPolicy)
	}
	if p.MaxPayloadBytes < 0 {
		return fmt.Errorf("%w: max_payload_bytes must be >= 0", ErrInvalidPolicy)
	}
	return nil
}

func (p *Policy) normalize() {
	p.normalizedTools = make([]string, len(p.BlockedTools))
	for i, t := range p.BlockedTools {
		p.normalizedTools[i] = strings.ToLower(strings.TrimSpace(t))
	}
	p.normalizedPatterns = make([]string, len(p.BlockedPatterns))
	for i, pat := range p.BlockedPatterns {
		p.normalizedPatterns[i] = strings.ToLower(strings.TrimSpace(pat))
	}
	p.normalizedModels = make([]string, len(p.AllowedModels))
	for i, m := range p.AllowedModels {
		p.normalizedModels[i] = strings.ToLower(strings.TrimSpace(m))
	}
}

// AgentInstance represents a governed agent registered in the fleet.
type AgentInstance struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"tenant_id"`
	Region        string    `json:"region"`
	Model         string    `json:"model"`
	Version       string    `json:"version"`
	Status        string    `json:"status"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
}

// RequestContext holds parsed metadata and payload inspected by the policy engine.
type RequestContext struct {
	TenantID    string
	AgentID     string
	Region      string
	Method      string
	Path        string
	Headers     http.Header
	Payload     []byte
	ContentType string
}

// Decision is the result of evaluating all applicable policies against a RequestContext.
type Decision struct {
	Allowed  bool   `json:"allowed"`
	PolicyID string `json:"policy_id,omitempty"`
	Reason   string `json:"reason"`
}

// Replicator persists or replicates state snapshots to compliant regional targets.
type Replicator interface {
	Replicate(region string, stateVersion int, policies []Policy) error
}

// InMemoryReplicator records replicated state per region for verification and local HA.
type InMemoryReplicator struct {
	mu       sync.RWMutex
	replicas map[string][]Policy
}

// NewInMemoryReplicator creates an in-memory regional state replicator.
func NewInMemoryReplicator() *InMemoryReplicator {
	return &InMemoryReplicator{
		replicas: make(map[string][]Policy),
	}
}

// Replicate stores a deep copy of the policy set for the target region.
func (r *InMemoryReplicator) Replicate(region string, _ int, policies []Policy) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replicas[region] = slices.Clone(policies)
	return nil
}

// Snapshot returns the replicated policies for a given region.
func (r *InMemoryReplicator) Snapshot(region string) []Policy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.replicas[region])
}

// Engine manages policies, registered agents, regional state replication,
// and high-speed request evaluation.
type Engine struct {
	enforcer   *residency.Enforcer
	collector  *telemetry.Collector
	replicator Replicator

	mu           sync.RWMutex
	policies     map[string]Policy
	sortedCache  []Policy
	agents       map[string]AgentInstance
	stateVersion int
}

// NewEngine creates a new policy governance Engine.
func NewEngine(enforcer *residency.Enforcer, collector *telemetry.Collector, replicator Replicator) *Engine {
	if replicator == nil {
		replicator = NewInMemoryReplicator()
	}
	return &Engine{
		enforcer:   enforcer,
		collector:  collector,
		replicator: replicator,
		policies:   make(map[string]Policy),
		agents:     make(map[string]AgentInstance),
	}
}

// UpsertPolicy creates or updates a policy with immediate global enforcement,
// triggers compliant regional state replication, and emits an audit event.
func (e *Engine) UpsertPolicy(p Policy) (Policy, error) {
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	for _, r := range p.AllowedRegions {
		if err := e.enforcer.ValidateWorkloadRegion(r); err != nil {
			return Policy{}, err
		}
	}

	e.mu.Lock()
	existing, exists := e.policies[p.ID]
	if exists {
		p.Version = existing.Version + 1
	} else {
		p.Version = 1
	}
	p.UpdatedAt = time.Now().UTC()
	p.normalize()
	e.policies[p.ID] = p
	e.stateVersion++
	version := e.stateVersion
	e.rebuildCacheLocked()
	snapshot := slices.Clone(e.sortedCache)
	e.mu.Unlock()

	eventType := telemetry.EventPolicyCreated
	if exists {
		eventType = telemetry.EventPolicyUpdated
	}
	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     eventType,
		TenantID: p.TenantID,
		Region:   e.enforcer.PrimaryRegion(),
		Action:   "UPSERT_POLICY",
		Outcome:  "APPLIED",
		PolicyID: p.ID,
		Metadata: map[string]string{
			"policy_name": p.Name,
			"version":     fmt.Sprintf("%d", p.Version),
			"enabled":     fmt.Sprintf("%t", p.Enabled),
		},
	})

	if err := e.replicateState(version, snapshot); err != nil {
		return p, err
	}
	return p, nil
}

// DeletePolicy removes a policy by ID, replicates the updated state, and emits an audit event.
func (e *Engine) DeletePolicy(id string) error {
	e.mu.Lock()
	existing, ok := e.policies[id]
	if !ok {
		e.mu.Unlock()
		return ErrPolicyNotFound
	}
	delete(e.policies, id)
	e.stateVersion++
	version := e.stateVersion
	e.rebuildCacheLocked()
	snapshot := slices.Clone(e.sortedCache)
	e.mu.Unlock()

	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     telemetry.EventPolicyDeleted,
		TenantID: existing.TenantID,
		Region:   e.enforcer.PrimaryRegion(),
		Action:   "DELETE_POLICY",
		Outcome:  "DELETED",
		PolicyID: id,
	})

	return e.replicateState(version, snapshot)
}

// ListPolicies returns all policies ordered by descending priority then ID.
func (e *Engine) ListPolicies() []Policy {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.sortedCache)
}

// GetPolicy fetches a single policy by ID.
func (e *Engine) GetPolicy(id string) (Policy, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	p, ok := e.policies[id]
	return p, ok
}

// RegisterAgent registers or updates an agent instance in the governed fleet.
func (e *Engine) RegisterAgent(agent AgentInstance) (AgentInstance, error) {
	if strings.TrimSpace(agent.ID) == "" || strings.TrimSpace(agent.TenantID) == "" {
		return AgentInstance{}, fmt.Errorf("%w: id and tenant_id are required", ErrInvalidAgent)
	}
	if agent.Region == "" {
		agent.Region = e.enforcer.PrimaryRegion()
	}
	if err := e.enforcer.ValidateWorkloadRegion(agent.Region); err != nil {
		return AgentInstance{}, err
	}
	if agent.Status == "" {
		agent.Status = "ACTIVE"
	}
	agent.LastHeartbeat = time.Now().UTC()

	e.mu.Lock()
	e.agents[agent.ID] = agent
	e.mu.Unlock()

	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     telemetry.EventAgentRegistered,
		TenantID: agent.TenantID,
		Region:   agent.Region,
		Action:   "REGISTER_AGENT",
		Outcome:  "REGISTERED",
		Metadata: map[string]string{
			"agent_id": agent.ID,
			"model":    agent.Model,
			"status":   agent.Status,
		},
	})
	return agent, nil
}

// ListAgents returns all registered agent instances sorted by ID.
func (e *Engine) ListAgents() []AgentInstance {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]AgentInstance, 0, len(e.agents))
	for _, a := range e.agents {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b AgentInstance) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// ReplicateToRegion validates regional data residency and replicates policy state to targetRegion.
func (e *Engine) ReplicateToRegion(targetRegion string) error {
	if err := e.enforcer.ValidateReplicationTarget(targetRegion); err != nil {
		return err
	}
	e.mu.RLock()
	version := e.stateVersion
	snapshot := slices.Clone(e.sortedCache)
	e.mu.RUnlock()

	if err := e.replicator.Replicate(targetRegion, version, snapshot); err != nil {
		return err
	}
	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     telemetry.EventStateReplicated,
		TenantID: "*",
		Region:   targetRegion,
		Action:   "REPLICATE_STATE",
		Outcome:  "REPLICATED",
		Metadata: map[string]string{
			"state_version": fmt.Sprintf("%d", version),
			"policy_count":  fmt.Sprintf("%d", len(snapshot)),
		},
	})
	return nil
}

func (e *Engine) replicateState(version int, snapshot []Policy) error {
	for _, region := range e.enforcer.ReplicationRegions() {
		if err := e.enforcer.ValidateReplicationTarget(region); err != nil {
			return err
		}
		if err := e.replicator.Replicate(region, version, snapshot); err != nil {
			return err
		}
		_ = e.collector.Emit(telemetry.AuditEvent{
			Type:     telemetry.EventStateReplicated,
			TenantID: "*",
			Region:   region,
			Action:   "REPLICATE_STATE",
			Outcome:  "REPLICATED",
			Metadata: map[string]string{
				"state_version": fmt.Sprintf("%d", version),
				"policy_count":  fmt.Sprintf("%d", len(snapshot)),
			},
		})
	}
	return nil
}

func (e *Engine) rebuildCacheLocked() {
	list := make([]Policy, 0, len(e.policies))
	for _, p := range e.policies {
		list = append(list, p)
	}
	slices.SortFunc(list, func(a, b Policy) int {
		if a.Priority != b.Priority {
			return b.Priority - a.Priority // higher priority first
		}
		return strings.Compare(a.ID, b.ID)
	})
	e.sortedCache = list
}

type payloadEnvelope struct {
	Model string   `json:"model"`
	Tool  string   `json:"tool"`
	Tools []string `json:"tools"`
}

// Evaluate inspects the request metadata and payload against regional residency
// constraints and all active policies for the tenant. It is optimized for sub-millisecond
// execution on the hot request path.
func (e *Engine) Evaluate(req RequestContext) Decision {
	region := req.Region
	if region == "" {
		region = e.enforcer.PrimaryRegion()
	}
	if err := e.enforcer.ValidateWorkloadRegion(region); err != nil {
		return e.recordDecision(req, region, Decision{
			Allowed: false,
			Reason:  err.Error(),
		})
	}

	// Validate JSON structure when Content-Type indicates JSON and body is non-empty.
	var env payloadEnvelope
	var hasJSON bool
	if len(req.Payload) > 0 && strings.Contains(strings.ToLower(req.ContentType), "application/json") {
		if err := json.Unmarshal(req.Payload, &env); err != nil {
			return e.recordDecision(req, region, Decision{
				Allowed: false,
				Reason:  fmt.Sprintf("invalid JSON request payload: %v", err),
			})
		}
		hasJSON = true
	}

	e.mu.RLock()
	policies := e.sortedCache
	e.mu.RUnlock()

	var lowerBody string
	var lowerBodyComputed bool

	for _, p := range policies {
		if !p.Enabled {
			continue
		}
		if p.TenantID != "*" && p.TenantID != req.TenantID {
			continue
		}

		if len(p.AllowedRegions) > 0 && !slices.Contains(p.AllowedRegions, region) {
			return e.recordDecision(req, region, Decision{
				Allowed:  false,
				PolicyID: p.ID,
				Reason:   fmt.Sprintf("region %q is not allowed by policy %q", region, p.ID),
			})
		}

		if p.MaxPayloadBytes > 0 && int64(len(req.Payload)) > p.MaxPayloadBytes {
			return e.recordDecision(req, region, Decision{
				Allowed:  false,
				PolicyID: p.ID,
				Reason:   fmt.Sprintf("payload size %d exceeds policy %q limit of %d bytes", len(req.Payload), p.ID, p.MaxPayloadBytes),
			})
		}

		for _, hdr := range p.RequiredHeaders {
			if strings.TrimSpace(req.Headers.Get(hdr)) == "" {
				return e.recordDecision(req, region, Decision{
					Allowed:  false,
					PolicyID: p.ID,
					Reason:   fmt.Sprintf("missing required header %q for policy %q", hdr, p.ID),
				})
			}
		}

		if hasJSON && len(p.normalizedModels) > 0 && env.Model != "" {
			if !slices.Contains(p.normalizedModels, strings.ToLower(strings.TrimSpace(env.Model))) {
				return e.recordDecision(req, region, Decision{
					Allowed:  false,
					PolicyID: p.ID,
					Reason:   fmt.Sprintf("model %q is not permitted by policy %q", env.Model, p.ID),
				})
			}
		}

		if hasJSON && len(p.normalizedTools) > 0 {
			if env.Tool != "" && slices.Contains(p.normalizedTools, strings.ToLower(strings.TrimSpace(env.Tool))) {
				return e.recordDecision(req, region, Decision{
					Allowed:  false,
					PolicyID: p.ID,
					Reason:   fmt.Sprintf("tool %q is blocked by policy %q", env.Tool, p.ID),
				})
			}
			for _, t := range env.Tools {
				if slices.Contains(p.normalizedTools, strings.ToLower(strings.TrimSpace(t))) {
					return e.recordDecision(req, region, Decision{
						Allowed:  false,
						PolicyID: p.ID,
						Reason:   fmt.Sprintf("tool %q is blocked by policy %q", t, p.ID),
					})
				}
			}
		}

		if len(p.normalizedPatterns) > 0 && len(req.Payload) > 0 {
			if !lowerBodyComputed {
				lowerBody = strings.ToLower(string(req.Payload))
				lowerBodyComputed = true
			}
			for _, pat := range p.normalizedPatterns {
				if pat != "" && strings.Contains(lowerBody, pat) {
					return e.recordDecision(req, region, Decision{
						Allowed:  false,
						PolicyID: p.ID,
						Reason:   fmt.Sprintf("payload matched blocked pattern in policy %q", p.ID),
					})
				}
			}
		}
	}

	return e.recordDecision(req, region, Decision{
		Allowed: true,
		Reason:  "all active governance policies satisfied",
	})
}

func (e *Engine) recordDecision(req RequestContext, region string, decision Decision) Decision {
	outcome := "ALLOW"
	if !decision.Allowed {
		outcome = "DENY"
	}
	_ = e.collector.Emit(telemetry.AuditEvent{
		Type:     telemetry.EventPolicyDecision,
		TenantID: req.TenantID,
		Region:   region,
		Action:   req.Method + " " + req.Path,
		Outcome:  outcome,
		Reason:   decision.Reason,
		PolicyID: decision.PolicyID,
	})
	return decision
}
