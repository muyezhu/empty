"""Immutable data models for tool schemas, aliases, lifecycle metadata, transforms, and execution results."""

from __future__ import annotations

from copy import deepcopy
from dataclasses import dataclass, field
from datetime import datetime, timezone
from enum import Enum
from typing import Any

from .errors import InvalidLifecycleError
from .semver import SemVer


def utc_now() -> datetime:
    """Return current UTC datetime."""
    return datetime.now(timezone.utc)


def ensure_utc(dt: datetime | None) -> datetime | None:
    """Normalize a datetime to timezone-aware UTC."""
    if dt is None:
        return None
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def parse_iso_datetime(value: str | datetime | None) -> datetime | None:
    """Parse an ISO-8601 string or datetime into a UTC-aware datetime."""
    if value is None:
        return None
    if isinstance(value, datetime):
        return ensure_utc(value)
    if isinstance(value, str):
        normalized = value.strip()
        if normalized.endswith("Z"):
            normalized = normalized[:-1] + "+00:00"
        return ensure_utc(datetime.fromisoformat(normalized))
    raise InvalidLifecycleError(f"Expected ISO-8601 datetime string or datetime object, got {type(value).__name__}.")


class LifecycleStatus(str, Enum):
    """Lifecycle status of a registered tool schema version."""

    ACTIVE = "ACTIVE"
    DEPRECATED = "DEPRECATED"
    SUNSET = "SUNSET"


@dataclass(frozen=True)
class LifecycleMetadata:
    """Lifecycle metadata tracking deprecation and sunset deadlines for a tool version."""

    deprecated_at: datetime | None = None
    sunset_at: datetime | None = None
    replacement_version: str | None = None
    migration_guide: str | None = None

    def __post_init__(self) -> None:
        dep = ensure_utc(self.deprecated_at)
        sun = ensure_utc(self.sunset_at)
        object.__setattr__(self, "deprecated_at", dep)
        object.__setattr__(self, "sunset_at", sun)
        if dep is not None and sun is not None and sun < dep:
            raise InvalidLifecycleError(
                f"sunset_at ({sun.isoformat()}) cannot be earlier than deprecated_at ({dep.isoformat()})."
            )

    def status_at(self, now: datetime | None = None) -> LifecycleStatus:
        """Compute the effective lifecycle status at a given timestamp."""
        current = ensure_utc(now) or utc_now()
        if self.sunset_at is not None and current >= self.sunset_at:
            return LifecycleStatus.SUNSET
        if self.deprecated_at is not None and current >= self.deprecated_at:
            return LifecycleStatus.DEPRECATED
        return LifecycleStatus.ACTIVE

    def is_deprecated_at(self, now: datetime | None = None) -> bool:
        """Return True if the version is deprecated or sunset at the given timestamp."""
        return self.status_at(now) in (LifecycleStatus.DEPRECATED, LifecycleStatus.SUNSET)

    def is_sunset_at(self, now: datetime | None = None) -> bool:
        """Return True if the version has reached or passed its sunset timestamp."""
        return self.status_at(now) == LifecycleStatus.SUNSET

    def to_dict(self, now: datetime | None = None) -> dict[str, Any]:
        return {
            "status": self.status_at(now).value,
            "deprecated_at": self.deprecated_at.isoformat() if self.deprecated_at else None,
            "sunset_at": self.sunset_at.isoformat() if self.sunset_at else None,
            "replacement_version": self.replacement_version,
            "migration_guide": self.migration_guide,
        }


@dataclass(frozen=True)
class ToolSchema:
    """Immutable semantic-versioned tool schema record."""

    tool_id: str
    version: SemVer
    input_schema: dict[str, Any]
    description: str = ""
    output_schema: dict[str, Any] | None = None
    endpoint: str | None = None
    created_at: datetime = field(default_factory=utc_now)
    lifecycle: LifecycleMetadata = field(default_factory=LifecycleMetadata)

    def __post_init__(self) -> None:
        object.__setattr__(self, "input_schema", deepcopy(self.input_schema))
        if self.output_schema is not None:
            object.__setattr__(self, "output_schema", deepcopy(self.output_schema))
        object.__setattr__(self, "created_at", ensure_utc(self.created_at) or utc_now())

    @property
    def qualified_name(self) -> str:
        """Canonical tool_id@MAJOR.MINOR.PATCH identifier."""
        return f"{self.tool_id}@{self.version.canonical}"

    def snapshot(self) -> ToolSchema:
        """Return an isolated deep copy so callers cannot mutate registry internals."""
        return ToolSchema(
            tool_id=self.tool_id,
            version=self.version,
            input_schema=deepcopy(self.input_schema),
            description=self.description,
            output_schema=deepcopy(self.output_schema) if self.output_schema is not None else None,
            endpoint=self.endpoint,
            created_at=self.created_at,
            lifecycle=self.lifecycle,
        )

    def to_dict(self, now: datetime | None = None) -> dict[str, Any]:
        return {
            "tool_id": self.tool_id,
            "version": self.version.canonical,
            "qualified_name": self.qualified_name,
            "description": self.description,
            "input_schema": deepcopy(self.input_schema),
            "output_schema": deepcopy(self.output_schema) if self.output_schema is not None else None,
            "endpoint": self.endpoint,
            "created_at": self.created_at.isoformat(),
            "lifecycle": self.lifecycle.to_dict(now),
        }


@dataclass(frozen=True)
class ToolAlias:
    """Dynamic alias mapping a symbolic name (e.g. 'stable', 'v1', 'default') to a semver."""

    tool_id: str
    alias: str
    target_version: SemVer
    description: str = ""
    updated_at: datetime = field(default_factory=utc_now)

    def __post_init__(self) -> None:
        object.__setattr__(self, "updated_at", ensure_utc(self.updated_at) or utc_now())

    def to_dict(self) -> dict[str, Any]:
        return {
            "tool_id": self.tool_id,
            "alias": self.alias,
            "target_version": self.target_version.canonical,
            "description": self.description,
            "updated_at": self.updated_at.isoformat(),
        }


@dataclass(frozen=True)
class ResolvedTool:
    """Result of resolving a tool reference (semver, alias, or unversioned legacy default)."""

    schema: ToolSchema
    requested_ref: str | None
    resolved_via: str  # "semver", "alias", or "legacy_default"
    alias_used: str | None = None

    def to_dict(self, now: datetime | None = None) -> dict[str, Any]:
        return {
            "schema": self.schema.to_dict(now),
            "requested_ref": self.requested_ref,
            "resolved_via": self.resolved_via,
            "alias_used": self.alias_used,
        }


class TransformOperation(str, Enum):
    """Supported declarative schema transformation operations."""

    RENAME = "rename"
    SET_DEFAULT = "set_default"
    SET_CONSTANT = "set_constant"
    REMOVE = "remove"
    CAST = "cast"
    MAP_VALUE = "map_value"
    WRAP = "wrap"
    UNWRAP = "unwrap"
    COMPUTE_TEMPLATE = "compute_template"


@dataclass(frozen=True)
class TransformRule:
    """A single declarative transformation rule applied to a JSON argument payload."""

    op: TransformOperation
    source: str | None = None
    target: str | None = None
    value: Any = None
    target_type: str | None = None
    mapping: dict[Any, Any] | None = None
    default: Any = None
    fields: tuple[str, ...] = ()
    template: str | None = None
    if_none: bool = False

    def __post_init__(self) -> None:
        if isinstance(self.op, str):
            object.__setattr__(self, "op", TransformOperation(self.op))
        if self.mapping is not None:
            object.__setattr__(self, "mapping", deepcopy(self.mapping))
        if isinstance(self.fields, list):
            object.__setattr__(self, "fields", tuple(self.fields))

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> TransformRule:
        """Construct a TransformRule from a JSON-compatible dictionary."""
        return cls(
            op=TransformOperation(data["op"]),
            source=data.get("source"),
            target=data.get("target"),
            value=data.get("value"),
            target_type=data.get("target_type"),
            mapping=data.get("mapping"),
            default=data.get("default"),
            fields=tuple(data.get("fields", ())),
            template=data.get("template"),
            if_none=bool(data.get("if_none", False)),
        )

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {"op": self.op.value}
        if self.source is not None:
            out["source"] = self.source
        if self.target is not None:
            out["target"] = self.target
        if self.value is not None:
            out["value"] = deepcopy(self.value)
        if self.target_type is not None:
            out["target_type"] = self.target_type
        if self.mapping is not None:
            out["mapping"] = deepcopy(self.mapping)
        if self.default is not None:
            out["default"] = deepcopy(self.default)
        if self.fields:
            out["fields"] = list(self.fields)
        if self.template is not None:
            out["template"] = self.template
        if self.if_none:
            out["if_none"] = True
        return out


@dataclass(frozen=True)
class SchemaTransformer:
    """Declarative adapter transforming payloads between two semantic versions of a tool."""

    tool_id: str
    from_version: SemVer
    to_version: SemVer
    input_rules: tuple[TransformRule, ...] = ()
    output_rules: tuple[TransformRule, ...] = ()
    description: str = ""

    def __post_init__(self) -> None:
        object.__setattr__(self, "input_rules", tuple(self.input_rules))
        object.__setattr__(self, "output_rules", tuple(self.output_rules))

    def to_dict(self) -> dict[str, Any]:
        return {
            "tool_id": self.tool_id,
            "from_version": self.from_version.canonical,
            "to_version": self.to_version.canonical,
            "input_rules": [r.to_dict() for r in self.input_rules],
            "output_rules": [r.to_dict() for r in self.output_rules],
            "description": self.description,
        }


@dataclass(frozen=True)
class ExecutionMetadata:
    """Runtime telemetry and routing metadata returned alongside a tool execution result."""

    tool_id: str
    requested_ref: str | None
    resolved_version: str
    resolved_via: str
    alias_used: str | None
    backend_version: str
    transformed: bool
    transformation_path: tuple[str, ...] = ()
    input_transform_latency_ms: float = 0.0
    output_transform_latency_ms: float = 0.0
    total_transform_latency_ms: float = 0.0
    warnings: tuple[dict[str, Any], ...] = ()

    def to_dict(self) -> dict[str, Any]:
        return {
            "tool_id": self.tool_id,
            "requested_ref": self.requested_ref,
            "resolved_version": self.resolved_version,
            "resolved_via": self.resolved_via,
            "alias_used": self.alias_used,
            "backend_version": self.backend_version,
            "transformed": self.transformed,
            "transformation_path": list(self.transformation_path),
            "input_transform_latency_ms": round(self.input_transform_latency_ms, 4),
            "output_transform_latency_ms": round(self.output_transform_latency_ms, 4),
            "total_transform_latency_ms": round(self.total_transform_latency_ms, 4),
            "warnings": list(self.warnings),
        }


@dataclass(frozen=True)
class ExecutionResult:
    """Result of executing a tool through the TransformationProxy."""

    output: Any
    metadata: ExecutionMetadata

    def to_dict(self) -> dict[str, Any]:
        return {
            "output": deepcopy(self.output),
            "metadata": self.metadata.to_dict(),
        }
