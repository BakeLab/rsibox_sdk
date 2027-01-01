"""Persistent regional volume & file operations (`/v1/volumes*`)."""

from __future__ import annotations

import io
import json
import secrets
from typing import TYPE_CHECKING, Any, BinaryIO

from ._snapshots import project_query, validate_path_segment
from ._types import (
    DeleteVolumeResponse,
    Volume,
    VolumeFileListResponse,
    VolumeFileWriteResponse,
    VolumeListResponse,
)
from .errors import parse_api_error

if TYPE_CHECKING:
    from .client import RsiboxClient

VOLUME_FILE_CHUNK_SIZE = 32 * 1024 * 1024


def _normalize_volume_rel_path(raw: str, *, allow_root: bool) -> str:
    p = raw.strip().lstrip("/") if isinstance(raw, str) else ""
    if not p and allow_root:
        return "."
    return p


def _volume_query(
    client: RsiboxClient,
    extra: dict[str, str],
) -> dict[str, str]:
    q = project_query(client) or {}
    q.update(extra)
    return q


def list_volumes(
    client: RsiboxClient,
    *,
    project: str | None = None,
) -> VolumeListResponse:
    """List persistent volumes (GET /v1/volumes)."""
    return client._request_json(
        "GET",
        "/v1/volumes",
        query=project_query(client, project),
        compute=False,
    )


def create_volume(
    client: RsiboxClient,
    size_gib: int,
    *,
    name: str | None = None,
    kind: str | None = None,
    region: str | None = None,
    read_only: bool | None = None,
    project: str | None = None,
) -> Volume:
    """Create a persistent volume (POST /v1/volumes)."""
    if type(size_gib) is not int or size_gib < 1:
        raise ValueError("size_gib must be >= 1")
    resolved_project = (project or "").strip() or (client.project or "")
    body: dict[str, Any] = {"size_gib": size_gib}
    if name is not None:
        body["name"] = name
    if kind is not None:
        body["kind"] = kind
    if region is not None:
        body["region"] = region
    if read_only is not None:
        body["read_only"] = read_only
    if resolved_project:
        body["project"] = resolved_project
    return client._request_json(
        "POST",
        "/v1/volumes",
        query=project_query(client, resolved_project),
        body=body,
        compute=False,
        retry=False,
    )


def get_volume(
    client: RsiboxClient,
    volume_id: str,
    *,
    project: str | None = None,
) -> Volume:
    """Inspect a persistent volume (GET /v1/volumes/{volume_id})."""
    vid = validate_path_segment(volume_id, "volume_id")
    return client._request_json(
        "GET",
        f"/v1/volumes/{vid}",
        query=project_query(client, project),
        compute=False,
    )


def resize_volume(
    client: RsiboxClient,
    volume_id: str,
    size_gib: int,
    *,
    project: str | None = None,
) -> Volume:
    """Grow a persistent volume (PATCH /v1/volumes/{volume_id})."""
    vid = validate_path_segment(volume_id, "volume_id")
    if type(size_gib) is not int or size_gib < 1:
        raise ValueError("size_gib must be >= 1")
    resolved_project = (project or "").strip() or (client.project or "")
    body: dict[str, Any] = {"size_gib": size_gib}
    if resolved_project:
        body["project"] = resolved_project
    return client._request_json(
        "PATCH",
        f"/v1/volumes/{vid}",
        query=project_query(client, resolved_project),
        body=body,
        compute=False,
        retry=False,
    )


def delete_volume(
    client: RsiboxClient,
    volume_id: str,
    *,
    project: str | None = None,
) -> DeleteVolumeResponse:
    """Delete a persistent volume (DELETE /v1/volumes/{volume_id})."""
    vid = validate_path_segment(volume_id, "volume_id")
    return client._request_json(
        "DELETE",
        f"/v1/volumes/{vid}",
        query=project_query(client, project),
        compute=False,
    )


def list_volume_files(
    client: RsiboxClient,
    volume_id: str,
    path: str = ".",
) -> VolumeFileListResponse:
    """List files in a volume directory (GET /v1/volumes/{volume_id}/files)."""
    vid = validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=True)
    return client._request_json(
        "GET",
        f"/v1/volumes/{vid}/files",
        query=_volume_query(client, {"path": rel}),
        compute=False,
    )


def mkdir_volume(
    client: RsiboxClient,
    volume_id: str,
    path: str,
) -> None:
    """Create a directory inside a volume (POST /v1/volumes/{volume_id}/mkdir)."""
    vid = validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=False)
    if not rel:
        raise ValueError("path is required")
    client._request_json(
        "POST",
        f"/v1/volumes/{vid}/mkdir",
        query=project_query(client),
        body={"path": rel},
        compute=False,
        retry=False,
    )


def upload_volume_file(
    client: RsiboxClient,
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
    vid = validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=False)
    if not rel:
        raise ValueError("path is required")
    if type(offset) is not int or offset < 0:
        raise ValueError("offset must be >= 0")
    if expected_mtime_ms is not None and (type(expected_mtime_ms) is not int or expected_mtime_ms < 0):
        raise ValueError("expected_mtime_ms must be >= 0")

    params: dict[str, str] = {"path": rel, "offset": str(offset)}
    trimmed_upload_id = (upload_id or "").strip()
    if trimmed_upload_id:
        params["upload_id"] = trimmed_upload_id
        params["final"] = "1" if final else "0"
    trimmed_inm = (if_none_match or "").strip()
    if trimmed_inm:
        params["if_none_match"] = trimmed_inm
    if expected_mtime_ms is not None and expected_mtime_ms > 0:
        params["expected_mtime_ms"] = str(expected_mtime_ms)

    req_path = f"/v1/volumes/{vid}/files"
    target = client._encode_path(req_path, _volume_query(client, params))
    url = f"{client.base_url}{target}"
    headers = client._build_headers(
        compute=False,
        path=req_path,
        extra={
            "Accept": "application/json",
            "Content-Type": "application/octet-stream",
        },
    )
    payload = data if isinstance(data, (bytes, bytearray, memoryview)) else data.read()
    eff_timeout = timeout_s if timeout_s is not None else max(client.timeout_s, 120.0)
    resp = client._get_http_client().request(
        "PUT", url, headers=headers, content=bytes(payload), timeout=eff_timeout
    )
    if not (200 <= resp.status_code < 300):
        raise parse_api_error(resp.status_code, resp.headers, resp.content)
    if not resp.content:
        return {}
    return json.loads(resp.content.decode("utf-8"))


def upload_volume_file_chunked(
    client: RsiboxClient,
    volume_id: str,
    path: str,
    source: bytes | BinaryIO,
    *,
    chunk_size: int = VOLUME_FILE_CHUNK_SIZE,
    upload_id: str | None = None,
    if_none_match: str | None = None,
    expected_mtime_ms: int | None = None,
    timeout_s: float | None = None,
) -> int:
    """Upload a file to a volume in staged chunks (default 32 MiB per chunk)."""
    validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=False)
    if not rel:
        raise ValueError("path is required")
    if expected_mtime_ms is not None and (type(expected_mtime_ms) is not int or expected_mtime_ms < 0):
        raise ValueError("expected_mtime_ms must be >= 0")
    if chunk_size <= 0:
        chunk_size = VOLUME_FILE_CHUNK_SIZE

    stream: BinaryIO = io.BytesIO(source) if isinstance(source, (bytes, bytearray, memoryview)) else source
    offset = 0
    carry = b""
    active_upload_id = (upload_id or "").strip()

    while True:
        need = chunk_size + 1 - len(carry)
        more = stream.read(need)
        buf = carry + more
        carry = b""

        if not buf:
            if offset == 0:
                upload_volume_file(
                    client,
                    volume_id,
                    rel,
                    b"",
                    offset=0,
                    upload_id=active_upload_id or None,
                    final=bool(active_upload_id),
                    if_none_match=if_none_match,
                    expected_mtime_ms=expected_mtime_ms,
                    timeout_s=timeout_s,
                )
            return offset

        has_more = len(buf) > chunk_size
        if has_more:
            chunk = buf[:chunk_size]
            carry = buf[chunk_size:]
            if not active_upload_id:
                active_upload_id = secrets.token_hex(16)
        else:
            chunk = buf

        upload_volume_file(
            client,
            volume_id,
            rel,
            chunk,
            offset=offset,
            upload_id=active_upload_id or None,
            final=(not has_more) if active_upload_id else False,
            if_none_match=if_none_match,
            expected_mtime_ms=expected_mtime_ms,
            timeout_s=timeout_s,
        )
        offset += len(chunk)
        if not has_more:
            return offset


def download_volume_file(
    client: RsiboxClient,
    volume_id: str,
    path: str,
    *,
    sink: BinaryIO | None = None,
    timeout_s: float | None = None,
) -> bytes:
    """Download a file from a volume (GET /v1/volumes/{volume_id}/files?download=1)."""
    vid = validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=False)
    if not rel:
        raise ValueError("path is required")
    req_path = f"/v1/volumes/{vid}/files"
    target = client._encode_path(req_path, _volume_query(client, {"path": rel, "download": "1"}))
    url = f"{client.base_url}{target}"
    headers = client._build_headers(compute=False, path=req_path)
    eff_timeout = timeout_s if timeout_s is not None else max(client.timeout_s, 120.0)

    with client._get_http_client().stream("GET", url, headers=headers, timeout=eff_timeout) as resp:
        if not (200 <= resp.status_code < 300):
            raise parse_api_error(resp.status_code, resp.headers, resp.read())
        if sink is not None:
            for chunk in resp.iter_bytes():
                if chunk:
                    sink.write(chunk)
            return b""
        buf = bytearray()
        for chunk in resp.iter_bytes():
            if chunk:
                buf.extend(chunk)
        return bytes(buf)


def delete_volume_file(
    client: RsiboxClient,
    volume_id: str,
    path: str,
    *,
    recursive: bool = False,
) -> None:
    """Delete a file or directory inside a volume (DELETE /v1/volumes/{volume_id}/files)."""
    vid = validate_path_segment(volume_id, "volume_id")
    rel = _normalize_volume_rel_path(path, allow_root=False)
    if not rel:
        raise ValueError("path is required")
    client._request_json(
        "DELETE",
        f"/v1/volumes/{vid}/files",
        query=_volume_query(client, {"path": rel, "recursive": "true" if recursive else "false"}),
        compute=False,
    )
