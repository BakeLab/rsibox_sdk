"""Unified error types for RSIBox /compute and /v1 APIs."""

from __future__ import annotations

import email.utils
import json
import math
import time
from collections.abc import Mapping
from typing import Any


class ExecWaitTimeout(TimeoutError):
    """Raised when waiting for an exec passes its deadline while the exec runs on."""


class RsiboxAPIError(Exception):
    """Normalized HTTP error from either the /compute or /v1 RSIBox gateway API."""

    def __init__(
        self,
        code: str,
        detail: str,
        status: int,
        *,
        field: str | None = None,
        details: dict[str, Any] | None = None,
        request_id: str | None = None,
        retry_after: float | None = None,
        idempotency_key: str | None = None,
    ) -> None:
        message = f"{code} (HTTP {status}): {detail}"
        if field:
            message += f" [field={field}]"
        if request_id:
            message += f" (request ID {request_id})"
        super().__init__(message)
        self.code = code
        self.detail = detail
        self.status = status
        self.field = field
        self.details = details
        self.request_id = request_id
        self.retry_after = retry_after
        self.idempotency_key = idempotency_key

    @property
    def is_retryable(self) -> bool:
        """True only for HTTP 429/502/503 responses carrying Retry-After."""
        return self.status in (429, 502, 503) and self.retry_after is not None


def parse_retry_after(value: str | None) -> float | None:
    if not value:
        return None
    raw = value.strip()
    if not raw:
        return None
    try:
        secs = float(raw)
        return secs if math.isfinite(secs) and secs >= 0 else None
    except ValueError:
        pass
    try:
        dt = email.utils.parsedate_to_datetime(raw)
        return max(0.0, dt.timestamp() - time.time())
    except (TypeError, ValueError):
        return None


def _get_header(headers: Mapping[str, str], name: str) -> str | None:
    target = name.lower()
    for k, v in headers.items():
        if k.lower() == target:
            val = v.strip()
            return val or None
    return None


def parse_api_error(
    status: int,
    headers: Mapping[str, str],
    body: bytes,
    *,
    idempotency_key: str | None = None,
) -> RsiboxAPIError:
    code = _get_header(headers, "X-BB-Error-Code")
    request_id = _get_header(headers, "X-Request-Id")
    retry_after = parse_retry_after(_get_header(headers, "Retry-After"))
    detail = ""
    field: str | None = None
    details: dict[str, Any] | None = None

    try:
        payload = json.loads(body.decode("utf-8", errors="replace"))
    except ValueError:
        payload = None

    if isinstance(payload, dict):
        raw_field = payload.get("field")
        if isinstance(raw_field, str) and raw_field.strip():
            field = raw_field.strip()
        raw_details = payload.get("details")
        if isinstance(raw_details, dict):
            details = raw_details

        err = payload.get("error")
        if isinstance(err, str) and err.strip():
            code = err.strip()
        elif isinstance(err, dict):
            if isinstance(err.get("code"), str) and err["code"].strip():
                code = err["code"].strip()
            if isinstance(err.get("detail"), str) and err["detail"].strip():
                detail = err["detail"].strip()
            elif isinstance(err.get("message"), str) and err["message"].strip():
                detail = err["message"].strip()
            if isinstance(err.get("details"), dict):
                details = err["details"]

        if not detail:
            for key in ("detail", "message"):
                val = payload.get(key)
                if isinstance(val, str) and val.strip():
                    detail = val.strip()
                    break

    if not code:
        code = "api_error"
    if not detail:
        detail = body.decode("utf-8", errors="replace").strip()[:256]

    return RsiboxAPIError(
        code=code,
        detail=detail,
        status=status,
        field=field,
        details=details,
        request_id=request_id,
        retry_after=retry_after,
        idempotency_key=idempotency_key,
    )
