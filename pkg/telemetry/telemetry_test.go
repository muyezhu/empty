package telemetry

import (
	"errors"
	"testing"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
)

func TestCollectorEmitSubscribeAndSnapshot(t *testing.T) {
	enforcer := residency.NewEnforcer("us-central1", []string{"us-central1"}, config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1"},
	})
	c := NewCollector(enforcer, 3)

	subCh, unsub := c.Subscribe(1)
	defer unsub()

	// Valid events (overflowing ring buffer of size 3 to exercise eviction)
	for i := 0; i < 4; i++ {
		if err := c.Emit(AuditEvent{
			Type:     EventPolicyDecision,
			TenantID: "tenant-a",
			Action:   "POST /v1/invoke",
			Outcome:  "ALLOW",
		}); err != nil {
			t.Fatalf("unexpected emit error: %v", err)
		}
	}

	// Verify subscriber received at least the first buffered event
	select {
	case ev := <-subCh:
		if ev.AuditRegion != "us-central1" {
			t.Fatalf("expected audit region us-central1, got %s", ev.AuditRegion)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscriber event")
	}

	// Cross-region audit write must fail with residency violation
	err := c.Emit(AuditEvent{
		Type:        EventPolicyDecision,
		TenantID:    "tenant-a",
		AuditRegion: "europe-west1",
		Action:      "POST /v1/invoke",
		Outcome:     "ALLOW",
	})
	if !errors.Is(err, residency.ErrResidencyViolation) {
		t.Fatalf("expected ErrResidencyViolation, got: %v", err)
	}

	c.RecordRequest(true, 200*time.Microsecond)
	c.RecordRequest(false, 450*time.Microsecond)
	c.RecordRateLimited()
	c.RecordRetry()
	c.RecordFallback()
	c.RecordCircuitTrip()
	c.RecordPanicRecovered()

	snap := c.Snapshot()
	if snap.TotalRequests != 2 || snap.AllowedRequests != 1 || snap.DeniedRequests != 1 {
		t.Fatalf("unexpected request counts: %+v", snap)
	}
	if snap.ComplianceCoveragePct != 100.0 || snap.UnhandledErrors != 0 {
		t.Fatalf("unexpected compliance/error stats: %+v", snap)
	}
	if snap.ResidencyViolations != 1 || snap.AuditEventsEmitted != 4 {
		t.Fatalf("unexpected audit stats: %+v", snap)
	}
	if snap.RateLimitedRequests != 1 || snap.RetryAttempts != 1 || snap.FallbackRequests != 1 ||
		snap.CircuitBreakerTrips != 1 || snap.RecoveredPanics != 1 {
		t.Fatalf("unexpected resilience counters: %+v", snap)
	}
	if snap.InterceptionP99Micros < 200 {
		t.Fatalf("unexpected latency percentile: %d", snap.InterceptionP99Micros)
	}

	recent := c.RecentEvents(2)
	if len(recent) != 2 || recent[0].ID != "evt-4" || recent[1].ID != "evt-3" {
		t.Fatalf("unexpected recent events order: %+v", recent)
	}
}
