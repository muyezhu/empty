package controlplane

import (
	"net/http"

	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/admin"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/config"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/middleware"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/policy"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/residency"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/resilience"
	"github.com/muyezhu/gcp-agent-fleet-governance/pkg/telemetry"
)

// ControlPlane bundles all validated data-plane and admin control-plane components.
type ControlPlane struct {
	Config      config.Config
	Enforcer    *residency.Enforcer
	Collector   *telemetry.Collector
	Replicator  *policy.InMemoryReplicator
	Engine      *policy.Engine
	RateLimiter *resilience.RateLimiter
	Breaker     *resilience.CircuitBreaker
	Executor    *resilience.Executor
	Interceptor *middleware.Interceptor
	AdminServer *admin.Server
}

// New validates all mandatory configuration options prior to runtime execution
// and constructs a ready-to-serve ControlPlane instance.
func New(cfg config.Config) (*ControlPlane, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	enforcer := residency.NewEnforcer(cfg.Region, cfg.AllowedRegions, cfg.DataResidency)
	collector := telemetry.NewCollector(enforcer, 2000)
	replicator := policy.NewInMemoryReplicator()
	engine := policy.NewEngine(enforcer, collector, replicator)
	limiter := resilience.NewRateLimiter(cfg.RateLimit)
	breaker := resilience.NewCircuitBreaker(cfg.CircuitBreaker)

	httpClient := &http.Client{
		Timeout: cfg.UpstreamTimeout,
	}
	executor := resilience.NewExecutor(httpClient, cfg.Retry, breaker, cfg.FallbackURL, collector)
	interceptor := middleware.NewInterceptor(cfg, engine, limiter, executor, collector)
	adminSrv := admin.NewServer(engine, collector)

	return &ControlPlane{
		Config:      cfg,
		Enforcer:    enforcer,
		Collector:   collector,
		Replicator:  replicator,
		Engine:      engine,
		RateLimiter: limiter,
		Breaker:     breaker,
		Executor:    executor,
		Interceptor: interceptor,
		AdminServer: adminSrv,
	}, nil
}
