"""Guest workload identity (`bbw1.*`) credential resolution for RSIBox sandboxes."""

from __future__ import annotations

import json
import os
import stat
import subprocess
import sys
import threading
import time
from collections.abc import Callable

GUEST_AGENT = "/usr/bin/bb-guest-agent"
_WORKLOAD_UNAVAILABLE_MSG = (
    "Box identity unavailable or expired. Use a Box created with --recursive or supply an API key"
)
_WORKLOAD_SCOPE_MSG = "Box identity is only available for project compute at rsibox.ai"


def _token_valid(token: str) -> bool:
    return bool(token) and all("!" <= ch <= "~" for ch in token)


def has_guest_agent() -> bool:
    """Return True when running on Linux with an executable bb-guest-agent binary."""
    if sys.platform != "linux":
        return False
    try:
        st = os.stat(GUEST_AGENT)
    except OSError:
        return False
    return stat.S_ISREG(st.st_mode) and bool(st.st_mode & 0o111)


def request_workload_proof() -> bytes:
    """Request a short-lived workload identity proof from the guest agent."""
    proc = subprocess.run(
        [GUEST_AGENT, "secret", "request", "@bb-workload", "--path", "/v1/workload/identity"],
        capture_output=True,
        timeout=5.0,
        check=True,
    )
    return proc.stdout


class WorkloadCredential:
    """In-memory cached guest workload proof with automatic expiry refresh."""

    __slots__ = ("_lock", "_request", "_clock", "_token", "_expires_at")

    def __init__(
        self,
        request: Callable[[], bytes] = request_workload_proof,
        *,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self._lock = threading.Lock()
        self._request = request
        self._clock = clock
        self._token = ""
        self._expires_at = 0

    def token(self) -> str:
        with self._lock:
            now = int(self._clock())
            if self._expires_at > now + 10:
                return self._token
            try:
                raw = self._request()
            except Exception as exc:
                raise RuntimeError(_WORKLOAD_UNAVAILABLE_MSG) from exc
            try:
                parsed = json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, ValueError) as exc:
                raise RuntimeError(_WORKLOAD_UNAVAILABLE_MSG) from exc

            now = int(self._clock())
            if not isinstance(parsed, dict):
                raise RuntimeError(_WORKLOAD_UNAVAILABLE_MSG)
            tok = parsed.get("token")
            exp = parsed.get("expires_at")
            if (
                not isinstance(tok, str)
                or not tok.startswith("bbw1.")
                or not _token_valid(tok)
                or type(exp) is not int
                or exp <= now
                or exp > now + 60
            ):
                raise RuntimeError(_WORKLOAD_UNAVAILABLE_MSG)
            self._token = tok
            self._expires_at = exp
            return tok

    def authorize_url(self, base_url: str, path: str, *, default_base_url: str) -> str:
        if base_url != default_base_url or not path.startswith("/compute/"):
            raise RuntimeError(_WORKLOAD_SCOPE_MSG)
        return self.token()
