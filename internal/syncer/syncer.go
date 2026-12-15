package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
)

const (
	defaultPollInterval    = 1 * time.Second
	defaultRequestTimeout  = 2 * time.Second
	defaultMaxRetryBackoff = 1500 * time.Millisecond
	maxBundleSizeBytes     = 4 << 20 // 4 MiB ceiling to protect 64MB memory budget
)

// Config configures the asynchronous global policy registry synchronizer.
type Config struct {
	RegistryURL     string
	NodeID          string
	PollInterval    time.Duration
	RequestTimeout  time.Duration
	MaxRetryBackoff time.Duration
	CachePath       string // Optional path to persist last-known-good policy bundle
	BootstrapPath   string // Optional path to load initial policy bundle if registry unreachable
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

// Status reports the current synchronization state of the edge sidecar.
type Status struct {
	State               string    `json:"state"` // "synced", "degraded", "initializing"
	PolicyVersion       int64     `json:"policy_version"`
	PolicyDigest        string    `json:"policy_digest"`
	LastSyncAttempt     time.Time `json:"last_sync_attempt,omitempty"`
	LastSuccessfulSync  time.Time `json:"last_successful_sync,omitempty"`
	ConsecutiveFailures int64     `json:"consecutive_failures"`
	TotalSyncs          int64     `json:"total_syncs"`
	TotalFailures       int64     `json:"total_failures"`
	LastError           string    `json:"last_error,omitempty"`
}

// Syncer asynchronously synchronizes policy bundles from the global MCP
// registry into the local lock-free policy.Engine.
type Syncer struct {
	cfg    Config
	engine *policy.Engine
	client *http.Client
	logger *slog.Logger

	mu     sync.RWMutex
	etag   string
	status Status
}

// New constructs a new asynchronous Syncer.
func New(cfg Config, engine *policy.Engine) *Syncer {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	if cfg.MaxRetryBackoff <= 0 {
		cfg.MaxRetryBackoff = defaultMaxRetryBackoff
	}
	if cfg.NodeID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "edge-node"
		}
		cfg.NodeID = host
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: cfg.RequestTimeout,
			Transport: &http.Transport{
				MaxIdleConns:        4,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     30 * time.Second,
			},
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Syncer{
		cfg:    cfg,
		engine: engine,
		client: client,
		logger: logger,
		status: Status{State: "initializing"},
	}
}

// LoadLocalFallback attempts to load a policy bundle from CachePath or
// BootstrapPath so the sidecar can enforce policies even if the global registry
// is partitioned at startup.
func (s *Syncer) LoadLocalFallback() error {
	paths := []string{}
	if s.cfg.CachePath != "" {
		paths = append(paths, s.cfg.CachePath)
	}
	if s.cfg.BootstrapPath != "" {
		paths = append(paths, s.cfg.BootstrapPath)
	}
	var lastErr error
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				lastErr = err
			}
			continue
		}
		var bundle policy.PolicyBundle
		if err := json.Unmarshal(raw, &bundle); err != nil {
			lastErr = fmt.Errorf("decode local policy %s: %w", p, err)
			continue
		}
		snap, err := s.engine.Update(bundle)
		if err != nil {
			lastErr = fmt.Errorf("load local policy %s: %w", p, err)
			continue
		}
		s.mu.Lock()
		s.status.PolicyVersion = snap.Version
		s.status.PolicyDigest = snap.Digest
		if s.status.State == "initializing" {
			s.status.State = "degraded"
		}
		s.mu.Unlock()
		s.logger.Info("loaded local fallback policy snapshot",
			"path", p, "version", snap.Version, "digest", snap.Digest)
		return nil
	}
	return lastErr
}

// SyncOnce performs a single conditional fetch against the global registry.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	if s.cfg.RegistryURL == "" {
		return errors.New("registry URL is empty")
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.RegistryURL, nil)
	if err != nil {
		s.recordFailure(err)
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Node-ID", s.cfg.NodeID)

	s.mu.RLock()
	etag := s.etag
	s.mu.RUnlock()
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		s.recordFailure(err)
		return err
	}
	defer resp.Body.Close()

	now := time.Now().UTC()
	if resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		s.mu.Lock()
		s.status.State = "synced"
		s.status.LastSyncAttempt = now
		s.status.LastSuccessfulSync = now
		s.status.ConsecutiveFailures = 0
		s.status.TotalSyncs++
		s.status.LastError = ""
		if snap := s.engine.Snapshot(); snap != nil {
			s.status.PolicyVersion = snap.Version
			s.status.PolicyDigest = snap.Digest
		}
		s.mu.Unlock()
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("registry returned HTTP %d", resp.StatusCode)
		s.recordFailure(err)
		return err
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBundleSizeBytes+1))
	if err != nil {
		s.recordFailure(err)
		return err
	}
	if len(body) > maxBundleSizeBytes {
		err := fmt.Errorf("policy bundle exceeds max size %d bytes", maxBundleSizeBytes)
		s.recordFailure(err)
		return err
	}

	var bundle policy.PolicyBundle
	if err := json.Unmarshal(body, &bundle); err != nil {
		err = fmt.Errorf("decode policy bundle: %w", err)
		s.recordFailure(err)
		return err
	}

	snap, err := s.engine.Update(bundle)
	if err != nil {
		s.recordFailure(err)
		return err
	}

	if s.cfg.CachePath != "" {
		if persistErr := s.persistCache(body); persistErr != nil {
			s.logger.Warn("failed to persist local policy cache", "path", s.cfg.CachePath, "error", persistErr)
		}
	}

	newETag := resp.Header.Get("ETag")
	if newETag == "" {
		newETag = `"` + snap.Digest + `"`
	}

	s.mu.Lock()
	s.etag = newETag
	s.status.State = "synced"
	s.status.PolicyVersion = snap.Version
	s.status.PolicyDigest = snap.Digest
	s.status.LastSyncAttempt = now
	s.status.LastSuccessfulSync = now
	s.status.ConsecutiveFailures = 0
	s.status.TotalSyncs++
	s.status.LastError = ""
	s.mu.Unlock()

	return nil
}

// Run continuously synchronizes policies in the background until ctx is
// canceled. On failure (e.g., network partition), it retains the last-known-good
// snapshot and retries with bounded backoff so recovery converges within 5s.
func (s *Syncer) Run(ctx context.Context) {
	// Attempt local fallback first so enforcement is active immediately if available.
	if err := s.LoadLocalFallback(); err != nil {
		s.logger.Warn("local fallback policy load failed", "error", err)
	}

	// Perform initial sync immediately.
	_ = s.SyncOnce(ctx)

	backoff := s.cfg.PollInterval
	for {
		wait := s.cfg.PollInterval
		s.mu.RLock()
		failures := s.status.ConsecutiveFailures
		s.mu.RUnlock()
		if failures > 0 {
			wait = backoff
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if err := s.SyncOnce(ctx); err != nil {
			backoff = min(backoff*2, s.cfg.MaxRetryBackoff)
			if backoff < s.cfg.PollInterval {
				backoff = s.cfg.PollInterval
			}
			s.logger.Warn("policy sync failed; continuing with last-known-good snapshot",
				"node_id", s.cfg.NodeID, "error", err, "next_retry", backoff)
		} else {
			backoff = s.cfg.PollInterval
		}
	}
}

// Status returns a copy of the current synchronization status.
func (s *Syncer) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status
}

func (s *Syncer) recordFailure(err error) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.LastSyncAttempt = now
	s.status.ConsecutiveFailures++
	s.status.TotalFailures++
	s.status.LastError = err.Error()
	if s.engine.HasPolicy() {
		s.status.State = "degraded"
	} else {
		s.status.State = "initializing"
	}
}

func (s *Syncer) persistCache(raw []byte) error {
	dir := filepath.Dir(s.cfg.CachePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp := s.cfg.CachePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.cfg.CachePath)
}
