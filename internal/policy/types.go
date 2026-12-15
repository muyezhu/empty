package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Action represents the policy enforcement decision.
type Action string

const (
	ActionAllow Action = "allow"
	ActionDeny  Action = "deny"
)

// PolicyBundle is the versioned set of cross-tenant MCP policies distributed by
// the global registry to all edge sidecars.
type PolicyBundle struct {
	Version       int64                   `json:"version"`
	UpdatedAt     time.Time               `json:"updated_at"`
	Digest        string                  `json:"digest,omitempty"`
	DefaultAction Action                  `json:"default_action"`
	Tenants       map[string]TenantPolicy `json:"tenants"`
}

// TenantPolicy defines allowed/denied MCP methods, tools, models, and explicit
// cross-tenant access grants for a single tenant.
type TenantPolicy struct {
	AllowedMethods    []string            `json:"allowed_methods,omitempty"`
	DeniedMethods     []string            `json:"denied_methods,omitempty"`
	AllowedTools      []string            `json:"allowed_tools,omitempty"`
	DeniedTools       []string            `json:"denied_tools,omitempty"`
	AllowedModels     []string            `json:"allowed_models,omitempty"`
	DeniedModels      []string            `json:"denied_models,omitempty"`
	CrossTenantGrants []CrossTenantGrant  `json:"cross_tenant_grants,omitempty"`
	MaxPayloadBytes   int64               `json:"max_payload_bytes,omitempty"`
	Metadata          map[string]string   `json:"metadata,omitempty"`
}

// CrossTenantGrant explicitly allows a caller tenant to invoke specific tools
// or models owned by TargetTenant. Cross-tenant access is denied by default
// unless a matching grant exists.
type CrossTenantGrant struct {
	TargetTenant  string   `json:"target_tenant"`
	AllowedTools  []string `json:"allowed_tools,omitempty"`
	AllowedModels []string `json:"allowed_models,omitempty"`
}

// RequestContext captures the attributes extracted from an incoming MCP tool or
// model call for local policy evaluation.
type RequestContext struct {
	CallerTenantID string
	TargetTenantID string
	Method         string // e.g., "tools/call", "sampling/createMessage", "model/invoke"
	ToolName       string
	ModelName      string
	PayloadBytes   int64
}

// Decision is the result of evaluating a RequestContext against the active
// policy snapshot.
type Decision struct {
	Allowed       bool          `json:"allowed"`
	Action        Action        `json:"action"`
	Reason        string        `json:"reason"`
	PolicyVersion int64         `json:"policy_version"`
	PolicyDigest  string        `json:"policy_digest"`
	Latency       time.Duration `json:"-"`
}

// ComputeDigest computes a deterministic SHA-256 hex digest over the canonical
// JSON representation of the bundle (excluding the Digest field itself).
func (b PolicyBundle) ComputeDigest() (string, error) {
	canonical := struct {
		Version       int64                   `json:"version"`
		UpdatedAt     time.Time               `json:"updated_at"`
		DefaultAction Action                  `json:"default_action"`
		Tenants       map[string]TenantPolicy `json:"tenants"`
	}{
		Version:       b.Version,
		UpdatedAt:     b.UpdatedAt.UTC(),
		DefaultAction: b.DefaultAction,
		Tenants:       b.Tenants,
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("marshal canonical policy bundle: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
