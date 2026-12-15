package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/controlplane"
)

func main() {
	cfg := config.DefaultConfig()

	var allowedRegions string
	var replicationRegions string

	flag.StringVar(&cfg.Region, "region", envOrDefault("GOVERNANCE_REGION", cfg.Region), "Primary GCP region")
	flag.StringVar(&allowedRegions, "allowed-regions", envOrDefault("GOVERNANCE_ALLOWED_REGIONS", strings.Join(cfg.AllowedRegions, ",")), "Comma-separated allowed GCP regions")
	flag.StringVar(&cfg.ListenAddr, "listen", envOrDefault("GOVERNANCE_LISTEN_ADDR", cfg.ListenAddr), "Data-plane proxy listen address")
	flag.StringVar(&cfg.AdminListenAddr, "admin-listen", envOrDefault("GOVERNANCE_ADMIN_ADDR", cfg.AdminListenAddr), "Admin API & UI listen address")
	flag.StringVar(&cfg.UpstreamURL, "upstream", envOrDefault("GOVERNANCE_UPSTREAM_URL", cfg.UpstreamURL), "Primary upstream backend URL")
	flag.StringVar(&cfg.FallbackURL, "fallback", envOrDefault("GOVERNANCE_FALLBACK_URL", cfg.FallbackURL), "Optional fallback upstream URL")
	flag.StringVar(&cfg.DataResidency.AuditRegion, "audit-region", envOrDefault("GOVERNANCE_AUDIT_REGION", cfg.DataResidency.AuditRegion), "Audit log residency region")
	flag.StringVar(&replicationRegions, "replication-regions", envOrDefault("GOVERNANCE_REPLICATION_REGIONS", strings.Join(cfg.DataResidency.ReplicationRegions, ",")), "Comma-separated state replication regions")
	flag.BoolVar(&cfg.DataResidency.StrictEnforcement, "strict-residency", cfg.DataResidency.StrictEnforcement, "Enforce strict single-region data residency")
	flag.Parse()

	cfg.AllowedRegions = splitNonEmpty(allowedRegions)
	cfg.DataResidency.ReplicationRegions = splitNonEmpty(replicationRegions)

	cp, err := controlplane.New(cfg)
	if err != nil {
		log.Fatalf("control plane startup aborted: %v", err)
	}

	dataServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           cp.Interceptor,
		ReadHeaderTimeout: 5 * time.Second,
	}
	adminServer := &http.Server{
		Addr:              cfg.AdminListenAddr,
		Handler:           cp.AdminServer,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("data-plane governance proxy listening on %s -> upstream %s (region=%s)", cfg.ListenAddr, cfg.UpstreamURL, cfg.Region)
		if err := dataServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		log.Printf("admin control plane UI & API listening on %s", cfg.AdminListenAddr)
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("received signal %v, shutting down gracefully", sig)
	case err := <-errCh:
		log.Fatalf("server error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = dataServer.Shutdown(ctx)
	_ = adminServer.Shutdown(ctx)
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func splitNonEmpty(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
