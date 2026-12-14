"""End-to-end demonstration of a zero-downtime v1.0.0 -> v2.0.0 microservice upgrade."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import json

from mcp_schema_registry import (
    InMemoryTelemetrySink,
    LoggingTelemetrySink,
    SemverSchemaRegistry,
    TelemetryEmitter,
    TransformationProxy,
    TransformOperation,
    TransformRule,
)


def main() -> None:
    sink = InMemoryTelemetrySink()
    telemetry = TelemetryEmitter(sinks=[LoggingTelemetrySink(), sink])
    registry = SemverSchemaRegistry(telemetry=telemetry)
    proxy = TransformationProxy(registry, telemetry=telemetry)

    # 1. Register v1.0.0 inventory lookup schema with 'stable', 'v1', and legacy 'default' aliases
    registry.RegisterTool(
        tool_id="inventory_lookup",
        version="1.0.0",
        description="Look up warehouse inventory count by SKU (v1 contract).",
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

    # 2. Register breaking v2.0.0 schema: sku -> product_id, warehouse -> region_code (required), currency added
    registry.RegisterTool(
        tool_id="inventory_lookup",
        version="2.0.0",
        description="Look up warehouse inventory count by product_id and region_code (v2 contract).",
        input_schema={
            "type": "object",
            "required": ["product_id", "region_code"],
            "properties": {
                "product_id": {"type": "string"},
                "region_code": {"type": "string", "enum": ["us-east", "us-west", "eu-central"]},
                "include_reserved": {"type": "boolean"},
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

    # 3. Deploy upgraded v2.0.0 backend microservice
    def inventory_v2_backend(args: dict) -> dict:
        stock_db = {
            ("SKU-42", "us-east"): 128,
            ("SKU-42", "eu-central"): 54,
        }
        qty = stock_db.get((args["product_id"], args["region_code"]), 0)
        return {"product_id": args["product_id"], "quantity_on_hand": qty}

    proxy.register_backend("inventory_lookup", "2.0.0", inventory_v2_backend)

    # 4. Configure declarative v1.0.0 -> v2.0.0 input & output schema transformer
    proxy.register_transformer(
        tool_id="inventory_lookup",
        from_version="1.0.0",
        to_version="2.0.0",
        input_rules=[
            TransformRule(op=TransformOperation.RENAME, source="sku", target="product_id"),
            TransformRule(op=TransformOperation.RENAME, source="warehouse", target="region_code"),
            TransformRule(
                op=TransformOperation.MAP_VALUE,
                source="region_code",
                target="region_code",
                mapping={"US": "us-east", "EU": "eu-central"},
                default="us-east",
            ),
            TransformRule(op=TransformOperation.SET_DEFAULT, target="region_code", value="us-east"),
            TransformRule(op=TransformOperation.SET_DEFAULT, target="include_reserved", value=False),
        ],
        output_rules=[
            TransformRule(op=TransformOperation.RENAME, source="product_id", target="sku"),
            TransformRule(op=TransformOperation.RENAME, source="quantity_on_hand", target="available"),
        ],
    )

    # 5. Deprecate v1.0.0 with a sunset deadline 90 days out
    now = datetime.now(timezone.utc)
    registry.deprecate_tool_version(
        "inventory_lookup",
        "1.0.0",
        deprecated_at=now - timedelta(days=1),
        sunset_at=now + timedelta(days=90),
        replacement_version="2.0.0",
        migration_guide="Rename 'sku' to 'product_id' and specify 'region_code'.",
    )

    # 6. Legacy agent calls via alias 'stable' (still mapped to v1.0.0)
    legacy_result = proxy.ExecuteTool(
        "inventory_lookup@stable",
        {"sku": "SKU-42", "warehouse": "EU"},
        caller_id="legacy-agent-session-001",
    )
    print("Legacy agent (@stable -> v1.0.0 -> backend v2.0.0):")
    print(json.dumps(legacy_result.to_dict(), indent=2))

    # 7. Unversioned legacy agent call routes automatically to 'default' alias
    unversioned_result = proxy.ExecuteTool(
        "inventory_lookup",
        {"sku": "SKU-42"},
        caller_id="unversioned-agent-002",
    )
    print("\nUnversioned agent (default -> v1.0.0 -> backend v2.0.0):")
    print(json.dumps(unversioned_result.to_dict(), indent=2))

    # 8. New agent binds directly to v2.0.0 (zero transformation overhead, no deprecation warnings)
    v2_result = proxy.ExecuteTool(
        "inventory_lookup@v2.0.0",
        {"product_id": "SKU-42", "region_code": "us-east"},
        caller_id="modern-agent-003",
    )
    print("\nModern agent (@v2.0.0 -> backend v2.0.0):")
    print(json.dumps(v2_result.to_dict(), indent=2))

    print(f"\nTotal deprecation telemetry events emitted: {len(sink.events)}")


if __name__ == "__main__":
    main()
