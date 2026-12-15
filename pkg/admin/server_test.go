package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/policy"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

func TestAdminServerCRUDTelemetryAndUI(t *testing.T) {
	enforcer := residency.NewEnforcer("us-central1", []string{"us-central1"}, config.DataResidencyConfig{
		StrictEnforcement:  true,
		AuditRegion:        "us-central1",
		ReplicationRegions: []string{"us-central1"},
	})
	collector := telemetry.NewCollector(enforcer, 100)
	engine := policy.NewEngine(enforcer, collector, nil)
	srv := NewServer(engine, collector)

	// 1. Dashboard UI
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Google Cloud Agent Fleet Governance") {
		t.Fatalf("expected dashboard HTML, got code=%d", rec.Code)
	}

	// 2. Healthz
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", rec.Code)
	}

	// 3. Create policy
	body := `{"id":"pol-1","name":"Prod Guard","tenant_id":"*","enabled":true,"priority":50}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/policies", bytes.NewBufferString(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating policy, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Update policy
	updateBody := `{"name":"Prod Guard v2","tenant_id":"*","enabled":true,"priority":100}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/policies/pol-1", bytes.NewBufferString(updateBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 updating policy, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. List policies
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/policies", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Prod Guard v2") {
		t.Fatalf("expected updated policy in list, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Register & list agents
	agentBody := `{"id":"agent-01","tenant_id":"acme","model":"gemini-2.5-pro"}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewBufferString(agentBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 registering agent, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "agent-01") {
		t.Fatalf("expected agent-01 in list, got %d", rec.Code)
	}

	// 7. Residency violation returns 422
	badRegionAgent := `{"id":"agent-eu","tenant_id":"acme","region":"europe-west1"}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewBufferString(badRegionAgent)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for residency violation, got %d", rec.Code)
	}

	// 8. Telemetry & Audit endpoints
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/telemetry", nil))
	var snap telemetry.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || snap.AuditEventsEmitted == 0 {
		t.Fatalf("expected valid telemetry snapshot, got err=%v snap=%+v", err, snap)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/audit?limit=10", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "POLICY_CREATED") {
		t.Fatalf("expected audit events, got %d: %s", rec.Code, rec.Body.String())
	}

	// 9. Delete policy & 404 on second delete
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/policies/pol-1", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting policy, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/policies/pol-1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing policy, got %d", rec.Code)
	}
}
