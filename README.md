# Semver Schema Registry with Dynamic Alias Routing and Transformation Proxy

A zero-dependency Python implementation of a **Semantic-Versioned MCP Tool Schema Registry**, **Dynamic Alias Router**, and **Declarative Runtime Transformation Proxy** designed to enable zero-downtime backend microservice upgrades for Vertex AI / enterprise AI agent platforms.

## Features

- **Strict SemVer & Immutable Registrations (`RegisterTool`)**: Enforces `MAJOR.MINOR.PATCH` semantic versioning (accepting optional `v` prefix normalization) and rejects any attempt to modify an existing semver record (`409 Conflict`).
- **Dynamic Alias Routing (`CreateToolAlias`, `UpdateToolAlias`)**: Maps symbolic aliases (`latest`, `stable`, `v1`, etc.) to concrete semantic versions and automatically routes unversioned tool invocations to legacy default aliases (`default` or `v0`).
- **Declarative Schema Transformation Proxy (`ExecuteTool`)**: Bridges breaking schema changes between legacy agent contracts and upgraded backend microservices using composable declarative rules (`rename`, `set_default`, `set_constant`, `remove`, `cast`, `map_value`, `wrap`, `unwrap`, `compute_template`), supporting both input/output transformations, BFS multi-hop chaining, and strict `<5ms` latency tracking/enforcement.
- **Lifecycle Metadata & Deprecation Telemetry**: Tracks `deprecated_at`, `sunset_at`, `replacement_version`, and `migration_guide` metadata, emitting structured telemetry warnings (`TOOL_VERSION_DEPRECATED`, `TOOL_VERSION_SUNSET`) via Python logging and pluggable sinks, plus RFC-compliant HTTP `Deprecation` and `Sunset` headers.
- **REST HTTP API Server**: Thread-safe `ThreadingHTTPServer` exposing all registry, alias, transformer, lifecycle, and execution endpoints.

## Project Layout

```text
src/mcp_schema_registry/
├── errors.py        # Typed exception hierarchy with HTTP status codes
├── models.py        # Immutable dataclasses for schemas, aliases, lifecycle, rules, results
├── semver.py        # Strict MAJOR.MINOR.PATCH parser and tool_id@ref parser
├── validator.py     # Lightweight JSON Schema validator
├── transformer.py   # Declarative transformation engine (<5ms budget & multi-hop BFS)
├── telemetry.py     # Structured deprecation, sunset, and latency telemetry emitter
├── registry.py      # Thread-safe SemverSchemaRegistry
├── proxy.py         # Runtime TransformationProxy
└── server.py        # Zero-dependency REST HTTP API server
```

## Quickstart

```bash
# Run the test suite
PYTHONPATH=src python3 -m unittest discover -s tests -v

# Run the end-to-end v1.0.0 -> v2.0.0 zero-downtime upgrade demo
PYTHONPATH=src python3 examples/demo_upgrade.py
```

## REST API Endpoints

| Method | Path | Operation |
| --- | --- | --- |
| `POST` | `/v1/tools` | `RegisterTool` — register an immutable `MAJOR.MINOR.PATCH` tool schema |
| `GET` | `/v1/tools/{tool_ref}/schema` | `GetToolSchema` — resolve `tool_id@version`, `tool_id@alias`, or unversioned `tool_id` |
| `GET` | `/v1/tools/{tool_id}/versions` | List all registered semantic versions |
| `POST` | `/v1/tools/{tool_id}/versions/{version}/deprecate` | Attach `deprecated_at` / `sunset_at` lifecycle metadata |
| `POST` | `/v1/tools/{tool_id}/aliases` | `CreateToolAlias` — create a dynamic alias |
| `PUT` | `/v1/tools/{tool_id}/aliases/{alias}` | `UpdateToolAlias` — atomically retarget an existing alias |
| `DELETE` | `/v1/tools/{tool_id}/aliases/{alias}` | Delete an alias |
| `GET` | `/v1/tools/{tool_id}/aliases` | List all aliases for a tool |
| `POST` | `/v1/transformers` | Register a declarative schema transformation adapter |
| `POST` | `/v1/tools/{tool_ref}:execute` | `ExecuteTool` — validate, transform (`<5ms`), and invoke backend |
