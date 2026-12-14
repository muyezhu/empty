"""Custom exception hierarchy for the Semver Schema Registry and Transformation Proxy."""

from __future__ import annotations


class RegistryError(Exception):
    """Base exception for all schema registry and proxy errors."""

    status_code: int = 500
    error_code: str = "REGISTRY_ERROR"

    def __init__(self, message: str, *, details: dict | None = None) -> None:
        super().__init__(message)
        self.message = message
        self.details = details or {}


class InvalidSemVerError(RegistryError):
    """Raised when a semantic version string does not match MAJOR.MINOR.PATCH."""

    status_code = 400
    error_code = "INVALID_SEMVER"


class InvalidToolReferenceError(RegistryError):
    """Raised when a tool_id or tool_id@ref string is malformed."""

    status_code = 400
    error_code = "INVALID_TOOL_REFERENCE"


class InvalidAliasError(RegistryError):
    """Raised when an alias name is invalid or collides with a semver string."""

    status_code = 400
    error_code = "INVALID_ALIAS"


class InvalidLifecycleError(RegistryError):
    """Raised when lifecycle metadata timestamps are invalid (e.g. sunset before deprecation)."""

    status_code = 400
    error_code = "INVALID_LIFECYCLE"


class ImmutableVersionError(RegistryError):
    """Raised when attempting to modify or overwrite an existing immutable semver record."""

    status_code = 409
    error_code = "IMMUTABLE_VERSION"


class AliasAlreadyExistsError(RegistryError):
    """Raised when creating an alias that already exists for a tool."""

    status_code = 409
    error_code = "ALIAS_ALREADY_EXISTS"


class ToolNotFoundError(RegistryError):
    """Raised when a requested tool_id has no registered versions."""

    status_code = 404
    error_code = "TOOL_NOT_FOUND"


class VersionNotFoundError(RegistryError):
    """Raised when a specific semantic version does not exist for a tool."""

    status_code = 404
    error_code = "VERSION_NOT_FOUND"


class AliasNotFoundError(RegistryError):
    """Raised when an alias (or default legacy alias) cannot be resolved."""

    status_code = 404
    error_code = "ALIAS_NOT_FOUND"


class BackendNotFoundError(RegistryError):
    """Raised when no backend handler is registered for a tool."""

    status_code = 404
    error_code = "BACKEND_NOT_FOUND"


class ToolVersionSunsetError(RegistryError):
    """Raised when invoking a tool version whose sunset timestamp has passed."""

    status_code = 410
    error_code = "TOOL_VERSION_SUNSET"


class SchemaValidationError(RegistryError):
    """Raised when tool arguments or outputs fail JSON schema validation."""

    status_code = 422
    error_code = "SCHEMA_VALIDATION_ERROR"


class TransformationError(RegistryError):
    """Raised when a declarative schema transformation fails or no adapter path exists."""

    status_code = 422
    error_code = "TRANSFORMATION_ERROR"


class TransformationLatencyExceededError(RegistryError):
    """Raised when schema transformation exceeds the strict latency bound (default 5ms)."""

    status_code = 504
    error_code = "TRANSFORMATION_LATENCY_EXCEEDED"
