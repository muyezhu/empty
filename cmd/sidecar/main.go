package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/muyezhu/mcp-policy-sidecar/internal/policy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/proxy"
	"github.com/muyezhu/mcp-policy-sidecar/internal/syncer"
)

func main() {
	var (
		proxyAddr       = flag.String("proxy-addr", envOrDefault("PROXY_ADDR", ":8080"), "Address for incoming MCP/model traffic")
		adminAddr       = flag.String("admin-addr", envOrDefault("ADMIN_ADDR", ":8081"), "Address for /startupz, /healthz, /readyz, /metrics")
		upstreamURL     = flag.String("upstream-url", envOrDefault("UPSTREAM_URL", "http://127.0.0.1:9000"), "Local upstream MCP worker URL")
		registryURL     = flag.String("registry-url", envOrDefault("REGISTRY_URL", "http://127.0.0.1:8090/v1/policies/bundle"), "Global MCP policy registry bundle URL")
		nodeID          = flag.String("node-id", envOrDefault("NODE_ID", ""), "Edge node identifier (defaults to hostname)")
		pollInterval    = flag.Duration("poll-interval", envDurationOrDefault("POLICY_POLL_INTERVAL", 1*time.Second), "Async policy sync poll interval")
		requestTimeout  = flag.Duration("sync-timeout", envDurationOrDefault("POLICY_SYNC_TIMEOUT", 2*time.Second), "HTTP timeout for registry sync")
		maxRetryBackoff = flag.Duration("max-retry-backoff", envDurationOrDefault("POLICY_MAX_RETRY_BACKOFF", 1500*time.Millisecond), "Maximum backoff during partition recovery")
		cachePath       = flag.String("cache-path", envOrDefault("POLICY_CACHE_PATH", "/tmp/mcp-policy-cache.json"), "Local disk path for last-known-good policy snapshot")
		bootstrapPath   = flag.String("bootstrap-path", envOrDefault("POLICY_BOOTSTRAP_PATH", ""), "Optional bootstrap policy file path")
		maxInspectBytes = flag.Int64("max-inspect-bytes", envInt64OrDefault("MAX_INSPECT_BYTES", 1<<20), "Maximum request body bytes to inspect")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	engine := policy.NewEngine()

	sync := syncer.New(syncer.Config{
		RegistryURL:     *registryURL,
		NodeID:          *nodeID,
		PollInterval:    *pollInterval,
		RequestTimeout:  *requestTimeout,
		MaxRetryBackoff: *maxRetryBackoff,
		CachePath:       *cachePath,
		BootstrapPath:   *bootstrapPath,
		Logger:          logger,
	}, engine)

	sidecarProxy, err := proxy.NewSidecarProxy(proxy.Config{
		UpstreamURL:     *upstreamURL,
		MaxInspectBytes: *maxInspectBytes,
	}, engine)
	if err != nil {
		logger.Error("failed to initialize sidecar proxy", "error", err)
		os.Exit(1)
	}

	adminHandler := proxy.NewAdminHandler(engine, sync, sidecarProxy.Metrics())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go sync.Run(ctx)

	proxyServer := &http.Server{
		Addr:              *proxyAddr,
		Handler:           sidecarProxy,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	adminServer := &http.Server{
		Addr:              *adminAddr,
		Handler:           adminHandler.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("starting MCP policy sidecar proxy", "addr", *proxyAddr, "upstream", *upstreamURL)
		if err := proxyServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		logger.Info("starting sidecar admin/health server", "addr", *adminAddr)
		if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining sidecar")
	case err := <-errCh:
		logger.Error("server error; initiating shutdown", "error", err)
	}

	adminHandler.SetShuttingDown()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_ = proxyServer.Shutdown(shutdownCtx)
	_ = adminServer.Shutdown(shutdownCtx)
	logger.Info("mcp-policy-sidecar stopped cleanly")
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDurationOrDefault(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envInt64OrDefault(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}
