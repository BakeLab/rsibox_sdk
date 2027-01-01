"""Unit tests for extend_sandbox, snapshots, volumes, and workload identity auth."""

from __future__ import annotations

import io
import json
import threading
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

from rsibox import RsiboxAPIError, RsiboxClient
from rsibox._workload import WorkloadCredential
from rsibox.auth import DEFAULT_BASE_URL, resolve_config, state_file_path


class _ParityServer:
    def __init__(self, handler_fn: Any) -> None:
        self._handler_fn = handler_fn
        self.requests: list[dict[str, Any]] = []
        self._lock = threading.Lock()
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
        srv = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

            def _handle(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length) if length > 0 else b""
                parsed = urllib.parse.urlsplit(self.path)
                query = urllib.parse.parse_qs(parsed.query)
                record = {
                    "method": self.command,
                    "path": parsed.path,
                    "query": query,
                    "headers": {k.lower(): v for k, v in self.headers.items()},
                    "body": raw,
                }
                with srv._lock:
                    srv.requests.append(record)
                status, resp_headers, resp_body = srv._handler_fn(record)
                data = (
                    resp_body
                    if isinstance(resp_body, bytes)
                    else json.dumps(resp_body).encode("utf-8")
                )
                self.send_response(status)
                for k, v in resp_headers.items():
                    self.send_header(k, v)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = _handle
            do_POST = _handle
            do_PUT = _handle
            do_PATCH = _handle
            do_DELETE = _handle

        return Handler


def test_extend_sandbox() -> None:
    def handle(req: dict[str, Any]) -> tuple[int, dict[str, str], Any]:
        assert req["method"] == "POST"
        assert req["path"] == "/compute/v1/sandboxes/sb_ext1/extend"
        assert req["headers"].get("idempotency-key")
        body = json.loads(req["body"].decode("utf-8"))
        assert body["duration"] == "2h"
        assert body["expected_expires_ms"] == 1700003600000
        return (
            200,
            {"Content-Type": "application/json"},
            {
                "id": "sb_ext1",
                "name": "demo",
                "project_id": "proj_1",
                "state": "running",
                "lifecycle_seq": 4,
                "state_reason_code": None,
                "state_reason": None,
                "state_changed_ms": 1700000001000,
                "created_ms": 1700000000000,
                "terminated_ms": None,
                "retry_count": 0,
                "network": "gateway",
                "allowed_hosts": [],
                "spec": {
                    "runtime": "sandbox-vm",
                    "cpu": {"vcpus": 4, "memory_mb": 8192},
                    "disk_mb": 20480,
                    "network": "gateway",
                    "expires_ms": 1700010800000,
                },
            },
        )

    srv = _ParityServer(handle)
    try:
        with RsiboxClient(base_url=srv.base_url, api_key="rsi_test_key", project="research") as client:
            res = client.extend_sandbox(
                "sb_ext1",
                " 2h ",
                expected_expires_ms=1700003600000,
                idempotency_key="ext-key-1",
            )
            assert res["id"] == "sb_ext1"
            assert res["spec"]["expires_ms"] == 1700010800000
            assert srv.requests[0]["headers"]["idempotency-key"] == "ext-key-1"

            with pytest.raises(ValueError, match="invalid sandbox_id"):
                client.extend_sandbox("..", "1h")
            with pytest.raises(ValueError, match="duration is required"):
                client.extend_sandbox("sb_ext1", "   ")
            with pytest.raises(ValueError, match="expected_expires_ms"):
                client.extend_sandbox("sb_ext1", "1h", expected_expires_ms=0)
    finally:
        srv.close()


def test_snapshots_and_create_sandbox_snapshot_id() -> None:
    def handle(req: dict[str, Any]) -> tuple[int, dict[str, str], Any]:
        method, path, q = req["method"], req["path"], req["query"]
        if method == "POST" and path == "/v1/boxes/box_abc123/snapshots":
            body = json.loads(req["body"].decode("utf-8"))
            assert body == {"name": "pre-train-v1"}
            return (
                202,
                {"Content-Type": "application/json"},
                {
                    "id": "snp_0123456789abcdef0123",
                    "name": "pre-train-v1",
                    "state": "creating",
                    "size_bytes": 0,
                    "billed_gib": 0,
                    "virtual_disk_mb": 51200,
                    "arch": "x86_64",
                    "source_box_id": "box_abc123",
                    "region": "us-west",
                    "created_at": 1700000000000,
                    "ready_at": None,
                },
            )
        if method == "GET" and path == "/v1/snapshots":
            assert q.get("project") == ["research"]
            return (
                200,
                {"Content-Type": "application/json"},
                {
                    "items": [
                        {
                            "id": "snp_0123456789abcdef0123",
                            "name": "pre-train-v1",
                            "state": "ready",
                            "size_bytes": 2147483648,
                            "billed_gib": 2,
                            "virtual_disk_mb": 51200,
                            "arch": "x86_64",
                            "created_at": 1700000000000,
                            "ready_at": 1700000010000,
                        }
                    ]
                },
            )
        if method == "GET" and path == "/v1/snapshots/snp_0123456789abcdef0123":
            assert q.get("project") == ["override-proj"]
            return (
                200,
                {"Content-Type": "application/json"},
                {
                    "id": "snp_0123456789abcdef0123",
                    "name": "pre-train-v1",
                    "state": "ready",
                    "size_bytes": 2147483648,
                    "billed_gib": 2,
                    "virtual_disk_mb": 51200,
                    "arch": "x86_64",
                    "created_at": 1700000000000,
                    "ready_at": 1700000010000,
                },
            )
        if method == "DELETE" and path == "/v1/snapshots/snp_0123456789abcdef0123":
            assert q.get("project") == ["research"]
            return (
                200,
                {"Content-Type": "application/json"},
                {"ok": True, "id": "snp_0123456789abcdef0123", "deleted_at": 1700000020000},
            )
        if method == "POST" and path == "/v1/boxes/box_running/snapshots":
            return (
                409,
                {"Content-Type": "application/json"},
                {"error": {"code": "sandbox_not_stopped", "detail": "Stop box first"}},
            )
        if method == "POST" and path == "/compute/v1/sandboxes":
            body = json.loads(req["body"].decode("utf-8"))
            assert body["snapshot_id"] == "snp_0123456789abcdef0123"
            return (
                201,
                {"Content-Type": "application/json"},
                {
                    "id": "box_restored",
                    "name": "restored",
                    "project_id": "proj_1",
                    "state": "requested",
                    "lifecycle_seq": 1,
                    "state_reason_code": None,
                    "state_reason": None,
                    "state_changed_ms": 1700000030000,
                    "created_ms": 1700000030000,
                    "terminated_ms": None,
                    "retry_count": 0,
                    "network": "gateway",
                    "allowed_hosts": [],
                    "spec": {
                        "runtime": "sandbox-vm",
                        "cpu": {"vcpus": 4, "memory_mb": 8192},
                        "disk_mb": 51200,
                        "network": "gateway",
                    },
                },
            )
        raise AssertionError(f"unexpected {method} {path}")

    srv = _ParityServer(handle)
    try:
        with RsiboxClient(base_url=srv.base_url, api_key="rsi_test_key", project="research") as client:
            snap = client.create_box_snapshot("box_abc123", " pre-train-v1 ")
            assert snap["id"] == "snp_0123456789abcdef0123"
            assert snap["state"] == "creating"

            listed = client.list_snapshots()
            assert len(listed["items"]) == 1
            assert listed["items"][0]["billed_gib"] == 2

            got = client.get_snapshot(snap["id"], project="override-proj")
            assert got["size_bytes"] == 2147483648

            deleted = client.delete_snapshot(snap["id"])
            assert deleted["ok"] is True

            restored = client.create_sandbox(
                name="restored", snapshot_id="snp_0123456789abcdef0123"
            )
            assert restored["id"] == "box_restored"

            with pytest.raises(RsiboxAPIError) as exc_info:
                client.create_box_snapshot("box_running", "snap1")
            assert exc_info.value.status == 409

            with pytest.raises(ValueError, match="invalid box_id"):
                client.create_box_snapshot("", "snap1")
            with pytest.raises(ValueError, match="name is required"):
                client.create_box_snapshot("box_abc123", "   ")
            with pytest.raises(ValueError, match="invalid snapshot_id"):
                client.get_snapshot("..")
    finally:
        srv.close()


def test_volumes_crud_and_files() -> None:
    uploads: list[dict[str, Any]] = []

    def handle(req: dict[str, Any]) -> tuple[int, dict[str, str], Any]:
        method, path, q = req["method"], req["path"], req["query"]
        assert q.get("project") == ["research"]
        if method == "POST" and path == "/v1/volumes":
            body = json.loads(req["body"].decode("utf-8"))
            assert body == {"size_gib": 100, "name": "checkpoints", "project": "research"}
            return (
                201,
                {"Content-Type": "application/json"},
                {
                    "id": "vol_0123456789abcdef0123",
                    "name": "checkpoints",
                    "size_gib": 100,
                    "state": "ready",
                    "created_ms": 1700000000000,
                },
            )
        if method == "GET" and path == "/v1/volumes":
            return (
                200,
                {"Content-Type": "application/json"},
                {"items": [{"id": "vol_0123456789abcdef0123", "size_gib": 100, "created_ms": 1700000000000}]},
            )
        if method == "GET" and path == "/v1/volumes/vol_0123456789abcdef0123":
            return (
                200,
                {"Content-Type": "application/json"},
                {"id": "vol_0123456789abcdef0123", "size_gib": 100, "created_ms": 1700000000000},
            )
        if method == "PATCH" and path == "/v1/volumes/vol_0123456789abcdef0123":
            body = json.loads(req["body"].decode("utf-8"))
            assert body == {"size_gib": 200, "project": "research"}
            return (
                200,
                {"Content-Type": "application/json"},
                {"id": "vol_0123456789abcdef0123", "size_gib": 200, "generation": 2, "created_ms": 1700000000000},
            )
        if method == "DELETE" and path == "/v1/volumes/vol_0123456789abcdef0123":
            return (
                200,
                {"Content-Type": "application/json"},
                {"ok": True, "id": "vol_0123456789abcdef0123", "released_ms": 1700003600000},
            )
        if method == "GET" and path == "/v1/volumes/vol_0123456789abcdef0123/files":
            if q.get("download") == ["1"]:
                assert q.get("path") == ["models/weights.bin"]
                return 200, {"Content-Type": "application/octet-stream"}, b"weights-payload"
            assert q.get("path") == ["."]
            return (
                200,
                {"Content-Type": "application/json"},
                {"path": ".", "entries": [{"name": "models", "type": "dir"}]},
            )
        if method == "POST" and path == "/v1/volumes/vol_0123456789abcdef0123/mkdir":
            body = json.loads(req["body"].decode("utf-8"))
            assert body == {"path": "models/v2"}
            return 200, {"Content-Type": "application/json"}, {"ok": True}
        if method == "PUT" and path == "/v1/volumes/vol_0123456789abcdef0123/files":
            uploads.append({"query": q, "data": req["body"]})
            return (
                200,
                {"Content-Type": "application/json"},
                {"ok": True, "path": q["path"][0], "offset": int(q["offset"][0]), "bytes": len(req["body"])},
            )
        if method == "DELETE" and path == "/v1/volumes/vol_0123456789abcdef0123/files":
            assert q.get("path") == ["models/v2"]
            assert q.get("recursive") == ["true"]
            return 200, {"Content-Type": "application/json"}, {"ok": True}
        raise AssertionError(f"unexpected {method} {path} {q}")

    srv = _ParityServer(handle)
    try:
        with RsiboxClient(base_url=srv.base_url, api_key="rsi_test_key", project="research") as client:
            vol = client.create_volume(100, name="checkpoints")
            assert vol["id"] == "vol_0123456789abcdef0123"
            assert len(client.list_volumes()["items"]) == 1
            assert client.get_volume(vol["id"])["size_gib"] == 100
            assert client.resize_volume(vol["id"], 200)["generation"] == 2

            files = client.list_volume_files(vol["id"], "/")
            assert files["entries"][0]["name"] == "models"

            client.mkdir_volume(vol["id"], "/models/v2")

            write_res = client.upload_volume_file(
                vol["id"],
                "/models/weights.bin",
                b"abc",
                offset=0,
                if_none_match="*",
                expected_mtime_ms=1700000000000,
            )
            assert write_res["bytes"] == 3
            assert uploads[0]["query"]["if_none_match"] == ["*"]
            assert uploads[0]["query"]["expected_mtime_ms"] == ["1700000000000"]

            total = client.upload_volume_file_chunked(
                vol["id"], "models/big.bin", b"0123456789", chunk_size=4
            )
            assert total == 10
            staged = uploads[1:]
            assert len(staged) == 3
            uid = staged[0]["query"]["upload_id"][0]
            assert [u["query"]["final"][0] for u in staged] == ["0", "0", "1"]
            assert [u["query"]["upload_id"][0] for u in staged] == [uid, uid, uid]
            assert b"".join(u["data"] for u in staged) == b"0123456789"

            assert client.download_volume_file(vol["id"], "/models/weights.bin") == b"weights-payload"
            sink = io.BytesIO()
            client.download_volume_file(vol["id"], "models/weights.bin", sink=sink)
            assert sink.getvalue() == b"weights-payload"

            client.delete_volume_file(vol["id"], "/models/v2", recursive=True)
            assert client.delete_volume(vol["id"])["ok"] is True

            with pytest.raises(ValueError, match="size_gib"):
                client.resize_volume(vol["id"], 0)
            with pytest.raises(ValueError, match="path is required"):
                client.mkdir_volume(vol["id"], "///")
    finally:
        srv.close()


def test_workload_credential_caching_boundaries_and_precedence(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    now = [1_700_000_000.0]
    calls = [0]

    def fetch_proof() -> bytes:
        calls[0] += 1
        return json.dumps(
            {"token": f"bbw1.proof{calls[0]}", "expires_at": int(now[0]) + 55}
        ).encode("utf-8")

    cred = WorkloadCredential(fetch_proof, clock=lambda: now[0])

    # Rejects non-default origin or non-compute path without invoking guest agent.
    with pytest.raises(RuntimeError, match="project compute at rsibox.ai"):
        cred.authorize_url("https://other.example", "/compute/v1/sandboxes", default_base_url=DEFAULT_BASE_URL)
    with pytest.raises(RuntimeError, match="project compute at rsibox.ai"):
        cred.authorize_url(DEFAULT_BASE_URL, "/v1/volumes", default_base_url=DEFAULT_BASE_URL)
    assert calls[0] == 0

    # Caches until within 10s of expiry, then refreshes.
    assert cred.authorize_url(DEFAULT_BASE_URL, "/compute/v1/sandboxes", default_base_url=DEFAULT_BASE_URL) == "bbw1.proof1"
    assert cred.authorize_url(DEFAULT_BASE_URL, "/compute/v1/sandboxes", default_base_url=DEFAULT_BASE_URL) == "bbw1.proof1"
    assert calls[0] == 1

    now[0] += 50.0  # 5s remaining -> refresh
    assert cred.authorize_url(DEFAULT_BASE_URL, "/compute/v1/sandboxes", default_base_url=DEFAULT_BASE_URL) == "bbw1.proof2"
    assert calls[0] == 2

    # Fails closed without leaking raw agent output or errors.
    for raw in (
        b"secret",
        b'{"token":"bbw1.secret","expires_at":1}',
        b'{"token":"other.secret","expires_at":1700000050}',
        None,
    ):
        def _bad(payload: bytes | None = raw) -> bytes:
            if payload is None:
                raise OSError("secret diagnostic")
            return payload

        bad_cred = WorkloadCredential(_bad, clock=lambda: now[0])
        with pytest.raises(RuntimeError) as exc_info:
            bad_cred.token()
        assert "secret" not in str(exc_info.value)

    # Credential selection precedence in resolve_config.
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path))
    monkeypatch.delenv("RSIBOX_API_URL", raising=False)
    monkeypatch.delenv("RSIBOX_API_KEY", raising=False)
    monkeypatch.delenv("RSIBOX_PROJECT", raising=False)

    with pytest.raises(FileNotFoundError):
        resolve_config(base_url="https://other.example", _guest_available=lambda: True)
    with pytest.raises(FileNotFoundError):
        resolve_config(_guest_available=lambda: False)

    cfg = resolve_config(_guest_available=lambda: True)
    assert cfg.workload is not None
    assert cfg.token == ""
    assert cfg.project is None

    session_file = state_file_path("session", DEFAULT_BASE_URL)
    session_file.parent.mkdir(parents=True, exist_ok=True)
    session_file.write_text(json.dumps({"access_token": "saved_tok"}), encoding="utf-8")

    cfg_saved = resolve_config(_guest_available=lambda: True)
    assert cfg_saved.workload is None
    assert cfg_saved.token == "saved_tok"

    monkeypatch.setenv("RSIBOX_API_KEY", "env_tok")
    cfg_env = resolve_config(_guest_available=lambda: True)
    assert cfg_env.workload is None
    assert cfg_env.token == "env_tok"

    cfg_explicit = resolve_config(api_key="explicit_tok", _guest_available=lambda: True)
    assert cfg_explicit.workload is None
    assert cfg_explicit.token == "explicit_tok"


def test_poweroff_sandbox_and_wait() -> None:
    def _box(state: str) -> dict[str, Any]:
        return {
            "id": "sb_pwr1",
            "name": "demo",
            "project_id": "proj_1",
            "state": state,
            "lifecycle_seq": 5,
            "state_reason_code": None,
            "state_reason": None,
            "state_changed_ms": 1700000001000,
            "created_ms": 1700000000000,
            "terminated_ms": None,
            "retry_count": 0,
            "network": "gateway",
            "allowed_hosts": [],
            "spec": {
                "runtime": "sandbox-vm",
                "cpu": {"vcpus": 4, "memory_mb": 8192},
                "disk_mb": 20480,
                "network": "gateway",
            },
        }

    def handle(req: dict[str, Any]) -> tuple[int, dict[str, str], Any]:
        method, path, q = req["method"], req["path"], req["query"]
        if method == "POST" and path == "/compute/v1/sandboxes/sb_pwr1/poweroff":
            assert json.loads(req["body"].decode("utf-8")) == {}
            return 200, {"Content-Type": "application/json"}, _box("powering_off")
        if method == "GET" and path == "/compute/v1/sandboxes/sb_pwr1":
            return 200, {"Content-Type": "application/json"}, _box("powering_off")
        if method == "GET" and path == "/compute/v1/sandboxes/sb_pwr1/wait":
            assert q.get("while_state") == ["powering_off"]
            return 200, {"Content-Type": "application/json"}, _box("powered_off")
        if method == "POST" and path == "/compute/v1/sandboxes/sb_dead/poweroff":
            return (
                409,
                {"Content-Type": "application/json"},
                {"error": {"code": "sandbox_not_poweroffable", "detail": "Already terminated"}},
            )
        raise AssertionError(f"unexpected {method} {path}")

    srv = _ParityServer(handle)
    try:
        with RsiboxClient(base_url=srv.base_url, api_key="rsi_test_key", project="research") as client:
            res = client.poweroff_sandbox("sb_pwr1")
            assert res["id"] == "sb_pwr1"
            assert res["state"] == "powering_off"

            off = client.wait_until_powered_off("sb_pwr1", timeout_s=10.0)
            assert off["state"] == "powered_off"

            with pytest.raises(RsiboxAPIError) as exc_info:
                client.poweroff_sandbox("sb_dead")
            assert exc_info.value.status == 409

            with pytest.raises(ValueError, match="invalid sandbox_id"):
                client.poweroff_sandbox("..")
    finally:
        srv.close()
