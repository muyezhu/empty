package registry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
)

// Server is a lightweight reference/mock Global MCP Policy Registry HTTP server
// that serves versioned, digest-verified policy bundles with ETag support.
type Server struct {
	mu     sync.RWMutex
	bundle policy.PolicyBundle
	raw    []byte
	etag   string
}

// NewServer initializes a registry Server with the given initial PolicyBundle.
func NewServer(initial policy.PolicyBundle) (*Server, error) {
	s := &Server{}
	if err := s.SetBundle(initial); err != nil {
		return nil, err
	}
	return s, nil
}

// SetBundle validates, computes the canonical digest, and atomically publishes
// a new policy bundle version.
func (s *Server) SetBundle(bundle policy.PolicyBundle) error {
	if bundle.UpdatedAt.IsZero() {
		bundle.UpdatedAt = time.Now().UTC()
	}
	if bundle.DefaultAction == "" {
		bundle.DefaultAction = policy.ActionDeny
	}
	digest, err := bundle.ComputeDigest()
	if err != nil {
		return fmt.Errorf("compute bundle digest: %w", err)
	}
	bundle.Digest = digest

	if _, err := policy.Compile(bundle); err != nil {
		return fmt.Errorf("validate bundle: %w", err)
	}

	raw, err := json.Marshal(bundle)
	if err != nil {
		return fmt.Errorf("marshal bundle: %w", err)
	}

	s.mu.Lock()
	s.bundle = bundle
	s.raw = raw
	s.etag = `"` + digest + `"`
	s.mu.Unlock()
	return nil
}

// Bundle returns a copy of the currently published PolicyBundle.
func (s *Server) Bundle() policy.PolicyBundle {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bundle
}

// Handler returns an http.Handler exposing GET/PUT /v1/policies/bundle and /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/policies/bundle", s.handleBundle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

func (s *Server) handleBundle(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.RLock()
		raw := s.raw
		etag := s.etag
		version := s.bundle.Version
		s.mu.RUnlock()

		if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("X-Policy-Version", fmt.Sprintf("%d", version))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)

	case http.MethodPut:
		var bundle policy.PolicyBundle
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&bundle); err != nil {
			http.Error(w, fmt.Sprintf("invalid policy bundle: %v", err), http.StatusBadRequest)
			return
		}
		if err := s.SetBundle(bundle); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		updated := s.Bundle()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(updated)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
