"""Unit and integration tests for TransformationProxy."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import unittest

from mcp_schema_registry import (
    BackendNotFoundError,
    InMemoryTelemetrySink,
    SchemaValidationError,
    SemverSchemaRegistry,
    TelemetryEmitter,
    ToolVersionSunsetError,
    TransformationProxy,
    TransformOperation,
    TransformRule,
)


class TestTransformationProxy(unittest.TestCase):
    def setUp(self) -> None:
        self.sink = InMemoryTelemetrySink()
        self.telemetry = TelemetryEmitter(sinks=[self.sink])
        self.registry = SemverSchemaRegistry(telemetry=self.telemetry)
        self.proxy = TransformationProxy(self.registry, telemetry=self.telemetry)

        self.registry.RegisterTool(
            "inventory_lookup",
            "1.0.0",
            input_schema={
                "type": "object",
                "required": ["sku"],
                "properties": {
                    "sku": {"type": "string"},
                    "warehouse": {"type": "string"},
                },
                "additionalProperties": False,
            },
            output_schema={
                "type": "object",
                "required": ["sku", "available"],
                "properties": {
                    "sku": {"type": "string"},
                    "available": {"type": "integer"},
                },
            },
            aliases=["stable", "v1", "default"],
        )

        self.registry.RegisterTool(
            "inventory_lookup",
            "2.0.0",
            input_schema={
                "type": "object",
                "required": ["product_id", "region_code"],
                "properties": {
                    "product_id": {"type": "string"},
                    "region_code": {"type": "string", "enum": ["us-east", "eu-central"]},
                },
                "additionalProperties": False,
            },
            output_schema={
                "type": "object",
                "required": ["product_id", "quantity_on_hand"],
                "properties": {
                    "product_id": {"type": "string"},
                    "quantity_on_hand": {"type": "integer"},
                },
            },
            aliases=["latest"],
        )

        self.v2_calls: list[dict] = []

        def v2_backend(args: dict) -> dict:
            self.v2_calls.append(dict(args))
            return {"product_id": args["product_id"], "quantity_on_hand": 75}

        self.proxy.register_backend("inventory_lookup", "2.0.0", v2_backend)
        self.proxy.register_transformer(
            "inventory_lookup",
            "1.0.0",
            "2.0.0",
            input_rules=[
                TransformRule(op=TransformOperation.RENAME, source="sku", target="product_id"),
                TransformRule(op=TransformOperation.RENAME, source="warehouse", target="region_code"),
                TransformRule(op=TransformOperation.SET_DEFAULT, target="region_code", value="us-east"),
            ],
            output_rules=[
                TransformRule(op=TransformOperation.RENAME, source="product_id", target="sku"),
                TransformRule(op=TransformOperation.RENAME, source="quantity_on_hand", target="available"),
            ],
        )

    def test_legacy_alias_transformed_transparently(self) -> None:
        result = self.proxy.ExecuteTool("inventory_lookup@stable", {"sku": "SKU-10"})
        self.assertEqual(result.output, {"sku": "SKU-10", "available": 75})
        self.assertTrue(result.metadata.transformed)
        self.assertEqual(result.metadata.resolved_version, "1.0.0")
        self.assertEqual(result.metadata.backend_version, "2.0.0")
        self.assertEqual(result.metadata.alias_used, "stable")
        self.assertLess(result.metadata.total_transform_latency_ms, 5.0)
        self.assertEqual(self.v2_calls[-1], {"product_id": "SKU-10", "region_code": "us-east"})

    def test_direct_v2_invocation_has_zero_transform_overhead(self) -> None:
        result = self.proxy.ExecuteTool(
            "inventory_lookup@v2.0.0",
            {"product_id": "SKU-10", "region_code": "eu-central"},
        )
        self.assertEqual(result.output, {"product_id": "SKU-10", "quantity_on_hand": 75})
        self.assertFalse(result.metadata.transformed)
        self.assertEqual(result.metadata.total_transform_latency_ms, 0.0)

    def test_input_schema_validation_rejects_bad_arguments(self) -> None:
        with self.assertRaises(SchemaValidationError):
            self.proxy.ExecuteTool("inventory_lookup@1.0.0", {"wrong_key": "abc"})

        with self.assertRaises(SchemaValidationError):
            self.proxy.ExecuteTool(
                "inventory_lookup@2.0.0",
                {"product_id": "SKU-10", "region_code": "ap-south"},  # invalid enum
            )

    def test_deprecated_and_sunset_enforcement(self) -> None:
        now = datetime.now(timezone.utc)
        self.registry.deprecate_tool_version(
            "inventory_lookup",
            "1.0.0",
            deprecated_at=now - timedelta(days=10),
            sunset_at=now + timedelta(days=20),
            replacement_version="2.0.0",
        )

        # Before sunset: succeeds with deprecation warning in telemetry and metadata
        res = self.proxy.ExecuteTool("inventory_lookup@v1", {"sku": "SKU-1"}, caller_id="agent-A", now=now)
        self.assertEqual(res.output["available"], 75)
        self.assertEqual(len(res.metadata.warnings), 1)
        self.assertEqual(res.metadata.warnings[0]["event_type"], "TOOL_VERSION_DEPRECATED")
        self.assertEqual(len(self.sink.events), 1)

        # After sunset: rejected with ToolVersionSunsetError and sunset telemetry event
        after_sunset = now + timedelta(days=21)
        with self.assertRaises(ToolVersionSunsetError):
            self.proxy.ExecuteTool("inventory_lookup@v1", {"sku": "SKU-1"}, caller_id="agent-A", now=after_sunset)
        self.assertEqual(self.sink.events[-1].event_type, "TOOL_VERSION_SUNSET")

        # Explicit allow_sunset override permits emergency execution while still logging telemetry
        res_override = self.proxy.ExecuteTool(
            "inventory_lookup@v1",
            {"sku": "SKU-1"},
            now=after_sunset,
            allow_sunset=True,
        )
        self.assertEqual(res_override.output["available"], 75)

    def test_missing_backend_raises_error(self) -> None:
        self.registry.RegisterTool(
            "unbacked_tool",
            "1.0.0",
            input_schema={"type": "object", "properties": {}},
        )
        with self.assertRaises(BackendNotFoundError):
            self.proxy.ExecuteTool("unbacked_tool@1.0.0", {})


if __name__ == "__main__":
    unittest.main()
