"""Strict MAJOR.MINOR.PATCH Semantic Versioning parser and tool reference utilities."""

from __future__ import annotations

from dataclasses import dataclass
import re

from .errors import InvalidAliasError, InvalidSemVerError, InvalidToolReferenceError

# Strict MAJOR.MINOR.PATCH without leading zeros; optional leading 'v' prefix.
_SEMVER_RE = re.compile(r"^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$")

# Valid tool IDs: alphanumeric with underscores, hyphens, or dots, starting with alphanumeric.
_TOOL_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")

# Valid alias names: alphanumeric with underscores, hyphens, or dots (e.g. latest, stable, v1, v0, default).
_ALIAS_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")


@dataclass(frozen=True, order=True)
class SemVer:
    """Immutable strict MAJOR.MINOR.PATCH semantic version."""

    major: int
    minor: int
    patch: int

    def __post_init__(self) -> None:
        for field_name in ("major", "minor", "patch"):
            val = getattr(self, field_name)
            if isinstance(val, bool) or not isinstance(val, int) or val < 0:
                raise InvalidSemVerError(
                    f"SemVer component '{field_name}' must be a non-negative integer, got {val!r}."
                )

    @classmethod
    def parse(cls, raw: str | SemVer) -> SemVer:
        """Parse a strict MAJOR.MINOR.PATCH version string (accepts optional leading 'v')."""
        if isinstance(raw, cls):
            return raw
        if not isinstance(raw, str):
            raise InvalidSemVerError(
                f"Semantic version must be a string in MAJOR.MINOR.PATCH format, got {type(raw).__name__}."
            )
        stripped = raw.strip()
        match = _SEMVER_RE.match(stripped)
        if not match:
            raise InvalidSemVerError(
                f"Invalid semantic version '{raw}'. Expected strict MAJOR.MINOR.PATCH format (e.g. '1.2.0' or 'v1.2.0')."
            )
        return cls(
            major=int(match.group(1)),
            minor=int(match.group(2)),
            patch=int(match.group(3)),
        )

    @classmethod
    def is_valid(cls, raw: str) -> bool:
        """Return True if raw is a valid strict MAJOR.MINOR.PATCH string."""
        if not isinstance(raw, str):
            return False
        return bool(_SEMVER_RE.match(raw.strip()))

    @property
    def canonical(self) -> str:
        """Canonical MAJOR.MINOR.PATCH string without leading 'v'."""
        return f"{self.major}.{self.minor}.{self.patch}"

    @property
    def tagged(self) -> str:
        """Tagged version string with leading 'v' (e.g. 'v1.2.0')."""
        return f"v{self.major}.{self.minor}.{self.patch}"

    def __str__(self) -> str:
        return self.canonical


def validate_tool_id(tool_id: str) -> str:
    """Validate and return a normalized tool_id."""
    if not isinstance(tool_id, str) or not _TOOL_ID_RE.match(tool_id.strip()):
        raise InvalidToolReferenceError(
            f"Invalid tool_id '{tool_id}'. Must match ^[A-Za-z0-9][A-Za-z0-9._-]{{0,127}}$."
        )
    return tool_id.strip()


def validate_alias_name(alias: str) -> str:
    """Validate an alias name, ensuring it cannot be confused with a full semver string."""
    if not isinstance(alias, str) or not _ALIAS_RE.match(alias.strip()):
        raise InvalidAliasError(
            f"Invalid alias name '{alias}'. Must match ^[A-Za-z0-9][A-Za-z0-9._-]{{0,63}}$."
        )
    normalized = alias.strip()
    if SemVer.is_valid(normalized):
        raise InvalidAliasError(
            f"Alias name '{alias}' cannot be a full semantic version (MAJOR.MINOR.PATCH)."
        )
    return normalized


def parse_tool_reference(tool_ref: str, explicit_ref: str | None = None) -> tuple[str, str | None]:
    """Parse 'tool_id@ref' or ('tool_id', 'ref') into (tool_id, ref_or_none).

    Examples:
        parse_tool_reference("inventory_lookup@v1.2.0") -> ("inventory_lookup", "v1.2.0")
        parse_tool_reference("inventory_lookup@stable") -> ("inventory_lookup", "stable")
        parse_tool_reference("inventory_lookup")        -> ("inventory_lookup", None)
        parse_tool_reference("inventory_lookup", "v1")  -> ("inventory_lookup", "v1")
    """
    if not isinstance(tool_ref, str) or not tool_ref.strip():
        raise InvalidToolReferenceError("Tool reference must be a non-empty string.")

    raw = tool_ref.strip()
    if "@" in raw:
        if explicit_ref is not None:
            raise InvalidToolReferenceError(
                f"Ambiguous tool reference: '{tool_ref}' already includes '@' while ref='{explicit_ref}' was also provided."
            )
        parts = raw.split("@")
        if len(parts) != 2 or not parts[0].strip() or not parts[1].strip():
            raise InvalidToolReferenceError(
                f"Malformed tool reference '{tool_ref}'. Expected 'tool_id@version_or_alias'."
            )
        return validate_tool_id(parts[0]), parts[1].strip()

    tool_id = validate_tool_id(raw)
    if explicit_ref is not None:
        ref = explicit_ref.strip()
        if not ref:
            raise InvalidToolReferenceError("Explicit version or alias reference cannot be empty.")
        return tool_id, ref
    return tool_id, None
