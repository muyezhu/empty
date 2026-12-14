"""Unit tests for deprecation, sunset, and latency telemetry emission."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import json
import logging
import unittest

from mcp_schema_registry import (
    InMemoryTelemetrySink,
    LifecycleMetadata,
    LoggingTelemetrySink,
    TelemetryEmitter,
)


class _ListLogHandler(logging.Handler):
    def __init__(self) -> None:
        super().__init__()
        self.records: list[logging.LogRecord] = []

    def emit(self, record: logging.LogRecord) -> None:
        self.records.append(record)


class TestTelemetry(unittest.TestCase):
    def test_logging_and_in_memory_sinks(self) -> None:
        test_logger = logging.getLogger("test.mcp_schema_registry.telemetry")
        test_logger.setLevel(logging.WARNING)
        test_logger.propagate = False
        handler = _ListLogHandler()
        test_logger.addHandler(handler)
        try:
            mem_sink = InMemoryTelemetrySink()
            emitter = TelemetryEmitter(sinks=[LoggingTelemetrySink(test_logger), mem_sink])
            now = datetime.now(timezone.utc)
            lifecycle = LifecycleMetadata(
                deprecated_at=now - timedelta(days=2),
                sunset_at=now + timedelta(days=28),
                replacement_version="2.0.0",
                migration_guide="Use product_id instead of sku",
            )

            emitter.emit_deprecation_warning(
                tool_id="inventory",
                version="1.0.0",
                lifecycle=lifecycle,
                resolved_via="alias",
                alias_used="stable",
                caller_id="agent-7",
            )

            self.assertEqual(len(mem_sink.events), 1)
            self.assertEqual(len(handler.records), 1)
            self.assertEqual(handler.records[0].levelno, logging.WARNING)

            parsed_log = json.loads(handler.records[0].getMessage())
            self.assertEqual(parsed_log["event_type"], "TOOL_VERSION_DEPRECATED")
            self.assertEqual(parsed_log["tool_id"], "inventory")
            self.assertEqual(parsed_log["version"], "1.0.0")
            self.assertEqual(parsed_log["attributes"]["replacement_version"], "2.0.0")
        finally:
            test_logger.removeHandler(handler)


if __name__ == "__main__":
    unittest.main()
