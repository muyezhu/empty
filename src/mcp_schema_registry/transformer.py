"""Declarative schema transformation engine with <5ms latency tracking and multi-hop chaining."""

from __future__ import annotations

from collections import deque
from copy import deepcopy
import threading
import time
from typing import Any, Sequence

from .errors import TransformationError, TransformationLatencyExceededError
from .models import SchemaTransformer, TransformOperation, TransformRule
from .semver import SemVer

_SENTINEL = object()


def _has_path(data: dict[str, Any], path: str) -> bool:
    parts = path.split(".")
    curr: Any = data
    for part in parts:
        if not isinstance(curr, dict) or part not in curr:
            return False
        curr = curr[part]
    return True


def _get_path(data: dict[str, Any], path: str, default: Any = _SENTINEL) -> Any:
    parts = path.split(".")
    curr: Any = data
    for part in parts:
        if not isinstance(curr, dict) or part not in curr:
            return default
        curr = curr[part]
    return curr


def _set_path(data: dict[str, Any], path: str, value: Any) -> None:
    parts = path.split(".")
    curr = data
    for part in parts[:-1]:
        if part not in curr or not isinstance(curr[part], dict):
            curr[part] = {}
        curr = curr[part]
    curr[parts[-1]] = value


def _delete_path(data: dict[str, Any], path: str) -> Any:
    parts = path.split(".")
    curr: Any = data
    for part in parts[:-1]:
        if not isinstance(curr, dict) or part not in curr:
            return _SENTINEL
        curr = curr[part]
    if isinstance(curr, dict) and parts[-1] in curr:
        return curr.pop(parts[-1])
    return _SENTINEL


def _cast_value(value: Any, target_type: str) -> Any:
    try:
        if target_type == "string":
            return str(value)
        if target_type == "integer":
            if isinstance(value, bool):
                return int(value)
            return int(value)
        if target_type == "number":
            return float(value)
        if target_type == "boolean":
            if isinstance(value, str):
                lower = value.strip().lower()
                if lower in ("true", "1", "yes"):
                    return True
                if lower in ("false", "0", "no", ""):
                    return False
            return bool(value)
        if target_type == "array":
            if isinstance(value, list):
                return value
            return [value]
    except (ValueError, TypeError) as exc:
        raise TransformationError(
            f"Failed to cast value {value!r} to '{target_type}': {exc}"
        ) from exc
    raise TransformationError(f"Unsupported cast target_type '{target_type}'.")


def _apply_single_rule(data: dict[str, Any], rule: TransformRule) -> None:
    op = rule.op

    if op == TransformOperation.RENAME:
        if not rule.source or not rule.target:
            raise TransformationError("RENAME rule requires both 'source' and 'target'.")
        val = _delete_path(data, rule.source)
        if val is not _SENTINEL:
            _set_path(data, rule.target, val)
        return

    if op == TransformOperation.SET_DEFAULT:
        target = rule.target or rule.source
        if not target:
            raise TransformationError("SET_DEFAULT rule requires 'target'.")
        if not _has_path(data, target) or (rule.if_none and _get_path(data, target) is None):
            _set_path(data, target, deepcopy(rule.value))
        return

    if op == TransformOperation.SET_CONSTANT:
        target = rule.target or rule.source
        if not target:
            raise TransformationError("SET_CONSTANT rule requires 'target'.")
        _set_path(data, target, deepcopy(rule.value))
        return

    if op == TransformOperation.REMOVE:
        target = rule.target or rule.source
        if not target:
            raise TransformationError("REMOVE rule requires 'source' or 'target'.")
        _delete_path(data, target)
        return

    if op == TransformOperation.CAST:
        source = rule.source or rule.target
        target = rule.target or rule.source
        if not source or not target or not rule.target_type:
            raise TransformationError("CAST rule requires 'source', 'target', and 'target_type'.")
        val = _get_path(data, source)
        if val is not _SENTINEL:
            _set_path(data, target, _cast_value(val, rule.target_type))
        return

    if op == TransformOperation.MAP_VALUE:
        source = rule.source or rule.target
        target = rule.target or rule.source
        if not source or not target or rule.mapping is None:
            raise TransformationError("MAP_VALUE rule requires 'source', 'target', and 'mapping'.")
        val = _get_path(data, source)
        if val is not _SENTINEL:
            if val in rule.mapping:
                _set_path(data, target, deepcopy(rule.mapping[val]))
            elif rule.default is not None:
                _set_path(data, target, deepcopy(rule.default))
        return

    if op == TransformOperation.WRAP:
        if not rule.target or not rule.fields:
            raise TransformationError("WRAP rule requires 'target' and non-empty 'fields'.")
        wrapped: dict[str, Any] = {}
        existing = _get_path(data, rule.target)
        if isinstance(existing, dict):
            wrapped.update(existing)
        for field_name in rule.fields:
            val = _delete_path(data, field_name)
            if val is not _SENTINEL:
                leaf_key = field_name.split(".")[-1]
                wrapped[leaf_key] = val
        if wrapped:
            _set_path(data, rule.target, wrapped)
        return

    if op == TransformOperation.UNWRAP:
        if not rule.source:
            raise TransformationError("UNWRAP rule requires 'source'.")
        nested = _delete_path(data, rule.source)
        if isinstance(nested, dict):
            selected = rule.fields or tuple(nested.keys())
            for key in selected:
                if key in nested:
                    dest = f"{rule.target}.{key}" if rule.target else key
                    _set_path(data, dest, nested[key])
        return

    if op == TransformOperation.COMPUTE_TEMPLATE:
        if not rule.target or rule.template is None:
            raise TransformationError("COMPUTE_TEMPLATE rule requires 'target' and 'template'.")
        try:
            rendered = rule.template.format(**data)
        except KeyError as exc:
            raise TransformationError(
                f"COMPUTE_TEMPLATE missing field {exc} for template '{rule.template}'."
            ) from exc
        _set_path(data, rule.target, rendered)
        return

    raise TransformationError(f"Unsupported transform operation: {op}")


def apply_rules(
    payload: dict[str, Any],
    rules: Sequence[TransformRule],
    *,
    max_latency_ms: float = 5.0,
    enforce_latency_budget: bool = True,
) -> tuple[dict[str, Any], float]:
    """Apply declarative transformation rules to a payload copy and measure latency in ms."""
    if not isinstance(payload, dict):
        raise TransformationError(
            f"Transformation payload must be a JSON object (dict), got {type(payload).__name__}."
        )

    start_ns = time.perf_counter_ns()
    result = deepcopy(payload)
    for rule in rules:
        _apply_single_rule(result, rule)
    elapsed_ms = (time.perf_counter_ns() - start_ns) / 1_000_000.0

    if enforce_latency_budget and elapsed_ms > max_latency_ms:
        raise TransformationLatencyExceededError(
            f"Transformation took {elapsed_ms:.3f}ms, exceeding strict {max_latency_ms:.3f}ms budget.",
            details={"latency_ms": elapsed_ms, "max_latency_ms": max_latency_ms},
        )
    return result, elapsed_ms


class TransformerStore:
    """Thread-safe registry of declarative SchemaTransformers with BFS multi-hop path resolution."""

    def __init__(self) -> None:
        self._lock = threading.RLock()
        # tool_id -> {(from_version, to_version): SchemaTransformer}
        self._transformers: dict[str, dict[tuple[SemVer, SemVer], SchemaTransformer]] = {}

    def register(self, transformer: SchemaTransformer) -> SchemaTransformer:
        with self._lock:
            tool_map = self._transformers.setdefault(transformer.tool_id, {})
            tool_map[(transformer.from_version, transformer.to_version)] = transformer
            return transformer

    def get(
        self, tool_id: str, from_version: SemVer, to_version: SemVer
    ) -> SchemaTransformer | None:
        with self._lock:
            return self._transformers.get(tool_id, {}).get((from_version, to_version))

    def list_for_tool(self, tool_id: str) -> list[SchemaTransformer]:
        with self._lock:
            return list(self._transformers.get(tool_id, {}).values())

    def find_path(
        self, tool_id: str, from_version: SemVer, to_version: SemVer
    ) -> list[SchemaTransformer]:
        """Find the shortest sequence of SchemaTransformers from from_version to to_version."""
        if from_version == to_version:
            return []

        with self._lock:
            tool_map = self._transformers.get(tool_id, {})
            direct = tool_map.get((from_version, to_version))
            if direct is not None:
                return [direct]

            # Build adjacency list for BFS shortest path
            adjacency: dict[SemVer, list[SchemaTransformer]] = {}
            for (src, _dst), adapter in tool_map.items():
                adjacency.setdefault(src, []).append(adapter)

        queue: deque[tuple[SemVer, list[SchemaTransformer]]] = deque([(from_version, [])])
        visited: set[SemVer] = {from_version}

        while queue:
            curr_ver, path = queue.popleft()
            for adapter in adjacency.get(curr_ver, []):
                nxt = adapter.to_version
                if nxt == to_version:
                    return path + [adapter]
                if nxt not in visited:
                    visited.add(nxt)
                    queue.append((nxt, path + [adapter]))

        raise TransformationError(
            f"No schema transformation path registered for tool '{tool_id}' "
            f"from '{from_version.canonical}' to '{to_version.canonical}'."
        )

    def transform_input(
        self,
        tool_id: str,
        from_version: SemVer,
        to_version: SemVer,
        payload: dict[str, Any],
        *,
        max_latency_ms: float = 5.0,
        enforce_latency_budget: bool = True,
    ) -> tuple[dict[str, Any], list[SchemaTransformer], float]:
        """Transform request arguments along the adapter path from from_version -> to_version."""
        path = self.find_path(tool_id, from_version, to_version)
        if not path:
            return deepcopy(payload), [], 0.0

        combined_rules: list[TransformRule] = []
        for adapter in path:
            combined_rules.extend(adapter.input_rules)

        transformed, latency_ms = apply_rules(
            payload,
            combined_rules,
            max_latency_ms=max_latency_ms,
            enforce_latency_budget=enforce_latency_budget,
        )
        return transformed, path, latency_ms

    def transform_output(
        self,
        path: Sequence[SchemaTransformer],
        payload: Any,
        *,
        max_latency_ms: float = 5.0,
        enforce_latency_budget: bool = True,
    ) -> tuple[Any, float]:
        """Transform response payload back along the reversed adapter path (to_version -> from_version)."""
        if not path or not isinstance(payload, dict):
            return deepcopy(payload), 0.0

        combined_rules: list[TransformRule] = []
        for adapter in reversed(path):
            combined_rules.extend(adapter.output_rules)

        if not combined_rules:
            return deepcopy(payload), 0.0

        return apply_rules(
            payload,
            combined_rules,
            max_latency_ms=max_latency_ms,
            enforce_latency_budget=enforce_latency_budget,
        )
