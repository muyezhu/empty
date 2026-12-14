"""Thread-safe Semver Schema Registry with immutable versioning, dynamic aliases, and lifecycle metadata."""

from __future__ import annotations

from datetime import datetime
import threading
from typing import Any, Iterable

from .errors import (
    AliasAlreadyExistsError,
    AliasNotFoundError,
    ImmutableVersionError,
    ToolNotFoundError,
    VersionNotFoundError,
)
from .models import (
    LifecycleMetadata,
    ResolvedTool,
    ToolAlias,
    ToolSchema,
    parse_iso_datetime,
    utc_now,
)
from .semver import SemVer, parse_tool_reference, validate_alias_name, validate_tool_id
from .telemetry import TelemetryEmitter

# Legacy default alias lookup order for unversioned tool invocations (Constraint 3).
LEGACY_DEFAULT_ALIASES: tuple[str, ...] = ("default", "v0")


class SemverSchemaRegistry:
    """Semver Schema Registry supporting immutable schema versions, dynamic aliases, and lifecycle metadata."""

    def __init__(self, telemetry: TelemetryEmitter | None = None) -> None:
        self._lock = threading.RLock()
        self._telemetry = telemetry or TelemetryEmitter()
        # tool_id -> {SemVer: ToolSchema}
        self._schemas: dict[str, dict[SemVer, ToolSchema]] = {}
        # tool_id -> {alias_name: ToolAlias}
        self._aliases: dict[str, dict[str, ToolAlias]] = {}

    @property
    def telemetry(self) -> TelemetryEmitter:
        return self._telemetry

    def register_tool(
        self,
        tool_id: str,
        version: str | SemVer,
        input_schema: dict[str, Any],
        *,
        description: str = "",
        output_schema: dict[str, Any] | None = None,
        endpoint: str | None = None,
        aliases: Iterable[str] | None = None,
        set_as_default: bool = False,
        deprecated_at: str | datetime | None = None,
        sunset_at: str | datetime | None = None,
        replacement_version: str | None = None,
        migration_guide: str | None = None,
    ) -> ToolSchema:
        """Register a new immutable semantic-versioned tool schema (RegisterTool API).

        Rejects invalid MAJOR.MINOR.PATCH strings and rejects attempts to modify an
        already-registered semantic version.
        """
        normalized_id = validate_tool_id(tool_id)
        semver = SemVer.parse(version)
        lifecycle = LifecycleMetadata(
            deprecated_at=parse_iso_datetime(deprecated_at),
            sunset_at=parse_iso_datetime(sunset_at),
            replacement_version=replacement_version,
            migration_guide=migration_guide,
        )

        # Validate any requested aliases before mutating state
        requested_aliases: list[str] = []
        if aliases:
            for alias_name in aliases:
                requested_aliases.append(validate_alias_name(alias_name))
        if set_as_default and "default" not in requested_aliases:
            requested_aliases.append("default")

        with self._lock:
            versions = self._schemas.setdefault(normalized_id, {})
            if semver in versions:
                raise ImmutableVersionError(
                    f"Tool schema '{normalized_id}@{semver.canonical}' already exists and is immutable. "
                    "Register a new semantic version to publish schema updates."
                )

            schema = ToolSchema(
                tool_id=normalized_id,
                version=semver,
                input_schema=input_schema,
                description=description,
                output_schema=output_schema,
                endpoint=endpoint,
                created_at=utc_now(),
                lifecycle=lifecycle,
            )
            versions[semver] = schema
            alias_map = self._aliases.setdefault(normalized_id, {})

            for alias_name in requested_aliases:
                alias_map[alias_name] = ToolAlias(
                    tool_id=normalized_id,
                    alias=alias_name,
                    target_version=semver,
                    updated_at=utc_now(),
                )

            return schema.snapshot()

    # Spec-aligned PascalCase alias
    RegisterTool = register_tool

    def create_tool_alias(
        self,
        tool_id: str,
        alias: str,
        target_version: str | SemVer,
        *,
        description: str = "",
    ) -> ToolAlias:
        """Create a new dynamic alias pointing to an existing semantic version (CreateToolAlias API)."""
        normalized_id = validate_tool_id(tool_id)
        normalized_alias = validate_alias_name(alias)
        semver = SemVer.parse(target_version)

        with self._lock:
            versions = self._schemas.get(normalized_id)
            if not versions:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            if semver not in versions:
                raise VersionNotFoundError(
                    f"Target version '{semver.canonical}' is not registered for tool '{normalized_id}'."
                )

            alias_map = self._aliases.setdefault(normalized_id, {})
            if normalized_alias in alias_map:
                raise AliasAlreadyExistsError(
                    f"Alias '{normalized_alias}' already exists for tool '{normalized_id}'. "
                    "Use UpdateToolAlias to retarget an existing alias."
                )

            record = ToolAlias(
                tool_id=normalized_id,
                alias=normalized_alias,
                target_version=semver,
                description=description,
                updated_at=utc_now(),
            )
            alias_map[normalized_alias] = record
            return record

    CreateToolAlias = create_tool_alias

    def update_tool_alias(
        self,
        tool_id: str,
        alias: str,
        target_version: str | SemVer,
        *,
        description: str | None = None,
    ) -> ToolAlias:
        """Atomically retarget an existing dynamic alias to a registered semantic version (UpdateToolAlias API)."""
        normalized_id = validate_tool_id(tool_id)
        normalized_alias = validate_alias_name(alias)
        semver = SemVer.parse(target_version)

        with self._lock:
            versions = self._schemas.get(normalized_id)
            if not versions:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            if semver not in versions:
                raise VersionNotFoundError(
                    f"Target version '{semver.canonical}' is not registered for tool '{normalized_id}'."
                )

            alias_map = self._aliases.get(normalized_id, {})
            if normalized_alias not in alias_map:
                raise AliasNotFoundError(
                    f"Alias '{normalized_alias}' does not exist for tool '{normalized_id}'. "
                    "Use CreateToolAlias to create it first."
                )

            existing = alias_map[normalized_alias]
            updated = ToolAlias(
                tool_id=normalized_id,
                alias=normalized_alias,
                target_version=semver,
                description=existing.description if description is None else description,
                updated_at=utc_now(),
            )
            alias_map[normalized_alias] = updated
            return updated

    UpdateToolAlias = update_tool_alias

    def delete_tool_alias(self, tool_id: str, alias: str) -> None:
        """Delete an existing alias for a tool."""
        normalized_id = validate_tool_id(tool_id)
        normalized_alias = validate_alias_name(alias)

        with self._lock:
            if normalized_id not in self._schemas:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            alias_map = self._aliases.get(normalized_id, {})
            if normalized_alias not in alias_map:
                raise AliasNotFoundError(
                    f"Alias '{normalized_alias}' does not exist for tool '{normalized_id}'."
                )
            del alias_map[normalized_alias]

    def get_tool_alias(self, tool_id: str, alias: str) -> ToolAlias:
        """Retrieve a specific alias record for a tool."""
        normalized_id = validate_tool_id(tool_id)
        normalized_alias = validate_alias_name(alias)
        with self._lock:
            if normalized_id not in self._schemas:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            alias_map = self._aliases.get(normalized_id, {})
            if normalized_alias not in alias_map:
                raise AliasNotFoundError(
                    f"Alias '{normalized_alias}' does not exist for tool '{normalized_id}'."
                )
            return alias_map[normalized_alias]

    def list_tool_aliases(self, tool_id: str) -> list[ToolAlias]:
        """List all dynamic aliases for a tool sorted by alias name."""
        normalized_id = validate_tool_id(tool_id)
        with self._lock:
            if normalized_id not in self._schemas:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            return sorted(self._aliases.get(normalized_id, {}).values(), key=lambda a: a.alias)

    def list_tool_versions(self, tool_id: str) -> list[ToolSchema]:
        """List all registered semantic versions for a tool in ascending SemVer order."""
        normalized_id = validate_tool_id(tool_id)
        with self._lock:
            versions = self._schemas.get(normalized_id)
            if not versions:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            return [versions[v].snapshot() for v in sorted(versions.keys())]

    def list_tools(self) -> list[str]:
        """List all registered tool IDs."""
        with self._lock:
            return sorted(self._schemas.keys())

    def deprecate_tool_version(
        self,
        tool_id: str,
        version: str | SemVer,
        *,
        deprecated_at: str | datetime | None = None,
        sunset_at: str | datetime | None = None,
        replacement_version: str | None = None,
        migration_guide: str | None = None,
    ) -> ToolSchema:
        """Attach deprecation and sunset lifecycle metadata to an existing tool version.

        Note: Only lifecycle metadata is updated; the tool's schema contract remains immutable.
        """
        normalized_id = validate_tool_id(tool_id)
        semver = SemVer.parse(version)
        dep_dt = parse_iso_datetime(deprecated_at) or utc_now()
        sun_dt = parse_iso_datetime(sunset_at)

        new_lifecycle = LifecycleMetadata(
            deprecated_at=dep_dt,
            sunset_at=sun_dt,
            replacement_version=replacement_version,
            migration_guide=migration_guide,
        )

        with self._lock:
            versions = self._schemas.get(normalized_id)
            if not versions:
                raise ToolNotFoundError(f"Tool '{normalized_id}' is not registered.")
            existing = versions.get(semver)
            if existing is None:
                raise VersionNotFoundError(
                    f"Version '{semver.canonical}' is not registered for tool '{normalized_id}'."
                )

            updated = ToolSchema(
                tool_id=existing.tool_id,
                version=existing.version,
                input_schema=existing.input_schema,
                description=existing.description,
                output_schema=existing.output_schema,
                endpoint=existing.endpoint,
                created_at=existing.created_at,
                lifecycle=new_lifecycle,
            )
            versions[semver] = updated
            return updated.snapshot()

    def resolve_tool_reference(
        self,
        tool_ref: str,
        ref: str | None = None,
    ) -> ResolvedTool:
        """Resolve 'tool_id@semver', 'tool_id@alias', or unversioned 'tool_id' to a concrete ToolSchema."""
        tool_id, parsed_ref = parse_tool_reference(tool_ref, ref)

        with self._lock:
            versions = self._schemas.get(tool_id)
            if not versions:
                raise ToolNotFoundError(f"Tool '{tool_id}' is not registered.")
            alias_map = self._aliases.get(tool_id, {})

            # Case 1: Unversioned invocation -> route to legacy default alias ('default' or 'v0')
            if parsed_ref is None:
                for default_alias in LEGACY_DEFAULT_ALIASES:
                    alias_record = alias_map.get(default_alias)
                    if alias_record is not None:
                        schema = versions[alias_record.target_version].snapshot()
                        return ResolvedTool(
                            schema=schema,
                            requested_ref=None,
                            resolved_via="legacy_default",
                            alias_used=default_alias,
                        )
                raise AliasNotFoundError(
                    f"Unversioned tool '{tool_id}' has no legacy default alias configured "
                    f"(checked {LEGACY_DEFAULT_ALIASES}). Register a 'default' or 'v0' alias."
                )

            # Case 2: Explicit semantic version (e.g. '1.2.0' or 'v1.2.0')
            if SemVer.is_valid(parsed_ref):
                semver = SemVer.parse(parsed_ref)
                schema = versions.get(semver)
                if schema is None:
                    raise VersionNotFoundError(
                        f"Version '{semver.canonical}' is not registered for tool '{tool_id}'."
                    )
                return ResolvedTool(
                    schema=schema.snapshot(),
                    requested_ref=parsed_ref,
                    resolved_via="semver",
                    alias_used=None,
                )

            # Case 3: Dynamic alias (e.g. 'stable', 'latest', 'v1')
            alias_record = alias_map.get(parsed_ref)
            if alias_record is None:
                raise AliasNotFoundError(
                    f"Alias '{parsed_ref}' is not defined for tool '{tool_id}'."
                )
            schema = versions[alias_record.target_version].snapshot()
            return ResolvedTool(
                schema=schema,
                requested_ref=parsed_ref,
                resolved_via="alias",
                alias_used=parsed_ref,
            )

    def get_tool_schema(
        self,
        tool_ref: str,
        ref: str | None = None,
        *,
        emit_telemetry: bool = True,
        caller_id: str | None = None,
        now: datetime | None = None,
    ) -> ResolvedTool:
        """Resolve and return a tool schema (GetToolSchema API), emitting deprecation telemetry if applicable."""
        resolved = self.resolve_tool_reference(tool_ref, ref)
        if emit_telemetry and resolved.schema.lifecycle.is_deprecated_at(now):
            self._telemetry.emit_deprecation_warning(
                tool_id=resolved.schema.tool_id,
                version=resolved.schema.version.canonical,
                lifecycle=resolved.schema.lifecycle,
                resolved_via=resolved.resolved_via,
                alias_used=resolved.alias_used,
                caller_id=caller_id,
                operation="GetToolSchema",
            )
        return resolved

    GetToolSchema = get_tool_schema
