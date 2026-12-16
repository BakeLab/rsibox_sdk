"""HTTP/2-enabled synchronous client (httpx[http2]) for the RSIBox 1.4.0 public API."""

from __future__ import annotations

import contextlib
import hashlib
import io
import json
import os
import posixpath
import re
import secrets
import threading
import time
import urllib.error
import urllib.parse
from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass
from typing import Any, BinaryIO, Literal, NoReturn, Self, TypeVar
from weakref import WeakSet, finalize

import httpx

from ._types import (
    ComputeHealthResponse,
    CreditsResponse,
    DirectFileTransferResponse,
    EnrolledNodeListResponse,
    ExecCreatedResponse,
    ExecOutputResponse,
    ExecResponse,
    ExecState,
    FileDownloadReceipt,
    FilePutResponse,
    HardwareListResponse,
    MeResponse,
    NodeEnrollTicketResponse,
    PortConnectionResponse,
    PriceListResponse,
    ProjectListResponse,
    ProjectOffersResponse,
    SandboxGPUStatus,
    SandboxLifecycleEventsResponse,
    SandboxListResponse,
    SandboxNetworkResponse,
    SandboxResponse,
    SandboxSpecRequest,
    SandboxStopResponse,
    SetNodeProjectsResponse,
    UnenrollNodeResponse,
)
from .auth import IDEMPOTENCY_KEY_RE, _is_loopback, _token_valid, resolve_config
from .errors import ExecWaitTimeout, RsiboxAPIError, parse_api_error
from .ports import SandboxPortConnection

_TERMINAL_SANDBOX_STATES = frozenset({"failed", "terminated"})
_MAX_RETRY_WAIT_S = 25.0
_CHUNK_SIZE = 65536
_T = TypeVar("_T")
_DIRECT_UPLOAD_MIN_BYTES = 64 * 1024
_MAX_DIRECT_UNAVAILABLE_CACHE = 256
_HTTPX_LIMITS = httpx.Limits(max_keepalive_connections=16, max_connections=64)
_TRANSIENT_TRANSPORT_ERRORS = (
    httpx.RemoteProtocolError, httpx.ReadError, httpx.WriteError, httpx.ConnectError, httpx.PoolTimeout, OSError,
)
_ARCH_X86_HOSTS = ("geo.mirror.pkgbuild.com", "archive.archlinux.org")
_ARCH_ARM_HOSTS = ("mirror.archlinuxarm.org", "*.mirror.archlinuxarm.org")


def _close_http_state(lock: threading.Lock, state: list[Any]) -> None:
    with lock:
        client, pid, state[0] = state[0], state[1], None
    if client is not None and os.getpid() == pid:
        with contextlib.suppress(Exception):
            client.close()


def _raise_transport_error(exc: Exception) -> NoReturn:
    if isinstance(exc, httpx.TimeoutException):
        raise TimeoutError(str(exc)) from exc
    raise urllib.error.URLError(str(exc)) from exc


def _run_transport_retry(fn: Callable[[], _T], *, on_retry: Callable[[], bool] | None = None) -> _T:
    for attempt in range(2):
        try:
            return fn()
        except TimeoutError:
            raise
        except _TRANSIENT_TRANSPORT_ERRORS as exc:
            if attempt == 0 and (on_retry is None or on_retry()):
                continue
            _raise_transport_error(exc)
        except httpx.HTTPError as exc:
            _raise_transport_error(exc)
    raise AssertionError("unreachable")  # pragma: no cover


class _UploadStream:
    __slots__ = ("_source", "_preamble", "_epilogue", "digest", "sent_bytes")

    def __init__(self, source: BinaryIO, *, preamble: bytes = b"", epilogue: bytes = b"") -> None:
        self._source, self._preamble, self._epilogue = source, preamble, epilogue
        self.digest, self.sent_bytes = hashlib.sha256(), 0

    def __iter__(self) -> Iterator[bytes]:
        if self._preamble:
            yield self._preamble
        while chunk := self._source.read(_CHUNK_SIZE):
            self.digest.update(chunk)
            self.sent_bytes += len(chunk)
            yield chunk
        if self._epilogue:
            yield self._epilogue


def _seekable_pos(source: BinaryIO) -> int | None:
    with contextlib.suppress(AttributeError, OSError, io.UnsupportedOperation):
        return source.tell() if source.seekable() else None
    return None


@dataclass(frozen=True, slots=True)
class RunResult:
    """Completed execution result returned by :meth:`RsiboxClient.run`."""

    exec_id: str
    run_id: str
    state: str
    exit_code: int | None
    oom_killed: bool | None
    stdout: str
    stderr: str


def _normalize_guest_path(path: str) -> str:
    if not path or len(path) > 4096 or any(c in path for c in ("\x00", "\r", "\n")):
        raise ValueError("guest file path must be a non-empty relative Unix path")
    if path.startswith("\\") or (len(path) > 1 and path[1] == ":"):
        raise ValueError("guest file path must be a relative Unix path such as tmp/file")
    normalized = path.lstrip("/")
    if not normalized or normalized.endswith("/") or normalized.endswith("\\"):
        raise ValueError("guest file path must name a file, not a directory")
    parts = normalized.split("/")
    depth = 0
    for seg in parts:
        if seg == "..":
            depth -= 1
            if depth < 0:
                raise ValueError("guest file path escapes the guest root")
        elif seg and seg != ".":
            depth += 1
    if depth == 0 or parts[-1] in (".", ".."):
        raise ValueError("guest file path must name a file, not a directory")
    return normalized


def _validate_idempotency_key(key: str | None) -> str:
    if key is None:
        return f"rsibox-{secrets.token_hex(16)}"
    if not IDEMPOTENCY_KEY_RE.fullmatch(key):
        raise ValueError("invalid Idempotency-Key")
    return key


def _validate_direct_transfer_url(
    raw_url: str,
    base_scheme: str,
) -> urllib.parse.SplitResult | None:
    parsed = urllib.parse.urlsplit(raw_url.strip())
    if (
        not parsed.netloc
        or parsed.username is not None
        or parsed.password is not None
        or parsed.fragment
    ):
        return None
    scheme = parsed.scheme.lower()
    if scheme == "https":
        return parsed
    if scheme == "http" and base_scheme == "http" and _is_loopback(parsed.hostname):
        return parsed
    return None


def _parse_multipart_boundary(content_type: str) -> str:
    parts = [p.strip() for p in content_type.split(";")]
    if not parts or parts[0].lower() != "multipart/mixed":
        raise ValueError(f"unsupported download content type {content_type!r}: multipart/mixed required")
    for param in parts[1:]:
        k, sep, v = param.partition("=")
        if sep and k.strip().lower() == "boundary":
            boundary = v.strip()
            if len(boundary) >= 2 and boundary[0] == '"' and boundary[-1] == '"':
                boundary = boundary[1:-1]
            if boundary:
                return boundary
    raise ValueError("download multipart boundary is missing")


def _parse_part_headers(header_block: bytes) -> dict[str, str]:
    headers: dict[str, str] = {}
    for line in header_block.split(b"\r\n"):
        if not line:
            continue
        k, sep, v = line.partition(b":")
        if not sep:
            raise ValueError("malformed multipart header")
        headers[k.decode("latin-1").strip().lower()] = v.decode("latin-1").strip()
    return headers


def _stream_multipart_download(
    resp: httpx.Response,
    boundary: str,
    sink: BinaryIO,
) -> FileDownloadReceipt:
    """Strictly parse multipart/mixed response streamingly and verify trailing JSON receipt."""
    b_bytes = boundary.encode("ascii")
    open_delim = b"--" + b_bytes
    next_delim = b"\r\n--" + b_bytes

    chunks = resp.iter_bytes(chunk_size=_CHUNK_SIZE)
    buf = bytearray()
    eof = False

    def read_more(min_bytes: int = 1) -> bool:
        nonlocal eof
        while not eof and len(buf) < min_bytes:
            chunk = next(chunks, b"")
            if not chunk:
                eof = True
                break
            buf.extend(chunk)
        return len(buf) >= min_bytes

    def read_until(needle: bytes, max_size: int) -> bytes:
        while True:
            idx = buf.find(needle)
            if idx != -1:
                out = bytes(buf[:idx])
                del buf[: idx + len(needle)]
                return out
            if len(buf) > max_size:
                raise ValueError("multipart section exceeded maximum size")
            if eof or not read_more(len(buf) + 1):
                raise ValueError("incomplete multipart download stream")

    def expect_part_header(expected_media: str) -> None:
        header_bytes = read_until(b"\r\n\r\n", 8192)
        headers = _parse_part_headers(header_bytes)
        media = headers.get("content-type", "").split(";", 1)[0].strip().lower()
        if media != expected_media or headers.get("content-transfer-encoding"):
            raise ValueError(f"invalid download {expected_media} part")

    # Expect opening boundary: --<boundary>\r\n
    read_more(len(open_delim) + 2)
    if not buf.startswith(open_delim + b"\r\n"):
        raise ValueError("missing opening multipart boundary")
    del buf[: len(open_delim) + 2]

    # Part 1: application/octet-stream (streamed directly to sink + sha256)
    expect_part_header("application/octet-stream")
    digest = hashlib.sha256()
    written = 0
    keep_tail = len(next_delim)

    while True:
        idx = buf.find(next_delim)
        if idx != -1:
            if idx > 0:
                piece = bytes(buf[:idx])
                sink.write(piece)
                digest.update(piece)
                written += len(piece)
            del buf[: idx + len(next_delim)]
            break
        if len(buf) > keep_tail:
            flush_len = len(buf) - keep_tail
            piece = bytes(buf[:flush_len])
            sink.write(piece)
            digest.update(piece)
            written += len(piece)
            del buf[:flush_len]
        if eof or not read_more(len(buf) + 1):
            raise ValueError("incomplete download: truncated before receipt boundary")

    read_more(2)
    if not buf.startswith(b"\r\n"):
        raise ValueError("missing receipt part after download bytes")
    del buf[:2]

    # Part 2: application/json receipt (<= 1024 bytes)
    expect_part_header("application/json")
    receipt_bytes = read_until(next_delim, 1024)
    if len(receipt_bytes) > 1024:
        raise ValueError("download receipt is too large")

    read_more(2)
    if not buf.startswith(b"--"):
        raise ValueError("unexpected part after download receipt")
    del buf[:2]

    # Drain remaining transport bytes to EOF so late disconnects are surfaced.
    while not eof:
        trailing = next(chunks, b"")
        if not trailing:
            eof = True

    try:
        receipt = json.loads(receipt_bytes.decode("utf-8"))
    except (UnicodeDecodeError, ValueError) as exc:
        raise ValueError("invalid JSON download receipt") from exc
    if (
        not isinstance(receipt, dict)
        or not isinstance(receipt.get("size"), int)
        or isinstance(receipt.get("size"), bool)
        or not isinstance(receipt.get("sha256"), str)
    ):
        raise ValueError("download size or SHA-256 receipt missing or invalid")
    if receipt["size"] != written or receipt["sha256"].lower() != digest.hexdigest():
        raise ValueError("download size or SHA-256 receipt mismatch")

    return {"size": written, "sha256": digest.hexdigest()}


class RsiboxClient:
    """Synchronous HTTP/2-enabled client for the RSIBox 1.4.0 public API."""

    def __init__(
        self,
        *,
        base_url: str | None = None,
        api_key: str | None = None,
        project: str | None = None,
        timeout_s: float = 30.0,
        max_retries: int = 5,
    ) -> None:
        cfg = resolve_config(base_url=base_url, api_key=api_key, project=project)
        self.base_url = cfg.base_url
        self._token = cfg.token
        self.project = cfg.project
        self.timeout_s = timeout_s
        self.max_retries = max_retries
        self._port_connections: WeakSet[SandboxPortConnection] = WeakSet()
        self._parsed = urllib.parse.urlsplit(self.base_url)
        self._http_lock = threading.Lock()
        self._http_state: list[Any] = [None, os.getpid()]
        self._direct_transfer_unavailable: dict[str, None] = {}
        self._http_finalizer = finalize(self, _close_http_state, self._http_lock, self._http_state)

    def close(self) -> None:
        """Close active port contexts and the underlying HTTP client."""
        for connection in list(self._port_connections):
            connection.close()
        self._port_connections.clear()
        _close_http_state(self._http_lock, self._http_state)

    def __enter__(self) -> Self:
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def _get_http_client(self) -> httpx.Client:
        pid = os.getpid()
        with self._http_lock:
            if self._http_state[0] is not None and self._http_state[1] != pid:
                self._http_state[0] = None  # Forked child: drop without closing parent sockets.
            if self._http_state[0] is None:
                self._http_state[0] = httpx.Client(
                    http2=True, follow_redirects=False, timeout=self.timeout_s, limits=_HTTPX_LIMITS
                )
                self._http_state[1] = pid
            return self._http_state[0]

    def _send_upload_stream(
        self, method: str, url: str, source: BinaryIO, *,
        headers: Mapping[str, str], timeout: float, preamble: bytes = b"", epilogue: bytes = b"",
    ) -> FilePutResponse:
        start_pos = _seekable_pos(source)
        holder: list[_UploadStream] = []

        def _do() -> httpx.Response:
            holder[:] = [_UploadStream(source, preamble=preamble, epilogue=epilogue)]
            return self._get_http_client().request(method, url, headers=headers, content=holder[0], timeout=timeout)

        def _rewind() -> bool:
            if holder[0].sent_bytes == 0:
                return True
            if start_pos is None:
                return False
            source.seek(start_pos)
            return True

        resp = _run_transport_retry(_do, on_retry=_rewind)
        stream = holder[0]
        if not (200 <= resp.status_code < 300):
            raise parse_api_error(resp.status_code, resp.headers, resp.content)
        receipt = json.loads(resp.content.decode("utf-8"))
        actual_sha = stream.digest.hexdigest()
        if receipt.get("size") != stream.sent_bytes or str(receipt.get("sha256", "")).lower() != actual_sha:
            raise ValueError("upload receipt does not match source size and SHA-256; reconcile destination before retrying")
        return {"size": stream.sent_bytes, "sha256": actual_sha}

    def _build_headers(
        self,
        *,
        compute: bool,
        extra: Mapping[str, str] | None = None,
    ) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self._token}",
            "User-Agent": "rsibox-python/1.4.0",
        }
        if compute and self.project:
            headers["X-Breadboard-Project"] = self.project
        if extra:
            headers.update(extra)
        return headers

    def _encode_path(
        self,
        path: str,
        query: Sequence[tuple[str, str]] | Mapping[str, Any] | None = None,
    ) -> str:
        if not query:
            return path
        pairs: list[tuple[str, str]] = []
        if isinstance(query, Mapping):
            for k, v in query.items():
                if v is None:
                    continue
                if isinstance(v, (list, tuple)):
                    for item in v:
                        pairs.append((k, str(item)))
                else:
                    pairs.append((k, str(v)))
        else:
            pairs = list(query)
        if not pairs:
            return path
        return f"{path}?{urllib.parse.urlencode(pairs)}"

    def _request_json(
        self,
        method: str,
        path: str,
        *,
        query: Mapping[str, Any] | None = None,
        body: Any = None,
        headers: Mapping[str, str] | None = None,
        compute: bool = True,
        timeout_s: float | None = None,
        idempotency_key: str | None = None,
        retry: bool = True,
    ) -> Any:
        target = self._encode_path(path, query)
        req_headers = self._build_headers(compute=compute, extra=headers)
        req_headers.setdefault("Accept", "application/json")
        if idempotency_key is not None:
            req_headers["Idempotency-Key"] = idempotency_key

        payload: bytes | None = None
        if body is not None:
            payload = json.dumps(body, separators=(",", ":")).encode("utf-8")
            req_headers["Content-Type"] = "application/json"
            req_headers["Content-Length"] = str(len(payload))

        retries = self.max_retries if retry else 0
        url = f"{self.base_url}{target}"
        eff_timeout = self.timeout_s if timeout_s is None else timeout_s
        for attempt in range(retries + 1):
            resp = _run_transport_retry(
                lambda: self._get_http_client().request(method, url, headers=req_headers, content=payload, timeout=eff_timeout)
            )
            if 200 <= resp.status_code < 300:
                return json.loads(resp.content.decode("utf-8")) if resp.content else None

            err = parse_api_error(resp.status_code, resp.headers, resp.content, idempotency_key=idempotency_key)
            if err.is_retryable and attempt < retries:
                delay = min(err.retry_after or 0.0, _MAX_RETRY_WAIT_S)
                if delay > 0:
                    time.sleep(delay)
                continue
            raise err

    # ── Compute (/compute/*) — 16 operations ──────────────────────────────────

    def compute_health(self) -> ComputeHealthResponse:
        return self._request_json("GET", "/compute/healthz", compute=True)

    def create_sandbox(
        self,
        spec: SandboxSpecRequest | Mapping[str, Any] | None = None,
        *,
        name: str | None = None,
        region: str | None = None,
        idempotency_key: str | None = None,
    ) -> SandboxResponse:
        key = _validate_idempotency_key(idempotency_key)
        body: dict[str, Any] = {}
        if name is not None:
            body["name"] = name
        if region is not None:
            body["region"] = region
        if spec is not None:
            body["spec"] = dict(spec)
        return self._request_json(
            "POST",
            "/compute/v1/sandboxes",
            body=body,
            compute=True,
            idempotency_key=key,
        )

    def get_sandbox_by_create_key(self, key: str) -> SandboxResponse:
        return self._request_json(
            "GET",
            "/compute/v1/sandboxes/by-create-key",
            query={"key": key},
            compute=True,
        )

    def list_sandboxes(
        self,
        *,
        limit: int | None = None,
        cursor: str | None = None,
        state: Sequence[str] | None = None,
        runtime: str | None = None,
    ) -> SandboxListResponse:
        return self._request_json(
            "GET",
            "/compute/v1/sandboxes",
            query={
                "limit": limit,
                "cursor": cursor,
                "state": list(state) if state else None,
                "runtime": runtime,
            },
            compute=True,
        )

    def get_sandbox(self, sandbox_id: str) -> SandboxResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        return self._request_json("GET", f"/compute/v1/sandboxes/{sid}", compute=True)

    def wait_sandbox(
        self,
        sandbox_id: str,
        while_state: str,
        *,
        wait_s: float = 25.0,
    ) -> SandboxResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        return self._request_json(
            "GET",
            f"/compute/v1/sandboxes/{sid}/wait",
            query={"while_state": while_state, "wait_s": wait_s},
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )

    def get_sandbox_gpu_status(self, sandbox_id: str) -> SandboxGPUStatus:
        sid = urllib.parse.quote(sandbox_id, safe="")
        return self._request_json("GET", f"/compute/v1/sandboxes/{sid}/gpu", compute=True)

    def get_sandbox_events(
        self,
        sandbox_id: str,
        *,
        after_seq: int = 0,
        wait_s: float = 0.0,
    ) -> SandboxLifecycleEventsResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        return self._request_json(
            "GET",
            f"/compute/v1/sandboxes/{sid}/events",
            query={"after_seq": after_seq, "wait_s": wait_s},
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )

    def set_sandbox_network(
        self,
        sandbox_id: str,
        network: str,
        *,
        allowed_hosts: Sequence[str] | None = None,
        wait_s: float = 0.0,
    ) -> SandboxNetworkResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        body: dict[str, Any] = {"network": network}
        if allowed_hosts is not None:
            body["allowed_hosts"] = list(allowed_hosts)
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/network",
            query={"wait_s": wait_s},
            body=body,
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )

    def stop_sandbox(self, sandbox_id: str) -> SandboxStopResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        with self._http_lock:
            self._direct_transfer_unavailable.pop(sandbox_id, None)
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/stop",
            body={},
            compute=True,
        )

    def exec_sandbox(
        self,
        sandbox_id: str,
        cmd: Sequence[str],
        *,
        cwd: str | None = None,
        env: Mapping[str, str] | None = None,
        user: str | int | None = None,
        timeout_s: int | None = None,
        idempotency_key: str | None = None,
    ) -> ExecCreatedResponse:
        key = _validate_idempotency_key(idempotency_key)
        sid = urllib.parse.quote(sandbox_id, safe="")
        body: dict[str, Any] = {"cmd": list(cmd)}
        if cwd is not None:
            body["cwd"] = cwd
        if env is not None:
            body["env"] = dict(env)
        if user is not None:
            body["user"] = str(user) if isinstance(user, int) else user
        if timeout_s is not None:
            body["timeout_s"] = timeout_s
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/exec",
            body=body,
            compute=True,
            idempotency_key=key,
        )

    def get_exec(self, exec_id: str, *, wait_s: float = 0.0) -> ExecResponse:
        eid = urllib.parse.quote(exec_id, safe="")
        return self._request_json(
            "GET",
            f"/compute/v1/execs/{eid}",
            query={"wait_s": wait_s},
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )

    def get_exec_output(
        self,
        exec_id: str,
        *,
        stdout_since: int = 0,
        stderr_since: int = 0,
        wait_s: float = 0.0,
    ) -> ExecOutputResponse:
        eid = urllib.parse.quote(exec_id, safe="")
        return self._request_json(
            "GET",
            f"/compute/v1/execs/{eid}/output",
            query={
                "stdout_since": stdout_since,
                "stderr_since": stderr_since,
                "wait_s": wait_s,
            },
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )

    def create_sandbox_port_connection(
        self, sandbox_id: str, port: int, *, token: str | None = None, timeout_s: float | None = None,
    ) -> PortConnectionResponse:
        """Authorize a private TCP connection, or renew it using its opaque renewal token."""
        if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
            raise ValueError("port must be an integer from 1 to 65535")
        if not isinstance(sandbox_id, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}", sandbox_id):
            raise ValueError("sandbox_id must be a canonical sandbox ID")
        sid = urllib.parse.quote(sandbox_id, safe="")
        return self._request_json(
            "POST", f"/compute/v1/sandboxes/{sid}/port-connections",
            body={"port": port, **({"token": token} if token is not None else {})},
            compute=True, timeout_s=timeout_s, retry=False,
        )

    def connect_sandbox_port(
        self, sandbox_id: str, port: int, *, connect_timeout_s: float = 10.0,
    ) -> SandboxPortConnection:
        """Return a loopback TCP forwarding context using direct node connections.

        The node must be reachable (for example over NetBird); no CP data relay
        or NAT traversal is attempted. Each local connection obtains a fresh
        ticket. Use the context's check() method to surface background failures.
        """
        if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
            raise ValueError("port must be an integer from 1 to 65535")
        if not isinstance(sandbox_id, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}", sandbox_id):
            raise ValueError("sandbox_id must be a canonical sandbox ID")
        connection = SandboxPortConnection(
            lambda: self.create_sandbox_port_connection(sandbox_id, port, timeout_s=connect_timeout_s),
            f"{sandbox_id}:{port}", connect_timeout_s=connect_timeout_s,
            renew_ticket=lambda previous: self.create_sandbox_port_connection(
                sandbox_id, port, token=previous["renew_token"], timeout_s=connect_timeout_s,
            ),
        )
        self._port_connections.add(connection)
        return connection

    def create_sandbox_direct_file_transfer(
        self,
        sandbox_id: str,
        op: Literal["put", "get"],
        path: str,
        *,
        mode: int | None = None,
    ) -> DirectFileTransferResponse:
        """Mint a short-lived direct-to-node file transfer ticket."""
        sid = urllib.parse.quote(sandbox_id, safe="")
        body: dict[str, Any] = {"op": op, "path": path}
        if mode is not None:
            body["mode"] = mode
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/files/direct-transfer",
            body=body,
            compute=True,
        )

    def _try_direct_file_transfer(
        self,
        sandbox_id: str,
        op: Literal["put", "get"],
        guest_path: str,
        *,
        mode: int | None = None,
    ) -> tuple[urllib.parse.SplitResult, str] | None:
        with self._http_lock:
            if sandbox_id in self._direct_transfer_unavailable:
                return None

        try:
            ticket = self.create_sandbox_direct_file_transfer(
                sandbox_id, op, guest_path, mode=mode
            )
        except RsiboxAPIError as exc:
            if exc.status in (404, 405, 501):
                return None
            raise

        if not ticket.get("available"):
            with self._http_lock:
                cache = self._direct_transfer_unavailable
                if sandbox_id not in cache and len(cache) >= _MAX_DIRECT_UNAVAILABLE_CACHE:
                    cache.pop(next(iter(cache)))
                cache[sandbox_id] = None
            return None
        raw_url = ticket.get("url")
        token = ticket.get("token")
        method = ticket.get("method")
        if not isinstance(raw_url, str) or not isinstance(token, str) or not _token_valid(token):
            return None
        if method is not None and str(method).upper() != op.upper():
            return None
        parsed = _validate_direct_transfer_url(raw_url, self._parsed.scheme.lower())
        if parsed is None:
            return None
        return parsed, token

    def _upload_file_direct(
        self,
        parsed: urllib.parse.SplitResult,
        ticket_token: str,
        source: BinaryIO,
        *,
        size: int | None,
        sha256: str | None,
        timeout_s: float | None,
    ) -> FilePutResponse:
        url = urllib.parse.urlunsplit(parsed)
        # Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
        headers: dict[str, str] = {
            "Authorization": f"Bearer {ticket_token}",
            "User-Agent": "rsibox-python/1.4.0",
            "Accept": "application/json",
            "Content-Type": "application/octet-stream",
        }
        if size is not None:
            headers["Content-Length"] = str(size)
            headers["X-BB-File-Size"] = str(size)
        if sha256 is not None:
            headers["X-BB-File-SHA256"] = sha256.lower()

        eff_timeout = timeout_s if timeout_s is not None else max(self.timeout_s, 120.0)
        return self._send_upload_stream("PUT", url, source, headers=headers, timeout=eff_timeout)

    def upload_file(
        self,
        sandbox_id: str,
        path: str,
        source: BinaryIO,
        *,
        mode: int | None = None,
        size: int | None = None,
        sha256: str | None = None,
        filename: str | None = None,
        timeout_s: float | None = None,
    ) -> FilePutResponse:
        """Stream a file upload (direct-first with fallback) and verify the returned receipt."""
        guest_path = _normalize_guest_path(path)
        if mode is not None and (mode < 0 or mode > 0o777):
            raise ValueError("file mode must be between 0 and 0o777")

        direct = (
            None
            if size is not None and size < _DIRECT_UPLOAD_MIN_BYTES
            else self._try_direct_file_transfer(sandbox_id, "put", guest_path, mode=mode)
        )
        if direct is not None:
            return self._upload_file_direct(
                direct[0],
                direct[1],
                source,
                size=size,
                sha256=sha256,
                timeout_s=timeout_s,
            )

        sid = urllib.parse.quote(sandbox_id, safe="")
        boundary = f"rsibox{secrets.token_hex(16)}"
        part_name = (filename or posixpath.basename(guest_path) or "file").replace('"', "_")
        preamble = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="file"; filename="{part_name}"\r\n'
            f"Content-Type: application/octet-stream\r\n\r\n"
        ).encode()
        epilogue = f"\r\n--{boundary}--\r\n".encode()

        headers = self._build_headers(
            compute=True,
            extra={
                "Accept": "application/json",
                "Content-Type": f"multipart/form-data; boundary={boundary}",
                "X-BB-File-Path": guest_path,
            },
        )
        if mode is not None:
            headers["X-BB-File-Mode"] = str(mode)
        if size is not None:
            headers["Content-Length"] = str(len(preamble) + size + len(epilogue))
            headers["X-BB-File-Size"] = str(size)
        if sha256 is not None:
            headers["X-BB-File-SHA256"] = sha256.lower()

        eff_timeout = timeout_s if timeout_s is not None else max(self.timeout_s, 120.0)
        return self._send_upload_stream(
            "POST", f"{self.base_url}/compute/v1/sandboxes/{sid}/files", source,
            headers=headers, timeout=eff_timeout, preamble=preamble, epilogue=epilogue,
        )

    def put_file(
        self,
        sandbox_id: str,
        path: str,
        data: bytes,
        mode: int | None = None,
        *,
        timeout_s: float | None = None,
    ) -> FilePutResponse:
        """Upload an in-memory bytes buffer to a guest file path."""
        digest = hashlib.sha256(data).hexdigest()
        return self.upload_file(
            sandbox_id,
            path,
            io.BytesIO(data),
            mode=mode,
            size=len(data),
            sha256=digest,
            timeout_s=timeout_s,
        )

    def download_file(
        self,
        sandbox_id: str,
        path: str,
        sink: BinaryIO,
        *,
        timeout_s: float | None = None,
    ) -> FileDownloadReceipt:
        """Stream a guest file (direct-first with fallback) and verify the trailing JSON receipt."""
        guest_path = _normalize_guest_path(path)
        eff_timeout = timeout_s if timeout_s is not None else max(self.timeout_s, 120.0)

        direct = self._try_direct_file_transfer(sandbox_id, "get", guest_path)
        if direct is not None:
            parsed, ticket_token = direct
            url = urllib.parse.urlunsplit(parsed)
            # Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
            headers = {
                "Authorization": f"Bearer {ticket_token}",
                "User-Agent": "rsibox-python/1.4.0",
                "Accept": "multipart/mixed",
            }
        else:
            sid = urllib.parse.quote(sandbox_id, safe="")
            target = self._encode_path(f"/compute/v1/sandboxes/{sid}/files", {"path": guest_path})
            url = f"{self.base_url}{target}"
            headers = self._build_headers(compute=True, extra={"Accept": "multipart/mixed"})

        headers_received = False

        def _download() -> FileDownloadReceipt:
            nonlocal headers_received
            headers_received = False
            with self._get_http_client().stream("GET", url, headers=headers, timeout=eff_timeout) as resp:
                headers_received = True
                if not (200 <= resp.status_code < 300):
                    raise parse_api_error(resp.status_code, resp.headers, resp.read())
                return _stream_multipart_download(
                    resp, _parse_multipart_boundary(resp.headers.get("Content-Type", "")), sink
                )

        return _run_transport_retry(_download, on_retry=lambda: not headers_received)

    def get_file(
        self,
        sandbox_id: str,
        path: str,
        *,
        timeout_s: float | None = None,
    ) -> bytes:
        """Download a guest file into memory after verifying size and SHA-256."""
        buf = io.BytesIO()
        self.download_file(sandbox_id, path, buf, timeout_s=timeout_s)
        return buf.getvalue()

    # ── Discovery (/v1/*) — 6 operations ──────────────────────────────────────

    def get_me(self) -> MeResponse:
        return self._request_json("GET", "/v1/me", compute=False)

    def list_projects(self) -> ProjectListResponse:
        return self._request_json("GET", "/v1/projects", compute=False)

    def get_project_offers(self, slug: str) -> ProjectOffersResponse:
        escaped = urllib.parse.quote(slug, safe="")
        return self._request_json("GET", f"/v1/projects/{escaped}/offers", compute=False)

    def list_prices(self, *, project: str | None = None) -> PriceListResponse:
        return self._request_json("GET", "/v1/prices", query={"project": project}, compute=False)

    def list_hardware(self, *, project: str | None = None) -> HardwareListResponse:
        return self._request_json("GET", "/v1/hardware", query={"project": project}, compute=False)

    def get_credits(self) -> CreditsResponse:
        return self._request_json("GET", "/v1/credits", compute=False)

    # ── BYO Nodes (/v1/nodes*) — 4 operations ─────────────────────────────────

    def create_node_enroll_ticket(
        self,
        name: str,
        *,
        org: str | None = None,
        project: str | None = None,
        reissue: bool | None = None,
    ) -> NodeEnrollTicketResponse:
        body: dict[str, Any] = {"name": name}
        if org is not None:
            body["org"] = org
        if project is not None:
            body["project"] = project
        if reissue is not None:
            body["reissue"] = reissue
        return self._request_json("POST", "/v1/nodes/enroll-ticket", body=body, compute=False)

    def list_enrolled_nodes(
        self,
        *,
        org: str | None = None,
        project: str | None = None,
    ) -> EnrolledNodeListResponse:
        return self._request_json(
            "GET",
            "/v1/nodes",
            query={"org": org, "project": project},
            compute=False,
        )

    def set_node_projects(
        self,
        node: str,
        projects: Sequence[str],
        *,
        org: str | None = None,
    ) -> SetNodeProjectsResponse:
        escaped = urllib.parse.quote(node, safe="")
        return self._request_json(
            "PUT",
            f"/v1/nodes/{escaped}/projects",
            query={"org": org},
            body={"projects": list(projects)},
            compute=False,
        )

    def unenroll_node(self, node: str, *, org: str | None = None) -> UnenrollNodeResponse:
        escaped = urllib.parse.quote(node, safe="")
        return self._request_json(
            "DELETE",
            f"/v1/nodes/{escaped}",
            query={"org": org},
            compute=False,
        )

    # ── High-level helpers ────────────────────────────────────────────────────

    def wait_until_running(
        self,
        sandbox_id: str,
        *,
        timeout_s: float = 300.0,
        initial_state: str | None = None,
    ) -> SandboxResponse:
        """Wait until a sandbox enters 'running', raising on terminal state or timeout."""
        deadline = time.monotonic() + timeout_s
        if initial_state is None:
            sandbox: SandboxResponse | None = self.get_sandbox(sandbox_id)
            state = sandbox["state"]
        else:
            sandbox, state = None, initial_state
        while True:
            if state == "running":
                return self.get_sandbox(sandbox_id) if sandbox is None else sandbox
            if state in _TERMINAL_SANDBOX_STATES:
                reason = " ".join(filter(None, (sandbox.get("state_reason_code"), sandbox.get("state_reason")))) if sandbox is not None else ""
                msg = f"sandbox {sandbox_id} entered terminal state {state!r}"
                raise RuntimeError(f"{msg}: {reason}" if reason else msg)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"sandbox {sandbox_id} did not reach running within {timeout_s}s (last state: {state})"
                )
            sandbox = self.wait_sandbox(sandbox_id, state, wait_s=min(25.0, remaining))
            state = sandbox["state"]

    def run(
        self,
        sandbox_id: str,
        cmd: Sequence[str],
        *,
        cwd: str | None = None,
        env: Mapping[str, str] | None = None,
        user: str | int | None = None,
        timeout_s: int | None = None,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        idempotency_key: str | None = None,
    ) -> RunResult:
        """Execute a command and drain both stdout/stderr cursors until output_complete."""
        created = self.exec_sandbox(
            sandbox_id,
            cmd,
            cwd=cwd,
            env=env,
            user=user,
            timeout_s=timeout_s,
            idempotency_key=idempotency_key,
        )
        exec_id = created["exec_id"]
        stdout_parts: list[str] = []
        stderr_parts: list[str] = []
        stdout_since = 0
        stderr_since = 0
        deadline = None if timeout_s is None else time.monotonic() + timeout_s + 30.0

        while True:
            wait_s = 25.0
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise ExecWaitTimeout(f"exec {exec_id} did not finish within {timeout_s}s")
                wait_s = min(25.0, remaining)

            began = time.monotonic()
            try:
                page = self.get_exec_output(
                    exec_id,
                    stdout_since=stdout_since,
                    stderr_since=stderr_since,
                    wait_s=wait_s,
                )
            except TimeoutError:
                if deadline is not None and time.monotonic() >= deadline:
                    raise ExecWaitTimeout(f"exec {exec_id} did not finish within {timeout_s}s") from None
                time.sleep(0.5)
                continue

            execution = page["exec"]
            if execution["exec_id"] != exec_id:
                raise RuntimeError("server returned output for a different execution")
            if page["output_complete"] and not ExecState(execution["state"]).terminal:
                raise RuntimeError("server marked a non-terminal execution's output complete")

            out_page = page["stdout"]
            err_page = page["stderr"]
            if out_page["next_since"] < stdout_since or (
                out_page["segments"] and out_page["next_since"] == stdout_since
            ):
                raise RuntimeError("stdout log cursor did not advance")
            if err_page["next_since"] < stderr_since or (
                err_page["segments"] and err_page["next_since"] == stderr_since
            ):
                raise RuntimeError("stderr log cursor did not advance")

            for seg in out_page["segments"]:
                stdout_parts.append(seg["data"])
                if on_stdout is not None:
                    on_stdout(seg["data"])
            for seg in err_page["segments"]:
                stderr_parts.append(seg["data"])
                if on_stderr is not None:
                    on_stderr(seg["data"])

            stdout_since = out_page["next_since"]
            stderr_since = err_page["next_since"]

            if page["output_complete"]:
                return RunResult(
                    exec_id=execution["exec_id"],
                    run_id=execution["run_id"],
                    state=execution["state"],
                    exit_code=execution["exit_code"],
                    oom_killed=execution["oom_killed"],
                    stdout="".join(stdout_parts),
                    stderr="".join(stderr_parts),
                )

            if (
                not out_page["segments"]
                and not err_page["segments"]
                and time.monotonic() - began < wait_s / 2
            ):
                time.sleep(0.5)

    def package_set(
        self,
        sandbox_id: str,
        preset: str,
        *,
        timeout_s: int = 1800,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
    ) -> RunResult:
        """Install a base package set, temporarily enabling mirror egress when needed."""
        box = self.get_sandbox(sandbox_id)
        if box["state"] != "running" or box["spec"]["runtime"] != "sandbox-vm":
            raise RuntimeError("package_set requires a running sandbox-vm")

        hw = box.get("hardware") or {}
        arch = ((hw.get("cpu") or {}).get("arch") or "").lower()
        required = _ARCH_ARM_HOSTS if arch in ("arm64", "aarch64") else _ARCH_X86_HOSTS

        orig_network = box["network"]
        orig_hosts = list(box.get("allowed_hosts") or [])
        already_ok = orig_network == "gateway" and (
            not orig_hosts
            or "*" in orig_hosts
            or all(host in orig_hosts for host in required)
        )

        def _apply_network(net: str, hosts: Sequence[str]) -> None:
            applied = self.set_sandbox_network(sandbox_id, net, allowed_hosts=hosts, wait_s=25.0)
            if applied["network"] != net or list(applied["allowed_hosts"]) != list(hosts):
                raise RuntimeError("sandbox has not confirmed the requested network policy")

        cmd = ["bb-guest-agent", "package-set", preset]
        if already_ok:
            return self.run(
                sandbox_id,
                cmd,
                user="root",
                timeout_s=timeout_s,
                on_stdout=on_stdout,
                on_stderr=on_stderr,
            )

        temp_hosts = list(dict.fromkeys([*orig_hosts, *required]))
        _apply_network("gateway", temp_hosts)
        try:
            return self.run(
                sandbox_id,
                cmd,
                user="root",
                timeout_s=timeout_s,
                on_stdout=on_stdout,
                on_stderr=on_stderr,
            )
        finally:
            _apply_network(orig_network, orig_hosts if orig_network == "gateway" else [])


def upload_local_file(
    client: RsiboxClient,
    sandbox_id: str,
    local_path: str | os.PathLike[str],
    guest_path: str,
    *,
    mode: int | None = None,
    timeout_s: float | None = None,
) -> FilePutResponse:
    """Convenience helper to stream a local file from disk with size and SHA-256."""
    file_size = os.path.getsize(local_path)
    h = hashlib.sha256()
    with open(local_path, "rb") as f:
        while chunk := f.read(_CHUNK_SIZE):
            h.update(chunk)
    with open(local_path, "rb") as f:
        return client.upload_file(
            sandbox_id,
            guest_path,
            f,
            mode=mode,
            size=file_size,
            sha256=h.hexdigest(),
            filename=os.path.basename(os.fspath(local_path)),
            timeout_s=timeout_s,
        )
