"""HTTP REST API integration tests for RegistryHTTPServer."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
import json
import threading
import unittest
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from mcp_schema_registry import (
    InMemoryTelemetrySink,
    SemverSchemaRegistry,
    TelemetryEmitter,
    TransformationProxy,
    create_server,
)


class TestRegistryHTTPServer(unittest.TestCase):
    def setUp(self) -> None:
        self.sink = InMemoryTelemetrySink()
        self.telemetry = TelemetryEmitter(sinks=[self.sink])
        self.registry = SemverSchemaRegistry(telemetry=self.telemetry)
        self.proxy = TransformationProxy(self.registry, telemetry=self.telemetry)
        self.server = create_server("127.0.0.1", 0, registry=self.registry, proxy=self.proxy)
        self.port = self.server.server_address[1]
        self.base_url = f"http://127.0.0.1:{self.port}"
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2.0)

    def _request(
        self,
        method: str,
        path: str,
        body: dict | None = None,
        headers: dict[str, str] | None = None,
    ) -> tuple[int, dict, dict[str, str]]:
        data = json.dumps(body).encode("utf-8") if body is not None else None
        req_headers = {"Content-Type": "application/json"}
        if headers:
            req_headers.update(headers)
        req = Request(f"{self.base_url}{path}", data=data, headers=req_headers, method=method)
        try:
            with urlopen(req) as resp:
                resp_body = json.loads(resp.read().decode("utf-8"))
                return resp.status, resp_body, dict(resp.headers.items())
        except HTTPError as err:
            resp_body = json.loads(err.read().decode("utf-8"))
            return err.code, resp_body, dict(err.headers.items())

    def test_full_rest_lifecycle_and_headers(self) -> None:
        # Health check
        status, body, _ = self._request("GET", "/health")
        self.assertEqual(status, 200)
        self.assertEqual(body["status"], "ok")

        # 1. Register v1.0.0
        status, v1, _ = self._request(
            "POST",
            "/v1/tools",
            {
                "tool_id": "billing_charge",
                "version": "1.0.0",
                "input_schema": {
                    "type": "object",
                    "required": ["amount"],
                    "properties": {"amount": {"type": "integer"}},
                },
                "aliases": ["default"],
            },
        )
        self.assertEqual(status, 201)
        self.assertEqual(v1["qualified_name"], "billing_charge@1.0.0")

        # Duplicate registration rejected with 409 Conflict
        status, err, _ = self._request(
            "POST",
            "/v1/tools",
            {
                "tool_id": "billing_charge",
                "version": "1.0.0",
                "input_schema": {"type": "object"},
            },
        )
        self.assertEqual(status, 409)
        self.assertEqual(err["error"]["code"], "IMMUTABLE_VERSION")

        # Invalid semver rejected with 400 Bad Request
        status, err, _ = self._request(
            "POST",
            "/v1/tools",
            {
                "tool_id": "billing_charge",
                "version": "not-semver",
                "input_schema": {"type": "object"},
            },
        )
        self.assertEqual(status, 400)
        self.assertEqual(err["error"]["code"], "INVALID_SEMVER")

        # 2. Register v2.0.0
        status, _, _ = self._request(
            "POST",
            "/v1/tools",
            {
                "tool_id": "billing_charge",
                "version": "2.0.0",
                "input_schema": {
                    "type": "object",
                    "required": ["amount_cents", "currency"],
                    "properties": {
                        "amount_cents": {"type": "integer"},
                        "currency": {"type": "string"},
                    },
                },
            },
        )
        self.assertEqual(status, 201)

        # 3. Create & Update aliases
        status, alias, _ = self._request(
            "POST",
            "/v1/tools/billing_charge/aliases",
            {"alias": "stable", "target_version": "1.0.0"},
        )
        self.assertEqual(status, 201)
        self.assertEqual(alias["target_version"], "1.0.0")

        status, _, _ = self._request(
            "PUT",
            "/v1/tools/billing_charge/aliases/stable",
            {"target_version": "1.0.0", "description": "pinned to v1"},
        )
        self.assertEqual(status, 200)

        # 4. Register transformer via REST
        status, _, _ = self._request(
            "POST",
            "/v1/transformers",
            {
                "tool_id": "billing_charge",
                "from_version": "1.0.0",
                "to_version": "2.0.0",
                "input_rules": [
                    {"op": "rename", "source": "amount", "target": "amount_cents"},
                    {"op": "set_default", "target": "currency", "value": "USD"},
                ],
            },
        )
        self.assertEqual(status, 201)

        # Attach v2.0.0 backend
        self.proxy.register_backend(
            "billing_charge",
            "2.0.0",
            lambda args: {"charged": args["amount_cents"], "currency": args["currency"]},
        )

        # 5. Deprecate v1.0.0
        now = datetime.now(timezone.utc)
        status, dep_body, _ = self._request(
            "POST",
            "/v1/tools/billing_charge/versions/1.0.0/deprecate",
            {
                "deprecated_at": (now - timedelta(hours=1)).isoformat(),
                "sunset_at": (now + timedelta(days=30)).isoformat(),
                "replacement_version": "2.0.0",
                "migration_guide": "Pass amount_cents and currency.",
            },
        )
        self.assertEqual(status, 200)
        self.assertEqual(dep_body["lifecycle"]["status"], "DEPRECATED")

        # 6. GetToolSchema via alias returns Deprecation & Sunset HTTP headers
        status, schema_resp, headers = self._request(
            "GET",
            "/v1/tools/billing_charge@stable/schema",
            headers={"X-Caller-Id": "agent-http-1"},
        )
        self.assertEqual(status, 200)
        self.assertEqual(schema_resp["schema"]["version"], "1.0.0")
        self.assertIn("Deprecation", headers)
        self.assertIn("Sunset", headers)

        # 7. ExecuteTool via unversioned legacy path routes through default -> v1.0.0 -> transform -> v2.0.0
        status, exec_resp, exec_headers = self._request(
            "POST",
            "/v1/tools/billing_charge:execute",
            {"arguments": {"amount": 2500}},
            headers={"X-Caller-Id": "legacy-http-agent"},
        )
        self.assertEqual(status, 200)
        self.assertEqual(exec_resp["output"], {"charged": 2500, "currency": "USD"})
        self.assertTrue(exec_resp["metadata"]["transformed"])
        self.assertEqual(exec_resp["metadata"]["resolved_via"], "legacy_default")
        self.assertEqual(exec_headers["X-Resolved-Version"], "1.0.0")
        self.assertEqual(exec_headers["X-Backend-Version"], "2.0.0")
        self.assertIn("Deprecation", exec_headers)
        self.assertIn("Sunset", exec_headers)
        self.assertLess(float(exec_headers["X-Transform-Latency-Ms"]), 5.0)


if __name__ == "__main__":
    unittest.main()
