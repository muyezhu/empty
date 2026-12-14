"""Runtime Transformation Proxy bridging versioned agent tool calls to upgraded backend microservices."""

from __future__ import annotations

from datetime import datetime
import threading
from typing import Any, Callable, Sequence

from .errors import (
    BackendNotFoundError,
    ToolNotFoundError,
    ToolVersionSunsetError,
    TransformationLatencyExceededError,
    VersionNotFoundError,
)
from .models import (
    ExecutionMetadata,
    ExecutionResult,
    SchemaTransformer,
    TransformRule,
)
from .registry import SemverSchemaRegistry
from .semver import SemVer, validate_tool_id
from .telemetry import TelemetryEmitter
from .transformer import TransformerStore
from .validator import validate_payload

BackendHandler = Callable[[dict[str, Any]], Any]


class TransformationProxy:
    """Executes MCP tool calls with alias resolution, declarative schema transformation, and deprecation telemetry."""

    def __init__(
        self,
        registry: SemverSchemaRegistry,
        *,
        telemetry: TelemetryEmitter | None = None,
        max_transform_latency_ms: float = 5.0,
        enforce_latency_budget: bool = True,
        reject_sunset: bool = True,
    ) -> None:
        self._lock = threading.RLock()
        self._registry = registry
        self._telemetry = telemetry or registry.telemetry
        self._max_transform_latency_ms = max_transform_latency_ms
        self._enforce_latency_budget = enforce_latency_budget
        self._reject_sunset = reject_sunset
        self._transformers = TransformerStore()
        # tool_id -> (active_backend_version, handler)
        self._active_backends: dict[str, tuple[SemVer, BackendHandler]] = {}
        # tool_id -> {version: handler} for version-pinned backends when multiple backends coexist
        self._versioned_backends: dict[str, dict[SemVer, BackendHandler]] = {}

    @property
    def registry(self) -> SemverSchemaRegistry:
        return self._registry

    @property
    def telemetry(self) -> TelemetryEmitter:
        return self._telemetry

    def register_backend(
        self,
        tool_id: str,
        backend_version: str | SemVer,
        handler: BackendHandler,
        *,
        replace_active: bool = True,
    ) -> None:
        """Bind a backend microservice handler to a registered tool version.

        When replace_active=True (the default), this upgrades the active backend for
        the tool so legacy version callers are transparently transformed to backend_version.
        """
        normalized_id = validate_tool_id(tool_id)
        semver = SemVer.parse(backend_version)
        # Ensure tool and version exist in registry
        self._registry.resolve_tool_reference(normalized_id, semver.canonical)

        with self._lock:
            if replace_active:
                self._active_backends[normalized_id] = (semver, handler)
                # Clear older pinned handlers when upgrading in-place so legacy callers route through transformer
                self._versioned_backends[normalized_id] = {semver: handler}
            else:
                self._versioned_backends.setdefault(normalized_id, {})[semver] = handler
                if normalized_id not in self._active_backends:
                    self._active_backends[normalized_id] = (semver, handler)

    def register_transformer(
        self,
        tool_id: str,
        from_version: str | SemVer,
        to_version: str | SemVer,
        input_rules: Sequence[TransformRule | dict[str, Any]] = (),
        output_rules: Sequence[TransformRule | dict[str, Any]] = (),
        *,
        description: str = "",
    ) -> SchemaTransformer:
        """Register a declarative SchemaTransformer bridging from_version -> to_version."""
        normalized_id = validate_tool_id(tool_id)
        src = SemVer.parse(from_version)
        dst = SemVer.parse(to_version)

        # Ensure both versions exist in the registry
        try:
            self._registry.resolve_tool_reference(normalized_id, src.canonical)
            self._registry.resolve_tool_reference(normalized_id, dst.canonical)
        except (ToolNotFoundError, VersionNotFoundError):
            raise

        parsed_in = tuple(
            r if isinstance(r, TransformRule) else TransformRule.from_dict(r)
            for r in input_rules
        )
        parsed_out = tuple(
            r if isinstance(r, TransformRule) else TransformRule.from_dict(r)
            for r in output_rules
        )

        adapter = SchemaTransformer(
            tool_id=normalized_id,
            from_version=src,
            to_version=dst,
            input_rules=parsed_in,
            output_rules=parsed_out,
            description=description,
        )
        return self._transformers.register(adapter)

    def list_transformers(self, tool_id: str) -> list[SchemaTransformer]:
        """List all registered transformers for a tool."""
        return self._transformers.list_for_tool(validate_tool_id(tool_id))

    def _select_backend(self, tool_id: str, resolved_version: SemVer) -> tuple[SemVer, BackendHandler]:
        with self._lock:
            versioned = self._versioned_backends.get(tool_id, {})
            if resolved_version in versioned:
                return resolved_version, versioned[resolved_version]
            active = self._active_backends.get(tool_id)
            if active is not None:
                return active
        raise BackendNotFoundError(
            f"No backend handler registered for tool '{tool_id}'."
        )

    def execute_tool(
        self,
        tool_ref: str,
        arguments: dict[str, Any],
        *,
        ref: str | None = None,
        caller_id: str | None = None,
        now: datetime | None = None,
        allow_sunset: bool = False,
    ) -> ExecutionResult:
        """Resolve, validate, transform (if needed), and execute a tool call (ExecuteTool API)."""
        resolved = self._registry.resolve_tool_reference(tool_ref, ref)
        caller_schema = resolved.schema
        tool_id = caller_schema.tool_id
        resolved_ver = caller_schema.version
        warnings: list[dict[str, Any]] = []

        # 1. Lifecycle enforcement & deprecation telemetry
        lifecycle = caller_schema.lifecycle
        if lifecycle.is_sunset_at(now):
            event = self._telemetry.emit_sunset_violation(
                tool_id=tool_id,
                version=resolved_ver.canonical,
                lifecycle=lifecycle,
                resolved_via=resolved.resolved_via,
                alias_used=resolved.alias_used,
                caller_id=caller_id,
                operation="ExecuteTool",
            )
            warnings.append(event.to_dict())
            if self._reject_sunset and not allow_sunset:
                raise ToolVersionSunsetError(
                    event.message,
                    details=event.attributes,
                )
        elif lifecycle.is_deprecated_at(now):
            event = self._telemetry.emit_deprecation_warning(
                tool_id=tool_id,
                version=resolved_ver.canonical,
                lifecycle=lifecycle,
                resolved_via=resolved.resolved_via,
                alias_used=resolved.alias_used,
                caller_id=caller_id,
                operation="ExecuteTool",
            )
            warnings.append(event.to_dict())

        # 2. Validate incoming arguments against caller's resolved schema contract
        validate_payload(arguments, caller_schema.input_schema, context=f"input({caller_schema.qualified_name})")

        # 3. Select target backend and transform arguments if versions differ
        backend_ver, backend_handler = self._select_backend(tool_id, resolved_ver)
        transformed = False
        transform_path: list[SchemaTransformer] = []
        in_latency_ms = 0.0
        out_latency_ms = 0.0
        backend_args = arguments

        if resolved_ver != backend_ver:
            transformed = True
            try:
                backend_args, transform_path, in_latency_ms = self._transformers.transform_input(
                    tool_id,
                    resolved_ver,
                    backend_ver,
                    arguments,
                    max_latency_ms=self._max_transform_latency_ms,
                    enforce_latency_budget=self._enforce_latency_budget,
                )
            except TransformationLatencyExceededError as exc:
                self._telemetry.emit_latency_warning(
                    tool_id=tool_id,
                    from_version=resolved_ver.canonical,
                    to_version=backend_ver.canonical,
                    latency_ms=exc.details.get("latency_ms", 0.0),
                    budget_ms=self._max_transform_latency_ms,
                )
                raise

            if in_latency_ms > self._max_transform_latency_ms:
                warn_event = self._telemetry.emit_latency_warning(
                    tool_id=tool_id,
                    from_version=resolved_ver.canonical,
                    to_version=backend_ver.canonical,
                    latency_ms=in_latency_ms,
                    budget_ms=self._max_transform_latency_ms,
                )
                warnings.append(warn_event.to_dict())

            # Validate transformed payload against backend's schema contract
            backend_schema = self._registry.resolve_tool_reference(tool_id, backend_ver.canonical).schema
            validate_payload(
                backend_args,
                backend_schema.input_schema,
                context=f"transformed_input({backend_schema.qualified_name})",
            )

        # 4. Invoke backend microservice handler
        raw_output = backend_handler(backend_args)

        # 5. Transform output back to caller's schema contract if output rules exist
        final_output = raw_output
        if transformed and transform_path:
            remaining_budget = max(0.0, self._max_transform_latency_ms - in_latency_ms)
            try:
                final_output, out_latency_ms = self._transformers.transform_output(
                    transform_path,
                    raw_output,
                    max_latency_ms=remaining_budget,
                    enforce_latency_budget=self._enforce_latency_budget,
                )
            except TransformationLatencyExceededError as exc:
                total_ms = in_latency_ms + exc.details.get("latency_ms", 0.0)
                self._telemetry.emit_latency_warning(
                    tool_id=tool_id,
                    from_version=backend_ver.canonical,
                    to_version=resolved_ver.canonical,
                    latency_ms=total_ms,
                    budget_ms=self._max_transform_latency_ms,
                )
                raise

        total_latency_ms = in_latency_ms + out_latency_ms
        if transformed and total_latency_ms > self._max_transform_latency_ms:
            warn_event = self._telemetry.emit_latency_warning(
                tool_id=tool_id,
                from_version=resolved_ver.canonical,
                to_version=backend_ver.canonical,
                latency_ms=total_latency_ms,
                budget_ms=self._max_transform_latency_ms,
            )
            warnings.append(warn_event.to_dict())

        # 6. Validate final output against caller's output schema if defined
        if caller_schema.output_schema is not None:
            validate_payload(
                final_output,
                caller_schema.output_schema,
                context=f"output({caller_schema.qualified_name})",
            )

        metadata = ExecutionMetadata(
            tool_id=tool_id,
            requested_ref=resolved.requested_ref,
            resolved_version=resolved_ver.canonical,
            resolved_via=resolved.resolved_via,
            alias_used=resolved.alias_used,
            backend_version=backend_ver.canonical,
            transformed=transformed,
            transformation_path=tuple(
                f"{a.from_version.canonical}->{a.to_version.canonical}" for a in transform_path
            ),
            input_transform_latency_ms=in_latency_ms,
            output_transform_latency_ms=out_latency_ms,
            total_transform_latency_ms=total_latency_ms,
            warnings=tuple(warnings),
        )
        return ExecutionResult(output=final_output, metadata=metadata)

    ExecuteTool = execute_tool
