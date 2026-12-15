package residency

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
)

// ErrResidencyViolation is returned when an audit log write or state replication
// attempts to target a region disallowed by the configured data residency policy.
var ErrResidencyViolation = errors.New("regional data residency violation")

// Enforcer validates that all state replication and audit logging operations
// strictly adhere to the configured regional data residency constraints.
type Enforcer struct {
	mu                 sync.RWMutex
	primaryRegion      string
	allowedRegions     []string
	auditRegion        string
	replicationRegions []string
	strictEnforcement  bool
}

// NewEnforcer constructs a regional data residency Enforcer from validated configuration.
func NewEnforcer(primaryRegion string, allowedRegions []string, cfg config.DataResidencyConfig) *Enforcer {
	return &Enforcer{
		primaryRegion:      primaryRegion,
		allowedRegions:     slices.Clone(allowedRegions),
		auditRegion:        cfg.AuditRegion,
		replicationRegions: slices.Clone(cfg.ReplicationRegions),
		strictEnforcement:  cfg.StrictEnforcement,
	}
}

// PrimaryRegion returns the control plane's configured home region.
func (e *Enforcer) PrimaryRegion() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.primaryRegion
}

// AuditRegion returns the region designated for audit log storage.
func (e *Enforcer) AuditRegion() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.auditRegion
}

// ReplicationRegions returns a copy of the permitted state replication regions.
func (e *Enforcer) ReplicationRegions() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.replicationRegions)
}

// ValidateAuditTarget ensures an audit event write targets a compliant region.
func (e *Enforcer) ValidateAuditTarget(targetRegion string) error {
	e.mu.RLock()
	defer e.mu.RUnlock()

	target := strings.TrimSpace(targetRegion)
	if target == "" {
		return fmt.Errorf("%w: audit target region must not be empty", ErrResidencyViolation)
	}
	if !slices.Contains(e.allowedRegions, target) {
		return fmt.Errorf("%w: audit region %q is not in allowed regions %v", ErrResidencyViolation, target, e.allowedRegions)
	}
	if e.strictEnforcement && target != e.auditRegion {
		return fmt.Errorf("%w: strict residency requires audit region %q, got %q", ErrResidencyViolation, e.auditRegion, target)
	}
	return nil
}

// ValidateReplicationTarget ensures policy/fleet state replication targets only
// compliant regions within the configured residency boundary.
func (e *Enforcer) ValidateReplicationTarget(targetRegion string) error {
	e.mu.RLock()
	defer e.mu.RUnlock()

	target := strings.TrimSpace(targetRegion)
	if target == "" {
		return fmt.Errorf("%w: replication target region must not be empty", ErrResidencyViolation)
	}
	if !slices.Contains(e.allowedRegions, target) {
		return fmt.Errorf("%w: replication region %q is not in allowed regions %v", ErrResidencyViolation, target, e.allowedRegions)
	}
	if !slices.Contains(e.replicationRegions, target) {
		return fmt.Errorf("%w: replication region %q is not in configured replication regions %v", ErrResidencyViolation, target, e.replicationRegions)
	}
	if e.strictEnforcement && target != e.primaryRegion {
		return fmt.Errorf("%w: strict residency forbids replicating outside primary region %q to %q", ErrResidencyViolation, e.primaryRegion, target)
	}
	return nil
}

// ValidateWorkloadRegion checks whether an agent request originating from or targeting
// workloadRegion is permitted under the control plane's regional policy.
func (e *Enforcer) ValidateWorkloadRegion(workloadRegion string) error {
	e.mu.RLock()
	defer e.mu.RUnlock()

	region := strings.TrimSpace(workloadRegion)
	if region == "" {
		return fmt.Errorf("%w: workload region must not be empty", ErrResidencyViolation)
	}
	if !slices.Contains(e.allowedRegions, region) {
		return fmt.Errorf("%w: workload region %q is outside allowed regions %v", ErrResidencyViolation, region, e.allowedRegions)
	}
	return nil
}
