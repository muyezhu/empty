"""Zero-dependency HTTP REST API server for the Semver Schema Registry and Transformation Proxy."""

from __future__ import annotations

from email.utils import format_datetime
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import re
from typing import Any
from urllib.parse import unquote, urlparse

from .errors import RegistryError
from .models import LifecycleMetadata
from .proxy import TransformationProxy
from .registry import SemverSchemaRegistry

_TOOL_SCHEMA_RE = re.compile(r"^/v1/tools/([^/]+)/schema$")
_TOOL_EXECUTE_RE = re.compile(r"^/v1/tools/([^/]+):execute$")
_TOOL_VERSIONS_RE = re.compile(r"^/v1/tools/([^/]+)/versions$")
_TOOL_DEPRECATE_RE = re.compile(r"^/v1/tools/([^/]+)/versions/([^/]+)/deprecate$")
_TOOL_ALIASES_RE = re.compile(r"^/v1/tools/([^/]+)/aliases$")
_TOOL_ALIAS_ITEM_RE = re.compile(r"^/v1/tools/([^/]+)/aliases/([^/]+)$")
_TOOL_TRANSFORMERS_RE = re.compile(r"^/v1/tools/([^/]+)/transformers$")


def _lifecycle_headers(lifecycle: LifecycleMetadata) -> dict[str, str]:
    """Generate RFC 8594 / draft-ietf-httpapi-deprecation-header headers."""
    headers: dict[str, str] = {}
    if lifecycle.deprecated_at is not None:
        headers["Deprecation"] = f"@{int(lifecycle.deprecated_at.timestamp())}"
    if lifecycle.sunset_at is not None:
        headers["Sunset"] = format_datetime(lifecycle.sunset_at, usegmt=True)
    return headers


class RegistryHTTPServer(ThreadingHTTPServer):
    """ThreadingHTTPServer holding references to the schema registry and transformation proxy."""

    allow_reuse_address = True

    def __init__(
        self,
        server_address: tuple[str, int],
        registry: SemverSchemaRegistry,
        proxy: TransformationProxy,
    ) -> None:
        self.registry = registry
        self.proxy = proxy
        super().__init__(server_address, RegistryRequestHandler)


class RegistryRequestHandler(BaseHTTPRequestHandler):
    """HTTP request handler exposing REST endpoints for the schema registry and runtime proxy."""

    server: RegistryHTTPServer  # type: ignore[assignment]

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        # Suppress noisy stderr logging during embedded/test runs
        return

    def _read_json_body(self) -> dict[str, Any]:
        length = int(self.headers.get("Content-Length", "0"))
        if length <= 0:
            return {}
        raw = self.rfile.read(length)
        try:
            parsed = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise ValueError(f"Invalid JSON request body: {exc}") from exc
        if not isinstance(parsed, dict):
            raise ValueError("JSON request body must be an object.")
        return parsed

    def _send_json(
        self,
        status: int,
        payload: dict[str, Any],
        extra_headers: dict[str, str] | None = None,
    ) -> None:
        body = json.dumps(payload, indent=None, sort_keys=True).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        if extra_headers:
            for k, v in extra_headers.items():
                self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def _handle_error(self, exc: Exception) -> None:
        if isinstance(exc, RegistryError):
            self._send_json(
                exc.status_code,
                {
                    "error": {
                        "code": exc.error_code,
                        "message": exc.message,
                        "details": exc.details,
                    }
                },
            )
            return
        if isinstance(exc, (ValueError, KeyError, TypeError)):
            self._send_json(
                HTTPStatus.BAD_REQUEST,
                {
                    "error": {
                        "code": "BAD_REQUEST",
                        "message": str(exc),
                    }
                },
            )
            return
        self._send_json(
            HTTPStatus.INTERNAL_SERVER_ERROR,
            {
                "error": {
                    "code": "INTERNAL_ERROR",
                    "message": str(exc),
                }
            },
        )

    def do_GET(self) -> None:  # noqa: N802
        try:
            path = urlparse(self.path).path

            if path == "/health":
                self._send_json(HTTPStatus.OK, {"status": "ok"})
                return

            if path == "/v1/tools":
                self._send_json(HTTPStatus.OK, {"tools": self.server.registry.list_tools()})
                return

            # GET /v1/tools/{tool_ref}/schema  (GetToolSchema)
            m = _TOOL_SCHEMA_RE.match(path)
            if m:
                tool_ref = unquote(m.group(1))
                caller_id = self.headers.get("X-Caller-Id")
                resolved = self.server.registry.get_tool_schema(tool_ref, caller_id=caller_id)
                headers = _lifecycle_headers(resolved.schema.lifecycle)
                self._send_json(HTTPStatus.OK, resolved.to_dict(), extra_headers=headers)
                return

            # GET /v1/tools/{tool_id}/versions
            m = _TOOL_VERSIONS_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                versions = self.server.registry.list_tool_versions(tool_id)
                self._send_json(
                    HTTPStatus.OK,
                    {"tool_id": tool_id, "versions": [v.to_dict() for v in versions]},
                )
                return

            # GET /v1/tools/{tool_id}/aliases
            m = _TOOL_ALIASES_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                aliases = self.server.registry.list_tool_aliases(tool_id)
                self._send_json(
                    HTTPStatus.OK,
                    {"tool_id": tool_id, "aliases": [a.to_dict() for a in aliases]},
                )
                return

            # GET /v1/tools/{tool_id}/transformers
            m = _TOOL_TRANSFORMERS_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                adapters = self.server.proxy.list_transformers(tool_id)
                self._send_json(
                    HTTPStatus.OK,
                    {"tool_id": tool_id, "transformers": [a.to_dict() for a in adapters]},
                )
                return

            self._send_json(
                HTTPStatus.NOT_FOUND,
                {"error": {"code": "NOT_FOUND", "message": f"Unknown route: GET {path}"}},
            )
        except Exception as exc:  # noqa: BLE001
            self._handle_error(exc)

    def do_POST(self) -> None:  # noqa: N802
        try:
            path = urlparse(self.path).path
            body = self._read_json_body()

            # POST /v1/tools  (RegisterTool)
            if path == "/v1/tools":
                schema = self.server.registry.register_tool(
                    tool_id=body["tool_id"],
                    version=body["version"],
                    input_schema=body["input_schema"],
                    description=body.get("description", ""),
                    output_schema=body.get("output_schema"),
                    endpoint=body.get("endpoint"),
                    aliases=body.get("aliases"),
                    set_as_default=bool(body.get("set_as_default", False)),
                    deprecated_at=body.get("deprecated_at"),
                    sunset_at=body.get("sunset_at"),
                    replacement_version=body.get("replacement_version"),
                    migration_guide=body.get("migration_guide"),
                )
                self._send_json(HTTPStatus.CREATED, schema.to_dict())
                return

            # POST /v1/tools/{tool_ref}:execute  (ExecuteTool)
            m = _TOOL_EXECUTE_RE.match(path)
            if m:
                tool_ref = unquote(m.group(1))
                caller_id = self.headers.get("X-Caller-Id") or body.get("caller_id")
                arguments = body.get("arguments", {})
                allow_sunset = bool(body.get("allow_sunset", False))
                result = self.server.proxy.execute_tool(
                    tool_ref,
                    arguments,
                    caller_id=caller_id,
                    allow_sunset=allow_sunset,
                )
                resolved = self.server.registry.resolve_tool_reference(tool_ref)
                headers = _lifecycle_headers(resolved.schema.lifecycle)
                headers["X-Resolved-Version"] = result.metadata.resolved_version
                headers["X-Backend-Version"] = result.metadata.backend_version
                headers["X-Transform-Latency-Ms"] = f"{result.metadata.total_transform_latency_ms:.4f}"
                self._send_json(HTTPStatus.OK, result.to_dict(), extra_headers=headers)
                return

            # POST /v1/tools/{tool_id}/aliases  (CreateToolAlias)
            m = _TOOL_ALIASES_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                alias = self.server.registry.create_tool_alias(
                    tool_id=tool_id,
                    alias=body["alias"],
                    target_version=body["target_version"],
                    description=body.get("description", ""),
                )
                self._send_json(HTTPStatus.CREATED, alias.to_dict())
                return

            # POST /v1/tools/{tool_id}/versions/{version}/deprecate
            m = _TOOL_DEPRECATE_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                version = unquote(m.group(2))
                updated = self.server.registry.deprecate_tool_version(
                    tool_id=tool_id,
                    version=version,
                    deprecated_at=body.get("deprecated_at"),
                    sunset_at=body.get("sunset_at"),
                    replacement_version=body.get("replacement_version"),
                    migration_guide=body.get("migration_guide"),
                )
                self._send_json(HTTPStatus.OK, updated.to_dict())
                return

            # POST /v1/transformers
            if path == "/v1/transformers":
                adapter = self.server.proxy.register_transformer(
                    tool_id=body["tool_id"],
                    from_version=body["from_version"],
                    to_version=body["to_version"],
                    input_rules=body.get("input_rules", ()),
                    output_rules=body.get("output_rules", ()),
                    description=body.get("description", ""),
                )
                self._send_json(HTTPStatus.CREATED, adapter.to_dict())
                return

            self._send_json(
                HTTPStatus.NOT_FOUND,
                {"error": {"code": "NOT_FOUND", "message": f"Unknown route: POST {path}"}},
            )
        except Exception as exc:  # noqa: BLE001
            self._handle_error(exc)

    def do_PUT(self) -> None:  # noqa: N802
        try:
            path = urlparse(self.path).path
            body = self._read_json_body()

            # PUT /v1/tools/{tool_id}/aliases/{alias}  (UpdateToolAlias)
            m = _TOOL_ALIAS_ITEM_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                alias_name = unquote(m.group(2))
                updated = self.server.registry.update_tool_alias(
                    tool_id=tool_id,
                    alias=alias_name,
                    target_version=body["target_version"],
                    description=body.get("description"),
                )
                self._send_json(HTTPStatus.OK, updated.to_dict())
                return

            self._send_json(
                HTTPStatus.NOT_FOUND,
                {"error": {"code": "NOT_FOUND", "message": f"Unknown route: PUT {path}"}},
            )
        except Exception as exc:  # noqa: BLE001
            self._handle_error(exc)

    def do_DELETE(self) -> None:  # noqa: N802
        try:
            path = urlparse(self.path).path

            # DELETE /v1/tools/{tool_id}/aliases/{alias}
            m = _TOOL_ALIAS_ITEM_RE.match(path)
            if m:
                tool_id = unquote(m.group(1))
                alias_name = unquote(m.group(2))
                self.server.registry.delete_tool_alias(tool_id, alias_name)
                self._send_json(HTTPStatus.OK, {"deleted": True, "tool_id": tool_id, "alias": alias_name})
                return

            self._send_json(
                HTTPStatus.NOT_FOUND,
                {"error": {"code": "NOT_FOUND", "message": f"Unknown route: DELETE {path}"}},
            )
        except Exception as exc:  # noqa: BLE001
            self._handle_error(exc)


def create_server(
    host: str = "127.0.0.1",
    port: int = 8080,
    *,
    registry: SemverSchemaRegistry | None = None,
    proxy: TransformationProxy | None = None,
) -> RegistryHTTPServer:
    """Create a configured RegistryHTTPServer instance."""
    reg = registry or SemverSchemaRegistry()
    prx = proxy or TransformationProxy(reg)
    return RegistryHTTPServer((host, port), reg, prx)
