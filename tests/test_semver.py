"""Unit tests for strict MAJOR.MINOR.PATCH SemVer parsing and tool reference parsing."""

from __future__ import annotations

import unittest

from mcp_schema_registry import (
    InvalidAliasError,
    InvalidSemVerError,
    InvalidToolReferenceError,
    SemVer,
    parse_tool_reference,
    validate_alias_name,
    validate_tool_id,
)


class TestSemVer(unittest.TestCase):
    def test_valid_semver_parsing_and_normalization(self) -> None:
        v1 = SemVer.parse("1.2.3")
        self.assertEqual((v1.major, v1.minor, v1.patch), (1, 2, 3))
        self.assertEqual(v1.canonical, "1.2.3")
        self.assertEqual(v1.tagged, "v1.2.3")

        v2 = SemVer.parse("v0.0.1")
        self.assertEqual(v2, SemVer(0, 0, 1))
        self.assertEqual(str(v2), "0.0.1")

        # Already a SemVer instance
        self.assertIs(SemVer.parse(v1), v1)

    def test_semver_ordering(self) -> None:
        versions = [SemVer.parse("2.0.0"), SemVer.parse("1.10.0"), SemVer.parse("1.2.0"), SemVer.parse("1.2.1")]
        self.assertEqual(
            [v.canonical for v in sorted(versions)],
            ["1.2.0", "1.2.1", "1.10.0", "2.0.0"],
        )

    def test_invalid_semver_rejected(self) -> None:
        invalid_cases = [
            "",
            "1",
            "1.2",
            "1.2.3.4",
            "01.2.3",
            "1.02.3",
            "1.2.03",
            "v1",
            "latest",
            "stable",
            "1.2.3-alpha",
            "1.2.3+build",
            "-1.0.0",
            "a.b.c",
            "vv1.0.0",
        ]
        for raw in invalid_cases:
            with self.subTest(raw=raw):
                self.assertFalse(SemVer.is_valid(raw))
                with self.assertRaises(InvalidSemVerError):
                    SemVer.parse(raw)

    def test_tool_reference_parsing(self) -> None:
        self.assertEqual(parse_tool_reference("inventory_lookup@v1.2.0"), ("inventory_lookup", "v1.2.0"))
        self.assertEqual(parse_tool_reference("inventory_lookup@stable"), ("inventory_lookup", "stable"))
        self.assertEqual(parse_tool_reference("inventory_lookup"), ("inventory_lookup", None))
        self.assertEqual(parse_tool_reference("inventory_lookup", "v1"), ("inventory_lookup", "v1"))

        with self.assertRaises(InvalidToolReferenceError):
            parse_tool_reference("inventory_lookup@v1.0.0", "stable")
        with self.assertRaises(InvalidToolReferenceError):
            parse_tool_reference("inventory_lookup@")
        with self.assertRaises(InvalidToolReferenceError):
            parse_tool_reference("@v1.0.0")
        with self.assertRaises(InvalidToolReferenceError):
            parse_tool_reference("")

    def test_alias_validation_rejects_full_semver(self) -> None:
        for valid_alias in ("latest", "stable", "v1", "v0", "default", "canary-1"):
            self.assertEqual(validate_alias_name(valid_alias), valid_alias)

        for invalid_alias in ("1.0.0", "v1.2.3", "", "bad alias", "@stable"):
            with self.subTest(alias=invalid_alias):
                with self.assertRaises(InvalidAliasError):
                    validate_alias_name(invalid_alias)

    def test_tool_id_validation(self) -> None:
        self.assertEqual(validate_tool_id("inventory.lookup_v1"), "inventory.lookup_v1")
        with self.assertRaises(InvalidToolReferenceError):
            validate_tool_id("invalid tool id")


if __name__ == "__main__":
    unittest.main()
