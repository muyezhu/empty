"""Lightweight zero-dependency JSON Schema validator for tool input/output payloads."""

from __future__ import annotations

from typing import Any

from .errors import SchemaValidationError


def _check_type(value: Any, expected_type: str) -> bool:
    if expected_type == "string":
        return isinstance(value, str)
    if expected_type == "integer":
        return isinstance(value, int) and not isinstance(value, bool)
    if expected_type == "number":
        return isinstance(value, (int, float)) and not isinstance(value, bool)
    if expected_type == "boolean":
        return isinstance(value, bool)
    if expected_type == "array":
        return isinstance(value, list)
    if expected_type == "object":
        return isinstance(value, dict)
    if expected_type == "null":
        return value is None
    return True


def _validate_node(value: Any, schema: dict[str, Any], path: str, errors: list[str]) -> None:
    if not schema:
        return

    expected_type = schema.get("type")
    if expected_type is not None:
        allowed_types = [expected_type] if isinstance(expected_type, str) else list(expected_type)
        if not any(_check_type(value, t) for t in allowed_types):
            errors.append(
                f"{path}: expected type {' | '.join(allowed_types)}, got {type(value).__name__}"
            )
            return

    if "enum" in schema and value not in schema["enum"]:
        errors.append(f"{path}: value {value!r} is not in allowed enum {schema['enum']!r}")

    if isinstance(value, (int, float)) and not isinstance(value, bool):
        if "minimum" in schema and value < schema["minimum"]:
            errors.append(f"{path}: value {value} is less than minimum {schema['minimum']}")
        if "maximum" in schema and value > schema["maximum"]:
            errors.append(f"{path}: value {value} is greater than maximum {schema['maximum']}")

    if isinstance(value, str):
        if "minLength" in schema and len(value) < schema["minLength"]:
            errors.append(f"{path}: string length {len(value)} is less than minLength {schema['minLength']}")
        if "maxLength" in schema and len(value) > schema["maxLength"]:
            errors.append(f"{path}: string length {len(value)} exceeds maxLength {schema['maxLength']}")

    if isinstance(value, list):
        item_schema = schema.get("items")
        if isinstance(item_schema, dict):
            for idx, item in enumerate(value):
                _validate_node(item, item_schema, f"{path}[{idx}]", errors)

    if isinstance(value, dict):
        required_fields = schema.get("required", [])
        for req in required_fields:
            if req not in value:
                errors.append(f"{path}: missing required property '{req}'")

        properties = schema.get("properties", {})
        for prop_name, prop_value in value.items():
            if prop_name in properties:
                _validate_node(prop_value, properties[prop_name], f"{path}.{prop_name}", errors)
            elif schema.get("additionalProperties") is False:
                errors.append(f"{path}: unexpected additional property '{prop_name}'")


def validate_payload(payload: Any, schema: dict[str, Any], *, context: str = "input") -> None:
    """Validate a payload against a JSON Schema subset, raising SchemaValidationError on failure."""
    errors: list[str] = []
    _validate_node(payload, schema, "$", errors)
    if errors:
        raise SchemaValidationError(
            f"Schema validation failed for {context}: {'; '.join(errors)}",
            details={"context": context, "validation_errors": errors},
        )
