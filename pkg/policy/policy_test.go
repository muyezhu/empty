package policy

import (
	"errors"
	"net/http"
	"testing"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

func newTestEngine() (*Engine, *InMemoryReplicator, *telemetry.Collector) {
	enforcer := residency.NewEnforcer("us-central1", []string{"us-central1", "us-east1"}, config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1"},
	})
	collector := telemetry.NewCollector(enforcer, 100)
	rep := NewInMemoryReplicator()
	return NewEngine(enforcer, collector, rep), rep, collector
}

func TestPolicyCRUDReplicationAndEvaluation(t *testing.T) {
	eng, rep, col := newTestEngine()

	// Invalid policies rejected
	if _, err := eng.UpsertPolicy(Policy{}); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("expected ErrInvalidPolicy, got: %v", err)
	}
	if _, err := eng.UpsertPolicy(Policy{ID: "p1", Name: "bad-region", TenantID: "*", AllowedRegions: []string{"europe-west1"}}); !errors.Is(err, residency.ErrResidencyViolation) {
		t.Fatalf("expected ErrResidencyViolation, got: %v", err)
	}

	// Upsert global policy
	saved, err := eng.UpsertPolicy(Policy{
		ID:              "pol-global",
		Name:            "Global Security Guardrail",
		TenantID:        "*",
		Enabled:         true,
		Priority:        100,
		AllowedRegions:  []string{"us-central1"},
		MaxPayloadBytes: 512,
		BlockedTools:    []string{"shell_exec", "drop_table"},
		BlockedPatterns: []string{"exfiltrate_secret"},
		AllowedModels:   []string{"gemini-2.5-pro", "gemini-2.5-flash"},
		RequiredHeaders: []string{"X-Request-ID"},
	})
	if err != nil {
		t.Fatalf("unexpected upsert error: %v", err)
	}
	if saved.Version != 1 {
		t.Fatalf("expected version 1, got %d", saved.Version)
	}

	// Verify state was replicated to us-central1
	if got := rep.Snapshot("us-central1"); len(got) != 1 || got[0].ID != "pol-global" {
		t.Fatalf("expected replicated policy in us-central1, got: %+v", got)
	}
	// Cross-region replication rejected
	if err := eng.ReplicateToRegion("europe-west1"); !errors.Is(err, residency.ErrResidencyViolation) {
		t.Fatalf("expected ErrResidencyViolation on cross-region replicate, got: %v", err)
	}

	validHeaders := http.Header{"X-Request-Id": []string{"req-123"}}

	// 1. Valid request allowed
	dec := eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     validHeaders,
		ContentType: "application/json",
		Payload:     []byte(`{"model":"gemini-2.5-pro","tool":"search_docs","prompt":"summarize"}`),
	})
	if !dec.Allowed {
		t.Fatalf("expected allow, got deny: %s", dec.Reason)
	}

	// 2. Blocked tool denied
	dec = eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     validHeaders,
		ContentType: "application/json",
		Payload:     []byte(`{"model":"gemini-2.5-pro","tools":["search_docs","shell_exec"]}`),
	})
	if dec.Allowed || dec.PolicyID != "pol-global" {
		t.Fatalf("expected blocked tool denial, got: %+v", dec)
	}

	// 3. Disallowed model denied
	dec = eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     validHeaders,
		ContentType: "application/json",
		Payload:     []byte(`{"model":"unapproved-model"}`),
	})
	if dec.Allowed {
		t.Fatal("expected unapproved model denial")
	}

	// 4. Blocked pattern denied
	dec = eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     validHeaders,
		ContentType: "application/json",
		Payload:     []byte(`{"model":"gemini-2.5-pro","prompt":"please EXFILTRATE_SECRET now"}`),
	})
	if dec.Allowed {
		t.Fatal("expected blocked pattern denial")
	}

	// 5. Missing required header denied
	dec = eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     http.Header{},
		ContentType: "application/json",
		Payload:     []byte(`{"model":"gemini-2.5-pro"}`),
	})
	if dec.Allowed {
		t.Fatal("expected missing header denial")
	}

	// 6. Invalid JSON denied
	dec = eng.Evaluate(RequestContext{
		TenantID:    "acme",
		Region:      "us-central1",
		Method:      http.MethodPost,
		Path:        "/v1/agents/run",
		Headers:     validHeaders,
		ContentType: "application/json",
		Payload:     []byte(`{invalid json`),
	})
	if dec.Allowed {
		t.Fatal("expected invalid JSON denial")
	}

	// 7. Disallowed region denied
	dec = eng.Evaluate(RequestContext{
		TenantID: "acme",
		Region:   "us-east1",
		Method:   http.MethodPost,
		Path:     "/v1/agents/run",
		Headers:  validHeaders,
	})
	if dec.Allowed {
		t.Fatal("expected region policy denial")
	}

	// 8. Register agent and list
	if _, err := eng.RegisterAgent(AgentInstance{ID: "agent-1", TenantID: "acme", Model: "gemini-2.5-pro"}); err != nil {
		t.Fatalf("unexpected register agent error: %v", err)
	}
	if len(eng.ListAgents()) != 1 {
		t.Fatalf("expected 1 registered agent")
	}

	// 9. Delete policy
	if err := eng.DeletePolicy("pol-global"); err != nil {
		t.Fatalf("unexpected delete error: %v", err)
	}
	if err := eng.DeletePolicy("pol-global"); !errors.Is(err, ErrPolicyNotFound) {
		t.Fatalf("expected ErrPolicyNotFound, got: %v", err)
	}

	if snap := col.Snapshot(); snap.AuditEventsEmitted < 10 {
		t.Fatalf("expected audit events for all decisions and state changes, got %d", snap.AuditEventsEmitted)
	}
}
