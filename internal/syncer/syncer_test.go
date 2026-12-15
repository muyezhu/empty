package syncer_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/registry"
	"github.com/muyezhu/mcp-policy-sidecar/internal/syncer"
)

func TestSyncerConditionalETagAndCacheFallback(t *testing.T) {
	reg, err := registry.NewServer(policy.PolicyBundle{
		Version:       1,
		DefaultAction: policy.ActionDeny,
		Tenants: map[string]policy.TenantPolicy{
			"tenant-a": {AllowedTools: []string{"tool-1"}},
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ts := httptest.NewServer(reg.Handler())
	defer ts.Close()

	cacheFile := filepath.Join(t.TempDir(), "policy-cache.json")
	eng := policy.NewEngine()
	s := syncer.New(syncer.Config{
		RegistryURL: ts.URL + "/v1/policies/bundle",
		NodeID:      "node-1",
		CachePath:   cacheFile,
	}, eng)

	// First sync fetches v1 and writes disk cache.
	if err := s.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first SyncOnce failed: %v", err)
	}
	st := s.Status()
	if st.State != "synced" || st.PolicyVersion != 1 || st.TotalSyncs != 1 {
		t.Fatalf("unexpected sync status: %+v", st)
	}

	// Second sync hits 304 Not Modified and preserves synced status.
	if err := s.SyncOnce(context.Background()); err != nil {
		t.Fatalf("second SyncOnce failed: %v", err)
	}
	if st := s.Status(); st.State != "synced" || st.TotalSyncs != 2 {
		t.Fatalf("expected 2 total syncs after 304, got %+v", st)
	}

	// Simulate fresh sidecar restart during registry outage: LoadLocalFallback loads cached v1.
	eng2 := policy.NewEngine()
	s2 := syncer.New(syncer.Config{
		RegistryURL: "http://127.0.0.1:1/unreachable",
		CachePath:   cacheFile,
	}, eng2)
	if err := s2.LoadLocalFallback(); err != nil {
		t.Fatalf("LoadLocalFallback failed: %v", err)
	}
	if !eng2.HasPolicy() || eng2.Snapshot().Version != 1 {
		t.Fatalf("expected cached policy v1 loaded on cold start")
	}
}

func TestSyncerRejectsCorruptedDigestFromRegistry(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":5,"default_action":"deny","digest":"corrupted-digest","tenants":{}}`))
	}))
	defer ts.Close()

	eng := policy.NewEngine()
	s := syncer.New(syncer.Config{
		RegistryURL:    ts.URL,
		RequestTimeout: 500 * time.Millisecond,
	}, eng)

	if err := s.SyncOnce(context.Background()); err == nil {
		t.Fatalf("expected SyncOnce to fail on corrupted digest")
	}
	if eng.HasPolicy() {
		t.Fatalf("engine must not load bundle with invalid digest")
	}
	if st := s.Status(); st.ConsecutiveFailures != 1 {
		t.Fatalf("expected 1 failure, got %+v", st)
	}
}
