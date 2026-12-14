"""Structured telemetry for deprecation warnings, sunset violations, and transformation latency."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
import json
import logging
import threading
from typing import Any, Protocol

from .models import LifecycleMetadata, utc_now

logger = logging.getLogger("mcp_schema_registry.telemetry")


@dataclass(frozen=True)
class TelemetryEvent:
    """Structured telemetry event emitted by the registry or transformation proxy."""

    event_type: str
    severity: str
    tool_id: str
    version: str
    message: str
    timestamp: datetime = field(default_factory=utc_now)
    attributes: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "event_type": self.event_type,
            "severity": self.severity,
            "tool_id": self.tool_id,
            "version": self.version,
            "message": self.message,
            "timestamp": self.timestamp.isoformat(),
            "attributes": dict(self.attributes),
        }


class TelemetrySink(Protocol):
    """Protocol for pluggable telemetry destinations (e.g. Cloud Logging, OpenTelemetry, tests)."""

    def emit(self, event: TelemetryEvent) -> None: ...


class LoggingTelemetrySink:
    """Telemetry sink that writes structured JSON warnings/errors to Python logging."""

    def __init__(self, target_logger: logging.Logger | None = None) -> None:
        self._logger = target_logger or logger

    def emit(self, event: TelemetryEvent) -> None:
        serialized = json.dumps(event.to_dict(), sort_keys=True)
        if event.severity == "ERROR":
            self._logger.error(serialized)
        else:
            self._logger.warning(serialized)


class InMemoryTelemetrySink:
    """Thread-safe in-memory telemetry sink useful for diagnostics and automated testing."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._events: list[TelemetryEvent] = []

    def emit(self, event: TelemetryEvent) -> None:
        with self._lock:
            self._events.append(event)

    @property
    def events(self) -> list[TelemetryEvent]:
        with self._lock:
            return list(self._events)

    def clear(self) -> None:
        with self._lock:
            self._events.clear()


class TelemetryEmitter:
    """Central telemetry dispatcher for deprecation, sunset, and latency events."""

    def __init__(self, sinks: list[TelemetrySink] | None = None) -> None:
        self._lock = threading.Lock()
        self._sinks: list[TelemetrySink] = list(sinks) if sinks is not None else [LoggingTelemetrySink()]

    def add_sink(self, sink: TelemetrySink) -> None:
        with self._lock:
            self._sinks.append(sink)

    def emit(self, event: TelemetryEvent) -> TelemetryEvent:
        with self._lock:
            sinks = list(self._sinks)
        for sink in sinks:
            sink.emit(event)
        return event

    def emit_deprecation_warning(
        self,
        *,
        tool_id: str,
        version: str,
        lifecycle: LifecycleMetadata,
        resolved_via: str,
        alias_used: str | None = None,
        caller_id: str | None = None,
        operation: str = "ExecuteTool",
    ) -> TelemetryEvent:
        sunset_str = lifecycle.sunset_at.isoformat() if lifecycle.sunset_at else "unspecified"
        replacement = lifecycle.replacement_version or "latest"
        msg = (
            f"Tool '{tool_id}@{version}' is deprecated (sunset: {sunset_str}). "
            f"Migrate to '{replacement}'."
        )
        if lifecycle.migration_guide:
            msg = f"{msg} Migration guide: {lifecycle.migration_guide}"

        event = TelemetryEvent(
            event_type="TOOL_VERSION_DEPRECATED",
            severity="WARNING",
            tool_id=tool_id,
            version=version,
            message=msg,
            attributes={
                "operation": operation,
                "resolved_via": resolved_via,
                "alias_used": alias_used,
                "caller_id": caller_id,
                "deprecated_at": lifecycle.deprecated_at.isoformat() if lifecycle.deprecated_at else None,
                "sunset_at": lifecycle.sunset_at.isoformat() if lifecycle.sunset_at else None,
                "replacement_version": lifecycle.replacement_version,
                "migration_guide": lifecycle.migration_guide,
            },
        )
        return self.emit(event)

    def emit_sunset_violation(
        self,
        *,
        tool_id: str,
        version: str,
        lifecycle: LifecycleMetadata,
        resolved_via: str,
        alias_used: str | None = None,
        caller_id: str | None = None,
        operation: str = "ExecuteTool",
    ) -> TelemetryEvent:
        sunset_str = lifecycle.sunset_at.isoformat() if lifecycle.sunset_at else "unknown"
        msg = (
            f"Tool '{tool_id}@{version}' reached sunset on {sunset_str} and is retired."
        )
        event = TelemetryEvent(
            event_type="TOOL_VERSION_SUNSET",
            severity="ERROR",
            tool_id=tool_id,
            version=version,
            message=msg,
            attributes={
                "operation": operation,
                "resolved_via": resolved_via,
                "alias_used": alias_used,
                "caller_id": caller_id,
                "deprecated_at": lifecycle.deprecated_at.isoformat() if lifecycle.deprecated_at else None,
                "sunset_at": lifecycle.sunset_at.isoformat() if lifecycle.sunset_at else None,
                "replacement_version": lifecycle.replacement_version,
                "migration_guide": lifecycle.migration_guide,
            },
        )
        return self.emit(event)

    def emit_latency_warning(
        self,
        *,
        tool_id: str,
        from_version: str,
        to_version: str,
        latency_ms: float,
        budget_ms: float,
    ) -> TelemetryEvent:
        msg = (
            f"Schema transformation for '{tool_id}' ({from_version} -> {to_version}) "
            f"took {latency_ms:.3f}ms, exceeding {budget_ms:.3f}ms budget."
        )
        event = TelemetryEvent(
            event_type="TRANSFORMATION_LATENCY_EXCEEDED",
            severity="WARNING",
            tool_id=tool_id,
            version=from_version,
            message=msg,
            attributes={
                "from_version": from_version,
                "to_version": to_version,
                "latency_ms": round(latency_ms, 4),
                "budget_ms": budget_ms,
            },
        )
        return self.emit(event)
