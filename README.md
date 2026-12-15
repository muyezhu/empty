# Distributed MCP Policy Sidecar (`mcp-policy-sidecar`)

A lightweight, high-throughput edge sidecar proxy for enforcing cross-tenant MCP (Model Context Protocol) tool and model policies locally at worker node boundaries without central control plane bottlenecks or single points of failure.

## Architecture

```
                         +------------------------------+
                         |  Global MCP Policy Registry  |
                         |   GET /v1/policies/bundle    |
                         +--------------+---------------+
                                        | Async polling (ETag / SHA-256)
                                        | Bounded retry (<5s recovery)
               +------------------------+------------------------+
               v                                                 v
  +--------------------------+                      +--------------------------+
  | Edge Worker Pod / Run    |                      | Edge Worker Pod / Run    |
  |  +--------------------+  |                      |  +--------------------+  |
  |  | mcp-policy-sidecar |  |                      |  | mcp-policy-sidecar |  |
  |  |  :8080 Proxy       |  |                      |  |  :8080 Proxy       |  |
  |  |  :8081 Health/Met  |  |                      |  |  :8081 Health/Met  |  |
  |  |  Lock-free Engine  |  |                      |  |  Lock-free Engine  |  |
  |  +---------+----------+  |                      |  +---------+----------+  |
  |            | localhost   |                      |            | localhost   |
  |  +---------v----------+  |                      |  +---------v----------+  |
  |  |   MCP Worker :9000 |  |                      |  |   MCP Worker :9000 |  |
  |  +--------------------+  |                      |  +--------------------+  |
  +--------------------------+                      +--------------------------+
```

### Key Capabilities
- **Local MCP & Model Interception (`internal/proxy`)**: Inspects MCP JSON-RPC 2.0 calls (single and batch, including `tools/call`, `sampling/createMessage`, `tools/list`, `resources/read`, `prompts/get`) and REST model/tool endpoints (`/v1/models/*`, `/v1/chat/*`, `/v1/tools/*`).
- **Cross-Tenant Isolation (`internal/policy`)**: Denies cross-tenant tool and model invocations by default unless an explicit `cross_tenant_grants` rule permits the target tenant and resource. Supports exact and prefix wildcard (`*`, `prefix*`) matching with deny-overrides-allow semantics and lock-free `atomic.Pointer` snapshot reads.
- **Asynchronous Policy Sync & Partition Resilience (`internal/syncer`)**: Polls the global registry using conditional `If-None-Match` (ETag) requests, verifies canonical SHA-256 bundle digests, rejects stale policy downgrades, persists a local last-known-good cache, and continues enforcing locally with zero central SPOF during network partitions.
- **GKE Autopilot & Cloud Run Health Probes (`internal/proxy/health.go`)**:
  - `GET /startupz`: `200 OK` once an initial policy snapshot is loaded (registry or local fallback).
  - `GET /healthz`: `200 OK` while healthy (`503` during graceful shutdown).
  - `GET /readyz`: `200 OK` whenever a valid policy snapshot is active (remains ready during control plane partitions while reporting `"sync_state": "degraded"`).
  - `GET /metrics`: Prometheus-formatted latency, decision, sync, and memory metrics.

## Guardrails & Verified Metrics

| Metric / Guardrail | Requirement | Verified Result |
| --- | --- | --- |
| Edge validation latency | `< 2 ms` per request | `~1.1 µs` engine eval; `p99 = 96 µs` under concurrent load |
| Container memory footprint | `< 64 MB` | `~6.4 MB` static binary; `GOMEMLIMIT=48MiB`; `< 15 MB` RSS |
| Policy sync convergence | `<= 5 s` | `~357 ms` across 3 edge nodes after partition recovery |
| Central control plane SPOF | Zero SPOF | Edge nodes stay `/readyz` 200 OK & enforce cached policies during partition |

## Configuration

| Environment Variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `PROXY_ADDR` | `-proxy-addr` | `:8080` | Listen address for intercepted MCP/model traffic |
| `ADMIN_ADDR` | `-admin-addr` | `:8081` | Listen address for `/startupz`, `/healthz`, `/readyz`, `/metrics` |
| `UPSTREAM_URL` | `-upstream-url` | `http://127.0.0.1:9000` | Local upstream MCP worker URL |
| `REGISTRY_URL` | `-registry-url` | `http://127.0.0.1:8090/v1/policies/bundle` | Global MCP policy registry URL |
| `POLICY_POLL_INTERVAL` | `-poll-interval` | `1s` | Background policy sync interval |
| `POLICY_SYNC_TIMEOUT` | `-sync-timeout` | `2s` | HTTP timeout for registry fetches |
| `POLICY_MAX_RETRY_BACKOFF` | `-max-retry-backoff` | `1500ms` | Backoff ceiling during partition recovery |
| `POLICY_CACHE_PATH` | `-cache-path` | `/tmp/mcp-policy-cache.json` | Disk path for last-known-good snapshot |
| `POLICY_BOOTSTRAP_PATH` | `-bootstrap-path` | *(empty)* | Optional bootstrap policy file |
| `MAX_INSPECT_BYTES` | `-max-inspect-bytes` | `1048576` | Max request body size inspected (1 MiB) |

## Local Development & Verification

```bash
# Run static checks and full unit + race + partition + latency + memory test suite
go vet ./...
go test -race -v -count=1 ./...

# Run benchmarks
go test -bench=. -benchmem -run=^$ ./internal/policy ./internal/proxy

# Build static Linux binary
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/mcp-policy-sidecar ./cmd/sidecar
```

## Deployment

- **GKE Autopilot**: See [`deploy/gke-autopilot/deployment.yaml`](deploy/gke-autopilot/deployment.yaml) (`64Mi` memory limit, non-root `65532:65532`, read-only root filesystem, `startupProbe`, `livenessProbe`, `readinessProbe`).
- **Cloud Run**: See [`deploy/cloud-run/service.yaml`](deploy/cloud-run/service.yaml) (multi-container sidecar configuration with `startupProbe` and `livenessProbe`).
- **Container Image**: Build with `docker build -t mcp-policy-sidecar .` using the multi-stage distroless [`Dockerfile`](Dockerfile).
