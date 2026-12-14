"""End-to-end acceptance criteria, user scenario tests, and <5ms latency benchmark."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import unittest

from mcp_schema_registry import (
    ImmutableVersionError,
    InMemoryTelemetrySink,
    SemverSchemaRegistry,
    TelemetryEmitter,
    TransformationProxy,
    TransformOperation,
    TransformRule,
)


class TestUserScenariosAndAcceptanceCriteria(unittest.TestCase):
    def test_scenario_1_zero_downtime_microservice_upgrade(self) -> None:
        """Scenario 1: Microservice API developer upgrades backend inventory tool from v1.0.0 to v2.0.0."""
        sink = InMemoryTelemetrySink()
        telemetry = TelemetryEmitter(sinks=[sink])
        registry = SemverSchemaRegistry(telemetry=telemetry)
        proxy = TransformationProxy(registry, telemetry=telemetry)

        # Initial v1.0.0 deployment
        registry.RegisterTool(
            "inventory",
            "v1.0.0",
            input_schema={
                "type": "object",
                "required": ["sku"],
                "properties": {"sku": {"type": "string"}, "warehouse": {"type": "string"}},
            },
            aliases=["stable", "v1", "default"],
        )
        proxy.register_backend("inventory", "1.0.0", lambda args: {"sku": args["sku"], "count": 42})

        # Active production agent works before upgrade
        before = proxy.ExecuteTool("inventory@stable", {"sku": "WIDGET-1"})
        self.assertEqual(before.output, {"sku": "WIDGET-1", "count": 42})
        self.assertFalse(before.metadata.transformed)

        # Developer registers breaking v2.0.0 schema and configures v1 -> v2 transformer
        registry.RegisterTool(
            "inventory",
            "v2.0.0",
            input_schema={
                "type": "object",
                "required": ["product_id", "region"],
                "properties": {
                    "product_id": {"type": "string"},
                    "region": {"type": "string"},
                },
            },
            aliases=["latest"],
        )
        proxy.register_transformer(
            "inventory",
            "1.0.0",
            "2.0.0",
            input_rules=[
                TransformRule(op=TransformOperation.RENAME, source="sku", target="product_id"),
                TransformRule(op=TransformOperation.RENAME, source="warehouse", target="region"),
                TransformRule(op=TransformOperation.SET_DEFAULT, target="region", value="us-central1"),
            ],
            output_rules=[
                TransformRule(op=TransformOperation.RENAME, source="product_id", target="sku"),
                TransformRule(op=TransformOperation.RENAME, source="available_units", target="count"),
            ],
        )

        # Backend microservice is upgraded in-place to v2.0.0
        proxy.register_backend(
            "inventory",
            "2.0.0",
            lambda args: {"product_id": args["product_id"], "available_units": 42},
        )

        # Active v1.0.0 / stable / unversioned agents continue working with ZERO errors
        for ref in ("inventory@v1.0.0", "inventory@stable", "inventory@v1", "inventory"):
            with self.subTest(ref=ref):
                res = proxy.ExecuteTool(ref, {"sku": "WIDGET-1"})
                self.assertEqual(res.output, {"sku": "WIDGET-1", "count": 42})
                self.assertTrue(res.metadata.transformed)
                self.assertLess(res.metadata.total_transform_latency_ms, 5.0)

        # New agents bind directly to v2.0.0
        v2_res = proxy.ExecuteTool("inventory@v2.0.0", {"product_id": "WIDGET-1", "region": "europe-west1"})
        self.assertEqual(v2_res.output, {"product_id": "WIDGET-1", "available_units": 42})
        self.assertFalse(v2_res.metadata.transformed)

    def test_scenario_2_architect_lifecycle_pinning_and_deprecation_alerts(self) -> None:
        """Scenario 2: Enterprise AI Agent Architect pins to v1/v1.2.0 and receives deprecation alerts."""
        sink = InMemoryTelemetrySink()
        telemetry = TelemetryEmitter(sinks=[sink])
        registry = SemverSchemaRegistry(telemetry=telemetry)
        proxy = TransformationProxy(registry, telemetry=telemetry)

        registry.RegisterTool("crm_search", "1.0.0", {"type": "object", "properties": {"q": {"type": "string"}}})
        registry.RegisterTool("crm_search", "1.2.0", {"type": "object", "properties": {"q": {"type": "string"}}})
        registry.CreateToolAlias("crm_search", "v1", "1.2.0")

        # Existing semver record cannot be modified
        with self.assertRaises(ImmutableVersionError):
            registry.RegisterTool("crm_search", "1.2.0", {"type": "object"})

        now = datetime.now(timezone.utc)
        sunset = now + timedelta(days=60)
        registry.deprecate_tool_version(
            "crm_search",
            "1.0.0",
            deprecated_at=now - timedelta(hours=1),
            sunset_at=sunset,
            replacement_version="1.2.0",
            migration_guide="Update alias binding from v1.0.0 to v1 (1.2.0).",
        )

        proxy.register_backend("crm_search", "1.0.0", lambda args: {"matches": [args.get("q", "")]})
        proxy.register_backend("crm_search", "1.2.0", lambda args: {"matches": [args.get("q", "")]}, replace_active=False)

        # Calling deprecated v1.0.0 emits warning with sunset deadline and migration steps
        dep_res = proxy.ExecuteTool("crm_search@v1.0.0", {"q": "acme"}, caller_id="prod-agent-legacy", now=now)
        self.assertEqual(dep_res.output, {"matches": ["acme"]})
        self.assertEqual(len(sink.events), 1)
        self.assertEqual(sink.events[0].event_type, "TOOL_VERSION_DEPRECATED")
        self.assertEqual(sink.events[0].attributes["sunset_at"], sunset.isoformat())
        self.assertIn("Update alias binding", sink.events[0].attributes["migration_guide"])

        # Calling pinned v1 (1.2.0) emits NO deprecation warnings
        sink.clear()
        ok_res = proxy.ExecuteTool("crm_search@v1", {"q": "acme"}, caller_id="prod-agent-v1", now=now)
        self.assertEqual(ok_res.metadata.resolved_version, "1.2.0")
        self.assertEqual(len(sink.events), 0)

    def test_transformation_latency_p99_well_under_5ms(self) -> None:
        """Constraint 2 benchmark: 1,000 invocations must execute schema transforms well under 5ms."""
        registry = SemverSchemaRegistry()
        proxy = TransformationProxy(registry, max_transform_latency_ms=5.0, enforce_latency_budget=True)

        registry.RegisterTool(
            "bench_tool",
            "1.0.0",
            {"type": "object", "required": ["sku"], "properties": {"sku": {"type": "string"}, "qty": {"type": "string"}}},
        )
        registry.RegisterTool(
            "bench_tool",
            "2.0.0",
            {
                "type": "object",
                "required": ["product_id", "quantity", "region"],
                "properties": {
                    "product_id": {"type": "string"},
                    "quantity": {"type": "integer"},
                    "region": {"type": "string"},
                },
            },
        )
        proxy.register_backend("bench_tool", "2.0.0", lambda args: {"ok": True, "id": args["product_id"]})
        proxy.register_transformer(
            "bench_tool",
            "1.0.0",
            "2.0.0",
            input_rules=[
                TransformRule(op=TransformOperation.RENAME, source="sku", target="product_id"),
                TransformRule(op=TransformOperation.RENAME, source="qty", target="quantity"),
                TransformRule(op=TransformOperation.CAST, source="quantity", target="quantity", target_type="integer"),
                TransformRule(op=TransformOperation.SET_DEFAULT, target="region", value="us-east"),
            ],
            output_rules=[
                TransformRule(op=TransformOperation.RENAME, source="id", target="sku"),
            ],
        )

        latencies: list[float] = []
        for i in range(1000):
            res = proxy.ExecuteTool("bench_tool@1.0.0", {"sku": f"SKU-{i}", "qty": "5"})
            latencies.append(res.metadata.total_transform_latency_ms)

        latencies.sort()
        p99 = latencies[int(len(latencies) * 0.99)]
        max_lat = latencies[-1]
        self.assertLess(p99, 5.0, f"p99 transformation latency {p99:.3f}ms exceeded 5ms budget")
        self.assertLess(max_lat, 5.0, f"max transformation latency {max_lat:.3f}ms exceeded 5ms budget")


if __name__ == "__main__":
    unittest.main()
