package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigIsValid(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected DefaultConfig to be valid, got: %v", err)
	}
}

func TestValidateRejectsAllInvalidMandatoryOptions(t *testing.T) {
	cfg := Config{
		Region:                    "",
		AllowedRegions:            nil,
		ListenAddr:                "",
		AdminListenAddr:           "",
		UpstreamURL:               "",
		FallbackURL:               "ftp://invalid-scheme",
		MaxPayloadBytes:           0,
		InterceptionLatencyBudget: 10 * time.Millisecond,
		UpstreamTimeout:           0,
		Retry: RetryConfig{
			MaxRetries:  -1,
			BaseBackoff: 0,
			MaxBackoff:  -1 * time.Millisecond,
		},
		CircuitBreaker: CircuitBreakerConfig{
			FailureThreshold: 0,
			RecoveryTimeout:  0,
		},
		RateLimit: RateLimitConfig{
			RequestsPerSecond: 0,
			Burst:             0,
		},
		DataResidency: DataResidencyConfig{
			StrictEnforcement:  true,
			AuditRegion:        "",
			ReplicationRegions: nil,
		},
	}

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}

	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if len(valErr.Violations) < 15 {
		t.Fatalf("expected at least 15 violations, got %d: %v", len(valErr.Violations), valErr.Violations)
	}
	if !strings.Contains(valErr.Error(), "invalid control plane configuration") {
		t.Fatalf("unexpected error string: %s", valErr.Error())
	}
}

func TestValidateRegionalResidencyRules(t *testing.T) {
	t.Run("region outside allowed_regions", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Region = "europe-west1"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must be present in allowed_regions") {
			t.Fatalf("expected region not in allowed_regions error, got: %v", err)
		}
	})

	t.Run("audit_region outside allowed_regions", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DataResidency.AuditRegion = "asia-east1"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "audit_region") {
			t.Fatalf("expected audit_region error, got: %v", err)
		}
	})

	t.Run("strict residency forbids cross-region replication and audit", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DataResidency.StrictEnforcement = true
		cfg.DataResidency.AuditRegion = "us-east1"
		cfg.DataResidency.ReplicationRegions = []string{"us-central1", "us-east1", "europe-west1", ""}
		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected strict residency validation error")
		}
		for _, want := range []string{
			"must not contain empty entries",
			"outside allowed_regions",
			"forbids cross-region replication",
			"requires audit_region",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("expected error to contain %q, got: %v", want, err)
			}
		}
	})

	t.Run("non-strict residency allows multi-region within allowed_regions", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FallbackURL = "https://fallback.internal:8443"
		cfg.DataResidency.StrictEnforcement = false
		cfg.DataResidency.AuditRegion = "us-east1"
		cfg.DataResidency.ReplicationRegions = []string{"us-central1", "us-east1"}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected valid config, got: %v", err)
		}
	})

	t.Run("invalid upstream URL format", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.UpstreamURL = "://bad-url"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "upstream_url must be a valid http or https URL") {
			t.Fatalf("expected invalid upstream_url error, got: %v", err)
		}
	})
}
