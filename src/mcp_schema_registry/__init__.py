"""Semver Schema Registry with Dynamic Alias Routing and Transformation Proxy."""

from .errors import (
    AliasAlreadyExistsError,
    AliasNotFoundError,
    BackendNotFoundError,
    ImmutableVersionError,
    InvalidAliasError,
    InvalidLifecycleError,
    InvalidSemVerError,
    InvalidToolReferenceError,
    RegistryError,
    SchemaValidationError,
    ToolNotFoundError,
    ToolVersionSunsetError,
    TransformationError,
    TransformationLatencyExceededError,
    VersionNotFoundError,
)
from .models import (
    ExecutionMetadata,
    ExecutionResult,
    LifecycleMetadata,
    LifecycleStatus,
    ResolvedTool,
    SchemaTransformer,
    ToolAlias,
    ToolSchema,
    TransformOperation,
    TransformRule,
)
from .proxy import TransformationProxy
from .registry import LEGACY_DEFAULT_ALIASES, SemverSchemaRegistry
from .semver import SemVer, parse_tool_reference, validate_alias_name, validate_tool_id
from .server import RegistryHTTPServer, create_server
from .telemetry import (
    InMemoryTelemetrySink,
    LoggingTelemetrySink,
    TelemetryEmitter,
    TelemetryEvent,
    TelemetrySink,
)
from .transformer import TransformerStore, apply_rules
from .validator import validate_payload

__all__ = [
    "AliasAlreadyExistsError",
    "AliasNotFoundError",
    "BackendNotFoundError",
    "ExecutionMetadata",
    "ExecutionResult",
    "ImmutableVersionError",
    "InMemoryTelemetrySink",
    "InvalidAliasError",
    "InvalidLifecycleError",
    "InvalidSemVerError",
    "InvalidToolReferenceError",
    "LEGACY_DEFAULT_ALIASES",
    "LifecycleMetadata",
    "LifecycleStatus",
    "LoggingTelemetrySink",
    "RegistryError",
    "RegistryHTTPServer",
    "ResolvedTool",
    "SchemaTransformer",
    "SchemaValidationError",
    "SemVer",
    "SemverSchemaRegistry",
    "TelemetryEmitter",
    "TelemetryEvent",
    "TelemetrySink",
    "ToolAlias",
    "ToolNotFoundError",
    "ToolSchema",
    "ToolVersionSunsetError",
    "TransformOperation",
    "TransformRule",
    "TransformationError",
    "TransformationLatencyExceededError",
    "TransformationProxy",
    "TransformerStore",
    "VersionNotFoundError",
    "apply_rules",
    "create_server",
    "parse_tool_reference",
    "validate_alias_name",
    "validate_payload",
    "validate_tool_id",
]
