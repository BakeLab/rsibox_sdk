import type { components } from "./schema.js";

export type GpuRatioDetails = components["schemas"]["GpuRatioDetails"];

export class ExecWaitTimeout extends Error {
  override readonly name = "ExecWaitTimeout";
  constructor(message: string) {
    super(message);
  }
}

export class QuiesceError extends Error {
  override readonly name = "QuiesceError";
  readonly idempotencyKey: string;
  constructor(message: string, idempotencyKey: string, options?: ErrorOptions) {
    super(message, options);
    this.idempotencyKey = idempotencyKey;
  }
}

export class RsiboxAPIError extends Error {
  override readonly name = "RsiboxAPIError";
  readonly status: number;
  readonly code: string;
  readonly detail: string;
  readonly field?: string;
  readonly details?: GpuRatioDetails;
  readonly requestId?: string;
  readonly retryAfterMs?: number;
  readonly idempotencyKey?: string;

  constructor(params: {
    status: number;
    code: string;
    detail: string;
    field?: string;
    details?: GpuRatioDetails;
    requestId?: string;
    retryAfterMs?: number;
    idempotencyKey?: string;
  }) {
    let msg = `${params.code} (HTTP ${params.status}): ${params.detail}`;
    if (params.field) msg += ` [field=${params.field}]`;
    if (params.requestId) msg += ` (request ID ${params.requestId})`;
    super(msg);
    this.status = params.status;
    this.code = params.code;
    this.detail = params.detail;
    this.field = params.field;
    this.details = params.details;
    this.requestId = params.requestId;
    this.retryAfterMs = params.retryAfterMs;
    this.idempotencyKey = params.idempotencyKey;
  }

  /** True only for HTTP 429, 502, or 503 responses carrying Retry-After. */
  get isRetryable(): boolean {
    return (
      this.retryAfterMs !== undefined &&
      (this.status === 429 || this.status === 502 || this.status === 503)
    );
  }
}

export function parseRetryAfterMs(header: string | null): number | undefined {
  if (!header) return undefined;
  const trimmed = header.trim();
  if (!trimmed) return undefined;
  const secs = Number(trimmed);
  if (Number.isFinite(secs) && secs >= 0) {
    return Math.round(secs * 1000);
  }
  const dateMs = Date.parse(trimmed);
  if (Number.isFinite(dateMs)) {
    return Math.max(0, dateMs - Date.now());
  }
  return undefined;
}

export async function parseAPIError(
  res: Response,
  idempotencyKey?: string,
): Promise<RsiboxAPIError> {
  const rawText = await res.text().catch(() => "");
  const retryAfterMs = parseRetryAfterMs(res.headers.get("retry-after"));
  const requestId = res.headers.get("x-request-id")?.trim() || undefined;
  let code = res.headers.get("x-bb-error-code")?.trim() || "";
  let detail = "";
  let field: string | undefined;
  let details: GpuRatioDetails | undefined;

  try {
    const parsed = JSON.parse(rawText) as Record<string, unknown>;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      if (typeof parsed.field === "string" && parsed.field.trim()) {
        field = parsed.field.trim();
      }
      if (parsed.details && typeof parsed.details === "object") {
        details = parsed.details as GpuRatioDetails;
      }
      if (typeof parsed.error === "string" && parsed.error.trim()) {
        code = parsed.error.trim();
      } else if (parsed.error && typeof parsed.error === "object" && !Array.isArray(parsed.error)) {
        const nested = parsed.error as Record<string, unknown>;
        if (typeof nested.code === "string" && nested.code.trim()) {
          code = nested.code.trim();
        }
        if (typeof nested.detail === "string" && nested.detail.trim()) {
          detail = nested.detail.trim();
        } else if (typeof nested.message === "string" && nested.message.trim()) {
          detail = nested.message.trim();
        }
        if (nested.details && typeof nested.details === "object") {
          details = nested.details as GpuRatioDetails;
        }
      }
      if (!detail) {
        if (typeof parsed.detail === "string" && parsed.detail.trim()) {
          detail = parsed.detail.trim();
        } else if (typeof parsed.message === "string" && parsed.message.trim()) {
          detail = parsed.message.trim();
        }
      }
    }
  } catch {
    // Non-JSON body
  }

  if (!code) code = "api_error";
  if (!detail) detail = rawText.trim().slice(0, 256) || res.statusText || "request failed";

  return new RsiboxAPIError({
    status: res.status,
    code,
    detail,
    field,
    details,
    requestId,
    retryAfterMs,
    idempotencyKey,
  });
}
