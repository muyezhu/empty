package residency

import (
	"errors"
	"testing"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
)

func TestEnforcerStrictResidency(t *testing.T) {
	cfg := config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1"},
	}
	e := NewEnforcer("us-central1", []string{"us-central1", "us-east1"}, cfg)

	if e.PrimaryRegion() != "us-central1" {
		t.Fatalf("unexpected primary region: %s", e.PrimaryRegion())
	}
	if e.AuditRegion() != "us-central1" {
		t.Fatalf("unexpected audit region: %s", e.AuditRegion())
	}
	if len(e.ReplicationRegions()) != 1 || e.ReplicationRegions()[0] != "us-central1" {
		t.Fatalf("unexpected replication regions: %v", e.ReplicationRegions())
	}

	// Audit target checks
	if err := e.ValidateAuditTarget("us-central1"); err != nil {
		t.Fatalf("expected valid audit target, got: %v", err)
	}
	for _, bad := range []string{"", "europe-west1", "us-east1"} {
		if err := e.ValidateAuditTarget(bad); !errors.Is(err, ErrResidencyViolation) {
			t.Errorf("expected ErrResidencyViolation for audit target %q, got: %v", bad, err)
		}
	}

	// Replication target checks
	if err := e.ValidateReplicationTarget("us-central1"); err != nil {
		t.Fatalf("expected valid replication target, got: %v", err)
	}
	for _, bad := range []string{"", "europe-west1", "us-east1"} {
		if err := e.ValidateReplicationTarget(bad); !errors.Is(err, ErrResidencyViolation) {
			t.Errorf("expected ErrResidencyViolation for replication target %q, got: %v", bad, err)
		}
	}

	// Strict check when replication region is in replicationRegions list but differs from primaryRegion
	eStrictCross := NewEnforcer("us-central1", []string{"us-central1", "us-east1"}, config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1", "us-east1"},
	})
	if err := eStrictCross.ValidateReplicationTarget("us-east1"); !errors.Is(err, ErrResidencyViolation) {
		t.Fatalf("expected strict cross-region replication error, got: %v", err)
	}

	// Workload region checks
	if err := e.ValidateWorkloadRegion("us-east1"); err != nil {
		t.Fatalf("expected allowed workload region, got: %v", err)
	}
	for _, bad := range []string{"", "asia-east1"} {
		if err := e.ValidateWorkloadRegion(bad); !errors.Is(err, ErrResidencyViolation) {
			t.Errorf("expected ErrResidencyViolation for workload region %q, got: %v", bad, err)
		}
	}
}
