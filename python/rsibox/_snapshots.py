"""Snapshot operations (`/v1/boxes/{id}/snapshots`, `/v1/snapshots*`)."""

from __future__ import annotations

import urllib.parse
from typing import TYPE_CHECKING

from ._types import DeleteSnapshotResponse, Snapshot, SnapshotListResponse

if TYPE_CHECKING:
    from .client import RsiboxClient


def validate_path_segment(value: str, name: str) -> str:
    """Validate and percent-encode a single URL path segment."""
    if (
        not isinstance(value, str)
        or not value
        or value in (".", "..")
        or any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in value)
    ):
        raise ValueError(f"invalid {name}")
    return urllib.parse.quote(value, safe="")


def project_query(client: RsiboxClient, explicit: str | None = None) -> dict[str, str] | None:
    """Return `{'project': slug}` using explicit override or client default project."""
    slug = (explicit or "").strip() or (client.project or "")
    return {"project": slug} if slug else None


def create_box_snapshot(
    client: RsiboxClient,
    box_id: str,
    name: str,
) -> Snapshot:
    """Create a snapshot of a stopped box (POST /v1/boxes/{box_id}/snapshots, HTTP 202)."""
    bid = validate_path_segment(box_id, "box_id")
    trimmed = name.strip() if isinstance(name, str) else ""
    if not trimmed:
        raise ValueError("name is required")
    return client._request_json(
        "POST",
        f"/v1/boxes/{bid}/snapshots",
        body={"name": trimmed},
        compute=False,
        retry=False,
    )


def list_snapshots(
    client: RsiboxClient,
    *,
    project: str | None = None,
) -> SnapshotListResponse:
    """List snapshots in the active or specified project (GET /v1/snapshots)."""
    return client._request_json(
        "GET",
        "/v1/snapshots",
        query=project_query(client, project),
        compute=False,
    )


def get_snapshot(
    client: RsiboxClient,
    snapshot_id: str,
    *,
    project: str | None = None,
) -> Snapshot:
    """Inspect a single snapshot (GET /v1/snapshots/{snapshot_id})."""
    sid = validate_path_segment(snapshot_id, "snapshot_id")
    return client._request_json(
        "GET",
        f"/v1/snapshots/{sid}",
        query=project_query(client, project),
        compute=False,
    )


def delete_snapshot(
    client: RsiboxClient,
    snapshot_id: str,
    *,
    project: str | None = None,
) -> DeleteSnapshotResponse:
    """Delete a snapshot (DELETE /v1/snapshots/{snapshot_id})."""
    sid = validate_path_segment(snapshot_id, "snapshot_id")
    return client._request_json(
        "DELETE",
        f"/v1/snapshots/{sid}",
        query=project_query(client, project),
        compute=False,
    )
