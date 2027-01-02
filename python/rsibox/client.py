"""HTTP/2-enabled synchronous client (httpx[http2]) for the RSIBox 1.8.1 public API."""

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
from dataclasses import dataclass, field
from typing import Any, BinaryIO, Literal, NoReturn, Self, TypeVar, cast
from weakref import WeakSet, finalize

import httpx

from . import _snapshots, _volumes
from ._types import (
    ComputeHealthResponse,
    CreditsResponse,
    DatasetDetailResponse,
    DatasetListResponse,
    DatasetSourceType,
    DeleteDatasetResponse,
    DeleteSnapshotResponse,
    DeleteVolumeResponse,
    DirectFileTransferResponse,
    EnrolledNodeListResponse,
    ExecCreatedResponse,
    ExecOutputResponse,
    ExecResponse,
    ExecState,
    FileDownloadReceipt,
    FilePutResponse,
    HardwareListResponse,
    ImportDatasetRequest,
    ImportDatasetResponse,
    MeResponse,
    NodeEnrollTicketResponse,
    OkResponse,
    P2PICEDescription,
    P2PSessionRenewResponse,
    P2PSessionResponse,
    PortConnectionResponse,
    PriceListResponse,
    ProjectListResponse,
    ProjectOffersResponse,
    SandboxExposedPort,
    SandboxGPUStatus,
    SandboxLifecycleEventsResponse,
    SandboxListResponse,
    SandboxNetworkResponse,
    SandboxResponse,
    SandboxSpecRequest,
    SandboxStopResponse,
    SetNodeProjectsRequest,
    SetNodeProjectsResponse,
    Snapshot,
    SnapshotListResponse,
    UnenrollNodeResponse,
    Volume,
    VolumeFileListResponse,
    VolumeFileWriteResponse,
    VolumeListResponse,
)
from ._version import __version__
from .auth import DEFAULT_BASE_URL, IDEMPOTENCY_KEY_RE, _is_loopback, _token_valid, resolve_config
from .errors import ExecWaitTimeout, RsiboxAPIError, parse_api_error
from .ports import SandboxPortConnection

_USER_AGENT = f"rsibox-python/{__version__}"
_TERMINAL_SANDBOX_STATES = frozenset({"failed", "terminated"})
_MAX_RETRY_WAIT_S = 25.0
_CHUNK_SIZE = 65536
_T = TypeVar("_T")
_DIRECT_UPLOAD_MIN_BYTES = 64 * 1024
_MAX_DIRECT_UNAVAILABLE_CACHE = 256
_DIRECT_UNAVAILABLE_TTL_S = 60.0
_CACHEABLE_DIRECT_UNAVAILABLE_REASONS = frozenset({
    "node_no_direct_file",
    "invalid_tunnel_domain",
})
_HTTPX_LIMITS = httpx.Limits(max_keepalive_connections=16, max_connections=64)
_TRANSIENT_TRANSPORT_ERRORS = (
    httpx.RemoteProtocolError, httpx.ReadError, httpx.WriteError, httpx.ConnectError, httpx.PoolTimeout, OSError,
)
_ARCH_X86_HOSTS = ("geo.mirror.pkgbuild.com", "archive.archlinux.org")
_ARCH_ARM_HOSTS = ("mirror.archlinuxarm.org", "*.mirror.archlinuxarm.org")
_SANDBOX_ID_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}")
_SESSION_ID_RE = re.compile(r"[A-Za-z0-9_-]{1,128}")


def _validate_sandbox_id(sandbox_id: str) -> str:
    if not isinstance(sandbox_id, str) or not _SANDBOX_ID_RE.fullmatch(sandbox_id):
        raise ValueError("sandbox_id must be a canonical sandbox ID")
    return urllib.parse.quote(sandbox_id, safe="")


def _validate_session_id(session_id: str) -> str:
    if not isinstance(session_id, str) or not _SESSION_ID_RE.fullmatch(session_id):
        raise ValueError("session_id must be a canonical P2P session ID")
    return urllib.parse.quote(session_id, safe="")


@dataclass(slots=True)
class _ClientState:
    http_client: httpx.Client | None = None
    pid: int = field(default_factory=os.getpid)
    closed: bool = False
    port_connections: WeakSet[SandboxPortConnection] = field(default_factory=WeakSet)
    direct_unavailable: dict[str, float] = field(default_factory=dict)


def _close_client_state(lock: threading.Lock, state: _ClientState) -> None:
    with lock:
        state.closed = True
        connections = list(state.port_connections)
        state.port_connections.clear()
        client, pid, state.http_client = state.http_client, state.pid, None
    for connection in connections:
        with contextlib.suppress(Exception):
            connection.close()
    if client is not None and os.getpid() == pid:
        with contextlib.suppress(Exception):
            client.close()


def _raise_transport_error(exc: Exception) -> NoReturn:
    if isinstance(exc, httpx.TimeoutException):
        raise TimeoutError(str(exc)) from exc
    raise urllib.error.URLError(str(exc)) from exc


def _run_transport_retry(
    fn: Callable[[], _T],
    *,
    retry: bool = True,
    on_retry: Callable[[], bool] | None = None,
) -> _T:
    for attempt in range(2):
        try:
            return fn()
        except TimeoutError:
            raise
        except _TRANSIENT_TRANSPORT_ERRORS as exc:
            if retry and attempt == 0 and (on_retry is None or on_retry()):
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


_Stream = Literal["stdout", "stderr"]
_STREAMS: tuple[_Stream, ...] = ("stdout", "stderr")
_INLINE_OUTPUT_FIELDS = frozenset({"exec", "stdout", "stderr", "output_complete"})


class _ExecOutput:
    """Drain inline and subsequent output pages with uniform identity and cursor checks."""

    __slots__ = ("sandbox_id", "exec_id", "run_id", "cursors", "parts", "result", "inline")

    def __init__(self, sandbox_id: str, created: ExecCreatedResponse) -> None:
        self.sandbox_id = sandbox_id
        if not all(isinstance(created.get(k), str) and created[k] for k in ("exec_id", "run_id")):
            raise RuntimeError("server returned invalid execution IDs")
        self.exec_id, self.run_id = created["exec_id"], created["run_id"]
        self.cursors: dict[_Stream, int] = dict.fromkeys(_STREAMS, 0)
        self.parts: dict[_Stream, list[str]] = {s: [] for s in _STREAMS}
        self.result: RunResult | None = None
        self.inline: ExecOutputResponse | None = None
        if _INLINE_OUTPUT_FIELDS.intersection(created):
            if not _INLINE_OUTPUT_FIELDS.issubset(created):
                raise RuntimeError("server returned a partial inline output page")
            self.inline = cast(ExecOutputResponse, created)

    def fetch(self, client: RsiboxClient, wait_s: float) -> ExecOutputResponse:
        return client.get_exec_output(
            self.exec_id, stdout_since=self.cursors["stdout"], stderr_since=self.cursors["stderr"], wait_s=wait_s
        )

    def consume(self, page: ExecOutputResponse) -> list[tuple[_Stream, str]]:
        self.inline = None
        execution = page["exec"]
        if (
            not isinstance(execution, dict)
            or execution.get("exec_id") != self.exec_id
            or execution.get("run_id") != self.run_id
            or execution.get("sandbox_id") != self.sandbox_id
        ):
            raise RuntimeError("server returned output for a different execution")
        try:
            state = ExecState(execution.get("state"))
        except ValueError as exc:
            raise RuntimeError("server returned an unknown execution state") from exc
        complete = page["output_complete"]
        if not isinstance(complete, bool):
            raise RuntimeError("invalid output completion flag")
        if complete and not state.terminal:
            raise RuntimeError("server marked a non-terminal execution's output complete")

        chunks: list[tuple[_Stream, str]] = []
        for stream in _STREAMS:
            logs = page[stream]
            since, cursor = self.cursors[stream], logs["next_since"]
            if type(cursor) is not int or cursor < since or (logs["segments"] and cursor == since):
                raise RuntimeError(f"{stream} log cursor did not advance")
            for seg in logs["segments"]:
                self.parts[stream].append(seg["data"])
                chunks.append((stream, seg["data"]))
            self.cursors[stream] = cursor
        if complete:
            self.result = RunResult(
                exec_id=self.exec_id, run_id=self.run_id, state=execution["state"],
                exit_code=execution["exit_code"], oom_killed=execution["oom_killed"],
                stdout="".join(self.parts["stdout"]), stderr="".join(self.parts["stderr"]),
            )
        return chunks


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
    stripped = raw_url.strip()
    if not stripped or any(ch <= " " or ch == "\x7f" for ch in stripped):
        return None
    parsed = urllib.parse.urlsplit(stripped)
    try:
        port = parsed.port
    except ValueError:
        return None
    if (
        not parsed.netloc
        or not parsed.hostname
        or (port is not None and not (1 <= port <= 65535))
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
    """Synchronous HTTP/2-enabled client for the RSIBox 1.8.1 public API."""

    def __init__(
        self,
        *,
        base_url: str | None = None,
        api_key: str | None = None,
        project: str | None = None,
        timeout_s: float = 30.0,
        max_retries: int = 5,
    ) -> None:
        if isinstance(max_retries, bool) or not isinstance(max_retries, int) or max_retries < 0:
            raise ValueError("max_retries must be a non-negative integer")
        cfg = resolve_config(base_url=base_url, api_key=api_key, project=project)
        self.base_url = cfg.base_url
        self._token = cfg.token
        self._workload = cfg.workload
        self.project = cfg.project
        self.timeout_s = timeout_s
        self.max_retries = max_retries
        self._parsed = urllib.parse.urlsplit(self.base_url)
        self._lock = threading.Lock()
        self._state = _ClientState()
        self._clock: Callable[[], float] = time.monotonic
        self._finalizer = finalize(self, _close_client_state, self._lock, self._state)

    @property
    def uses_workload_identity(self) -> bool:
        """True when compute requests authenticate via the guest workload identity agent."""
        return self._workload is not None

    def close(self) -> None:
        """Close active port contexts and the underlying HTTP client."""
        with self._lock:
            self._state.closed = True
            connections = list(self._state.port_connections)
            self._state.port_connections.clear()
            client, pid, self._state.http_client = self._state.http_client, self._state.pid, None
        first_error: Exception | None = None
        for connection in connections:
            try:
                connection.close()
            except Exception as exc:
                if first_error is None:
                    first_error = exc
        if client is not None and os.getpid() == pid:
            with contextlib.suppress(Exception):
                client.close()
        if first_error is not None:
            raise first_error

    def __enter__(self) -> Self:
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def _get_http_client(self) -> httpx.Client:
        pid = os.getpid()
        with self._lock:
            if self._state.closed:
                raise RuntimeError("RsiboxClient is closed")
            if self._state.http_client is not None and self._state.pid != pid:
                self._state.http_client = None  # Forked child: drop without closing parent sockets.
            if self._state.http_client is None:
                self._state.http_client = httpx.Client(
                    http2=True, follow_redirects=False, timeout=self.timeout_s, limits=_HTTPX_LIMITS
                )
                self._state.pid = pid
            return self._state.http_client

    def _send_upload_stream(
        self, method: str, url: str, source: BinaryIO, *,
        headers: Mapping[str, str], timeout: float, preamble: bytes = b"", epilogue: bytes = b"",
        retry: bool = True,
    ) -> FilePutResponse:
        start_pos = _seekable_pos(source) if retry else None
        holder: list[_UploadStream] = []

        def _do() -> httpx.Response:
            holder[:] = [_UploadStream(source, preamble=preamble, epilogue=epilogue)]
            return self._get_http_client().request(method, url, headers=headers, content=holder[0], timeout=timeout)

        def _rewind() -> bool:
            if not retry:
                return False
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
        try:
            receipt = json.loads(resp.content.decode("utf-8"))
        except (UnicodeDecodeError, ValueError) as exc:
            raise ValueError("invalid upload receipt JSON") from exc
        actual_sha = stream.digest.hexdigest()
        if (
            not isinstance(receipt, dict)
            or type(receipt.get("size")) is not int
            or not isinstance(receipt.get("sha256"), str)
            or receipt["size"] != stream.sent_bytes
            or receipt["sha256"].lower() != actual_sha
        ):
            raise ValueError("upload receipt does not match source size and SHA-256; reconcile destination before retrying")
        return {"size": stream.sent_bytes, "sha256": actual_sha}

    def _build_headers(
        self,
        *,
        compute: bool,
        path: str = "",
        extra: Mapping[str, str] | None = None,
    ) -> dict[str, str]:
        token = (
            self._workload.authorize_url(self.base_url, path, default_base_url=DEFAULT_BASE_URL)
            if self._workload is not None
            else self._token
        )
        headers = {
            "Authorization": f"Bearer {token}",
            "User-Agent": _USER_AGENT,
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
        payload: bytes | None = None
        if body is not None:
            payload = json.dumps(body, separators=(",", ":")).encode("utf-8")

        allow_transport_retry = retry is True and (
            method.upper() in ("GET", "HEAD", "PUT", "DELETE", "OPTIONS")
            or idempotency_key is not None
        )
        retries = self.max_retries if retry else 0
        url = f"{self.base_url}{target}"
        eff_timeout = self.timeout_s if timeout_s is None else timeout_s
        for attempt in range(retries + 1):
            req_headers = self._build_headers(compute=compute, path=path, extra=headers)
            req_headers.setdefault("Accept", "application/json")
            if idempotency_key is not None:
                req_headers["Idempotency-Key"] = idempotency_key
            if payload is not None:
                req_headers["Content-Type"] = "application/json"
                req_headers["Content-Length"] = str(len(payload))
            resp = _run_transport_retry(
                lambda h=req_headers: self._get_http_client().request(method, url, headers=h, content=payload, timeout=eff_timeout),
                retry=allow_transport_retry,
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

    # ── Compute (/compute/*) ──────────────────────────────────────────────────

    def compute_health(self) -> ComputeHealthResponse:
        return self._request_json("GET", "/compute/healthz", compute=True)

    def create_sandbox(
        self,
        spec: SandboxSpecRequest | Mapping[str, Any] | None = None,
        *,
        name: str | None = None,
        region: str | None = None,
        snapshot_id: str | None = None,
        idempotency_key: str | None = None,
    ) -> SandboxResponse:
        key = _validate_idempotency_key(idempotency_key)
        body: dict[str, Any] = {}
        if name is not None:
            body["name"] = name
        if region is not None:
            body["region"] = region
        if snapshot_id is not None:
            body["snapshot_id"] = snapshot_id
        if spec is not None:
            body["spec"] = dict(spec)
        box: SandboxResponse = self._request_json(
            "POST",
            "/compute/v1/sandboxes",
            body=body,
            compute=True,
            idempotency_key=key,
        )
        if isinstance(box, dict) and isinstance(box.get("id"), str) and box["id"]:
            self._forget_direct_unavailable(box["id"])
        return box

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
        while_state: str | None = None,
        *,
        until_state: Literal["running"] | None = None,
        wait_s: float = 25.0,
    ) -> SandboxResponse:
        if (while_state is None) == (until_state is None) or until_state not in (None, "running"):
            raise ValueError("specify either while_state or until_state='running'")
        sid = urllib.parse.quote(sandbox_id, safe="")
        box: SandboxResponse = self._request_json(
            "GET",
            f"/compute/v1/sandboxes/{sid}/wait",
            query={"while_state": while_state, "until_state": until_state, "wait_s": wait_s},
            compute=True,
            timeout_s=max(self.timeout_s, wait_s + 15.0),
        )
        self._forget_direct_unavailable(sandbox_id)
        return box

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

    def extend_sandbox(
        self,
        sandbox_id: str,
        duration: str,
        *,
        expected_expires_ms: int | None = None,
        idempotency_key: str | None = None,
    ) -> SandboxResponse:
        """Extend a running sandbox's lifetime (POST /compute/v1/sandboxes/{sandbox_id}/extend)."""
        sid = _snapshots.validate_path_segment(sandbox_id, "sandbox_id")
        trimmed = duration.strip() if isinstance(duration, str) else ""
        if not trimmed:
            raise ValueError("duration is required")
        if expected_expires_ms is not None and (
            type(expected_expires_ms) is not int or expected_expires_ms <= 0
        ):
            raise ValueError("expected_expires_ms must be a positive Unix timestamp in milliseconds")
        key = _validate_idempotency_key(idempotency_key)
        body: dict[str, Any] = {"duration": trimmed}
        if expected_expires_ms is not None:
            body["expected_expires_ms"] = expected_expires_ms
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/extend",
            body=body,
            compute=True,
            idempotency_key=key,
        )

    def stop_sandbox(self, sandbox_id: str) -> SandboxStopResponse:
        sid = urllib.parse.quote(sandbox_id, safe="")
        self._forget_direct_unavailable(sandbox_id)
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/stop",
            body={},
            compute=True,
        )

    def poweroff_sandbox(self, sandbox_id: str) -> SandboxResponse:
        """Gracefully power off a sandbox while retaining its disk for snapshots (POST /compute/v1/sandboxes/{sandbox_id}/poweroff)."""
        sid = _snapshots.validate_path_segment(sandbox_id, "sandbox_id")
        self._forget_direct_unavailable(sandbox_id)
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/poweroff",
            body={},
            compute=True,
        )

    def quiesce_sandbox(
        self, sandbox_id: str, *, idempotency_key: str | None = None
    ) -> ExecResponse:
        """Stop managed commands and containers, keeping the VM and its disk.

        Reuse the same idempotency_key when retrying an uncertain result.
        """
        key = _validate_idempotency_key(idempotency_key)
        sid = urllib.parse.quote(sandbox_id, safe="")
        try:
            execution: ExecResponse = self._request_json(
                "POST", f"/compute/v1/sandboxes/{sid}/quiesce", compute=True, idempotency_key=key
            )
            if (
                not isinstance(execution, dict)
                or execution.get("sandbox_id") != sandbox_id
                or not all(isinstance(execution.get(k), str) and execution[k] for k in ("exec_id", "run_id"))
                or "oom_killed" not in execution
                or not isinstance(execution["oom_killed"], bool | None)
            ):
                raise RuntimeError("Invalid execution returned for sandbox quiesce")
            if (
                execution.get("state") != ExecState.done
                or type(execution.get("exit_code")) is not int
                or execution["exit_code"] != 0
                or execution["oom_killed"] is True
            ):
                raise RuntimeError("Sandbox quiesce did not complete successfully")
        except (OSError, ValueError, RuntimeError) as error:
            error.idempotency_key = key  # type: ignore[attr-defined]
            raise
        return execution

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
        wait_s: float = 0.0,
    ) -> ExecCreatedResponse:
        """Submit once. A positive wait requests the first output page alongside the IDs."""
        if isinstance(wait_s, bool) or not 0 <= wait_s <= 25:
            raise ValueError("wait_s must be between 0 and 25")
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
            query={"wait_s": wait_s} if wait_s else None,
            timeout_s=max(self.timeout_s, wait_s + 15.0) if wait_s else None,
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
        sid = _validate_sandbox_id(sandbox_id)
        return self._request_json(
            "POST", f"/compute/v1/sandboxes/{sid}/port-connections",
            body={"port": port, **({"token": token} if token is not None else {})},
            compute=True, timeout_s=timeout_s, retry=False,
        )

    def set_sandbox_exposed_ports(
        self,
        sandbox_id: str,
        ports: Sequence[SandboxExposedPort | Mapping[str, Any]],
    ) -> SandboxResponse:
        """Replace the user-declared exposed ports on a sandbox for direct P2P access."""
        sid = _validate_sandbox_id(sandbox_id)
        return self._request_json(
            "PUT",
            f"/compute/v1/sandboxes/{sid}/exposed-ports",
            body={"ports": [dict(p) for p in ports]},
            compute=True,
        )

    def create_sandbox_p2p_session(
        self,
        sandbox_id: str,
        *,
        timeout_s: float | None = None,
    ) -> P2PSessionResponse:
        """Allocate a multiplexed P2P ICE+QUIC session offer for a sandbox's exposed ports."""
        sid = _validate_sandbox_id(sandbox_id)
        eff_timeout = max(self.timeout_s, 25.0) if timeout_s is None else timeout_s
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/p2p-sessions",
            body={},
            compute=True,
            timeout_s=eff_timeout,
            retry=False,
        )

    def connect_sandbox_p2p_session(
        self,
        sandbox_id: str,
        session_id: str,
        client_ice: P2PICEDescription | Mapping[str, Any],
        *,
        timeout_s: float | None = None,
    ) -> OkResponse:
        """Deliver local ICE candidates to complete signaling for a P2P session."""
        sid = _validate_sandbox_id(sandbox_id)
        sess_id = _validate_session_id(session_id)
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/p2p-sessions/{sess_id}/connect",
            body={"client_ice": dict(client_ice)},
            compute=True,
            timeout_s=timeout_s,
            retry=False,
        )

    def renew_sandbox_p2p_session(
        self,
        sandbox_id: str,
        session_id: str,
        renew_token: str,
        *,
        timeout_s: float | None = None,
    ) -> P2PSessionRenewResponse:
        """Renew an active P2P session lease using its opaque renew_token."""
        sid = _validate_sandbox_id(sandbox_id)
        sess_id = _validate_session_id(session_id)
        if not isinstance(renew_token, str) or not _token_valid(renew_token):
            raise ValueError("renew_token must be a valid opaque renewal token")
        return self._request_json(
            "POST",
            f"/compute/v1/sandboxes/{sid}/p2p-sessions/{sess_id}/renew",
            body={"token": renew_token},
            compute=True,
            timeout_s=timeout_s,
            retry=False,
        )

    def connect_sandbox_port(
        self, sandbox_id: str, port: int, *, connect_timeout_s: float = 10.0,
    ) -> SandboxPortConnection:
        """Return a loopback TCP forwarding context using direct node connections.

        The node must be directly reachable; no CP data relay or NAT traversal
        is attempted. Each local connection obtains a fresh ticket. Use the
        context's check() method to surface background failures.
        """
        if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
            raise ValueError("port must be an integer from 1 to 65535")
        _validate_sandbox_id(sandbox_id)
        with self._lock:
            if self._state.closed:
                raise RuntimeError("RsiboxClient is closed")
            connection = SandboxPortConnection(
                lambda: self.create_sandbox_port_connection(sandbox_id, port, timeout_s=connect_timeout_s),
                f"{sandbox_id}:{port}", connect_timeout_s=connect_timeout_s,
                renew_ticket=lambda previous: self.create_sandbox_port_connection(
                    sandbox_id, port, token=previous["renew_token"], timeout_s=connect_timeout_s,
                ),
            )
            self._state.port_connections.add(connection)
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

    def _is_direct_unavailable(self, sandbox_id: str) -> bool:
        now = self._clock()
        with self._lock:
            expires_at = self._state.direct_unavailable.get(sandbox_id)
            if expires_at is None:
                return False
            if now >= expires_at:
                self._state.direct_unavailable.pop(sandbox_id, None)
                return False
            return True

    def _disable_direct_transfer(self, sandbox_id: str) -> None:
        now = self._clock()
        expires_at = now + _DIRECT_UNAVAILABLE_TTL_S
        with self._lock:
            cache = self._state.direct_unavailable
            expired = [sid for sid, exp in cache.items() if now >= exp]
            for sid in expired:
                cache.pop(sid, None)
            cache.pop(sandbox_id, None)
            if len(cache) >= _MAX_DIRECT_UNAVAILABLE_CACHE:
                cache.pop(next(iter(cache)))
            cache[sandbox_id] = expires_at

    def _forget_direct_unavailable(self, sandbox_id: str) -> None:
        with self._lock:
            self._state.direct_unavailable.pop(sandbox_id, None)

    def _try_direct_file_transfer(
        self,
        sandbox_id: str,
        op: Literal["put", "get"],
        guest_path: str,
        *,
        mode: int | None = None,
    ) -> tuple[urllib.parse.SplitResult, str] | None:
        if self._is_direct_unavailable(sandbox_id):
            return None

        try:
            ticket = self.create_sandbox_direct_file_transfer(
                sandbox_id, op, guest_path, mode=mode
            )
        except RsiboxAPIError as exc:
            if exc.status in (404, 405, 501):
                return None
            raise

        if not isinstance(ticket, dict):
            return None
        available = ticket.get("available")
        if available is False:
            reason = ticket.get("reason")
            if isinstance(reason, str) and reason in _CACHEABLE_DIRECT_UNAVAILABLE_REASONS:
                self._disable_direct_transfer(sandbox_id)
            return None
        if available is not True:
            return None
        self._forget_direct_unavailable(sandbox_id)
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
            "User-Agent": _USER_AGENT,
            "Accept": "application/json",
            "Content-Type": "application/octet-stream",
        }
        if size is not None:
            headers["Content-Length"] = str(size)
            headers["X-BB-File-Size"] = str(size)
        if sha256 is not None:
            headers["X-BB-File-SHA256"] = sha256.lower()

        eff_timeout = timeout_s if timeout_s is not None else max(self.timeout_s, 120.0)
        # Single-use node tickets may be consumed before the first byte is sent.
        return self._send_upload_stream(
            "PUT", url, source, headers=headers, timeout=eff_timeout, retry=False
        )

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
        if mode is not None and (isinstance(mode, bool) or not isinstance(mode, int) or mode < 0 or mode > 0o777):
            raise ValueError("file mode must be between 0 and 0o777")
        if size is not None and (isinstance(size, bool) or not isinstance(size, int) or size < 0):
            raise ValueError("file size must be a non-negative integer")
        if filename is not None and any(ch in filename for ch in ("\r", "\n", "\x00")):
            raise ValueError("filename must not contain CR, LF, or NUL characters")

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
        part_name = (
            (filename or posixpath.basename(guest_path) or "file")
            .replace("\\", "_")
            .replace('"', "_")
        )
        preamble = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="file"; filename="{part_name}"\r\n'
            f"Content-Type: application/octet-stream\r\n\r\n"
        ).encode()
        epilogue = f"\r\n--{boundary}--\r\n".encode()

        upload_path = f"/compute/v1/sandboxes/{sid}/files"
        headers = self._build_headers(
            compute=True,
            path=upload_path,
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

        headers_received = False

        def _download() -> FileDownloadReceipt:
            nonlocal headers_received
            # Reacquire a fresh single-use ticket on a pre-header transport retry.
            direct = self._try_direct_file_transfer(sandbox_id, "get", guest_path)
            if direct is not None:
                parsed, ticket_token = direct
                url = urllib.parse.urlunsplit(parsed)
                # Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
                headers = {
                    "Authorization": f"Bearer {ticket_token}",
                    "User-Agent": _USER_AGENT,
                    "Accept": "multipart/mixed",
                }
            else:
                sid = urllib.parse.quote(sandbox_id, safe="")
                dl_path = f"/compute/v1/sandboxes/{sid}/files"
                target = self._encode_path(dl_path, {"path": guest_path})
                url = f"{self.base_url}{target}"
                headers = self._build_headers(
                    compute=True, path=dl_path, extra={"Accept": "multipart/mixed"}
                )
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
        return self._request_json(
            "POST", "/v1/nodes/enroll-ticket", body=body, compute=False, retry=False
        )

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
        region: str | None = None,
        revision: int | None = None,
    ) -> SetNodeProjectsResponse:
        """Pass the listed region and revision to reject stale replacements with HTTP 409."""
        if region is not None and (
            not isinstance(region, str) or not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,31}", region)
        ):
            raise ValueError("invalid node region")
        body: SetNodeProjectsRequest = {"projects": list(projects)}
        if revision is not None:
            if type(revision) is not int or not 0 <= revision < 2**53:
                raise ValueError("revision must be a non-negative safe integer")
            body["revision"] = revision
        escaped = urllib.parse.quote(node, safe="")
        return self._request_json(
            "PUT",
            f"/v1/nodes/{escaped}/projects",
            query={"org": org, "region": region},
            body=body,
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

    # ── Datasets (/v1/datasets*) — 4 operations ───────────────────────────────

    def import_dataset(
        self,
        name: str,
        source_type: DatasetSourceType | str,
        source_uri: str,
        *,
        version: str | None = None,
    ) -> ImportDatasetResponse:
        """Queue a dataset import (POST /v1/datasets/import, HTTP 202)."""
        body: ImportDatasetRequest = {
            "name": name,
            "source_type": DatasetSourceType(source_type),
            "source_uri": source_uri,
        }
        if version is not None:
            body["version"] = version
        return self._request_json(
            "POST",
            "/v1/datasets/import",
            body=body,
            compute=False,
            retry=False,
        )

    def list_datasets(self) -> DatasetListResponse:
        """List accessible datasets and private storage usage (GET /v1/datasets)."""
        return self._request_json(
            "GET",
            "/v1/datasets",
            compute=False,
        )

    def get_dataset(self, dataset_id: str) -> DatasetDetailResponse:
        """Inspect a dataset, its versions, and latest import job (GET /v1/datasets/{id})."""
        escaped = urllib.parse.quote(dataset_id, safe="")
        return self._request_json(
            "GET",
            f"/v1/datasets/{escaped}",
            compute=False,
        )

    def delete_dataset(self, dataset_id: str) -> DeleteDatasetResponse:
        """Soft-delete a private dataset (DELETE /v1/datasets/{id})."""
        escaped = urllib.parse.quote(dataset_id, safe="")
        return self._request_json(
            "DELETE",
            f"/v1/datasets/{escaped}",
            compute=False,
        )

    # ── Snapshots (/v1/boxes/{id}/snapshots, /v1/snapshots*) ──────────────────

    def create_box_snapshot(self, box_id: str, name: str) -> Snapshot:
        """Create a snapshot of a stopped box (POST /v1/boxes/{box_id}/snapshots)."""
        return _snapshots.create_box_snapshot(self, box_id, name)

    def list_snapshots(self, *, project: str | None = None) -> SnapshotListResponse:
        """List snapshots (GET /v1/snapshots)."""
        return _snapshots.list_snapshots(self, project=project)

    def get_snapshot(self, snapshot_id: str, *, project: str | None = None) -> Snapshot:
        """Inspect a snapshot (GET /v1/snapshots/{snapshot_id})."""
        return _snapshots.get_snapshot(self, snapshot_id, project=project)

    def delete_snapshot(self, snapshot_id: str, *, project: str | None = None) -> DeleteSnapshotResponse:
        """Delete a snapshot (DELETE /v1/snapshots/{snapshot_id})."""
        return _snapshots.delete_snapshot(self, snapshot_id, project=project)

    # ── Volumes (/v1/volumes*) ────────────────────────────────────────────────

    def list_volumes(self, *, project: str | None = None) -> VolumeListResponse:
        """List persistent volumes (GET /v1/volumes)."""
        return _volumes.list_volumes(self, project=project)

    def create_volume(
        self,
        size_gib: int,
        *,
        name: str | None = None,
        kind: str | None = None,
        region: str | None = None,
        read_only: bool | None = None,
        project: str | None = None,
    ) -> Volume:
        """Create a persistent volume (POST /v1/volumes)."""
        return _volumes.create_volume(
            self, size_gib, name=name, kind=kind, region=region, read_only=read_only, project=project
        )

    def get_volume(self, volume_id: str, *, project: str | None = None) -> Volume:
        """Inspect a persistent volume (GET /v1/volumes/{volume_id})."""
        return _volumes.get_volume(self, volume_id, project=project)

    def resize_volume(self, volume_id: str, size_gib: int, *, project: str | None = None) -> Volume:
        """Grow a persistent volume (PATCH /v1/volumes/{volume_id})."""
        return _volumes.resize_volume(self, volume_id, size_gib, project=project)

    def delete_volume(self, volume_id: str, *, project: str | None = None) -> DeleteVolumeResponse:
        """Delete a persistent volume (DELETE /v1/volumes/{volume_id})."""
        return _volumes.delete_volume(self, volume_id, project=project)

    def list_volume_files(self, volume_id: str, path: str = ".") -> VolumeFileListResponse:
        """List files in a volume directory (GET /v1/volumes/{volume_id}/files)."""
        return _volumes.list_volume_files(self, volume_id, path)

    def mkdir_volume(self, volume_id: str, path: str) -> None:
        """Create a directory inside a volume (POST /v1/volumes/{volume_id}/mkdir)."""
        _volumes.mkdir_volume(self, volume_id, path)

    def upload_volume_file(
        self,
        volume_id: str,
        path: str,
        data: bytes | BinaryIO,
        *,
        offset: int = 0,
        upload_id: str | None = None,
        final: bool = False,
        if_none_match: str | None = None,
        expected_mtime_ms: int | None = None,
        timeout_s: float | None = None,
    ) -> VolumeFileWriteResponse:
        """Upload bytes to a volume file (PUT /v1/volumes/{volume_id}/files)."""
        return _volumes.upload_volume_file(
            self,
            volume_id,
            path,
            data,
            offset=offset,
            upload_id=upload_id,
            final=final,
            if_none_match=if_none_match,
            expected_mtime_ms=expected_mtime_ms,
            timeout_s=timeout_s,
        )

    def upload_volume_file_chunked(
        self,
        volume_id: str,
        path: str,
        source: bytes | BinaryIO,
        *,
        chunk_size: int = _volumes.VOLUME_FILE_CHUNK_SIZE,
        upload_id: str | None = None,
        if_none_match: str | None = None,
        expected_mtime_ms: int | None = None,
        timeout_s: float | None = None,
    ) -> int:
        """Upload a file to a volume in staged chunks (default 32 MiB per chunk)."""
        return _volumes.upload_volume_file_chunked(
            self,
            volume_id,
            path,
            source,
            chunk_size=chunk_size,
            upload_id=upload_id,
            if_none_match=if_none_match,
            expected_mtime_ms=expected_mtime_ms,
            timeout_s=timeout_s,
        )

    def download_volume_file(
        self,
        volume_id: str,
        path: str,
        *,
        sink: BinaryIO | None = None,
        timeout_s: float | None = None,
    ) -> bytes:
        """Download a file from a volume (GET /v1/volumes/{volume_id}/files?download=1)."""
        return _volumes.download_volume_file(self, volume_id, path, sink=sink, timeout_s=timeout_s)

    def delete_volume_file(self, volume_id: str, path: str, *, recursive: bool = False) -> None:
        """Delete a file or directory inside a volume (DELETE /v1/volumes/{volume_id}/files)."""
        _volumes.delete_volume_file(self, volume_id, path, recursive=recursive)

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
        sandbox = self.get_sandbox(sandbox_id) if initial_state == "running" else None
        state = sandbox["state"] if sandbox else initial_state
        while True:
            if sandbox is not None and state == "running":
                self._forget_direct_unavailable(sandbox_id)
                return sandbox
            if state in _TERMINAL_SANDBOX_STATES:
                reason = " ".join(filter(None, (sandbox.get("state_reason_code"), sandbox.get("state_reason")))) if sandbox is not None else ""
                msg = f"sandbox {sandbox_id} entered terminal state {state!r}"
                raise RuntimeError(f"{msg}: {reason}" if reason else msg)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"sandbox {sandbox_id} did not reach running within {timeout_s}s (last state: {state})"
                )
            sandbox = self.wait_sandbox(
                sandbox_id,
                until_state="running",
                wait_s=min(25.0, remaining),
            )
            state = sandbox["state"]

    def wait_until_powered_off(
        self,
        sandbox_id: str,
        *,
        timeout_s: float = 300.0,
        initial_state: str | None = None,
    ) -> SandboxResponse:
        """Wait until a sandbox enters 'powered_off', raising on terminal state or timeout."""
        deadline = time.monotonic() + timeout_s
        sandbox = (
            self.get_sandbox(sandbox_id)
            if initial_state is None or initial_state == "powered_off"
            else None
        )
        state = sandbox["state"] if sandbox else initial_state
        while True:
            if sandbox is not None and state == "powered_off":
                self._forget_direct_unavailable(sandbox_id)
                return sandbox
            if state in _TERMINAL_SANDBOX_STATES:
                reason = (
                    " ".join(filter(None, (sandbox.get("state_reason_code"), sandbox.get("state_reason"))))
                    if sandbox is not None
                    else ""
                )
                msg = f"sandbox {sandbox_id} entered terminal state {state!r}"
                raise RuntimeError(f"{msg}: {reason}" if reason else msg)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"sandbox {sandbox_id} did not reach powered_off within {timeout_s}s (last state: {state})"
                )
            sandbox = self.wait_sandbox(
                sandbox_id,
                while_state=state or "powering_off",
                wait_s=min(25.0, remaining),
            )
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
        started = time.monotonic()
        created = self.exec_sandbox(
            sandbox_id,
            cmd,
            cwd=cwd,
            env=env,
            user=user,
            timeout_s=timeout_s,
            idempotency_key=idempotency_key,
            wait_s=25.0 if on_stdout is None and on_stderr is None else 0.0,
        )
        output = _ExecOutput(sandbox_id, created)
        deadline = None if timeout_s is None else started + timeout_s + 30.0
        while output.result is None:
            began = time.monotonic()
            inline = output.inline
            if inline is not None:
                page = inline
                wait_s = 0.0
            else:
                wait_s = 25.0 if deadline is None else min(25.0, deadline - began)
                if wait_s <= 0:
                    raise ExecWaitTimeout(f"exec {output.exec_id} did not finish within {timeout_s}s")
                try:
                    page = output.fetch(self, wait_s)
                except TimeoutError:
                    time.sleep(0.5)
                    continue
            chunks = output.consume(page)
            for stream, chunk in chunks:
                callback = on_stdout if stream == "stdout" else on_stderr
                if callback is not None:
                    callback(chunk)
            if not chunks and inline is None and not output.result and time.monotonic() - began < wait_s / 2:
                time.sleep(0.5)
        return output.result

    @contextlib.contextmanager
    def _temporary_network_policy(
        self,
        sandbox_id: str,
        *,
        orig_network: str,
        orig_hosts: Sequence[str],
        temp_network: str,
        temp_hosts: Sequence[str],
    ) -> Iterator[None]:
        def _apply(net: str, hosts: Sequence[str]) -> None:
            applied = self.set_sandbox_network(sandbox_id, net, allowed_hosts=hosts, wait_s=25.0)
            if applied["network"] != net or list(applied["allowed_hosts"]) != list(hosts):
                raise RuntimeError("sandbox has not confirmed the requested network policy")

        _apply(temp_network, temp_hosts)
        restore_hosts = list(orig_hosts) if orig_network == "gateway" else []
        primary_exc: BaseException | None = None
        try:
            yield
        except BaseException as exc:
            primary_exc = exc
            raise
        finally:
            try:
                _apply(orig_network, restore_hosts)
            except Exception as restore_exc:
                if primary_exc is None:
                    raise
                primary_exc.add_note(f"Failed to restore sandbox network policy: {restore_exc}")

    def package_set(
        self,
        sandbox_id: str,
        preset: str,
        *,
        timeout_s: int = 1800,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
    ) -> RunResult:
        """Install a base package set (``gpu``, ``docker``, or alias ``accelerator``), temporarily enabling mirror egress when needed."""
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

        guest_preset = "accelerator" if preset == "gpu" else preset
        cmd = ["bb-guest-agent", "package-set", guest_preset]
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
        with self._temporary_network_policy(
            sandbox_id,
            orig_network=orig_network,
            orig_hosts=orig_hosts,
            temp_network="gateway",
            temp_hosts=temp_hosts,
        ):
            return self.run(
                sandbox_id,
                cmd,
                user="root",
                timeout_s=timeout_s,
                on_stdout=on_stdout,
                on_stderr=on_stderr,
            )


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
