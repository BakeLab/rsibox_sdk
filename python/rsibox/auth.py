"""RSIBox origin, bearer token, and saved project resolution.

Matches ``rsibox login`` and ``rsibox project use`` file layouts byte-for-byte.
"""

from __future__ import annotations

import hashlib
import ipaddress
import json
import os
import re
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

from ._workload import WorkloadCredential, has_guest_agent

DEFAULT_BASE_URL = "https://rsibox.ai"

_ACCOUNT_ID_RE = re.compile(r"^[A-Za-z0-9_-]{1,128}$")
_PROJECT_SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,38}$")
IDEMPOTENCY_KEY_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$")


@dataclass(frozen=True, slots=True)
class ResolvedConfig:
    base_url: str
    token: str
    project: str | None
    workload: WorkloadCredential | None = None


def _is_loopback(host: str | None) -> bool:
    if not host:
        return False
    if host.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def _token_valid(token: str) -> bool:
    return bool(token) and all("!" <= ch <= "~" for ch in token)


def resolve_origin(raw: str | None = None) -> str:
    value = (raw if raw is not None else os.environ.get("RSIBOX_API_URL")) or DEFAULT_BASE_URL
    stripped = value.strip()
    if any(ch <= " " or ch == "\x7f" for ch in stripped):
        raise ValueError(
            "RSIBOX_API_URL must be an HTTPS gateway origin (HTTP is allowed on loopback hosts)"
        )
    parsed = urlsplit(stripped)
    try:
        port = parsed.port
    except ValueError:
        raise ValueError("RSIBOX_API_URL has an invalid port") from None
    if (
        not parsed.netloc
        or not parsed.hostname
        or (port is not None and not (1 <= port <= 65535))
        or parsed.username is not None
        or parsed.password is not None
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError(
            "RSIBOX_API_URL must be an HTTPS gateway origin (HTTP is allowed on loopback hosts)"
        )
    if parsed.path not in ("", "/"):
        raise ValueError("RSIBOX_API_URL must be an origin without a path")
    scheme = parsed.scheme.lower()
    if scheme == "https":
        pass
    elif scheme == "http":
        if not _is_loopback(parsed.hostname):
            raise ValueError("RSIBOX_API_URL must use HTTPS except on loopback hosts")
    else:
        raise ValueError("RSIBOX_API_URL must use https (or http on loopback hosts)")
    return f"{scheme}://{parsed.netloc.lower()}"


def rsibox_config_dir() -> Path:
    xdg = os.environ.get("XDG_CONFIG_HOME", "")
    if xdg:
        base = Path(xdg)
        if not base.is_absolute():
            raise ValueError("XDG_CONFIG_HOME must be absolute")
    else:
        base = Path.home() / ".config"
    return base / "rsibox"


def state_file_path(kind: str, scope: str) -> Path:
    digest = hashlib.sha256(scope.encode("utf-8")).hexdigest()
    return rsibox_config_dir() / f"{kind}-{digest}.json"


def _read_session(origin: str) -> tuple[str, str]:
    path = state_file_path("session", origin)
    if not path.is_file():
        raise FileNotFoundError(
            "no RSIBox credentials found; run rsibox login or set RSIBOX_API_KEY"
        )
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise ValueError("invalid RSIBox session; run rsibox login") from exc
    if not isinstance(raw, dict):
        raise ValueError("invalid RSIBox session; run rsibox login")
    token = raw.get("access_token")
    if not isinstance(token, str) or not _token_valid(token):
        raise ValueError("invalid RSIBox session; run rsibox login")
    account = raw.get("account")
    if isinstance(account, str) and "/" in account:
        user_id, org_id = account.split("/", 1)
        if _ACCOUNT_ID_RE.fullmatch(user_id) and _ACCOUNT_ID_RE.fullmatch(org_id):
            return token, f"{origin}\x00account\x00{account}"
    return token, f"{origin}\x00{token}"


def _read_saved_project(scope: str) -> str | None:
    path = state_file_path("project", scope)
    if not path.is_file():
        return None
    try:
        slug = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise ValueError(
            "invalid saved RSIBox project; choose one with rsibox project use SLUG"
        ) from exc
    if not isinstance(slug, str) or not _PROJECT_SLUG_RE.fullmatch(slug):
        raise ValueError("invalid saved RSIBox project; choose one with rsibox project use SLUG")
    return slug


def resolve_config(
    *,
    base_url: str | None = None,
    api_key: str | None = None,
    project: str | None = None,
    _guest_available: Callable[[], bool] | None = None,
) -> ResolvedConfig:
    origin = resolve_origin(base_url)
    workload: WorkloadCredential | None = None
    token = ""
    scope = ""

    if api_key is not None and api_key != "":
        if not _token_valid(api_key):
            raise ValueError("invalid RSIBox API key")
        token = api_key
        scope = f"{origin}\x00{token}"
    elif os.environ.get("RSIBOX_API_KEY"):
        token = os.environ["RSIBOX_API_KEY"]
        if not _token_valid(token):
            raise ValueError("invalid RSIBOX_API_KEY")
        scope = f"{origin}\x00{token}"
    else:
        try:
            token, scope = _read_session(origin)
        except FileNotFoundError:
            guest_check = has_guest_agent if _guest_available is None else _guest_available
            if origin == DEFAULT_BASE_URL and guest_check():
                workload = WorkloadCredential()
            else:
                raise

    resolved_project = project if project else os.environ.get("RSIBOX_PROJECT") or None
    if resolved_project is None and workload is None:
        resolved_project = _read_saved_project(scope)
    if resolved_project is not None and not _PROJECT_SLUG_RE.fullmatch(resolved_project):
        raise ValueError(f"invalid project slug {resolved_project!r}")

    return ResolvedConfig(
        base_url=origin,
        token=token,
        project=resolved_project,
        workload=workload,
    )
