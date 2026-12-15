package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Config defines all runtime and governance settings for the centralized
// agent fleet governance control plane.
type Config struct {
	// Region is the primary Google Cloud region where this control plane instance runs.
	Region string `json:"region"`
	// AllowedRegions lists all permitted regions for workloads, audit logs, and state replication.
	AllowedRegions []string `json:"allowed_regions"`
	// ListenAddr is the address for the data-plane governance proxy (e.g. ":8080").
	ListenAddr string `json:"listen_addr"`
	// AdminListenAddr is the address for the Enterprise Admin API & UI (e.g. ":8081").
	AdminListenAddr string `json:"admin_listen_addr"`
	// UpstreamURL is the primary backend agent/model service URL.
	UpstreamURL string `json:"upstream_url"`
	// FallbackURL is an optional secondary upstream URL used for automated failover.
	FallbackURL string `json:"fallback_url,omitempty"`
	// MaxPayloadBytes limits inbound request body size to protect backend services.
	MaxPayloadBytes int64 `json:"max_payload_bytes"`
	// InterceptionLatencyBudget is the maximum allowed middleware overhead per request.
	InterceptionLatencyBudget time.Duration `json:"interception_latency_budget"`
	// UpstreamTimeout is the per-attempt timeout when invoking upstream services.
	UpstreamTimeout time.Duration `json:"upstream_timeout"`
	// Retry configures automated retry behavior for transient upstream failures.
	Retry RetryConfig `json:"retry"`
	// CircuitBreaker configures automated failure isolation for unhealthy upstreams.
	CircuitBreaker CircuitBreakerConfig `json:"circuit_breaker"`
	// RateLimit configures global token-bucket throttling.
	RateLimit RateLimitConfig `json:"rate_limit"`
	// DataResidency configures strict regional residency rules for audit logs and state replication.
	DataResidency DataResidencyConfig `json:"data_residency"`
}

// RetryConfig configures bounded retry behavior for upstream errors and rate limits.
type RetryConfig struct {
	MaxRetries  int           `json:"max_retries"`
	BaseBackoff time.Duration `json:"base_backoff"`
	MaxBackoff  time.Duration `json:"max_backoff"`
}

// CircuitBreakerConfig configures the three-state circuit breaker.
type CircuitBreakerConfig struct {
	FailureThreshold int           `json:"failure_threshold"`
	RecoveryTimeout  time.Duration `json:"recovery_timeout"`
}

// RateLimitConfig configures token-bucket rate limiting.
type RateLimitConfig struct {
	RequestsPerSecond float64 `json:"requests_per_second"`
	Burst             int     `json:"burst"`
}

// DataResidencyConfig enforces regional boundaries on audit logging and state replication.
type DataResidencyConfig struct {
	StrictEnforcement  bool     `json:"strict_enforcement"`
	AuditRegion        string   `json:"audit_region"`
	ReplicationRegions []string `json:"replication_regions"`
}

// ValidationError aggregates all configuration validation failures discovered
// prior to runtime execution.
type ValidationError struct {
	Violations []string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("invalid control plane configuration (%d violation(s)): %s",
		len(e.Violations), strings.Join(e.Violations, "; "))
}

// DefaultConfig returns a production-ready default configuration targeting us-central1.
func DefaultConfig() Config {
	return Config{
		Region:                    "us-central1",
		AllowedRegions:            []string{"us-central1", "us-east1"},
		ListenAddr:                ":8080",
		AdminListenAddr:           ":8081",
		UpstreamURL:               "http://127.0.0.1:9000",
		MaxPayloadBytes:           1 << 20, // 1 MiB
		InterceptionLatencyBudget: 5 * time.Millisecond,
		UpstreamTimeout:           5 * time.Second,
		Retry: RetryConfig{
			MaxRetries:  2,
			BaseBackoff: 10 * time.Millisecond,
			MaxBackoff:  100 * time.Millisecond,
		},
		CircuitBreaker: CircuitBreakerConfig{
			FailureThreshold: 5,
			RecoveryTimeout:  15 * time.Second,
		},
		RateLimit: RateLimitConfig{
			RequestsPerSecond: 1000,
			Burst:             200,
		},
		DataResidency: DataResidencyConfig{
			StrictEnforcement:  true,
			AuditRegion:        "us-central1",
			ReplicationRegions: []string{"us-central1"},
		},
	}
}

// Validate checks every mandatory configuration option prior to runtime execution.
// It returns a *ValidationError listing all violations if any check fails.
func (c Config) Validate() error {
	var violations []string

	if strings.TrimSpace(c.Region) == "" {
		violations = append(violations, "region is required")
	}
	if len(c.AllowedRegions) == 0 {
		violations = append(violations, "allowed_regions must contain at least one region")
	} else if c.Region != "" && !slices.Contains(c.AllowedRegions, c.Region) {
		violations = append(violations, fmt.Sprintf("region %q must be present in allowed_regions", c.Region))
	}

	if strings.TrimSpace(c.ListenAddr) == "" {
		violations = append(violations, "listen_addr is required")
	}
	if strings.TrimSpace(c.AdminListenAddr) == "" {
		violations = append(violations, "admin_listen_addr is required")
	}

	if err := validateHTTPURL("upstream_url", c.UpstreamURL, true); err != nil {
		violations = append(violations, err.Error())
	}
	if err := validateHTTPURL("fallback_url", c.FallbackURL, false); err != nil {
		violations = append(violations, err.Error())
	}

	if c.MaxPayloadBytes <= 0 {
		violations = append(violations, "max_payload_bytes must be greater than 0")
	}
	if c.InterceptionLatencyBudget <= 0 || c.InterceptionLatencyBudget > 5*time.Millisecond {
		violations = append(violations, "interception_latency_budget must be > 0 and <= 5ms")
	}
	if c.UpstreamTimeout <= 0 {
		violations = append(violations, "upstream_timeout must be greater than 0")
	}

	if c.Retry.MaxRetries < 0 {
		violations = append(violations, "retry.max_retries must be >= 0")
	}
	if c.Retry.BaseBackoff <= 0 {
		violations = append(violations, "retry.base_backoff must be greater than 0")
	}
	if c.Retry.MaxBackoff < c.Retry.BaseBackoff {
		violations = append(violations, "retry.max_backoff must be >= retry.base_backoff")
	}

	if c.CircuitBreaker.FailureThreshold <= 0 {
		violations = append(violations, "circuit_breaker.failure_threshold must be greater than 0")
	}
	if c.CircuitBreaker.RecoveryTimeout <= 0 {
		violations = append(violations, "circuit_breaker.recovery_timeout must be greater than 0")
	}

	if c.RateLimit.RequestsPerSecond <= 0 {
		violations = append(violations, "rate_limit.requests_per_second must be greater than 0")
	}
	if c.RateLimit.Burst <= 0 {
		violations = append(violations, "rate_limit.burst must be greater than 0")
	}

	if strings.TrimSpace(c.DataResidency.AuditRegion) == "" {
		violations = append(violations, "data_residency.audit_region is required")
	} else if len(c.AllowedRegions) > 0 && !slices.Contains(c.AllowedRegions, c.DataResidency.AuditRegion) {
		violations = append(violations, fmt.Sprintf("data_residency.audit_region %q is outside allowed_regions", c.DataResidency.AuditRegion))
	}

	if len(c.DataResidency.ReplicationRegions) == 0 {
		violations = append(violations, "data_residency.replication_regions must contain at least one region")
	} else {
		for _, r := range c.DataResidency.ReplicationRegions {
			if strings.TrimSpace(r) == "" {
				violations = append(violations, "data_residency.replication_regions must not contain empty entries")
				continue
			}
			if len(c.AllowedRegions) > 0 && !slices.Contains(c.AllowedRegions, r) {
				violations = append(violations, fmt.Sprintf("data_residency.replication_regions entry %q is outside allowed_regions", r))
			}
			if c.DataResidency.StrictEnforcement && c.Region != "" && r != c.Region {
				violations = append(violations, fmt.Sprintf("strict data residency forbids cross-region replication to %q from %q", r, c.Region))
			}
		}
	}

	if c.DataResidency.StrictEnforcement && c.Region != "" && c.DataResidency.AuditRegion != "" && c.DataResidency.AuditRegion != c.Region {
		violations = append(violations, fmt.Sprintf("strict data residency requires audit_region %q to match control plane region %q", c.DataResidency.AuditRegion, c.Region))
	}

	if len(violations) > 0 {
		return &ValidationError{Violations: violations}
	}
	return nil
}

func validateHTTPURL(field, raw string, required bool) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New(field + " must be a valid http or https URL")
	}
	return nil
}
