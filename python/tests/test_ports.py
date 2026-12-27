"""Private port tests use only ephemeral local TLS fixtures and dummy tickets."""

from __future__ import annotations

import hashlib
import shutil
import socket
import socketserver
import ssl
import subprocess
import threading
import time
from contextlib import suppress
from datetime import UTC, datetime, timedelta

import pytest

from rsibox import PortConnectionError, RsiboxClient, SandboxPortConnection
from rsibox.ports import _ticket_fields


@pytest.fixture
def node(tmp_path):
    if not shutil.which("openssl"):
        pytest.skip("openssl is needed for ephemeral test TLS certificates")
    cert, key = tmp_path / "cert.pem", tmp_path / "key.pem"
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "ec",
            "-pkeyopt",
            "ec_paramgen_curve:prime256v1",
            "-nodes",
            "-days",
            "1",
            "-subj",
            "/CN=local-test-node",
            "-keyout",
            str(key),
            "-out",
            str(cert),
        ],
        check=True,
        capture_output=True,
    )
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    context.set_alpn_protocols(["http/1.1"])
    requests = []

    class Handler(socketserver.BaseRequestHandler):
        def handle(self):
            try:
                self.request.settimeout(2)
                stream = self.request.makefile("rb")
                first = stream.readline()
                if not first:
                    return
                headers = []
                while line := stream.readline():
                    if line == b"\r\n":
                        break
                    headers.append(line)
                requests.append((first, b"".join(headers)))
                if first.startswith(b"POST /v1/port-connections/"):
                    assert b"Authorization: Bearer renewed-ticket" in b"".join(headers)
                    status = getattr(self.server, "renew_status", 204)
                    self.request.sendall(f"HTTP/1.1 {status} Renewal\r\nContent-Length: 0\r\n\r\n".encode())
                    return
                if self.server.mode == "reject":
                    self.request.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
                    return
                if self.server.mode == "stall":
                    stream.read()
                    return
                self.request.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
                if self.server.mode in ("http", "http-large", "websocket"):
                    request = stream.readline()
                    assert request.startswith(b"GET /")
                    while stream.readline() != b"\r\n":
                        pass
                    if self.server.mode in ("http", "http-large"):
                        body = b"hello" if self.server.mode == "http" else bytes(range(256)) * 4096
                        self.request.sendall(
                            f"HTTP/1.1 200 OK\r\nContent-Length: {len(body)}\r\n\r\n".encode()
                            + body
                        )
                        return
                    self.request.sendall(
                        b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
                    )
                else:
                    self.request.sendall(b"ready")
                while data := stream.read1(65536):
                    self.request.sendall(data)
            except (OSError, ssl.SSLError):
                pass

    class Server(socketserver.ThreadingTCPServer):
        daemon_threads = True
        allow_reuse_address = True

    server = Server(("127.0.0.1", 0), Handler)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.mode = "echo"
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    count = 0
    count_lock = threading.Lock()

    def mint():
        nonlocal count
        with count_lock:
            count += 1
            ticket_number = count
        return {
            "url": f"https://127.0.0.1:{server.server_address[1]}",
            "tls_cert_sha256": hashlib.sha256(
                ssl.PEM_cert_to_DER_cert(cert.read_text())
            ).hexdigest(),
            "authority": "sb_test:1234",
            "token": f"dummy-ticket-{ticket_number}",
            "connection_id": f"connection-{ticket_number}",
            "lease_expires_at": (datetime.now(UTC) + timedelta(minutes=30)).isoformat(),
            "expires_at": (datetime.now(UTC) + timedelta(seconds=60)).isoformat(),
        }

    yield server, requests, mint
    server.shutdown()
    server.server_close()
    thread.join(3)


def wait_error(connection):
    deadline = time.monotonic() + 3
    while time.monotonic() < deadline:
        try:
            connection.check()
        except PortConnectionError:
            return
        time.sleep(0.01)
    pytest.fail("background failure was not observable")


def test_pinned_raw_streams_and_cleanup(node):
    _, requests, mint = node
    connection = SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2)
    with connection:
        assert connection.url.startswith("http://127.0.0.1:")
        sockets = [
            socket.create_connection((connection.host, connection.port), timeout=3)
            for _ in range(2)
        ]
        for stream in sockets:
            assert stream.recv(5) == b"ready"
            data = bytes(range(256)) * 300
            stream.sendall(data)
            received = bytearray()
            while len(received) < len(data):
                received.extend(stream.recv(65536))
            assert received == data
        connection.check()
        assert len(requests) == 2
        authorizations = set()
        for first, headers in requests:
            assert first == b"CONNECT sb_test:1234 HTTP/1.1\r\n"
            authorizations.update(line for line in headers.split(b"\r\n") if line.startswith(b"Proxy-Authorization:"))
            assert b"\r\nAuthorization:" not in b"\r\n" + headers
            assert b"X-Breadboard-Project" not in headers
        assert authorizations == {b"Proxy-Authorization: Bearer dummy-ticket-1", b"Proxy-Authorization: Bearer dummy-ticket-2"}
    assert not connection._thread.is_alive()
    for stream in sockets:
        assert stream.recv(1) == b""
        stream.close()
    with pytest.raises(OSError):
        socket.create_connection((connection.host, connection.port), timeout=1)
    connection.close()


@pytest.mark.parametrize("mode", ["http", "websocket"])
def test_http_and_upgrade_are_transparent(node, mode):
    server, _, mint = node
    server.mode = mode
    with SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            stream.sendall(
                b"GET / HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
            )
            file = stream.makefile("rb")
            assert file.readline().startswith(
                b"HTTP/1.1 200" if mode == "http" else b"HTTP/1.1 101"
            )
            while file.readline() != b"\r\n":
                pass
            if mode == "http":
                assert file.read(5) == b"hello"
            else:
                # Already-framed bytes pass through unchanged; SDK never parses WS.
                frame = b"\x82\x04test"
                stream.sendall(frame)
                assert file.read(len(frame)) == frame
            file.close()
        connection.check()


def test_wrong_pin_sends_no_ticket(node):
    _, requests, mint = node

    def wrong_pin():
        return {**mint(), "tls_cert_sha256": "0" * 64}

    with SandboxPortConnection(wrong_pin, "sb_test:1234", connect_timeout_s=2) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            assert stream.recv(1) == b""
        wait_error(connection)
    assert requests == []


def test_rejected_handshake_does_not_send_application_bytes(node):
    server, requests, mint = node
    server.mode = "reject"
    with SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            stream.sendall(b"do not replay this")
            with suppress(ConnectionResetError):
                assert stream.recv(1) == b""
        wait_error(connection)
    assert len(requests) == 1


def test_close_during_handshake(node):
    server, requests, mint = node
    server.mode = "stall"
    connection = SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2)
    with connection:
        stream = socket.create_connection((connection.host, connection.port), timeout=3)
        deadline = time.monotonic() + 2
        while not requests and time.monotonic() < deadline:
            time.sleep(0.01)
    assert not connection._thread.is_alive()
    stream.close()


def test_ticket_validation_and_client_request(node, monkeypatch):
    _, _, mint = node
    client = RsiboxClient(base_url="http://127.0.0.1:1", api_key="dummy-api-key", project="example")
    calls = []

    def request(method, path, **kwargs):
        calls.append((method, path, kwargs))
        return mint()

    monkeypatch.setattr(client, "_request_json", request)
    with client.connect_sandbox_port("sb_test", 1234) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            assert stream.recv(5) == b"ready"
        assert calls[0][0:2] == ("POST", "/compute/v1/sandboxes/sb_test/port-connections")
        assert calls[0][2]["body"] == {"port": 1234}
        assert calls[0][2]["compute"] is True
        assert calls[0][2]["retry"] is False
        client.close()
        assert not connection._thread.is_alive()
    for port in (0, 65536, True, 1.5):
        with pytest.raises(ValueError):
            client.connect_sandbox_port("sb_test", port)
    for field, value in (
        ("authority", "other:1234"),
        ("url", "http://127.0.0.1:1"),
        ("url", "https://127.0.0.1:1/path"),
        ("token", "bad\r\nheader"),
        ("expires_at", "2000-01-01T00:00:00Z"),
    ):
        with pytest.raises(PortConnectionError):
            _ticket_fields({**mint(), field: value}, "sb_test:1234")


def test_remote_eof_drains_large_buffered_http_response(node):
    server, _, mint = node
    server.mode = "http-large"
    with SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            stream.sendall(b"GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
            file = stream.makefile("rb")
            assert file.readline() == b"HTTP/1.1 200 OK\r\n"
            while file.readline() != b"\r\n":
                pass
            assert file.read() == bytes(range(256)) * 4096
            file.close()
        connection.check()


def test_renewal_preserves_the_original_stream(node):
    server, requests, mint = node
    grant = mint()
    grant["lease_expires_at"] = (datetime.now(UTC) + timedelta(seconds=1.2)).isoformat()

    def renew(previous):
        assert previous["connection_id"] == grant["connection_id"]
        return {**previous, "token": "renewed-ticket",
                "lease_expires_at": (datetime.now(UTC) + timedelta(seconds=3)).isoformat()}

    with SandboxPortConnection(lambda: grant, "sb_test:1234", renew_ticket=renew) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=2) as stream:
            assert stream.recv(5) == b"ready"
            until = time.monotonic() + 1.6
            while time.monotonic() < until:
                stream.sendall(b"same-stream")
                assert stream.recv(11) == b"same-stream"
                time.sleep(0.1)
            connection.check()
        assert sum(first.startswith(b"CONNECT ") for first, _ in requests) == 1
        assert any(first.startswith(b"POST /v1/port-connections/") for first, _ in requests)


@pytest.mark.parametrize("status", [403, 503])
def test_cp_grant_without_node_ack_cannot_extend_lease(node, status):
    server, requests, mint = node
    server.renew_status = status
    grant = mint()
    grant["lease_expires_at"] = (datetime.now(UTC) + timedelta(seconds=1.2)).isoformat()
    calls = []

    def renew(previous):
        calls.append(previous)
        return {**previous, "token": "renewed-ticket",
                "lease_expires_at": (datetime.now(UTC) + timedelta(minutes=30)).isoformat()}

    with SandboxPortConnection(lambda: grant, "sb_test:1234", renew_ticket=renew) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=2) as stream:
            assert stream.recv(5) == b"ready"
            assert stream.recv(1) == b""
        wait_error(connection)
        assert calls
        assert sum(first.startswith(b"CONNECT ") for first, _ in requests) == 1


def test_concurrent_enter_close_and_double_close_no_loop_crash():
    def dummy_mint():
        raise AssertionError("not called")

    for _ in range(20):
        conn = SandboxPortConnection(dummy_mint, "sb_test:1234", connect_timeout_s=2)
        barrier = threading.Barrier(3)
        errors = []

        def _enter(c=conn, b=barrier, errs=errors):
            b.wait()
            try:
                with c:
                    with suppress(RuntimeError):
                        _ = c.url
                    c.check()
            except RuntimeError as exc:
                if "reused" not in str(exc):
                    errs.append(exc)
            except BaseException as exc:
                errs.append(exc)

        def _close(c=conn, b=barrier, errs=errors):
            b.wait()
            try:
                c.close()
            except BaseException as exc:
                errs.append(exc)

        threads = [
            threading.Thread(target=_enter),
            threading.Thread(target=_close),
            threading.Thread(target=_close),
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=5)
            assert not t.is_alive()
        assert errors == []
        assert conn._closed and not conn._thread.is_alive()
        with pytest.raises(RuntimeError, match="not open"):
            _ = conn.url


def test_ports_ip_sni_suppression_ticket_url_and_header_guards(node):
    import asyncio
    import struct

    from rsibox.ports import _sni_hostname

    assert _sni_hostname("127.0.0.1") == ""
    assert _sni_hostname("::1") == ""
    assert _sni_hostname("node.example.com") == "node.example.com"

    server, _, mint = node
    seen_sni: list[str | None] = []
    server.socket.context.sni_callback = lambda _sock, name, _ctx: seen_sni.append(name) or None

    with SandboxPortConnection(mint, "sb_test:1234", connect_timeout_s=2) as connection:
        with socket.create_connection((connection.host, connection.port), timeout=3) as stream:
            assert stream.recv(5) == b"ready"
        # Abrupt local TCP RST must not poison connection.check().
        rst = socket.create_connection((connection.host, connection.port), timeout=3)
        assert rst.recv(5) == b"ready"
        rst.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        rst.close()
        time.sleep(0.05)
        connection.check()
    assert seen_sni and all(name is None for name in seen_sni)

    for bad_url in (
        "https://127.0.0.1:0",
        "https://127.0.0.1:443?",
        "https://127.0.0.1:443#",
        " https://127.0.0.1:443",
        "https://127.0.0.1:443\r\n",
    ):
        with pytest.raises(PortConnectionError):
            _ticket_fields({**mint(), "url": bad_url}, "sb_test:1234")

    async def check_status(raw: bytes) -> None:
        reader = asyncio.StreamReader(limit=65536)
        reader.feed_data(raw)
        reader.feed_eof()
        await SandboxPortConnection._status(reader, 200)

    for bad_resp in (
        b"HTTP/1.1 200 OK\n\n",
        b"HTTP/1.1 +20 OK\r\n\r\n",
        b"HTTP/1.1 2000 OK\r\n\r\n",
        b"HTTP/1.1 200 OK\r\nX-Pad: " + b"a" * 9000 + b"\r\n\r\n",
    ):
        with pytest.raises(PortConnectionError):
            asyncio.run(check_status(bad_resp))

