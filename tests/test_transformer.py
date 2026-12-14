"""Unit tests for the declarative schema transformation engine and <5ms latency constraint."""

from __future__ import annotations

import unittest

from mcp_schema_registry import (
    SchemaTransformer,
    SemVer,
    TransformationError,
    TransformationLatencyExceededError,
    TransformerStore,
    TransformOperation,
    TransformRule,
    apply_rules,
)


class TestTransformer(unittest.TestCase):
    def test_all_declarative_operations(self) -> None:
        payload = {
            "sku": "SKU-99",
            "qty": "12",
            "currency": "USD",
            "obsolete": "drop-me",
            "street": "123 Main St",
            "city": "Mountain View",
            "first": "Ada",
            "last": "Lovelace",
            "meta": {"source": "agent", "trace_id": "abc"},
        }
        rules = [
            TransformRule(op=TransformOperation.RENAME, source="sku", target="product_id"),
            TransformRule(op=TransformOperation.CAST, source="qty", target="qty", target_type="integer"),
            TransformRule(
                op=TransformOperation.MAP_VALUE,
                source="currency",
                target="currency_code",
                mapping={"USD": "usd", "EUR": "eur"},
            ),
            TransformRule(op=TransformOperation.REMOVE, source="currency"),
            TransformRule(op=TransformOperation.REMOVE, source="obsolete"),
            TransformRule(op=TransformOperation.SET_DEFAULT, target="region", value="us-east"),
            TransformRule(op=TransformOperation.SET_CONSTANT, target="schema_ver", value=2),
            TransformRule(op=TransformOperation.WRAP, target="address", fields=("street", "city")),
            TransformRule(op=TransformOperation.UNWRAP, source="meta"),
            TransformRule(op=TransformOperation.COMPUTE_TEMPLATE, target="full_name", template="{first} {last}"),
        ]

        transformed, latency_ms = apply_rules(payload, rules)

        # Original payload must remain untouched
        self.assertIn("sku", payload)
        self.assertIn("obsolete", payload)

        # Verify all transformations
        self.assertEqual(transformed["product_id"], "SKU-99")
        self.assertEqual(transformed["qty"], 12)
        self.assertEqual(transformed["currency_code"], "usd")
        self.assertNotIn("obsolete", transformed)
        self.assertEqual(transformed["region"], "us-east")
        self.assertEqual(transformed["schema_ver"], 2)
        self.assertEqual(transformed["address"], {"street": "123 Main St", "city": "Mountain View"})
        self.assertEqual(transformed["source"], "agent")
        self.assertEqual(transformed["trace_id"], "abc")
        self.assertEqual(transformed["full_name"], "Ada Lovelace")
        self.assertLess(latency_ms, 5.0)

    def test_set_default_preserves_existing_and_handles_if_none(self) -> None:
        rules = [
            TransformRule(op=TransformOperation.SET_DEFAULT, target="region", value="us-east"),
            TransformRule(op=TransformOperation.SET_DEFAULT, target="locale", value="en-US", if_none=True),
        ]
        result, _ = apply_rules({"region": "eu-west", "locale": None}, rules)
        self.assertEqual(result["region"], "eu-west")
        self.assertEqual(result["locale"], "en-US")

    def test_multi_hop_chained_transformation(self) -> None:
        store = TransformerStore()
        store.register(
            SchemaTransformer(
                tool_id="orders",
                from_version=SemVer.parse("1.0.0"),
                to_version=SemVer.parse("1.1.0"),
                input_rules=(
                    TransformRule(op=TransformOperation.RENAME, source="id", target="order_id"),
                ),
                output_rules=(
                    TransformRule(op=TransformOperation.RENAME, source="order_id", target="id"),
                ),
            )
        )
        store.register(
            SchemaTransformer(
                tool_id="orders",
                from_version=SemVer.parse("1.1.0"),
                to_version=SemVer.parse("2.0.0"),
                input_rules=(
                    TransformRule(op=TransformOperation.SET_DEFAULT, target="include_items", value=True),
                ),
                output_rules=(
                    TransformRule(op=TransformOperation.RENAME, source="total_cents", target="total"),
                ),
            )
        )

        transformed_in, path, in_ms = store.transform_input(
            "orders",
            SemVer.parse("1.0.0"),
            SemVer.parse("2.0.0"),
            {"id": "ORD-1"},
        )
        self.assertEqual(len(path), 2)
        self.assertEqual(transformed_in, {"order_id": "ORD-1", "include_items": True})
        self.assertLess(in_ms, 5.0)

        transformed_out, out_ms = store.transform_output(
            path,
            {"order_id": "ORD-1", "total_cents": 5000},
        )
        self.assertEqual(transformed_out, {"id": "ORD-1", "total": 5000})
        self.assertLess(out_ms, 5.0)

    def test_missing_transformation_path_raises(self) -> None:
        store = TransformerStore()
        with self.assertRaises(TransformationError):
            store.transform_input(
                "orders",
                SemVer.parse("1.0.0"),
                SemVer.parse("3.0.0"),
                {"id": "ORD-1"},
            )

    def test_strict_latency_budget_enforcement(self) -> None:
        # Impossible 0.0ms budget must trigger TransformationLatencyExceededError
        with self.assertRaises(TransformationLatencyExceededError):
            apply_rules(
                {"a": 1},
                [TransformRule(op=TransformOperation.RENAME, source="a", target="b")],
                max_latency_ms=0.0,
                enforce_latency_budget=True,
            )


if __name__ == "__main__":
    unittest.main()
