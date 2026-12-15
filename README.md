# Google Cloud Agent Fleet Governance — Centralized Control Plane

A lightweight, zero-dependency Go control plane providing centralized policy enforcement, request interception, real-time telemetry/audit logging, regional data residency guardrails, and automated resilience (retries, rate limiting, circuit breaking, and graceful degradation) for Google Cloud agent fleets.

## Architecture

- **`pkg/config`**: Pre-runtime configuration validation ensuring every mandatory setting (regions, upstream/fallback URLs, payload limits, latency budgets, retry/circuit-breaker/rate-limit thresholds, and regional data residency constraints) is verified before startup.
- **`pkg/residency`**: Strict regional data residency enforcement for audit log emission, state replication, and workload routing.
- **`pkg/telemetry`**: Real-time telemetry collector (p50/p95/p99/max interception latency, compliance coverage, retries, fallbacks, zero unhandled errors) and immutable residency-bound audit event stream.
- **`pkg/policy`**: High-speed, thread-safe policy and agent fleet governance engine with immediate global enforcement, payload validation, and compliant regional state replication.
- **`pkg/resilience`**: Token-bucket rate limiter, three-state circuit breaker (`CLOSED` / `OPEN` / `HALF_OPEN`), bounded retry executor, secondary upstream failover, and backward-compatible graceful degradation.
- **`pkg/middleware`**: Transparent HTTP data-plane proxy preserving existing API contracts (method, path, query, headers, body, status codes) with sub-5ms interception overhead and panic recovery.
- **`pkg/admin`**: Unified Enterprise Administrator REST API (`/api/v1/policies`, `/api/v1/agents`, `/api/v1/telemetry`, `/api/v1/audit`) and real-time Web Dashboard UI (`/`).
- **`cmd/control-plane`**: Production CLI entrypoint with environment/flag configuration and graceful shutdown.

## Quickstart

```bash
# Run unit, integration, and race-detector tests
go test -race -v -coverprofile=coverage.out ./...

# Inspect code coverage
go tool cover -func=coverage.out

# Run peak-load latency benchmarks (verifies sub-5ms interception overhead)
go test -bench=. -benchmem ./test/...

# Start the control plane
go run ./cmd/control-plane \
  -region=us-central1 \
  -allowed-regions=us-central1,us-east1 \
  -audit-region=us-central1 \
  -replication-regions=us-central1 \
  -upstream=http://127.0.0.1:9000 \
  -listen=:8080 \
  -admin-listen=:8081
```

## Admin Control Plane Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/` | Unified Enterprise Governance Dashboard UI |
| `GET` | `/healthz` | Health check |
| `GET` | `/api/v1/policies` | List active governance policies |
| `POST` | `/api/v1/policies` | Create/enforce a policy globally |
| `PUT` | `/api/v1/policies/{id}` | Update an existing policy |
| `DELETE` | `/api/v1/policies/{id}` | Delete a policy |
| `GET` | `/api/v1/agents` | List registered agent instances |
| `POST` | `/api/v1/agents` | Register an agent instance |
| `GET` | `/api/v1/telemetry` | Real-time telemetry & latency percentiles |
| `GET` | `/api/v1/audit?limit=50` | Recent residency-verified audit events |
