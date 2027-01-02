"""Comprehensive unit tests for the RSIBox Python SDK (3.11+ & 3.14+)."""

from __future__ import annotations

import hashlib
import io
import json
import os
import threading
import time
import types
import urllib.error
import urllib.parse
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import httpx
import pytest

from rsibox import ExecWaitTimeout, RsiboxAPIError, RsiboxClient
from rsibox.auth import state_file_path


def _sample_sandbox(sandbox_id: str = "sb_123", state: str = "running", network: str = "gateway") -> dict[str, Any]:
    return {
        "id": sandbox_id,
        "name": "demo",
        "project_id": "default",
        "state": state,
        "lifecycle_seq": 3,
        "state_reason_code": None,
        "state_reason": None,
        "state_changed_ms": 1700000001000,
        "created_ms": 1700000000000,
        "terminated_ms": None,
        "retry_count": 0,
        "network": network,
        "allowed_hosts": [],
        "region": "us-west-1",
        "hardware": {
            "profile": "hw_01234567",
            "cpu": {"arch": "x86_64"},
            "cpu_model": "epyc-9555",
            "cpu_sockets": 1,
            "gpu_model": "rtx5080",
            "peer_group": None,
            "memory_channels": 12,
            "memory_speed_mhz": 6400,
        },
        "tunnels": [{"port": 8080, "host": "demo.example.net", "tls_port": 443}],
        "spec": {
            "runtime": "sandbox-vm",
            "cpu": {"vcpus": 4, "memory_mb": 8192, "exclusive": True},
            "accelerator": {"model": "rtx5080", "count": 1},
            "disk_mb": 20480,
            "network": network,
        },
    }


def _multipart_mixed_bytes(boundary: str, payload: bytes, receipt: dict[str, Any] | None = None) -> bytes:
    if receipt is None:
        receipt = {"size": len(payload), "sha256": hashlib.sha256(payload).hexdigest()}
    receipt_json = json.dumps(receipt).encode("utf-8")
    return (
        f"--{boundary}\r\n"
        f"Content-Type: application/octet-stream\r\n\r\n"
    ).encode("ascii") + payload + (
        f"\r\n--{boundary}\r\n"
        f"Content-Type: application/json\r\n\r\n"
    ).encode("ascii") + receipt_json + f"\r\n--{boundary}--\r\n".encode("ascii")


class MockGateway:
    """Thread-safe local HTTP server mocking RSIBox public endpoints."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.requests: list[dict[str, Any]] = []
        self.connections_opened = 0
        self.retry_once_remaining = 0
        self.exec_polls = 0
        self.exec_state = "done"
        self.exec_exit_code: int | None = 0
        self.wait_polls = 0
        self.sandbox_network = "none"
        self.sandbox_allowed_hosts: list[str] = []
        self.download_payload = b"hello rsibox streaming world!\n" * 64
        self.corrupt_download_receipt = False
        self.truncate_download = False
        self.bad_upload_receipt = False
        self._server = ThreadingHTTPServer(("127.0.0.1", 0), self._make_handler())
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    @property
    def base_url(self) -> str:
        host, port = self._server.server_address
        return f"http://{host}:{port}"

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=2)

    def _make_handler(self) -> type[BaseHTTPRequestHandler]:
        gw = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def setup(self) -> None:
                super().setup()
                with gw._lock:
                    gw.connections_opened += 1

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

            def _read_body(self) -> bytes:
                if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
                    out = bytearray()
                    while True:
                        line = self.rfile.readline().strip()
                        size = int(line, 16)
                        if size == 0:
                            self.rfile.readline()
                            break
                        out.extend(self.rfile.read(size))
                        self.rfile.readline()
                    return bytes(out)
                length = int(self.headers.get("Content-Length", "0"))
                return self.rfile.read(length) if length > 0 else b""

            def _send_json(self, status: int, body: Any, headers: dict[str, str] | None = None) -> None:
                raw = json.dumps(body).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.send_header("X-Request-Id", "req_test_01")
                for k, v in (headers or {}).items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(raw)

            def _handle(self, method: str) -> None:
                raw_body = self._read_body()
                parsed = urllib.parse.urlsplit(self.path)
                path = parsed.path
                query = urllib.parse.parse_qs(parsed.query)
                gw.requests.append(
                    {
                        "method": method,
                        "path": path,
                        "query": query,
                        "headers": {k.lower(): v for k, v in self.headers.items()},
                        "body": raw_body,
                    }
                )

                if gw.retry_once_remaining > 0:
                    gw.retry_once_remaining -= 1
                    self._send_json(
                        503,
                        {"error": {"code": "service_busy", "detail": "Try again shortly"}},
                        {"X-BB-Error-Code": "service_busy", "Retry-After": "0.01"},
                    )
                    return

                # ── Compute (15 endpoints) ────────────────────────────────────
                if method == "GET" and path == "/compute/healthz":
                    self._send_json(200, {"ok": True, "sandbox_features": ["accelerator.class", "ingress"]})
                    return
                if method == "POST" and path == "/compute/v1/sandboxes":
                    self._send_json(200, _sample_sandbox("sb_created", state="queued"))
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/by-create-key":
                    self._send_json(200, _sample_sandbox("sb_recovered", state="running"))
                    return
                if method == "GET" and path == "/compute/v1/sandboxes":
                    self._send_json(200, {"items": [_sample_sandbox("sb_1")], "next_cursor": None})
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_1":
                    box = _sample_sandbox("sb_1", state="running", network=gw.sandbox_network)
                    box["allowed_hosts"] = list(gw.sandbox_allowed_hosts)
                    self._send_json(200, box)
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_boot":
                    self._send_json(200, _sample_sandbox("sb_boot", state="queued"))
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_boot/wait":
                    if "until_state" in query:
                        self._send_json(200, _sample_sandbox("sb_boot", state="running"))
                        return
                    gw.wait_polls += 1
                    state = "starting" if gw.wait_polls == 1 else "running"
                    self._send_json(200, _sample_sandbox("sb_boot", state=state))
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_1/gpu":
                    self._send_json(
                        200,
                        {
                            "observed_ms": 1700000005000,
                            "devices": [{"model": "rtx5080", "utilization_ratio": 0.42}],
                        },
                    )
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_1/events":
                    self._send_json(
                        200,
                        {
                            "items": [
                                {"seq": 1, "ts_ms": 1700000000000, "state": "queued", "reason_code": None, "reason": None},
                                {"seq": 2, "ts_ms": 1700000001000, "state": "running", "reason_code": None, "reason": None},
                            ],
                            "truncated": False,
                        },
                    )
                    return
                if method == "POST" and path == "/compute/v1/sandboxes/sb_1/network":
                    req = json.loads(raw_body.decode("utf-8"))
                    gw.sandbox_network = req["network"]
                    gw.sandbox_allowed_hosts = list(req.get("allowed_hosts") or [])
                    self._send_json(
                        200,
                        {
                            "sandbox_id": "sb_1",
                            "network": gw.sandbox_network,
                            "allowed_hosts": gw.sandbox_allowed_hosts,
                        },
                    )
                    return
                if method == "POST" and path == "/compute/v1/sandboxes/sb_1/stop":
                    self._send_json(200, {"sandbox_id": "sb_1", "state": "terminating"})
                    return
                if method == "POST" and path == "/compute/v1/sandboxes/sb_1/exec":
                    self._send_json(200, {"exec_id": "exec_1", "run_id": "run_1"})
                    return
                if method == "GET" and path == "/compute/v1/execs/exec_1":
                    self._send_json(
                        200,
                        {
                            "exec_id": "exec_1",
                            "run_id": "run_1",
                            "sandbox_id": "sb_1",
                            "state": gw.exec_state,
                            "exit_code": gw.exec_exit_code,
                            "oom_killed": False,
                        },
                    )
                    return
                if method == "GET" and path == "/compute/v1/execs/exec_1/output":
                    gw.exec_polls += 1
                    if gw.exec_polls == 1:
                        self._send_json(
                            200,
                            {
                                "exec": {
                                    "exec_id": "exec_1",
                                    "run_id": "run_1",
                                    "sandbox_id": "sb_1",
                                    "state": "pending",
                                    "exit_code": None,
                                    "oom_killed": None,
                                },
                                "stdout": {
                                    "segments": [{"id": 1, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": "hello "}],
                                    "next_since": 1,
                                },
                                "stderr": {"segments": [], "next_since": 0},
                                "output_complete": False,
                            },
                        )
                    else:
                        self._send_json(
                            200,
                            {
                                "exec": {
                                    "exec_id": "exec_1",
                                    "run_id": "run_1",
                                    "sandbox_id": "sb_1",
                                    "state": gw.exec_state,
                                    "exit_code": gw.exec_exit_code,
                                    "oom_killed": False,
                                },
                                "stdout": {
                                    "segments": [{"id": 2, "ts_ms": 2, "timestamp": "2026-01-01T00:00:01Z", "data": "world\n"}],
                                    "next_since": 2,
                                },
                                "stderr": {
                                    "segments": [{"id": 1, "ts_ms": 2, "timestamp": "2026-01-01T00:00:01Z", "data": "warn\n"}],
                                    "next_since": 1,
                                },
                                "output_complete": True,
                            },
                        )
                    return
                if method == "POST" and path == "/compute/v1/sandboxes/sb_1/files":
                    # Extract file part bytes between \r\n\r\n and trailing \r\n--boundary
                    ct = self.headers.get("Content-Type", "")
                    boundary = ct.split("boundary=", 1)[1].strip().strip('"').encode("ascii")
                    sep = b"\r\n\r\n"
                    start = raw_body.index(sep) + len(sep)
                    end = raw_body.rindex(b"\r\n--" + boundary)
                    file_bytes = raw_body[start:end]
                    sha = hashlib.sha256(file_bytes).hexdigest()
                    if gw.bad_upload_receipt:
                        sha = "0" * 64
                    self._send_json(200, {"size": len(file_bytes), "sha256": sha})
                    return
                if method == "GET" and path == "/compute/v1/sandboxes/sb_1/files":
                    boundary = "rsiboxdlboundary123"
                    receipt = None
                    if gw.corrupt_download_receipt:
                        receipt = {"size": len(gw.download_payload), "sha256": "0" * 64}
                    wire = _multipart_mixed_bytes(boundary, gw.download_payload, receipt)
                    if gw.truncate_download:
                        wire = wire[: len(wire) // 2]
                    self.send_response(200)
                    self.send_header("Content-Type", f'multipart/mixed; boundary="{boundary}"')
                    self.send_header("Content-Length", str(len(wire)))
                    self.end_headers()
                    self.wfile.write(wire)
                    return

                # ── Discovery (6 endpoints) ───────────────────────────────────
                if method == "GET" and path == "/v1/me":
                    self._send_json(
                        200,
                        {
                            "user": {"id": "usr_1", "email": "dev@example.com", "name": "Dev"},
                            "organization": {"id": "org_1", "name": "Acme", "slug": "acme", "role": "owner"},
                            "project_id": None,
                            "via": "api_key",
                        },
                    )
                    return
                if method == "GET" and path == "/v1/projects":
                    self._send_json(
                        200,
                        {
                            "items": [
                                {
                                    "id": "prj_1",
                                    "slug": "default",
                                    "name": "Default",
                                    "created_at": 1700000000,
                                    "active_sandboxes": 1,
                                    "api_keys": 2,
                                    "spent_30d_micro": 500000,
                                }
                            ]
                        },
                    )
                    return
                if method == "GET" and path == "/v1/projects/default/offers":
                    self._send_json(
                        200,
                        {
                            "project": "default",
                            "gpus": {
                                "models": ["rtx5080"],
                                "classes": ["cuda"],
                                "offered": ["rtx5080"],
                                "per_gpu_limits": [{"vcpus": 16, "memory_mb": 65536, "disk_mb": 204800}],
                            },
                            "limits": {
                                "max_sandboxes": 10,
                                "max_accelerators": 4,
                                "max_vcpus": 64,
                                "max_memory_mb": 262144,
                                "max_life_seconds": 86400,
                            },
                        },
                    )
                    return
                if method == "GET" and path == "/v1/prices":
                    self._send_json(
                        200,
                        {
                            "currency": "USD",
                            "credits_per_usd": 1,
                            "items": [
                                {
                                    "sku": "gpu.rtx5080",
                                    "kind": "gpu",
                                    "label": "Nvidia RTX 5080",
                                    "unit": "GPU",
                                    "micro_per_hour": 1090000,
                                    "availability": "high",
                                }
                            ],
                        },
                    )
                    return
                if method == "GET" and path == "/v1/hardware":
                    self._send_json(200, {"items": [_sample_sandbox()["hardware"]]})
                    return
                if method == "GET" and path == "/v1/credits":
                    self._send_json(
                        200,
                        {
                            "next_expiry": None,
                            "balance_micro": 5000000,
                            "granted_micro": 10000000,
                            "spent_last_24h_micro": 250000,
                            "ledger": [],
                        },
                    )
                    return

                # ── BYO Nodes (4 endpoints) ───────────────────────────────────
                if method == "POST" and path == "/v1/nodes/enroll-ticket":
                    self._send_json(
                        201,
                        {
                            "node_id": "node_1",
                            "name": "worker-a",
                            "organization": "acme",
                            "project": "default",
                            "zone": "external",
                            "endpoint": "https://rsibox.ai",
                            "enroll_ticket": "tkt_example_123",
                            "expires_at_ms": 1700003600000,
                        },
                    )
                    return
                if method == "GET" and path == "/v1/nodes":
                    self._send_json(
                        200,
                        {
                            "regions": ["us-west-1"],
                            "items": [
                                {
                                    "node_id": "node_1",
                                    "name": "worker-a",
                                    "region": "us-west-1",
                                    "revision": 0,
                                    "organization": "acme",
                                    "projects": ["default"],
                                    "zone": "external",
                                    "online": True,
                                    "last_seen_at_ms": 1700000000000,
                                    "draining": False,
                                    "allocated_vcpus": 4,
                                    "allocated_memory_mb": 8192,
                                    "boxes": [],
                                    "vcpus": 32,
                                    "memory_mb": 131072,
                                    "gpus": [{"model": "rtx5080", "count": 2}],
                                }
                            ]
                        },
                    )
                    return
                if method == "PUT" and path == "/v1/nodes/worker-a/projects":
                    req = json.loads(raw_body.decode("utf-8"))
                    if req.get("revision", 0) != 0:
                        self._send_json(409, {"error": "conflict", "message": "stale revision"}, {"Retry-After": "0"})
                        return
                    self._send_json(200, {"node_id": "node_1", "projects": req["projects"], "revision": 1})
                    return
                if method == "DELETE" and path == "/v1/nodes/worker-a":
                    self._send_json(200, {"node_id": "node_1", "name": "worker-a", "status": "unenrolled"})
                    return

                # ── Error simulation routes ───────────────────────────────────
                if path == "/compute/v1/sandboxes/err_ratio":
                    self._send_json(
                        400,
                        {
                            "error": {
                                "code": "gpu_resource_ratio_exceeded",
                                "detail": "Too many vCPUs for 1 GPU",
                                "details": {
                                    "gpu_count": 1,
                                    "requested": {"vcpus": 64, "memory_mb": 4096, "disk_mb": 20480},
                                    "limits": [{"vcpus": 16, "memory_mb": 65536, "disk_mb": 204800, "exceeded": ["vcpus"]}],
                                },
                            }
                        },
                        {"X-BB-Error-Code": "gpu_resource_ratio_exceeded"},
                    )
                    return
                if path == "/compute/v1/sandboxes/err_503_no_retry":
                    self._send_json(
                        503,
                        {"error": {"code": "compute_unavailable", "detail": "Compute is disabled"}},
                        {"X-BB-Error-Code": "compute_unavailable"},
                    )
                    return
                if path == "/v1/projects/bad/offers":
                    self._send_json(
                        400,
                        {"error": "invalid_request", "message": "bad slug", "field": "slug"},
                    )
                    return

                self._send_json(404, {"error": {"code": "not_found", "detail": "No such resource"}})

            def do_GET(self) -> None:
                self._handle("GET")

            def do_POST(self) -> None:
                self._handle("POST")

            def do_PUT(self) -> None:
                self._handle("PUT")

            def do_DELETE(self) -> None:
                self._handle("DELETE")

        return Handler


@pytest.fixture
def gateway() -> Any:
    gw = MockGateway()
    try:
        yield gw
    finally:
        gw.close()


def test_public_operations(gateway: MockGateway) -> None:
    with RsiboxClient(
        base_url=gateway.base_url,
        api_key="rsi_test_token_1234567890",
        project="default",
    ) as client:
        # Compute (15)
        assert client.compute_health()["ok"] is True
        created = client.create_sandbox({"network": "none", "life": "5m"}, name="demo")
        assert created["id"] == "sb_created"
        assert client.get_sandbox_by_create_key("k1")["id"] == "sb_recovered"
        assert len(client.list_sandboxes(limit=10, state=["running"], runtime="sandbox-vm")["items"]) == 1
        box = client.get_sandbox("sb_1")
        assert box["region"] == "us-west-1"
        assert box["hardware"] is not None
        assert box["tunnels"][0]["port"] == 8080
        assert client.wait_sandbox("sb_boot", "queued", wait_s=5)["state"] == "starting"
        assert client.get_sandbox_gpu_status("sb_1")["devices"][0]["model"] == "rtx5080"
        assert len(client.get_sandbox_events("sb_1", after_seq=0)["items"]) == 2
        net = client.set_sandbox_network("sb_1", "gateway", allowed_hosts=["example.com"], wait_s=5)
        assert net["network"] == "gateway"
        assert client.stop_sandbox("sb_1")["state"] == "terminating"
        ex = client.exec_sandbox("sb_1", ["echo", "hi"], user="root")
        assert ex["exec_id"] == "exec_1"
        assert client.get_exec("exec_1")["exit_code"] == 0
        out = client.get_exec_output("exec_1")
        assert out["stdout"]["segments"][0]["data"] == "hello "
        put = client.put_file("sb_1", "tmp/a.txt", b"abc123", mode=0o644)
        assert put["size"] == 6
        got = client.get_file("sb_1", "tmp/a.txt")
        assert got == gateway.download_payload

        # Discovery (6)
        assert client.get_me()["organization"]["slug"] == "acme"
        assert client.list_projects()["items"][0]["slug"] == "default"
        assert client.get_project_offers("default")["gpus"]["models"] == ["rtx5080"]
        assert client.list_prices(project="default")["currency"] == "USD"
        assert client.list_hardware(project="default")["items"][0]["profile"] == "hw_01234567"
        assert client.get_credits()["balance_micro"] == 5000000

        # BYO Nodes (4)
        tkt = client.create_node_enroll_ticket("worker-a", org="acme", project="default")
        assert tkt["node_id"] == "node_1"
        assert client.list_enrolled_nodes(org="acme")["items"][0]["online"] is True
        assert client.set_node_projects("worker-a", ["default"], org="acme")["projects"] == ["default"]
        assert json.loads(gateway.requests[-1]["body"]) == {"projects": ["default"]}
        assert gateway.requests[-1]["query"] == {"org": ["acme"]}
        assert client.unenroll_node("worker-a", org="acme")["status"] == "unenrolled"


def test_set_node_projects_revision(gateway: MockGateway) -> None:
    with RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890") as client:
        nodes = client.list_enrolled_nodes(org="acme")
        node = nodes["items"][0]
        assert nodes["regions"] == ["us-west-1"]
        updated = client.set_node_projects(
            node["name"], [], org="acme", region=node["region"], revision=node["revision"]
        )
        assert updated["revision"] == 1
        assert gateway.requests[-1]["query"] == {"org": ["acme"], "region": ["us-west-1"]}
        assert json.loads(gateway.requests[-1]["body"]) == {"projects": [], "revision": 0}
        with pytest.raises(RsiboxAPIError) as conflict:
            client.set_node_projects(node["name"], [], revision=2)
        assert conflict.value.status == 409 and conflict.value.code == "conflict"
        for revision in (-1, True, 1.5, 2**53):
            with pytest.raises(ValueError, match="revision"):
                client.set_node_projects(node["name"], [], revision=revision)
        with pytest.raises(ValueError, match="region"):
            client.set_node_projects(node["name"], [], region="us/west")
        assert len(gateway.requests) == 3


def test_session_and_project_file_discovery(
    gateway: MockGateway, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path))
    monkeypatch.setenv("RSIBOX_API_URL", gateway.base_url)
    monkeypatch.delenv("RSIBOX_API_KEY", raising=False)
    monkeypatch.delenv("RSIBOX_PROJECT", raising=False)

    session_file = state_file_path("session", gateway.base_url)
    session_file.parent.mkdir(parents=True, exist_ok=True)
    session_file.write_text(
        json.dumps({"access_token": "sess_tok_abc", "expires_at": int(time.time()) + 3600, "account": "usr_1/org_1"}),
        encoding="utf-8",
    )
    proj_scope = f"{gateway.base_url}\x00account\x00usr_1/org_1"
    proj_file = state_file_path("project", proj_scope)
    proj_file.write_text(json.dumps("team-alpha"), encoding="utf-8")

    client = RsiboxClient()
    assert client.project == "team-alpha"
    client.compute_health()
    req = gateway.requests[-1]
    assert req["headers"]["authorization"] == "Bearer sess_tok_abc"
    assert req["headers"]["x-breadboard-project"] == "team-alpha"


def _transport_client(handle: Callable[[httpx.Request], httpx.Response]) -> RsiboxClient:
    client = RsiboxClient(base_url="https://gateway.invalid", api_key="rsi_test_token_1234567890", project="team")
    client._state.http_client = httpx.Client(transport=httpx.MockTransport(handle))
    return client


@pytest.mark.parametrize("key", [None, "verify-1"])
def test_quiesce_retries_with_one_key(key: str | None) -> None:
    keys: list[str] = []
    execution = {"sandbox_id": "sb/1", "exec_id": "exec_1", "run_id": "run_1", "state": "done", "exit_code": 0, "oom_killed": None}

    def handle(request: httpx.Request) -> httpx.Response:
        assert request.method == "POST" and request.url.raw_path == b"/compute/v1/sandboxes/sb%2F1/quiesce"
        assert request.content == b"" and request.headers["x-breadboard-project"] == "team"
        keys.append(request.headers["idempotency-key"])
        if len(keys) == 1:
            raise httpx.RemoteProtocolError("lost reply")
        return httpx.Response(503, headers={"Retry-After": "0"}) if len(keys) == 2 else httpx.Response(200, json=execution)

    with _transport_client(handle) as client:
        with pytest.raises(ValueError, match="Idempotency-Key"):
            client.quiesce_sandbox("sb/1", idempotency_key="")
        assert not keys and client.quiesce_sandbox("sb/1", idempotency_key=key) == execution
        assert len(keys) == 3 and keys[0] and len(set(keys)) == 1 and (key is None or keys[0] == key)


@pytest.mark.parametrize(
    "changes",
    [{"sandbox_id": "other"}, {"exec_id": ""}, {"state": "pending"}, {"state": "failed"}, {"exit_code": 1}, {"exit_code": None}, {"exit_code": False}],
)
def test_quiesce_rejects_unconfirmed_result(changes: dict[str, Any]) -> None:
    body = {"sandbox_id": "sb_1", "exec_id": "exec_1", "run_id": "run_1", "state": "done", "exit_code": 0, "oom_killed": False, **changes}
    with _transport_client(lambda _: httpx.Response(200, json=body)) as client:
        with pytest.raises(RuntimeError, match="quiesce") as err:
            client.quiesce_sandbox("sb_1", idempotency_key="verify-1")
        assert err.value.idempotency_key == "verify-1"  # type: ignore[attr-defined]


def test_retry_only_when_retry_after_present(gateway: MockGateway) -> None:
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890")
    gateway.retry_once_remaining = 1
    created = client.create_sandbox({"network": "none"}, idempotency_key="idem-key-1")
    assert created["id"] == "sb_created"
    assert len(gateway.requests) == 2
    assert gateway.requests[0]["headers"]["idempotency-key"] == "idem-key-1"
    assert gateway.requests[1]["headers"]["idempotency-key"] == "idem-key-1"

    # 503 WITHOUT Retry-After must NOT retry
    before = len(gateway.requests)
    with pytest.raises(RsiboxAPIError) as exc_info:
        client.get_sandbox("err_503_no_retry")
    assert exc_info.value.status == 503
    assert exc_info.value.code == "compute_unavailable"
    assert not exc_info.value.is_retryable
    assert len(gateway.requests) == before + 1


def test_error_envelopes_normalized(gateway: MockGateway) -> None:
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890")
    with pytest.raises(RsiboxAPIError) as compute_err:
        client.get_sandbox("err_ratio")
    assert compute_err.value.code == "gpu_resource_ratio_exceeded"
    assert compute_err.value.request_id == "req_test_01"
    assert compute_err.value.details is not None
    assert compute_err.value.details["gpu_count"] == 1

    with pytest.raises(RsiboxAPIError) as acct_err:
        client.get_project_offers("bad")
    assert acct_err.value.code == "invalid_request"
    assert acct_err.value.field == "slug"
    assert acct_err.value.detail == "bad slug"


def test_helpers_wait_run_and_package_set(gateway: MockGateway) -> None:
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890")

    box = client.wait_until_running("sb_boot", timeout_s=10)
    assert box["state"] == "running"

    chunks: list[str] = []
    res = client.run("sb_1", ["echo", "hello"], on_stdout=chunks.append)
    assert not next(r for r in gateway.requests if r["path"].endswith("/exec"))["query"]
    assert res.exit_code == 0
    assert res.stdout == "hello world\n"
    assert res.stderr == "warn\n"
    assert "".join(chunks) == "hello world\n"

    # package_set temporarily switches network none -> gateway (mirror hosts) -> restores none
    # Both "gpu" (primary) and "accelerator" (backward-compatible alias) map to guest preset "accelerator".
    for preset in ("gpu", "accelerator"):
        req_start = len(gateway.requests)
        gateway.exec_polls = 0
        gateway.sandbox_network = "none"
        gateway.sandbox_allowed_hosts = []
        pkg_res = client.package_set("sb_1", preset)
        assert pkg_res.exit_code == 0
        assert gateway.sandbox_network == "none"
        assert gateway.sandbox_allowed_hosts == []
        recent = gateway.requests[req_start:]
        net_calls = [r for r in recent if r["path"] == "/compute/v1/sandboxes/sb_1/network"]
        assert len(net_calls) == 2
        first_net = json.loads(net_calls[0]["body"].decode("utf-8"))
        assert first_net["network"] == "gateway"
        assert "geo.mirror.pkgbuild.com" in first_net["allowed_hosts"]
        exec_calls = [r for r in recent if r["path"] == "/compute/v1/sandboxes/sb_1/exec"]
        assert len(exec_calls) == 1
        exec_body = json.loads(exec_calls[0]["body"].decode("utf-8"))
        assert exec_body["cmd"] == ["bb-guest-agent", "package-set", "accelerator"]


def test_file_integrity_failures_rejected(gateway: MockGateway) -> None:
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890")

    gateway.corrupt_download_receipt = True
    with pytest.raises(ValueError, match="SHA-256"):
        client.get_file("sb_1", "tmp/file.bin")

    gateway.corrupt_download_receipt = False
    gateway.truncate_download = True
    with pytest.raises(ValueError, match="incomplete"):
        client.get_file("sb_1", "tmp/file.bin")

    gateway.truncate_download = False
    gateway.bad_upload_receipt = True
    with pytest.raises(ValueError, match="SHA-256"):
        client.upload_file("sb_1", "tmp/out.bin", io.BytesIO(b"streamed"))


def test_exec_wait_timeout_export() -> None:
    assert issubclass(ExecWaitTimeout, TimeoutError)


class MockDirectNode:
    """Separate mock node server verifying direct-to-node PUT/GET without control-plane bytes."""

    def __init__(self, put_token: str, get_token: str, forbidden_api_key: str) -> None:
        self.put_token = put_token
        self.get_token = get_token
        self.forbidden_api_key = forbidden_api_key
        self.requests: list[dict[str, Any]] = []
        self.stored: bytes = b""
        self.corrupt_get_receipt = False
        self.leaked_secret = False
        self._server = ThreadingHTTPServer(("127.0.0.1", 0), self._make_handler())
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    @property
    def url(self) -> str:
        host, port = self._server.server_address
        return f"http://{host}:{port}/v1/direct-file"

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=2)

    def _make_handler(self) -> type[BaseHTTPRequestHandler]:
        node = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

            def _read_body(self) -> bytes:
                if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
                    out = bytearray()
                    while True:
                        line = self.rfile.readline().strip()
                        size = int(line, 16)
                        if size == 0:
                            self.rfile.readline()
                            break
                        out.extend(self.rfile.read(size))
                        self.rfile.readline()
                    return bytes(out)
                length = int(self.headers.get("Content-Length", "0"))
                return self.rfile.read(length) if length > 0 else b""

            def _record(self, method: str, body: bytes) -> dict[str, str]:
                hdrs = {k.lower(): v for k, v in self.headers.items()}
                if node.forbidden_api_key in hdrs.get("authorization", "") or "x-breadboard-project" in hdrs:
                    node.leaked_secret = True
                node.requests.append({"method": method, "path": self.path, "headers": hdrs, "body": body})
                return hdrs

            def do_PUT(self) -> None:
                body = self._read_body()
                hdrs = self._record("PUT", body)
                if hdrs.get("authorization") != f"Bearer {node.put_token}":
                    self.send_response(401)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                node.stored = body
                raw = json.dumps(
                    {"size": len(body), "sha256": hashlib.sha256(body).hexdigest()}
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self) -> None:
                hdrs = self._record("GET", b"")
                if hdrs.get("authorization") != f"Bearer {node.get_token}":
                    self.send_response(401)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                boundary = "pydirectboundary"
                receipt = (
                    {"size": len(node.stored), "sha256": "0" * 64}
                    if node.corrupt_get_receipt
                    else None
                )
                wire = _multipart_mixed_bytes(boundary, node.stored, receipt)
                self.send_response(200)
                self.send_header("Content-Type", f'multipart/mixed; boundary="{boundary}"')
                self.send_header("Content-Length", str(len(wire)))
                self.end_headers()
                self.wfile.write(wire)

        return Handler


def test_direct_file_transfer_and_fallbacks(gateway: MockGateway) -> None:
    api_key = "rsi_test_python_secret_999"
    put_token = "py_direct_put_ticket_01"
    get_token = "py_direct_get_ticket_02"
    node = MockDirectNode(put_token, get_token, api_key)

    direct_mode = {"state": "available"}
    legacy_calls = {"count": 0}

    class DirectAwareGateway(MockGateway):
        def _make_handler(self) -> type[BaseHTTPRequestHandler]:
            base_handler = super()._make_handler()
            outer = self

            class Handler(base_handler):  # type: ignore[valid-type, misc]
                def _handle(self, method: str) -> None:
                    parsed = urllib.parse.urlsplit(self.path)
                    if method == "POST" and parsed.path == "/compute/v1/sandboxes/sb_1/files/direct-transfer":
                        raw = self._read_body()
                        req = json.loads(raw.decode("utf-8"))
                        outer.requests.append(
                            {
                                "method": method,
                                "path": parsed.path,
                                "query": {},
                                "headers": {k.lower(): v for k, v in self.headers.items()},
                                "body": raw,
                            }
                        )
                        state = direct_mode["state"]
                        if state == "404":
                            self._send_json(404, {"error": {"code": "not_found", "detail": "unsupported"}})
                            return
                        if state == "409":
                            self._send_json(409, {"error": {"code": "sandbox_not_live", "detail": "not running"}})
                            return
                        if state == "unavailable":
                            self._send_json(200, {"available": False, "reason": "node_no_direct_file"})
                            return
                        is_get = req["op"] == "get"
                        self._send_json(
                            200,
                            {
                                "available": True,
                                "url": node.url,
                                "method": "GET" if is_get else "PUT",
                                "token": get_token if is_get else put_token,
                                "max_bytes": 1073741824,
                            },
                        )
                        return
                    if parsed.path == "/compute/v1/sandboxes/sb_1/files":
                        legacy_calls["count"] += 1
                    super()._handle(method)

            return Handler

    gw = DirectAwareGateway()
    try:
        with RsiboxClient(base_url=gw.base_url, api_key=api_key, project="team-direct") as client:
            # 1. Direct PUT (>= 64 KiB put_file sends size + sha256) and GET -> 0 bytes hit gateway /files.
            payload = b"direct python payload bytes\n" * 2400
            put_res = client.put_file("sb_1", "tmp/direct.bin", payload, mode=0o640)
            assert put_res["size"] == len(payload)
            assert put_res["sha256"] == hashlib.sha256(payload).hexdigest()
            assert legacy_calls["count"] == 0
            assert not node.leaked_secret
            assert node.requests[0]["method"] == "PUT"
            assert node.requests[0]["headers"]["authorization"] == f"Bearer {put_token}"
            assert node.requests[0]["headers"]["content-type"] == "application/octet-stream"
            assert node.requests[0]["headers"]["x-bb-file-size"] == str(len(payload))
            assert node.requests[0]["headers"]["x-bb-file-sha256"] == hashlib.sha256(payload).hexdigest()
            assert "x-breadboard-project" not in node.requests[0]["headers"]

            # 2. Direct PUT chunked stream (unknown size).
            stream_payload = b"chunked direct upload from BinaryIO"
            stream_res = client.upload_file("sb_1", "tmp/direct.bin", io.BytesIO(stream_payload))
            assert stream_res["size"] == len(stream_payload)
            assert legacy_calls["count"] == 0

            # 3. Direct GET verifies multipart/mixed + SHA-256 receipt.
            got = client.get_file("sb_1", "tmp/direct.bin")
            assert got == stream_payload
            assert legacy_calls["count"] == 0
            assert not node.leaked_secret
            assert node.requests[-1]["method"] == "GET"
            assert node.requests[-1]["headers"]["authorization"] == f"Bearer {get_token}"
            assert "x-breadboard-project" not in node.requests[-1]["headers"]

            # 4. Corrupted receipt from direct node must fail.
            node.corrupt_get_receipt = True
            with pytest.raises(ValueError, match="SHA-256"):
                client.get_file("sb_1", "tmp/direct.bin")
            node.corrupt_get_receipt = False

            # 4b. Small put_file (< 64 KiB) bypasses /direct-transfer even when available.
            direct_before = sum(1 for r in gw.requests if r["path"].endswith("/direct-transfer"))
            assert client.put_file("sb_1", "tmp/small.yaml", b"k: v\n")["size"] == 5
            assert sum(1 for r in gw.requests if r["path"].endswith("/direct-transfer")) == direct_before
            assert legacy_calls["count"] == 1

            # 5. Fallback when available=False; cached per sandbox (1 probe across put+get).
            direct_mode["state"] = "unavailable"
            large_fb = b"f" * (64 * 1024)
            assert client.put_file("sb_1", "tmp/fb.bin", large_fb)["size"] == len(large_fb)
            assert client.get_file("sb_1", "tmp/fb.bin") == gw.download_payload
            assert sum(1 for r in gw.requests if r["path"].endswith("/direct-transfer")) == direct_before + 1
            assert legacy_calls["count"] == 3

        with RsiboxClient(base_url=gw.base_url, api_key=api_key, project="team-direct") as client2:
            # 6. Fallback when endpoint returns 404.
            direct_mode["state"] = "404"
            assert client2.put_file("sb_1", "tmp/fb2.bin", large_fb)["size"] == len(large_fb)
            assert client2.get_file("sb_1", "tmp/fb2.bin") == gw.download_payload
            assert legacy_calls["count"] == 5

            # 7. Non-fallback error (409) must propagate without calling legacy /files.
            direct_mode["state"] = "409"
            with pytest.raises(RsiboxAPIError) as exc_info:
                client2.get_file("sb_1", "tmp/err.bin")
            assert exc_info.value.status == 409
            assert legacy_calls["count"] == 5
    finally:
        gw.close()
        node.close()


def test_direct_transfer_single_use_tickets() -> None:
    tickets, transfers = iter(["put", "get-1", "get-2"]), []

    def handle(request: httpx.Request) -> httpx.Response:
        if request.url.host == "gateway.invalid":
            token = next(tickets)
            return httpx.Response(200, json={"available": True, "url": f"https://{token}.invalid/f", "token": token})
        transfers.append((request.method, request.headers["authorization"]))
        assert "x-breadboard-project" not in request.headers
        if request.url.host != "get-2.invalid":
            raise httpx.RemoteProtocolError("lost response")
        return httpx.Response(200, headers={"content-type": "multipart/mixed; boundary=b"}, content=_multipart_mixed_bytes("b", b"ok"))

    with _transport_client(handle) as client:
        with pytest.raises(urllib.error.URLError, match="lost response"):
            client.put_file("sb_1", "tmp/f", b"x" * 65536)
        assert client.get_file("sb_1", "tmp/f") == b"ok"
    assert transfers == [("PUT", "Bearer put"), ("GET", "Bearer get-1"), ("GET", "Bearer get-2")]


@pytest.mark.parametrize("complete", [True, False])
def test_run_inline_output_and_cursor_resume(complete: bool) -> None:
    reqs: list[httpx.Request] = []
    ids = {"exec_id": "exec_1", "run_id": "run_1"}
    done_exec = {**ids, "sandbox_id": "sb_1", "state": "done", "exit_code": 0, "oom_killed": False}

    def handle(request: httpx.Request) -> httpx.Response:
        reqs.append(request)
        if request.method == "POST":
            assert request.url.params["wait_s"] == "25.0" and request.headers["idempotency-key"] == "once"
            return httpx.Response(200, json={
                **ids,
                "exec": done_exec if complete else {**done_exec, "state": "pending", "exit_code": None},
                "stdout": {"segments": [{"data": "first"}], "next_since": 1},
                "stderr": {"segments": [{"data": "warn"}], "next_since": 3},
                "output_complete": complete,
            })
        assert request.url.path == "/compute/v1/execs/exec_1/output"
        assert request.url.params["stdout_since"] == "1" and request.url.params["stderr_since"] == "3"
        return httpx.Response(200, json={"exec": done_exec, "stdout": {"segments": [{"data": " last"}], "next_since": 2}, "stderr": {"segments": [], "next_since": 3}, "output_complete": True})

    with _transport_client(handle) as client:
        res = client.run("sb_1", ["cmd"], idempotency_key="once")
    assert res.stdout == ("first" if complete else "first last") and res.stderr == "warn"
    assert [r.method for r in reqs] == (["POST"] if complete else ["POST", "GET"])


@pytest.mark.parametrize(
    ("resp_body", "match"),
    [
        ({"exec_id": "exec_1", "run_id": "run_1", "exec": {"exec_id": "exec_1", "run_id": "run_1", "sandbox_id": "other"}, "stdout": {"segments": [], "next_since": 0}, "stderr": {"segments": [], "next_since": 0}, "output_complete": True}, "different execution"),
        ({"exec_id": "exec_1", "run_id": "run_1", "exec": {"exec_id": "other", "run_id": "run_1", "sandbox_id": "sb_1"}, "stdout": {"segments": [], "next_since": 0}, "stderr": {"segments": [], "next_since": 0}, "output_complete": True}, "different execution"),
        ({"exec_id": "exec_1", "run_id": "run_1", "exec": {"exec_id": "exec_1", "run_id": "other", "sandbox_id": "sb_1"}, "stdout": {"segments": [], "next_since": 0}, "stderr": {"segments": [], "next_since": 0}, "output_complete": True}, "different execution"),
        ({"exec_id": "exec_1", "run_id": "run_1", "output_complete": True}, "partial inline"),
    ],
)
def test_run_rejects_invalid_inline_output(resp_body: dict[str, Any], match: str) -> None:
    with _transport_client(lambda _: httpx.Response(200, json=resp_body)) as client, pytest.raises(RuntimeError, match=match):
        client.run("sb_1", ["cmd"])


def test_run_never_resubmits_after_wait_rejection() -> None:
    reqs: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        reqs.append(request)
        return httpx.Response(400, json={"error": {"code": "invalid_request", "detail": "unknown wait_s"}})

    with _transport_client(handle) as client:
        with pytest.raises(RsiboxAPIError) as err:
            client.run("sb_1", ["cmd"])
        assert len(reqs) == 1 and err.value.idempotency_key == reqs[0].headers["idempotency-key"]


@pytest.mark.parametrize(
    ("state", "exit_code"),
    [("done", 0), ("failed", -124), ("cancelled", None)],
)
def test_run_accepts_canonical_terminal_states(
    gateway: MockGateway, state: str, exit_code: int | None
) -> None:
    gateway.exec_state = state
    gateway.exec_exit_code = exit_code
    with RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890") as client:
        result = client.run("sb_1", ["echo", "hello"])
    assert result.state == state
    assert result.exit_code == exit_code
    assert result.stdout == "hello world\n"


def test_run_rejects_pending_execution_with_complete_output(gateway: MockGateway) -> None:
    gateway.exec_state = "pending"
    gateway.exec_exit_code = None
    with (
        RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890") as client,
        pytest.raises(RuntimeError, match="non-terminal"),
    ):
        client.run("sb_1", ["echo", "hello"])


def test_httpx_config_keepalive_region_and_close(
    gateway: MockGateway, monkeypatch: pytest.MonkeyPatch
) -> None:
    captured: dict[str, Any] = {}
    real_cls = httpx.Client

    def _spy(*args: Any, **kwargs: Any) -> httpx.Client:
        captured.update(kwargs)
        return real_cls(*args, **kwargs)

    monkeypatch.setattr(httpx, "Client", _spy)
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890", project="default")
    assert client.compute_health()["ok"] is True
    client.create_sandbox({"network": "none"}, name="sg-box", region="sg")
    assert json.loads(gateway.requests[-1]["body"])["region"] == "sg"
    client.create_sandbox({"network": "none"})
    assert "region" not in json.loads(gateway.requests[-1]["body"])
    gateway.wait_polls, before = 0, len(gateway.requests)
    assert client.wait_until_running("sb_boot", timeout_s=10, initial_state="requested")["state"] == "running"
    reqs = gateway.requests[before:]
    assert len(reqs) == 1 and reqs[0]["path"] == "/compute/v1/sandboxes/sb_boot/wait"
    assert reqs[0]["query"]["until_state"] == ["running"] and "while_state" not in reqs[0]["query"]
    assert client.put_file("sb_1", "tmp/small.txt", b"hello keep-alive")["size"] == 16
    assert client.get_file("sb_1", "tmp/small.txt") == gateway.download_payload and gateway.connections_opened == 1
    http_client = client._state.http_client
    assert http_client is not None
    assert captured["http2"] is True and captured["follow_redirects"] is False
    client.close()
    assert http_client.is_closed and client._state.http_client is None


def test_transport_retry_and_fork_safety(gateway: MockGateway, monkeypatch: pytest.MonkeyPatch) -> None:
    parent_pid = os.getpid()
    client = RsiboxClient(base_url=gateway.base_url, api_key="rsi_test_token_1234567890", project="default")
    assert client.compute_health()["ok"] is True
    http_client = client._state.http_client
    assert http_client is not None
    real_req, real_stream, calls = http_client.request, http_client.stream, {"n": 0}
    client._disable_direct_transfer("sb_1")

    def _flaky(fn: Any, *args: Any, **kwargs: Any) -> Any:
        calls["n"] += 1
        if calls["n"] == 1:
            if "content" in kwargs and not isinstance(kwargs["content"], (bytes, type(None))):
                list(kwargs["content"])
            raise httpx.RemoteProtocolError("server disconnected")
        return fn(*args, **kwargs)

    try:
        monkeypatch.setattr(http_client, "request", lambda *a, **kw: _flaky(real_req, *a, **kw))
        assert client.get_sandbox("sb_1")["id"] == "sb_1" and calls["n"] == 2
        calls["n"], payload = 0, b"seekable-upload-retry"
        assert client.put_file("sb_1", "tmp/s.txt", payload)["sha256"] == hashlib.sha256(payload).hexdigest() and calls["n"] == 2
        assert gateway.requests[-1]["method"] == "POST" and gateway.requests[-1]["path"].endswith("/files")
        calls["n"] = 0
        nonseek = types.SimpleNamespace(seekable=lambda: False, read=io.BytesIO(b"nonseek").read)
        with pytest.raises(urllib.error.URLError, match="server disconnected"):
            client.upload_file("sb_1", "tmp/ns.bin", nonseek)  # type: ignore[arg-type]
        assert calls["n"] == 1
        monkeypatch.setattr(http_client, "request", real_req)
        monkeypatch.setattr(http_client, "stream", lambda *a, **kw: _flaky(real_stream, *a, **kw))
        calls["n"] = 0
        assert client.get_file("sb_1", "tmp/s.txt") == gateway.download_payload and calls["n"] == 2
        monkeypatch.setattr(os, "getpid", lambda: parent_pid + 9999)
        assert client.compute_health()["ok"] is True
        child_http = client._state.http_client
        assert child_http is not None and child_http is not http_client and client._state.pid == parent_pid + 9999 and not http_client.is_closed
        client.close()
        assert child_http.is_closed and not http_client.is_closed
        client._state.http_client = http_client
        client._state.pid = parent_pid
        client.close()
        assert not http_client.is_closed and client._state.http_client is None
    finally:
        monkeypatch.undo()
        http_client.close()


def test_closed_client_rejects_requests_and_ports_without_resurrection(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    created = 0
    real_cls = httpx.Client

    def _spy(*args: Any, **kwargs: Any) -> httpx.Client:
        nonlocal created
        created += 1
        return real_cls(*args, **kwargs)

    monkeypatch.setattr(httpx, "Client", _spy)
    client = RsiboxClient(base_url="http://127.0.0.1:1", api_key="rsi_test_token_1234567890")
    client.close()
    assert client._state.closed is True and client._state.http_client is None
    with pytest.raises(RuntimeError, match="closed"):
        client.compute_health()
    with pytest.raises(RuntimeError, match="closed"):
        client.connect_sandbox_port("sb_1", 8080)
    assert created == 0 and client._state.http_client is None


def test_concurrent_connect_sandbox_port_and_close_no_weakset_race() -> None:
    for _ in range(15):
        client = RsiboxClient(base_url="http://127.0.0.1:1", api_key="rsi_test_token_1234567890")
        barrier = threading.Barrier(4)
        created: list[Any] = []
        created_lock = threading.Lock()
        errors: list[BaseException] = []

        def _connect(c: RsiboxClient = client, b: threading.Barrier = barrier, out: list[Any] = created, lock: threading.Lock = created_lock, errs: list[BaseException] = errors) -> None:
            b.wait()
            for _ in range(20):
                try:
                    conn = c.connect_sandbox_port("sb_1", 8080)
                except RuntimeError as exc:
                    if "closed" not in str(exc):
                        errs.append(exc)
                    return
                except BaseException as exc:
                    errs.append(exc)
                    return
                with lock:
                    out.append(conn)

        def _close(c: RsiboxClient = client, b: threading.Barrier = barrier, errs: list[BaseException] = errors) -> None:
            b.wait()
            try:
                c.close()
            except BaseException as exc:
                errs.append(exc)

        threads = [
            threading.Thread(target=_connect),
            threading.Thread(target=_connect),
            threading.Thread(target=_connect),
            threading.Thread(target=_close),
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=5)
            assert not t.is_alive()
        assert errors == []
        assert all(conn._closed for conn in created)


def test_package_set_restore_error_does_not_mask_primary_error() -> None:
    net_calls = 0

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal net_calls
        if request.method == "GET" and request.url.path == "/compute/v1/sandboxes/sb_1":
            return httpx.Response(200, json=_sample_sandbox("sb_1", state="running", network="none"))
        if request.method == "POST" and request.url.path == "/compute/v1/sandboxes/sb_1/network":
            net_calls += 1
            body = json.loads(request.content.decode("utf-8"))
            if net_calls == 1:
                return httpx.Response(200, json={"sandbox_id": "sb_1", "network": body["network"], "allowed_hosts": body["allowed_hosts"]})
            return httpx.Response(500, json={"error": {"code": "internal", "detail": "restore failed"}})
        if request.method == "POST" and request.url.path == "/compute/v1/sandboxes/sb_1/exec":
            return httpx.Response(409, json={"error": {"code": "sandbox_not_live", "detail": "primary exec failed"}})
        return httpx.Response(404)

    with _transport_client(handle) as client:
        with pytest.raises(RsiboxAPIError) as exc_info:
            client.package_set("sb_1", "docker")
        assert exc_info.value.status == 409
        assert exc_info.value.code == "sandbox_not_live"
        assert net_calls == 2
        assert any("restore sandbox network policy" in note for note in getattr(exc_info.value, "__notes__", []))


def _make_scripted_http_server(
    handler_fn: Callable[[str, str, dict[str, str], bytes], tuple[int, dict[str, str], Any]],
) -> tuple[ThreadingHTTPServer, threading.Thread, str]:
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002
            return

        def _dispatch(self, method: str) -> None:
            length = int(self.headers.get("Content-Length", "0"))
            raw_body = self.rfile.read(length) if length > 0 else b""
            hdrs = {k.lower(): v for k, v in self.headers.items()}
            status, resp_headers, payload = handler_fn(method, self.path, hdrs, raw_body)
            raw = json.dumps(payload).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            for k, v in resp_headers.items():
                self.send_header(k, v)
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self) -> None:
            self._dispatch("GET")

        def do_POST(self) -> None:
            self._dispatch("POST")

        def do_DELETE(self) -> None:
            self._dispatch("DELETE")

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    host, port = server.server_address
    return server, thread, f"http://{host}:{port}"


def test_quiesce_oom_killed_and_contract_matrix() -> None:
    base_exec: dict[str, Any] = {
        "sandbox_id": "sb_1",
        "exec_id": "exec_1",
        "run_id": "run_1",
        "state": "done",
        "exit_code": 0,
        "oom_killed": False,
    }
    missing_oom = {k: v for k, v in base_exec.items() if k != "oom_killed"}
    replies: list[tuple[int, dict[str, str], Any]] = [
        (503, {"Retry-After": "0"}, {"error": {"code": "service_busy", "detail": "retry"}}),
        (200, {}, {**base_exec, "oom_killed": None}),
        (200, {}, dict(base_exec)),
        (200, {}, {**base_exec, "oom_killed": True}),
        (200, {}, {**base_exec, "oom_killed": "true"}),
        (200, {}, {**base_exec, "oom_killed": 0}),
        (200, {}, missing_oom),
    ]
    seen: list[tuple[str, str, dict[str, str], bytes]] = []
    lock = threading.Lock()

    def handle(method: str, path: str, headers: dict[str, str], body: bytes) -> tuple[int, dict[str, str], Any]:
        with lock:
            seen.append((method, path, headers, body))
            return replies.pop(0)

    server, thread, base_url = _make_scripted_http_server(handle)
    try:
        with RsiboxClient(base_url=base_url, api_key="rsi_test_token_1234567890", project="team") as client:
            # Idempotent replay across 503 + Retry-After: 0 with oom_killed=None succeeds.
            replay_res = client.quiesce_sandbox("sb_1", idempotency_key="replay-key-1")
            assert replay_res["oom_killed"] is None
            assert len(seen) == 2
            assert seen[0][0] == "POST" and seen[0][1] == "/compute/v1/sandboxes/sb_1/quiesce"
            assert seen[0][3] == b"" and seen[1][3] == b""
            assert seen[0][2]["idempotency-key"] == "replay-key-1"
            assert seen[1][2]["idempotency-key"] == "replay-key-1"

            # oom_killed=False succeeds.
            ok_res = client.quiesce_sandbox("sb_1", idempotency_key="ok-false")
            assert ok_res["oom_killed"] is False

            # oom_killed=True, non-boolean ("true", 0), and missing must all be rejected.
            for key in ("rej-true", "rej-str", "rej-int", "rej-missing"):
                with pytest.raises(RuntimeError, match="quiesce") as err:
                    client.quiesce_sandbox("sb_1", idempotency_key=key)
                assert err.value.idempotency_key == key  # type: ignore[attr-defined]
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


def test_direct_transfer_transient_unavailability_not_cached() -> None:
    api_key = "rsi_test_python_secret_999"
    put_token = "py_direct_put_ticket_transient"
    get_token = "py_direct_get_ticket_transient"
    node = MockDirectNode(put_token, get_token, api_key)

    lock = threading.Lock()
    ticket_replies: dict[str, list[dict[str, Any]]] = {}
    ticket_probes: dict[str, int] = {}
    cp_uploads: dict[str, int] = {}

    def handle(method: str, raw_path: str, headers: dict[str, str], body: bytes) -> tuple[int, dict[str, str], Any]:
        parsed = urllib.parse.urlsplit(raw_path)
        parts = parsed.path.strip("/").split("/")
        if len(parts) >= 4 and parts[:3] == ["compute", "v1", "sandboxes"]:
            sid = parts[3]
            tail = "/" + "/".join(parts[4:])
            if method == "POST" and tail == "/files/direct-transfer":
                with lock:
                    ticket_probes[sid] = ticket_probes.get(sid, 0) + 1
                    queue = ticket_replies.get(sid, [])
                    if queue:
                        return 200, {}, queue.pop(0)
                return 200, {}, {
                    "available": True,
                    "url": node.url,
                    "method": "PUT",
                    "token": put_token,
                    "max_bytes": 1073741824,
                }
            if method == "POST" and tail == "/files":
                with lock:
                    cp_uploads[sid] = cp_uploads.get(sid, 0) + 1
                ct = headers.get("content-type", "")
                boundary = ct.split("boundary=", 1)[1].strip().strip('"').encode("ascii")
                sep = b"\r\n\r\n"
                start = body.index(sep) + len(sep)
                end = body.rindex(b"\r\n--" + boundary)
                file_bytes = body[start:end]
                return 200, {}, {"size": len(file_bytes), "sha256": hashlib.sha256(file_bytes).hexdigest()}
            if method == "GET" and tail == "/wait":
                return 200, {}, _sample_sandbox(sid, state="running")
        return 404, {}, {"error": {"code": "not_found", "detail": "not found"}}

    server, thread, base_url = _make_scripted_http_server(handle)
    payload = b"t" * (64 * 1024)
    try:
        with RsiboxClient(base_url=base_url, api_key=api_key, project="team-direct") as client:
            transient_cases: list[tuple[str, dict[str, Any]]] = [
                ("sb_offline", {"available": False, "reason": "node_offline"}),
                ("sb_creds", {"available": False, "reason": "node_credentials_unavailable"}),
                ("sb_empty_reason", {"available": False, "reason": ""}),
                ("sb_unknown_reason", {"available": False, "reason": "temporary_backend_error"}),
                ("sb_missing_avail", {}),
                ("sb_null_avail", {"available": None}),
            ]
            for sid, reply in transient_cases:
                with lock:
                    ticket_replies[sid] = [reply]
                before_node = len(node.requests)
                # 1st upload gets transient unavailability -> falls back to control plane.
                assert client.put_file(sid, "tmp/a.bin", payload)["size"] == len(payload)
                assert cp_uploads.get(sid, 0) == 1
                assert len(node.requests) == before_node
                # 2nd upload after recovery MUST retry direct transfer and hit direct node.
                assert client.put_file(sid, "tmp/b.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 2
                assert cp_uploads.get(sid, 0) == 1
                assert len(node.requests) == before_node + 1

            # Capability reasons ARE negative-cached across transfers, and invalidated on recovery wait.
            for sid, reason, use_wait_until in (
                ("sb_no_direct", "node_no_direct_file", True),
                ("sb_bad_domain", "invalid_tunnel_domain", False),
            ):
                with lock:
                    ticket_replies[sid] = [{"available": False, "reason": reason}]
                before_node = len(node.requests)
                assert client.put_file(sid, "tmp/c1.bin", payload)["size"] == len(payload)
                assert client.put_file(sid, "tmp/c2.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 1
                assert cp_uploads.get(sid, 0) == 2
                assert len(node.requests) == before_node

                # Recovery via wait_until_running / wait_sandbox invalidates capability cache.
                if use_wait_until:
                    assert client.wait_until_running(sid, timeout_s=5)["state"] == "running"
                else:
                    assert client.wait_sandbox(sid, while_state="starting", wait_s=5)["state"] == "running"

                assert client.put_file(sid, "tmp/c3.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 2
                assert cp_uploads.get(sid, 0) == 2
                assert len(node.requests) == before_node + 1
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)
        node.close()


def test_direct_transfer_capability_cache_ttl_expires_with_injectable_clock() -> None:
    api_key = "rsi_test_python_secret_ttl"
    put_token = "py_direct_put_ticket_ttl"
    get_token = "py_direct_get_ticket_ttl"
    node = MockDirectNode(put_token, get_token, api_key)

    lock = threading.Lock()
    ticket_replies: dict[str, list[dict[str, Any]]] = {}
    ticket_probes: dict[str, int] = {}
    cp_uploads: dict[str, int] = {}

    def handle(method: str, raw_path: str, headers: dict[str, str], body: bytes) -> tuple[int, dict[str, str], Any]:
        parsed = urllib.parse.urlsplit(raw_path)
        parts = parsed.path.strip("/").split("/")
        if len(parts) >= 4 and parts[:3] == ["compute", "v1", "sandboxes"]:
            sid = parts[3]
            tail = "/" + "/".join(parts[4:])
            if method == "POST" and tail == "/files/direct-transfer":
                with lock:
                    ticket_probes[sid] = ticket_probes.get(sid, 0) + 1
                    queue = ticket_replies.get(sid, [])
                    if queue:
                        return 200, {}, queue.pop(0)
                return 200, {}, {
                    "available": True,
                    "url": node.url,
                    "method": "PUT",
                    "token": put_token,
                    "max_bytes": 1073741824,
                }
            if method == "POST" and tail == "/files":
                with lock:
                    cp_uploads[sid] = cp_uploads.get(sid, 0) + 1
                ct = headers.get("content-type", "")
                boundary = ct.split("boundary=", 1)[1].strip().strip('"').encode("ascii")
                sep = b"\r\n\r\n"
                start = body.index(sep) + len(sep)
                end = body.rindex(b"\r\n--" + boundary)
                file_bytes = body[start:end]
                return 200, {}, {"size": len(file_bytes), "sha256": hashlib.sha256(file_bytes).hexdigest()}
        return 404, {}, {"error": {"code": "not_found", "detail": "not found"}}

    server, thread, base_url = _make_scripted_http_server(handle)
    payload = b"x" * (64 * 1024)
    now = [100.0]
    try:
        with RsiboxClient(base_url=base_url, api_key=api_key, project="team-ttl") as client:
            client._clock = lambda: now[0]
            for sid, reason in (
                ("sb_ttl_no_direct", "node_no_direct_file"),
                ("sb_ttl_bad_domain", "invalid_tunnel_domain"),
            ):
                with lock:
                    ticket_replies[sid] = [{"available": False, "reason": reason}]
                before_node = len(node.requests)
                # Cached at t=now[0].
                assert client.put_file(sid, "tmp/1.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 1
                assert cp_uploads.get(sid, 0) == 1
                # Still cached at t+59s (no new direct-transfer probe).
                now[0] += 59.0
                assert client.put_file(sid, "tmp/2.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 1
                assert cp_uploads.get(sid, 0) == 2
                # Expired at t+60s -> re-probes and uploads directly to node.
                now[0] += 1.0
                assert client.put_file(sid, "tmp/3.bin", payload)["size"] == len(payload)
                assert ticket_probes.get(sid, 0) == 2
                assert cp_uploads.get(sid, 0) == 2
                assert len(node.requests) == before_node + 1
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)
        node.close()


def test_datasets_api() -> None:
    api_key = "rsi_test_python_datasets_0123456789abcdef"

    def handle(method: str, raw_path: str, headers: dict[str, str], body: bytes) -> tuple[int, dict[str, str], Any]:
        assert headers.get("authorization") == f"Bearer {api_key}"
        parsed = urllib.parse.urlsplit(raw_path)
        if method == "POST" and parsed.path == "/v1/datasets/import":
            req = json.loads(body.decode("utf-8"))
            assert req == {
                "name": "fineweb-edu",
                "source_type": "huggingface",
                "source_uri": "HuggingFaceFW/fineweb-edu",
                "version": "v2",
            }
            return 202, {}, {
                "dataset": {
                    "id": "ds_01",
                    "org_id": "org_1",
                    "team_id": "org_1",
                    "name": "fineweb-edu",
                    "visibility": "private",
                    "source_type": "huggingface",
                    "source_uri": "HuggingFaceFW/fineweb-edu",
                    "size_bytes": 0,
                    "status": "pending",
                    "created_at": 1700000000000,
                    "updated_at": 1700000000000,
                },
                "version": {
                    "id": "dsv_01",
                    "dataset_id": "ds_01",
                    "version": "v2",
                    "digest": None,
                    "size_bytes": 0,
                    "status": "pending",
                    "created_at": 1700000000000,
                    "ready_at": None,
                },
                "import_job": {
                    "id": "dij_01",
                    "dataset_id": "ds_01",
                    "version_id": "dsv_01",
                    "org_id": "org_1",
                    "team_id": "org_1",
                    "source_type": "huggingface",
                    "source_uri": "HuggingFaceFW/fineweb-edu",
                    "status": "queued",
                    "error_message": None,
                    "created_at": 1700000000000,
                    "updated_at": 1700000000000,
                },
            }
        if method == "GET" and parsed.path == "/v1/datasets":
            return 200, {}, {
                "items": [
                    {
                        "id": "ds_01",
                        "org_id": "org_1",
                        "team_id": "org_1",
                        "name": "fineweb-edu",
                        "visibility": "private",
                        "source_type": "huggingface",
                        "source_uri": "HuggingFaceFW/fineweb-edu",
                        "size_bytes": 1073741824,
                        "status": "ready",
                        "created_at": 1700000000000,
                        "updated_at": 1700000001000,
                    },
                ],
                "storage": {
                    "used_bytes": 1073741824,
                    "free_tier_bytes": 107374182400,
                    "billable_overage_bytes": 0,
                },
            }
        if method == "GET" and parsed.path == "/v1/datasets/ds_01":
            return 200, {}, {
                "dataset": {
                    "id": "ds_01",
                    "org_id": "org_1",
                    "team_id": "org_1",
                    "name": "fineweb-edu",
                    "visibility": "private",
                    "source_type": "huggingface",
                    "source_uri": "HuggingFaceFW/fineweb-edu",
                    "size_bytes": 1073741824,
                    "status": "ready",
                    "created_at": 1700000000000,
                    "updated_at": 1700000001000,
                },
                "versions": [
                    {
                        "id": "dsv_01",
                        "dataset_id": "ds_01",
                        "version": "v2",
                        "digest": "sha256:abc123",
                        "size_bytes": 1073741824,
                        "status": "ready",
                        "created_at": 1700000000000,
                        "ready_at": 1700000001000,
                    },
                ],
                "latest_import_job": None,
            }
        if method == "DELETE" and parsed.path == "/v1/datasets/ds_01":
            return 200, {}, {"id": "ds_01", "deleted": True, "deleted_at": 1700000002000}
        return 404, {}, {"error": "not_found", "message": "Dataset not found"}

    server, thread, base_url = _make_scripted_http_server(handle)
    try:
        with RsiboxClient(base_url=base_url, api_key=api_key) as client:
            imported = client.import_dataset(
                "fineweb-edu",
                "huggingface",
                "HuggingFaceFW/fineweb-edu",
                version="v2",
            )
            assert imported["dataset"]["id"] == "ds_01"
            assert imported["version"]["version"] == "v2"
            assert imported["import_job"]["status"] == "queued"

            listed = client.list_datasets()
            assert len(listed["items"]) == 1
            assert listed["storage"]["used_bytes"] == 1073741824
            assert listed["storage"]["free_tier_bytes"] == 107374182400
            assert listed["storage"]["billable_overage_bytes"] == 0

            detail = client.get_dataset("ds_01")
            assert detail["dataset"]["id"] == "ds_01"
            assert len(detail["versions"]) == 1
            assert detail.get("latest_import_job") is None

            deleted = client.delete_dataset("ds_01")
            assert deleted == {"id": "ds_01", "deleted": True, "deleted_at": 1700000002000}
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


def test_accelerator_arch_offers_and_create() -> None:
    api_key = "rsi_test_token_arch_python_123456"
    seen_create: dict[str, Any] = {}

    def handle(method: str, path: str, _headers: dict[str, str], body: bytes) -> tuple[int, dict[str, str], dict[str, Any]]:
        parsed = urllib.parse.urlsplit(path)
        if method == "GET" and parsed.path == "/v1/projects/default/offers":
            return 200, {}, {
                "project": "default",
                "gpus": {
                    "models": ["rtx5080"],
                    "classes": ["cuda"],
                    "offered": ["rtx5080"],
                    "per_gpu_limits": [{"vcpus": 16, "memory_mb": 65536, "disk_mb": 204800}],
                    "available": [
                        {
                            "model": "rtx5080",
                            "label": "Nvidia RTX 5080",
                            "class": "cuda",
                            "arch": "sm120",
                            "free_gpus": 4,
                            "total_gpus": 8,
                            "max_per_node": 4,
                            "available_nodes": 1,
                            "credits_per_hour": 1.2,
                        }
                    ],
                },
                "accelerator_arches": [
                    {
                        "class": "cuda",
                        "arch": "sm120",
                        "free_gpus": 4,
                        "total_gpus": 8,
                        "max_per_node": 4,
                        "available_nodes": 1,
                        "models": ["rtx5080"],
                    }
                ],
                "limits": {
                    "max_sandboxes": 10,
                    "max_accelerators": 4,
                    "max_vcpus": 64,
                    "max_memory_mb": 262144,
                    "max_life_seconds": 86400,
                },
            }
        if method == "POST" and parsed.path == "/compute/v1/sandboxes":
            seen_create.update(json.loads(body.decode("utf-8")))
            return 201, {}, {
                "id": "sb_arch_1",
                "project": "default",
                "state": "creating",
                "spec": {
                    "accelerator": {"class": "cuda", "arch": "sm120", "count": 2},
                },
            }
        return 404, {}, {"error": "not_found", "message": "Not found"}

    server, thread, base_url = _make_scripted_http_server(handle)
    try:
        with RsiboxClient(base_url=base_url, api_key=api_key, project="default") as client:
            offers = client.get_project_offers("default")
            assert offers["gpus"]["available"][0]["arch"] == "sm120"
            assert offers["accelerator_arches"][0]["class"] == "cuda"
            assert offers["accelerator_arches"][0]["arch"] == "sm120"
            assert offers["accelerator_arches"][0]["models"] == ["rtx5080"]

            box = client.create_sandbox({"accelerator": {"class": "cuda", "arch": "sm120", "count": 2}})
            assert seen_create["spec"]["accelerator"] == {"class": "cuda", "arch": "sm120", "count": 2}
            assert box["spec"]["accelerator"]["arch"] == "sm120"
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


def test_transport_retry_gated_for_non_idempotent_posts() -> None:
    calls = 0

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            raise httpx.RemoteProtocolError("drop")
        return httpx.Response(200, json={"ok": True})

    with _transport_client(handle) as client:
        # POST without idempotency key must NOT transport-retry.
        with pytest.raises(urllib.error.URLError, match="drop"):
            client.stop_sandbox("sb_1")
        assert calls == 1

        # retry=False must NOT transport-retry even for GET.
        calls = 0
        with pytest.raises(urllib.error.URLError, match="drop"):
            client._request_json("GET", "/compute/healthz", retry=False)
        assert calls == 1

        # GET with retry=True DOES transport-retry.
        calls = 0
        assert client.compute_health()["ok"] is True
        assert calls == 2

        # POST with idempotency_key DOES transport-retry.
        calls = 0
        res = client._request_json("POST", "/compute/v1/sandboxes", body={}, idempotency_key="k1")
        assert res["ok"] is True and calls == 2


def test_client_validation_errors_and_user_agent() -> None:
    from rsibox import __version__
    from rsibox.auth import resolve_origin
    from rsibox.client import _validate_direct_transfer_url
    from rsibox.errors import parse_retry_after

    for bad_retries in (-1, True, False):
        with pytest.raises(ValueError, match="max_retries"):
            RsiboxClient(base_url="http://127.0.0.1:1", api_key="rsi_tok", max_retries=bad_retries)

    for bad_origin in ("https://:443", "https://example.com:0", "https://example.com:99999", "https://ex ample.com"):
        with pytest.raises(ValueError):
            resolve_origin(bad_origin)

    for bad_direct in ("https://:443/f", "https://example.com:0/f", "https://example.com:99999/f"):
        assert _validate_direct_transfer_url(bad_direct, "https") is None

    for bad_ra in ("nan", "NaN", "inf", "-inf", "-1"):
        assert parse_retry_after(bad_ra) is None

    captured_ua: list[str] = []
    captured_body: list[bytes] = []

    def handle(request: httpx.Request) -> httpx.Response:
        captured_ua.append(request.headers["user-agent"])
        if request.url.path.endswith("/direct-transfer"):
            return httpx.Response(404)
        body = request.read()
        captured_body.append(body)
        return httpx.Response(200, json={"size": True, "sha256": hashlib.sha256(b"x").hexdigest()})

    with _transport_client(handle) as client:
        for bad_name in ("a\r\nb", "a\nb", "a\x00b"):
            with pytest.raises(ValueError, match="filename"):
                client.upload_file("sb_1", "tmp/f", io.BytesIO(b"x"), filename=bad_name)
        with pytest.raises(ValueError, match="mode"):
            client.upload_file("sb_1", "tmp/f", io.BytesIO(b"x"), mode=True)
        with pytest.raises(ValueError, match="size"):
            client.upload_file("sb_1", "tmp/f", io.BytesIO(b"x"), size=-1)
        with pytest.raises(ValueError, match="size"):
            client.upload_file("sb_1", "tmp/f", io.BytesIO(b"x"), size=True)

        # Bool size in upload receipt must be rejected; backslashes & quotes in filename sanitized.
        with pytest.raises(ValueError, match="receipt"):
            client.upload_file("sb_1", "tmp/f", io.BytesIO(b"x"), size=1, filename='a\\b"c.txt')
        assert captured_ua[-1] == f"rsibox-python/{__version__}"
        assert b'filename="a_b_c.txt"' in captured_body[-1]


def test_exposed_ports_and_p2p_session_endpoints() -> None:
    seen: list[tuple[str, str, Any]] = []

    def handle(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.read().decode("utf-8")) if request.content else None
        seen.append((request.method, request.url.path, body))
        if request.method == "PUT" and request.url.path == "/compute/v1/sandboxes/sb_1/exposed-ports":
            box = _sample_sandbox("sb_1")
            box["exposed_ports"] = body["ports"]
            return httpx.Response(200, json=box)
        if request.method == "POST" and request.url.path == "/compute/v1/sandboxes/sb_1/p2p-sessions":
            return httpx.Response(200, json={
                "session_id": "p2p_abc",
                "ice_servers": [{"urls": ["stun:198.51.100.1:3478"]}],
                "node_ice": {"ufrag": "nu", "pwd": "np", "candidates": ["candidate:1 1 udp 1 198.51.100.1 40000 typ srflx"]},
                "tls_cert_sha256": "a" * 64,
                "token": "tok_node_1",
                "renew_token": "tok_renew_1",
                "allowed_ports": [8888, 8000],
                "expires_at": "2030-01-01T00:01:00Z",
                "lease_expires_at": "2030-01-01T00:30:00Z",
            })
        if request.method == "POST" and request.url.path == "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/connect":
            return httpx.Response(200, json={"ok": True})
        if request.method == "POST" and request.url.path == "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/renew":
            return httpx.Response(200, json={
                "token": "tok_node_2",
                "renew_token": "tok_renew_2",
                "allowed_ports": [8888],
                "expires_at": "2030-01-01T00:02:00Z",
                "lease_expires_at": "2030-01-01T01:00:00Z",
            })
        return httpx.Response(404, json={"error": "not_found"})

    with _transport_client(handle) as client:
        updated = client.set_sandbox_exposed_ports("sb_1", [
            {"port": 8888, "name": "jupyter", "protocol": "http"},
            {"port": 8000, "protocol": "tcp"},
        ])
        assert updated["exposed_ports"] == [
            {"port": 8888, "name": "jupyter", "protocol": "http"},
            {"port": 8000, "protocol": "tcp"},
        ]

        offer = client.create_sandbox_p2p_session("sb_1")
        assert offer["session_id"] == "p2p_abc"
        assert offer["allowed_ports"] == [8888, 8000]

        client_ice = {"ufrag": "cu", "pwd": "cp", "candidates": ["candidate:1 1 udp 1 203.0.113.1 41000 typ srflx"]}
        assert client.connect_sandbox_p2p_session("sb_1", "p2p_abc", client_ice) == {"ok": True}

        renewed = client.renew_sandbox_p2p_session("sb_1", "p2p_abc", "tok_renew_1")
        assert renewed["token"] == "tok_node_2"
        assert renewed["allowed_ports"] == [8888]

        with pytest.raises(ValueError, match="sandbox_id"):
            client.set_sandbox_exposed_ports("../bad", [])
        with pytest.raises(ValueError, match="session_id"):
            client.connect_sandbox_p2p_session("sb_1", "../bad", client_ice)
        with pytest.raises(ValueError, match="renew_token"):
            client.renew_sandbox_p2p_session("sb_1", "p2p_abc", "bad\ntoken")

    assert seen == [
        ("PUT", "/compute/v1/sandboxes/sb_1/exposed-ports", {"ports": [
            {"port": 8888, "name": "jupyter", "protocol": "http"},
            {"port": 8000, "protocol": "tcp"},
        ]}),
        ("POST", "/compute/v1/sandboxes/sb_1/p2p-sessions", {}),
        ("POST", "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/connect", {"client_ice": client_ice}),
        ("POST", "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/renew", {"token": "tok_renew_1"}),
    ]


