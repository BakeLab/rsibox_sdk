"""Loopback forwarding through authenticated, certificate-pinned node connections."""

from __future__ import annotations

import asyncio
import hashlib
import hmac
import ipaddress
import math
import re
import ssl
import threading
import time
import urllib.parse
from collections.abc import Callable, Mapping
from contextlib import suppress
from datetime import UTC, datetime
from typing import Any, Self

from .auth import _token_valid
from .errors import RsiboxAPIError

_MAX_NODE_HEADER_BYTES = 8192


class PortConnectionError(RuntimeError):
    """A private sandbox port could not be connected safely."""


class _NodeResponseError(PortConnectionError):
    def __init__(self, status: int) -> None:
        super().__init__(f"Node refused the port connection request (HTTP {status})")
        self.status = status


def _lease_remaining(ticket: Mapping[str, Any]) -> float:
    try:
        expiry = datetime.fromisoformat(ticket["lease_expires_at"].replace("Z", "+00:00"))
        remaining = (expiry - datetime.now(UTC)).total_seconds()
        if not 0 < remaining <= 1805:
            raise ValueError
        return remaining
    except (KeyError, TypeError, ValueError, AttributeError):
        raise PortConnectionError("Invalid or expired connection lease") from None


def _sni_hostname(host: str) -> str:
    try:
        ipaddress.ip_address(host)
    except ValueError:
        return host
    return ""


def _ticket_fields(ticket: Mapping[str, Any], authority: str) -> tuple[str, int, str, str]:
    try:
        raw_url = ticket["url"]
        if (
            not isinstance(raw_url, str)
            or not raw_url
            or any(ch <= " " or ch == "\x7f" or ch in "?#" for ch in raw_url)
        ):
            raise ValueError
        url = urllib.parse.urlsplit(raw_url)
        pin, token = ticket["tls_cert_sha256"], ticket["token"]
        expiry = datetime.fromisoformat(ticket["expires_at"].replace("Z", "+00:00"))
        port = url.port
        valid = (
            url.scheme == "https"
            and bool(url.hostname)
            and not url.path
            and port is not None
            and 1 <= port <= 65535
            and not url.query
            and not url.fragment
            and url.username is None
            and url.password is None
            and ticket["authority"] == authority
            and isinstance(pin, str)
            and re.fullmatch(r"[0-9a-f]{64}", pin)
            and isinstance(token, str)
            and _token_valid(token)
            and expiry.tzinfo is not None
            and expiry > datetime.now(UTC)
            and isinstance(ticket["connection_id"], str)
            and re.fullmatch(r"[A-Za-z0-9_-]{1,128}", ticket["connection_id"])
            and _lease_remaining(ticket) > 0
        )
    except (KeyError, TypeError, ValueError, AttributeError):
        raise PortConnectionError("Invalid or expired node connection ticket") from None
    if not valid or port is None:
        raise PortConnectionError("Invalid or expired node connection ticket")
    return str(url.hostname), port, pin, token


class SandboxPortConnection:
    """A context-managed loopback TCP listener; no traffic passes through the CP.

    Each incoming connection obtains a fresh ticket. Background connection failures
    close that connection and are available through :meth:`check`. Application
    bytes are never replayed. Exiting closes the listener and all active streams;
    it does not stop the sandbox. Jupyter authentication remains the caller's job.
    """

    def __init__(
        self,
        mint_ticket: Callable[[], Mapping[str, Any]],
        authority: str,
        *,
        connect_timeout_s: float = 10.0,
        renew_ticket: Callable[[Mapping[str, Any]], Mapping[str, Any]] | None = None,
    ) -> None:
        if not math.isfinite(connect_timeout_s) or not 0 < connect_timeout_s <= 60:
            raise ValueError("connect_timeout_s must be greater than zero and at most 60")
        if (
            not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}:[1-9][0-9]{0,4}", authority)
            or int(authority.rsplit(":", 1)[1]) > 65535
        ):
            raise ValueError("Invalid sandbox port authority")
        self._mint_ticket = mint_ticket
        self._renew_ticket = renew_ticket
        self._authority = authority
        self._timeout = connect_timeout_s
        self._lock = threading.Lock()
        self._loop = asyncio.new_event_loop()
        self._thread = threading.Thread(target=self._serve, name="rsibox-port", daemon=True)
        self._server: asyncio.Server | None = None
        self._tasks: set[asyncio.Task[None]] = set()
        self._started = False
        self._closed = False
        self._error: Exception | None = None
        self.host = "127.0.0.1"
        self.port = 0

    @property
    def url(self) -> str:
        with self._lock:
            if not self._started or self._closed:
                raise RuntimeError("Port connection context is not open")
            return f"http://{self.host}:{self.port}"

    def check(self) -> None:
        """Raise the latest connection error, if any (no automatic stream replay)."""
        with self._lock:
            error = self._error
        if error is not None:
            raise error

    def __enter__(self) -> Self:
        with self._lock:
            if self._started or self._closed:
                raise RuntimeError("Port connection contexts cannot be reused")
            try:
                self._thread.start()
                self._started = True
                asyncio.run_coroutine_threadsafe(self._start(), self._loop).result(self._timeout)
            except BaseException:
                self._close_locked()
                raise
            return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def _serve(self) -> None:
        asyncio.set_event_loop(self._loop)
        try:
            self._loop.run_forever()
        finally:
            self._loop.run_until_complete(self._loop.shutdown_asyncgens())
            # Ticket issuance has a bounded timeout and disables automatic retries.
            self._loop.run_until_complete(self._loop.shutdown_default_executor())
            self._loop.close()

    async def _start(self) -> None:
        self._server = await asyncio.start_server(self._accept, self.host, 0)
        self.port = self._server.sockets[0].getsockname()[1]

    def _accept(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        if len(self._tasks) >= 32:
            writer.close()
            with self._lock:
                self._error = PortConnectionError("Too many concurrent local port connections")
            return
        task = self._loop.create_task(self._connection(reader, writer))
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)

    async def _open_tls(self, ticket: Mapping[str, Any]) -> tuple[asyncio.StreamReader, asyncio.StreamWriter]:
        host, port, pin, _ = _ticket_fields(ticket, self._authority)
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.minimum_version = ssl.TLSVersion.TLSv1_2
        context.check_hostname = False
        context.verify_mode = ssl.CERT_NONE
        context.set_alpn_protocols(["http/1.1"])
        reader, writer = await asyncio.open_connection(
            host,
            port,
            ssl=context,
            server_hostname=_sni_hostname(host),
            limit=65536,
            ssl_handshake_timeout=self._timeout,
            ssl_shutdown_timeout=1,
        )
        try:
            peer = writer.get_extra_info("ssl_object")
            der = peer.getpeercert(binary_form=True)
            # The authenticated CP response supplies the trust root. No ticket is
            # sent until the actual TLS peer's leaf certificate matches it.
            if not der or not hmac.compare_digest(hashlib.sha256(der).hexdigest(), pin):
                raise PortConnectionError("Node TLS certificate does not match the authorized pin")
            if peer.selected_alpn_protocol() not in (None, "http/1.1"):
                raise PortConnectionError("Node did not negotiate HTTP/1.1")
            return reader, writer
        except BaseException:
            writer.close()
            raise

    @staticmethod
    async def _status(reader: asyncio.StreamReader, expected: int) -> None:
        buf = bytearray()
        while True:
            try:
                line = await reader.readuntil(b"\n")
            except asyncio.LimitOverrunError:
                raise PortConnectionError("Node HTTP response header too large") from None
            except asyncio.IncompleteReadError:
                raise PortConnectionError("Invalid node HTTP response") from None
            buf.extend(line)
            if len(buf) > _MAX_NODE_HEADER_BYTES:
                raise PortConnectionError("Node HTTP response header too large")
            if not line.endswith(b"\r\n"):
                raise PortConnectionError("Invalid node HTTP response")
            if line == b"\r\n":
                if len(buf) == 2:
                    raise PortConnectionError("Invalid node HTTP response")
                break
        first_line = bytes(buf).split(b"\r\n", 1)[0]
        parts = first_line.split(b" ", 2)
        if (
            len(parts) < 2
            or parts[0] != b"HTTP/1.1"
            or len(parts[1]) != 3
            or not all(48 <= b <= 57 for b in parts[1])
        ):
            raise PortConnectionError("Invalid node HTTP response")
        code = int(parts[1])
        if code != expected:
            raise _NodeResponseError(code)

    async def _connect(self) -> tuple[asyncio.StreamReader, asyncio.StreamWriter, Mapping[str, Any]]:
        ticket = await asyncio.to_thread(self._mint_ticket)
        reader, writer = await self._open_tls(ticket)
        try:
            writer.write((
                f"CONNECT {self._authority} HTTP/1.1\r\n"
                f"Host: {self._authority}\r\n"
                f"Proxy-Authorization: Bearer {ticket['token']}\r\n\r\n"
            ).encode("ascii"))
            await writer.drain()
            await self._status(reader, 200)
            return reader, writer, ticket
        except BaseException:
            writer.close()
            raise

    async def _renew(self, previous: Mapping[str, Any]) -> Mapping[str, Any]:
        if self._renew_ticket is None:
            raise PortConnectionError("No lease renewal callback is configured")
        ticket = await asyncio.to_thread(self._renew_ticket, previous)
        # Renewal must target the existing TLS node and connection, not a new route.
        for field in ("url", "tls_cert_sha256", "authority", "connection_id"):
            if ticket.get(field) != previous.get(field):
                raise PortConnectionError("Connection identity changed during renewal")
        reader, writer = await self._open_tls(ticket)
        try:
            host = urllib.parse.urlsplit(ticket["url"]).netloc
            writer.write((
                f"POST /v1/port-connections/{ticket['connection_id']}/renew HTTP/1.1\r\n"
                f"Host: {host}\r\nAuthorization: Bearer {ticket['token']}\r\n"
                "Content-Length: 0\r\nConnection: close\r\n\r\n"
            ).encode("ascii"))
            await writer.drain()
            await self._status(reader, 204)
            return ticket
        finally:
            writer.close()
            with suppress(TimeoutError, OSError):
                await asyncio.wait_for(writer.wait_closed(), 1)

    async def _maintain_lease(self, ticket: Mapping[str, Any]) -> None:
        deadline = time.monotonic() + _lease_remaining(ticket)
        delay = min(600.0, (deadline - time.monotonic()) / 3)
        backoff = 1.0
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise PortConnectionError("Connection lease expired before renewal succeeded")
            await asyncio.sleep(min(delay, remaining))
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                continue
            try:
                renewed = await asyncio.wait_for(self._renew(ticket), min(self._timeout, remaining))
            except (RsiboxAPIError, _NodeResponseError) as exc:
                if exc.status not in (408, 429, 500, 502, 503, 504):
                    raise
                delay = min(backoff, 60.0)
                backoff = min(backoff * 2, 60.0)
            except (TimeoutError, OSError):
                delay = min(backoff, 60.0)
                backoff = min(backoff * 2, 60.0)
            else:
                # A CP grant alone never extends the local deadline: the node ACK is required.
                ticket = renewed
                deadline = time.monotonic() + _lease_remaining(ticket)
                delay = min(600.0, (deadline - time.monotonic()) / 3)
                backoff = 1.0

    async def _connection(
        self, local_reader: asyncio.StreamReader, local: asyncio.StreamWriter
    ) -> None:
        remote: asyncio.StreamWriter | None = None
        pumps: list[asyncio.Task[None]] = []
        try:
            remote_reader, remote, ticket = await asyncio.wait_for(self._connect(), self._timeout)

            async def copy(
                reader: asyncio.StreamReader,
                writer: asyncio.StreamWriter,
                *,
                local_read: bool,
            ) -> None:
                while True:
                    try:
                        data = await reader.read(65536)
                    except (ConnectionResetError, BrokenPipeError):
                        if local_read:
                            return
                        raise
                    if not data:
                        return
                    try:
                        writer.write(data)
                        await writer.drain()
                    except (ConnectionResetError, BrokenPipeError):
                        if not local_read:
                            return
                        raise

            pumps = [
                asyncio.create_task(copy(local_reader, remote, local_read=True)),
                asyncio.create_task(copy(remote_reader, local, local_read=False)),
                asyncio.create_task(self._maintain_lease(ticket)),
            ]
            # TLS cannot represent independent TCP half-closes. EOF closes this
            # stream; HTTP/WebSocket callers reconnect through a fresh ticket.
            done, _ = await asyncio.wait(pumps, return_when=asyncio.FIRST_COMPLETED)
            for task in done:
                task.result()
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            err: Exception = (
                exc
                if isinstance(exc, (PortConnectionError, RsiboxAPIError))
                else PortConnectionError(
                    "Sandbox port connection failed; check node reachability and authorization"
                )
            )
            with self._lock:
                self._error = err
        finally:
            for task in pumps:
                task.cancel()
            if pumps:
                await asyncio.gather(*pumps, return_exceptions=True)
            local.close()
            if remote is not None:
                remote.close()
            for writer in (local, remote):
                if writer is not None:
                    with suppress(TimeoutError, OSError):
                        await asyncio.wait_for(writer.wait_closed(), 1)

    async def _shutdown(self) -> None:
        if self._server is not None:
            self._server.close()
        tasks = list(self._tasks)
        for task in tasks:
            task.cancel()
        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)
        if self._server is not None:
            if hasattr(self._server, "close_clients"):
                self._server.close_clients()
            await self._server.wait_closed()

    def close(self) -> None:
        with self._lock:
            self._close_locked()

    def _close_locked(self) -> None:
        if self._closed:
            return
        self._closed = True
        if not self._started:
            if not self._loop.is_closed():
                self._loop.close()
            return
        try:
            if not self._loop.is_closed():
                asyncio.run_coroutine_threadsafe(self._shutdown(), self._loop).result(
                    self._timeout + 2
                )
        finally:
            if not self._loop.is_closed():
                with suppress(RuntimeError):
                    self._loop.call_soon_threadsafe(self._loop.stop)
            self._thread.join(self._timeout + 2)
        if self._thread.is_alive():
            raise RuntimeError("Port connection cleanup exceeded its deadline")
