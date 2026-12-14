"""Unit tests for SemverSchemaRegistry: immutable versioning, dynamic aliases, legacy default routing, and lifecycle."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import threading
import unittest

from mcp_schema_registry import (
    AliasAlreadyExistsError,
    AliasNotFoundError,
    ImmutableVersionError,
    InMemoryTelemetrySink,
    InvalidLifecycleError,
    InvalidSemVerError,
    LifecycleStatus,
    SemverSchemaRegistry,
    TelemetryEmitter,
    ToolNotFoundError,
    VersionNotFoundError,
)


class TestSemverSchemaRegistry(unittest.TestCase):
    def setUp(self) -> None:
        self.sink = InMemoryTelemetrySink()
        self.telemetry = TelemetryEmitter(sinks=[self.sink])
        self.registry = SemverSchemaRegistry(telemetry=self.telemetry)
        self.v1_schema = {
            "type": "object",
            "required": ["sku"],
            "properties": {"sku": {"type": "string"}},
        }
        self.v2_schema = {
            "type": "object",
            "required": ["product_id"],
            "properties": {"product_id": {"type": "string"}},
        }

    def test_register_tool_and_immutability(self) -> None:
        record = self.registry.RegisterTool("inventory", "v1.0.0", self.v1_schema, description="v1")
        self.assertEqual(record.qualified_name, "inventory@1.0.0")
        self.assertEqual(record.version.canonical, "1.0.0")

        # Attempting to re-register or modify existing semver record MUST be rejected
        with self.assertRaises(ImmutableVersionError):
            self.registry.RegisterTool("inventory", "1.0.0", self.v2_schema, description="mutated")

        # Mutating returned dict snapshot must NOT mutate registry state
        record.input_schema["required"].append("injected")
        fetched = self.registry.GetToolSchema("inventory@1.0.0")
        self.assertEqual(fetched.schema.input_schema["required"], ["sku"])

    def test_register_tool_rejects_invalid_semver(self) -> None:
        with self.assertRaises(InvalidSemVerError):
            self.registry.RegisterTool("inventory", "1.0", self.v1_schema)
        with self.assertRaises(InvalidSemVerError):
            self.registry.RegisterTool("inventory", "latest", self.v1_schema)

    def test_dynamic_alias_create_update_delete(self) -> None:
        self.registry.RegisterTool("inventory", "1.0.0", self.v1_schema)
        self.registry.RegisterTool("inventory", "2.0.0", self.v2_schema)

        alias = self.registry.CreateToolAlias("inventory", "stable", "1.0.0", description="prod")
        self.assertEqual(alias.target_version.canonical, "1.0.0")

        # Duplicate CreateToolAlias must fail
        with self.assertRaises(AliasAlreadyExistsError):
            self.registry.CreateToolAlias("inventory", "stable", "2.0.0")

        # Resolve via alias
        resolved = self.registry.GetToolSchema("inventory@stable")
        self.assertEqual(resolved.schema.version.canonical, "1.0.0")
        self.assertEqual(resolved.resolved_via, "alias")
        self.assertEqual(resolved.alias_used, "stable")

        # Atomically update alias to 2.0.0
        updated = self.registry.UpdateToolAlias("inventory", "stable", "2.0.0")
        self.assertEqual(updated.target_version.canonical, "2.0.0")

        resolved_after = self.registry.GetToolSchema("inventory@stable")
        self.assertEqual(resolved_after.schema.version.canonical, "2.0.0")

        # Updating missing alias fails
        with self.assertRaises(AliasNotFoundError):
            self.registry.UpdateToolAlias("inventory", "nonexistent", "2.0.0")

        # Pointing alias to non-existent version fails
        with self.assertRaises(VersionNotFoundError):
            self.registry.CreateToolAlias("inventory", "beta", "9.9.9")

        # Delete alias
        self.registry.delete_tool_alias("inventory", "stable")
        with self.assertRaises(AliasNotFoundError):
            self.registry.GetToolSchema("inventory@stable")

    def test_unversioned_invocation_routes_to_legacy_default_or_v0(self) -> None:
        # Case A: 'v0' alias exists
        self.registry.RegisterTool("legacy_tool", "0.1.0", self.v1_schema, aliases=["v0"])
        res_v0 = self.registry.GetToolSchema("legacy_tool")
        self.assertEqual(res_v0.schema.version.canonical, "0.1.0")
        self.assertEqual(res_v0.resolved_via, "legacy_default")
        self.assertEqual(res_v0.alias_used, "v0")

        # Case B: 'default' alias takes precedence over 'v0'
        self.registry.RegisterTool("legacy_tool", "1.0.0", self.v2_schema, set_as_default=True)
        res_default = self.registry.GetToolSchema("legacy_tool")
        self.assertEqual(res_default.schema.version.canonical, "1.0.0")
        self.assertEqual(res_default.resolved_via, "legacy_default")
        self.assertEqual(res_default.alias_used, "default")

        # Case C: No 'default' or 'v0' alias -> clear AliasNotFoundError
        self.registry.RegisterTool("strict_tool", "1.0.0", self.v1_schema)
        with self.assertRaises(AliasNotFoundError):
            self.registry.GetToolSchema("strict_tool")

    def test_deprecation_lifecycle_and_telemetry(self) -> None:
        self.registry.RegisterTool("inventory", "1.0.0", self.v1_schema, aliases=["v1"])
        now = datetime.now(timezone.utc)

        # Invalid sunset before deprecation rejected
        with self.assertRaises(InvalidLifecycleError):
            self.registry.deprecate_tool_version(
                "inventory",
                "1.0.0",
                deprecated_at=now,
                sunset_at=now - timedelta(days=1),
            )

        updated = self.registry.deprecate_tool_version(
            "inventory",
            "1.0.0",
            deprecated_at=now - timedelta(hours=1),
            sunset_at=now + timedelta(days=30),
            replacement_version="2.0.0",
            migration_guide="Switch to v2",
        )
        self.assertEqual(updated.lifecycle.status_at(now), LifecycleStatus.DEPRECATED)

        # GetToolSchema emits deprecation telemetry warning
        self.registry.GetToolSchema("inventory@v1", caller_id="architect-1", now=now)
        self.assertEqual(len(self.sink.events), 1)
        event = self.sink.events[0]
        self.assertEqual(event.event_type, "TOOL_VERSION_DEPRECATED")
        self.assertEqual(event.attributes["alias_used"], "v1")
        self.assertEqual(event.attributes["caller_id"], "architect-1")
        self.assertEqual(event.attributes["replacement_version"], "2.0.0")

    def test_missing_tool_and_version_errors(self) -> None:
        with self.assertRaises(ToolNotFoundError):
            self.registry.GetToolSchema("unknown_tool@1.0.0")

        self.registry.RegisterTool("inventory", "1.0.0", self.v1_schema)
        with self.assertRaises(VersionNotFoundError):
            self.registry.GetToolSchema("inventory@2.0.0")

    def test_thread_safety_under_concurrent_registrations(self) -> None:
        errors: list[Exception] = []

        def register_patch(patch: int) -> None:
            try:
                self.registry.RegisterTool("concurrent_tool", f"1.0.{patch}", self.v1_schema)
            except Exception as exc:  # noqa: BLE001
                errors.append(exc)

        threads = [threading.Thread(target=register_patch, args=(i,)) for i in range(25)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()

        self.assertEqual(errors, [])
        versions = self.registry.list_tool_versions("concurrent_tool")
        self.assertEqual(len(versions), 25)


if __name__ == "__main__":
    unittest.main()
