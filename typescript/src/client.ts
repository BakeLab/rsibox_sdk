import {
  type AuthOptions,
  DEFAULT_BASE_URL,
  IDEMPOTENCY_KEY_RE,
  isLoopbackHost,
  isValidToken,
  type ResolvedConfig,
  resolveConfig,
} from "./auth.js";
import { ExecWaitTimeout, parseAPIError, QuiesceError, RsiboxAPIError } from "./errors.js";
import {
  PortConnectionError,
  SandboxPortConnection,
  type SandboxPortConnectionOptions,
} from "./ports.js";
import type { components } from "./schema.js";
import * as snapshots from "./snapshots.js";
import type {
  CreateSnapshotRequest,
  DeleteSnapshotResponse,
  Snapshot,
  SnapshotListResponse,
  SnapshotOptions,
} from "./snapshots.js";
import * as volumes from "./volumes.js";
import type {
  CreateVolumeRequest,
  DeleteVolumeResponse,
  DownloadVolumeFileOptions,
  ResizeVolumeRequest,
  UploadVolumeFileChunkedOptions,
  UploadVolumeFileOptions,
  Volume,
  VolumeFileListResponse,
  VolumeFileWriteResponse,
  VolumeListResponse,
  VolumeTransport,
} from "./volumes.js";

export type AcceleratorClass = components["schemas"]["AcceleratorClass"];
export type AcceleratorRequest = components["schemas"]["AcceleratorRequest"];
export type AvailableAcceleratorArchOffer = components["schemas"]["AvailableAcceleratorArchOffer"];
export type AvailableGpuOffer = components["schemas"]["AvailableGpuOffer"];
export type ComputeHealthResponse = components["schemas"]["ComputeHealthResponse"];
export type CreateSandboxRequest = components["schemas"]["CreateSandboxRequest"];
export type SandboxSpecRequest = components["schemas"]["SandboxSpecRequest"];
export type SandboxResponse = components["schemas"]["SandboxResponse"];
export type SandboxListResponse = components["schemas"]["SandboxListResponse"];
export type SandboxRuntime = components["schemas"]["SandboxRuntime"];
export type SandboxNetworkMode = components["schemas"]["SandboxNetworkMode"];
export type SandboxNetworkRequest = components["schemas"]["SandboxNetworkRequest"];
export type SandboxNetworkResponse = components["schemas"]["SandboxNetworkResponse"];
export type ExtendSandboxRequest = components["schemas"]["ExtendSandboxRequest"];
export type SandboxStopResponse = components["schemas"]["SandboxStopResponse"];
export type SandboxExposedPort = components["schemas"]["SandboxExposedPort"];
export type SandboxExposedPortProtocol = components["schemas"]["SandboxExposedPortProtocol"];
export type SetSandboxExposedPortsRequest = components["schemas"]["SetSandboxExposedPortsRequest"];
export type OkResponse = components["schemas"]["OkResponse"];
export type P2PICEServer = components["schemas"]["P2PICEServer"];
export type P2PICEDescription = components["schemas"]["P2PICEDescription"];
export type P2PSessionResponse = components["schemas"]["P2PSessionResponse"];
export type P2PSessionConnectRequest = components["schemas"]["P2PSessionConnectRequest"];
export type P2PSessionRenewRequest = components["schemas"]["P2PSessionRenewRequest"];
export type P2PSessionRenewResponse = components["schemas"]["P2PSessionRenewResponse"];
export type SandboxGPUStatus = components["schemas"]["SandboxGPUStatus"];
export type SandboxLifecycleEventsResponse = components["schemas"]["SandboxLifecycleEventsResponse"];
export type ExecSandboxRequest = components["schemas"]["ExecSandboxRequest"];
export type ExecCreatedResponse = components["schemas"]["ExecCreatedResponse"];
export type ExecState = components["schemas"]["ExecState"];
export type ExecResponse = components["schemas"]["ExecResponse"];
export type ExecOutputResponse = components["schemas"]["ExecOutputResponse"];
export type FilePutResponse = components["schemas"]["FilePutResponse"];
export type FileDownloadReceipt = components["schemas"]["FileDownloadReceipt"];
export type DirectFileTransferRequest = components["schemas"]["DirectFileTransferRequest"];
export type DirectFileTransferResponse = components["schemas"]["DirectFileTransferResponse"];
export type PortConnectionRequest = components["schemas"]["PortConnectionRequest"];
export type PortConnectionResponse = components["schemas"]["PortConnectionResponse"];
export type MeResponse = components["schemas"]["MeResponse"];
export type ProjectGPUOffers = components["schemas"]["ProjectGPUOffers"];
export type ProjectListResponse = components["schemas"]["ProjectListResponse"];
export type ProjectOffersResponse = components["schemas"]["ProjectOffersResponse"];
export type PriceListResponse = components["schemas"]["PriceListResponse"];
export type HardwareListResponse = components["schemas"]["HardwareListResponse"];
export type CreditsResponse = components["schemas"]["CreditsResponse"];
export type CreateNodeEnrollTicketRequest = components["schemas"]["CreateNodeEnrollTicketRequest"];
export type NodeEnrollTicketResponse = components["schemas"]["NodeEnrollTicketResponse"];
export type EnrolledNode = components["schemas"]["EnrolledNode"];
export type EnrolledNodeListResponse = components["schemas"]["EnrolledNodeListResponse"];
export type SetNodeProjectsRequest = components["schemas"]["SetNodeProjectsRequest"];
export type SetNodeProjectsResponse = components["schemas"]["SetNodeProjectsResponse"];
export type UnenrollNodeResponse = components["schemas"]["UnenrollNodeResponse"];
export type DatasetSourceType = components["schemas"]["DatasetSourceType"];
export type DatasetVisibility = components["schemas"]["DatasetVisibility"];
export type DatasetStatus = components["schemas"]["DatasetStatus"];
export type DatasetImportJobStatus = components["schemas"]["DatasetImportJobStatus"];
export type Dataset = components["schemas"]["Dataset"];
export type DatasetVersion = components["schemas"]["DatasetVersion"];
export type DatasetImportJob = components["schemas"]["DatasetImportJob"];
export type DatasetStorage = components["schemas"]["DatasetStorage"];
export type ImportDatasetRequest = components["schemas"]["ImportDatasetRequest"];
export type ImportDatasetResponse = components["schemas"]["ImportDatasetResponse"];
export type DatasetListResponse = components["schemas"]["DatasetListResponse"];
export type DatasetDetailResponse = components["schemas"]["DatasetDetailResponse"];
export type DeleteDatasetResponse = components["schemas"]["DeleteDatasetResponse"];

export interface SetNodeProjectsOptions {
  org?: string;
  region?: string | null;
  revision?: number;
}

export interface RsiboxClientOptions extends AuthOptions {
  timeoutMs?: number;
  maxRetries?: number;
  fetch?: typeof globalThis.fetch;
  now?: () => number;
}

export interface RunCommandResult {
  execId: string;
  runId: string;
  state: string;
  exitCode: number | null;
  oomKilled: boolean | null;
  stdout: string;
  stderr: string;
}

export interface DownloadFileResult {
  data: Uint8Array;
  size: number;
  sha256: string;
}

export const SDK_VERSION = "1.8.1";

const USER_AGENT = `rsibox-ts/${SDK_VERSION}`;
const TERMINAL_SANDBOX_STATES = new Set(["failed", "terminated"]);
const TERMINAL_EXEC_STATES = new Set<components["schemas"]["ExecState"]>(["done", "failed", "cancelled"]);
const MAX_RETRY_WAIT_MS = 25_000;
const DIRECT_UPLOAD_MIN_BYTES = 64 * 1024;
const MAX_DIRECT_UNAVAILABLE = 256;
const DIRECT_UNAVAILABLE_TTL_MS = 60_000;
const CACHEABLE_DIRECT_UNAVAILABLE_REASONS = new Set([
  "node_no_direct_file",
  "invalid_tunnel_domain",
]);
const ARCH_X86_HOSTS = ["geo.mirror.pkgbuild.com", "archive.archlinux.org"];
const ARCH_ARM_HOSTS = ["mirror.archlinuxarm.org", "*.mirror.archlinuxarm.org"];
const SANDBOX_ID_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/;
const SESSION_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;

function validateSandboxId(sandboxId: string): string {
  if (!SANDBOX_ID_RE.test(sandboxId)) {
    throw new Error("sandboxId must be a canonical sandbox ID");
  }
  return encodeURIComponent(sandboxId);
}

function validateSessionId(sessionId: string): string {
  if (!SESSION_ID_RE.test(sessionId)) {
    throw new Error("sessionId must be a canonical P2P session ID");
  }
  return encodeURIComponent(sessionId);
}

function randomHex(bytes: number): string {
  const arr = new Uint8Array(bytes);
  globalThis.crypto.getRandomValues(arr);
  return Array.from(arr, (b) => b.toString(16).padStart(2, "0")).join("");
}

function validateIdempotencyKey(key?: string): string {
  if (key === undefined) return `rsibox-${randomHex(16)}`;
  if (!IDEMPOTENCY_KEY_RE.test(key)) throw new Error("invalid Idempotency-Key");
  return key;
}

function validExecutionIds(value: ExecCreatedResponse): boolean {
  return (
    typeof value?.exec_id === "string" && value.exec_id.length > 0 &&
    typeof value.run_id === "string" && value.run_id.length > 0
  );
}

function inlineOutput(created: ExecCreatedResponse): ExecOutputResponse | undefined {
  const { exec, stdout, stderr, output_complete } = created;
  if ([exec, stdout, stderr, output_complete].every((v) => v === undefined)) return;
  if (!exec || !stdout || !stderr || output_complete === undefined) {
    throw new Error("server returned a partial inline output page");
  }
  return { exec, stdout, stderr, output_complete };
}

function validateLogPage(stream: "stdout" | "stderr", page: components["schemas"]["LogPage"], since: number) {
  if (!Array.isArray(page?.segments) || page.segments.some((seg) => typeof seg?.data !== "string")) {
    throw new Error(`invalid ${stream} log segments`);
  }
  if (
    !Number.isSafeInteger(page.next_since) ||
    page.next_since < since ||
    (page.segments.length > 0 && page.next_since === since)
  ) {
    throw new Error(`${stream} log cursor did not advance`);
  }
}

function validateDirectTransferUrl(rawUrl: string, baseUrl: string): string | null {
  const trimmed = rawUrl.trim();
  if (!trimmed) return null;
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }
  if (!parsed.host || parsed.username || parsed.password || parsed.hash) {
    return null;
  }
  if (parsed.protocol === "https:") {
    return trimmed;
  }
  if (parsed.protocol === "http:" && baseUrl.startsWith("http://") && isLoopbackHost(parsed.hostname)) {
    return trimmed;
  }
  return null;
}

function normalizeGuestPath(raw: string): string {
  if (!raw || raw.length > 4096 || /[\0\r\n]/.test(raw) || raw.startsWith("\\") || raw[1] === ":") {
    throw new Error("guest file path must be a relative Unix path such as tmp/file");
  }
  const normalized = raw.replace(/^\/+/, "");
  if (!normalized || normalized.endsWith("/") || normalized.endsWith("\\")) {
    throw new Error("guest file path must name a file, not a directory");
  }
  const segments = normalized.split("/");
  let depth = 0;
  for (const seg of segments) {
    if (seg === "..") {
      if (--depth < 0) throw new Error("guest file path escapes the guest root");
    } else if (seg && seg !== ".") {
      depth++;
    }
  }
  const last = segments[segments.length - 1];
  if (depth === 0 || last === "." || last === "..") {
    throw new Error("guest file path must name a file, not a directory");
  }
  return normalized;
}

async function sha256Hex(data: Uint8Array): Promise<string> {
  const copy = new Uint8Array(data.byteLength);
  copy.set(data);
  const digest = await globalThis.crypto.subtle.digest("SHA-256", copy);
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

function parseBoundary(contentType: string): string {
  const match =
    /^multipart\/mixed\s*;\s*boundary=(?:"([A-Za-z0-9'()+_,./:=?-]{1,70})"|([A-Za-z0-9'()+_,./:=?-]{1,70}))\s*$/i.exec(
      contentType.trim(),
    );
  const boundary = match?.[1] ?? match?.[2];
  if (!boundary) {
    throw new Error(`unsupported download content type "${contentType}": multipart/mixed required`);
  }
  return boundary;
}

function indexOfBytes(haystack: Uint8Array, needle: Uint8Array): number {
  if (needle.length === 0 || haystack.length < needle.length) return -1;
  outer: for (let i = 0; i <= haystack.length - needle.length; i++) {
    for (let j = 0; j < needle.length; j++) {
      if (haystack[i + j] !== needle[j]) continue outer;
    }
    return i;
  }
  return -1;
}

function concatBytes(a: Uint8Array, b: Uint8Array): Uint8Array {
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

function parsePartHeaders(raw: Uint8Array): Record<string, string> {
  const text = new TextDecoder("latin1").decode(raw);
  const headers: Record<string, string> = {};
  for (const line of text.split("\r\n")) {
    if (!line) continue;
    const idx = line.indexOf(":");
    if (idx < 1) throw new Error("malformed multipart header");
    headers[line.slice(0, idx).trim().toLowerCase()] = line.slice(idx + 1).trim();
  }
  return headers;
}

interface IncrementalSha256 {
  update(chunk: Uint8Array): void;
  digestHex(): Promise<string>;
}

async function createIncrementalSha256(): Promise<IncrementalSha256> {
  if (typeof process !== "undefined" && process.versions?.node) {
    const crypto = await import("node:crypto");
    const h = crypto.createHash("sha256");
    return {
      update(chunk: Uint8Array) {
        h.update(chunk);
      },
      async digestHex() {
        return h.digest("hex");
      },
    };
  }
  const chunks: Uint8Array[] = [];
  let total = 0;
  return {
    update(chunk: Uint8Array) {
      chunks.push(chunk);
      total += chunk.length;
    },
    async digestHex() {
      const merged = new Uint8Array(total);
      let off = 0;
      for (const c of chunks) {
        merged.set(c, off);
        off += c.length;
      }
      return sha256Hex(merged);
    },
  };
}

async function parseMultipartDownload(
  body: ReadableStream<Uint8Array>,
  boundary: string,
  onChunk?: (chunk: Uint8Array) => void | Promise<void>,
): Promise<DownloadFileResult> {
  const enc = new TextEncoder();
  const openDelim = enc.encode(`--${boundary}\r\n`);
  const nextDelim = enc.encode(`\r\n--${boundary}`);
  const headerSep = enc.encode("\r\n\r\n");

  const reader = body.getReader();
  let buf: Uint8Array = new Uint8Array(0);
  let eof = false;

  async function readMore(minBytes: number): Promise<boolean> {
    while (!eof && buf.length < minBytes) {
      const { value, done } = await reader.read();
      if (done) {
        eof = true;
        break;
      }
      if (value && value.length > 0) {
        buf = concatBytes(buf, value);
      }
    }
    return buf.length >= minBytes;
  }

  async function readUntil(needle: Uint8Array, maxSize: number): Promise<Uint8Array> {
    while (true) {
      const idx = indexOfBytes(buf, needle);
      if (idx !== -1) {
        const out = buf.slice(0, idx);
        buf = buf.slice(idx + needle.length);
        return out;
      }
      if (buf.length > maxSize) throw new Error("multipart section exceeded maximum size");
      if (eof || !(await readMore(buf.length + 1))) {
        throw new Error("incomplete multipart download stream");
      }
    }
  }

  async function expectPartHeader(expectedMedia: string): Promise<void> {
    const rawHeaders = await readUntil(headerSep, 8192);
    const headers = parsePartHeaders(rawHeaders);
    const media = (headers["content-type"] ?? "").split(";", 1)[0]?.trim().toLowerCase();
    if (media !== expectedMedia || headers["content-transfer-encoding"]) {
      throw new Error(`invalid download ${expectedMedia} part`);
    }
  }

  try {
    await readMore(openDelim.length);
    if (indexOfBytes(buf.subarray(0, openDelim.length), openDelim) !== 0) {
      throw new Error("missing opening multipart boundary");
    }
    buf = buf.slice(openDelim.length);

    await expectPartHeader("application/octet-stream");
    const hasher = await createIncrementalSha256();
    const collected: Uint8Array[] = [];
    let written = 0;

    async function emit(piece: Uint8Array): Promise<void> {
      if (piece.length === 0) return;
      hasher.update(piece);
      written += piece.length;
      if (onChunk) {
        await onChunk(piece);
      } else {
        collected.push(piece);
      }
    }

    while (true) {
      const idx = indexOfBytes(buf, nextDelim);
      if (idx !== -1) {
        await emit(buf.slice(0, idx));
        buf = buf.slice(idx + nextDelim.length);
        break;
      }
      if (buf.length > nextDelim.length) {
        const flushLen = buf.length - nextDelim.length;
        await emit(buf.slice(0, flushLen));
        buf = buf.slice(flushLen);
      }
      if (eof || !(await readMore(buf.length + 1))) {
        throw new Error("incomplete download: truncated before receipt boundary");
      }
    }

    await readMore(2);
    if (buf[0] !== 0x0d || buf[1] !== 0x0a) {
      throw new Error("missing receipt part after download bytes");
    }
    buf = buf.slice(2);

    await expectPartHeader("application/json");
    const receiptBytes = await readUntil(nextDelim, 1024);
    if (receiptBytes.length > 1024) throw new Error("download receipt is too large");

    await readMore(2);
    if (buf[0] !== 0x2d || buf[1] !== 0x2d) {
      throw new Error("unexpected part after download receipt");
    }

    // Drain to transport EOF so late disconnects fail the download.
    while (!eof) {
      const { done } = await reader.read();
      if (done) eof = true;
    }

    let receipt: { size?: unknown; sha256?: unknown };
    try {
      receipt = JSON.parse(new TextDecoder("utf-8").decode(receiptBytes)) as {
        size?: unknown;
        sha256?: unknown;
      };
    } catch {
      throw new Error("invalid JSON download receipt");
    }

    const digest = await hasher.digestHex();
    if (
      typeof receipt.size !== "number" ||
      !Number.isSafeInteger(receipt.size) ||
      typeof receipt.sha256 !== "string" ||
      receipt.size !== written ||
      receipt.sha256.toLowerCase() !== digest
    ) {
      throw new Error("download size or SHA-256 receipt missing or invalid");
    }

    let data: Uint8Array;
    if (onChunk) {
      data = new Uint8Array(0);
    } else {
      data = new Uint8Array(written);
      let off = 0;
      for (const c of collected) {
        data.set(c, off);
        off += c.length;
      }
    }
    return { data, size: written, sha256: digest };
  } finally {
    if (!eof) {
      await reader.cancel().catch(() => {});
    }
    reader.releaseLock();
  }
}

async function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (ms <= 0) return;
  await new Promise<void>((resolve, reject) => {
    if (signal?.aborted) {
      reject(signal.reason ?? new Error("aborted"));
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason ?? new Error("aborted"));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export class RsiboxClient {
  private readonly options: RsiboxClientOptions;
  private readonly fetchImpl: typeof globalThis.fetch;
  private readonly timeoutMs: number;
  private readonly maxRetries: number;
  private readonly now: () => number;
  private readonly directUnavailable = new Map<string, number>();
  private readonly portConnections = new Set<SandboxPortConnection>();
  private closed = false;
  private configPromise: Promise<ResolvedConfig> | null = null;

  constructor(options: RsiboxClientOptions = {}) {
    const timeoutMs = options.timeoutMs ?? 30_000;
    if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
      throw new RangeError("timeoutMs must be a finite positive number");
    }
    const maxRetries = options.maxRetries ?? 5;
    if (!Number.isInteger(maxRetries) || maxRetries < 0) {
      throw new RangeError("maxRetries must be a non-negative integer");
    }
    this.options = options;
    this.fetchImpl = options.fetch ?? globalThis.fetch;
    this.timeoutMs = timeoutMs;
    this.maxRetries = maxRetries;
    this.now = options.now ?? Date.now;
  }

  private ensureOpen(): void {
    if (this.closed) {
      throw new Error("RsiboxClient is closed");
    }
  }

  private getConfig(): Promise<ResolvedConfig> {
    if (!this.configPromise) {
      const pending = resolveConfig(this.options).catch((err: unknown) => {
        if (this.configPromise === pending) {
          this.configPromise = null;
        }
        throw err;
      });
      this.configPromise = pending;
    }
    return this.configPromise;
  }

  private buildUrl(
    baseUrl: string,
    path: string,
    query?: Record<string, string | number | boolean | string[] | undefined>,
  ): string {
    if (!query) return `${baseUrl}${path}`;
    const sp = new URLSearchParams();
    for (const [k, v] of Object.entries(query)) {
      if (v === undefined) continue;
      if (Array.isArray(v)) {
        for (const item of v) sp.append(k, item);
      } else {
        sp.append(k, String(v));
      }
    }
    const qs = sp.toString();
    return qs ? `${baseUrl}${path}?${qs}` : `${baseUrl}${path}`;
  }

  private combineSignals(timeoutMs: number, signal?: AbortSignal): AbortSignal {
    if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
      throw new RangeError("timeoutMs must be a finite positive number");
    }
    const timeout = AbortSignal.timeout(Math.ceil(timeoutMs));
    return signal ? AbortSignal.any([signal, timeout]) : timeout;
  }

  async usesWorkloadIdentity(): Promise<boolean> {
    const cfg = await this.getConfig();
    return cfg.workload !== undefined;
  }

  private async resolveBearerToken(cfg: ResolvedConfig, path: string): Promise<string> {
    if (cfg.workload) {
      return cfg.workload.authorizeUrl(cfg.baseUrl, path, DEFAULT_BASE_URL);
    }
    return cfg.token;
  }

  private volumeTransport(): VolumeTransport {
    return {
      requestJson: (method, path, opts) => this.requestJson(method, path, opts),
      resolveProject: async (explicit?: string) => {
        const trimmed = explicit?.trim();
        if (trimmed) return trimmed;
        const cfg = await this.getConfig();
        return cfg.project;
      },
      rawRequest: async (method, path, opts) => {
        this.ensureOpen();
        const cfg = await this.getConfig();
        const token = await this.resolveBearerToken(cfg, path);
        const url = this.buildUrl(cfg.baseUrl, path, opts.query);
        const headers: Record<string, string> = {
          Authorization: `Bearer ${token}`,
          "User-Agent": USER_AGENT,
          ...opts.headers,
        };
        return this.fetchImpl(url, {
          method,
          headers,
          body: opts.body,
          redirect: "error",
          signal: opts.signal,
        });
      },
    };
  }

  private async requestJson<T>(
    method: string,
    path: string,
    opts: {
      compute: boolean;
      query?: Record<string, string | number | boolean | string[] | undefined>;
      body?: unknown;
      idempotencyKey?: string;
      timeoutMs?: number;
      signal?: AbortSignal;
      retry?: boolean;
    },
  ): Promise<T> {
    this.ensureOpen();
    const cfg = await this.getConfig();
    const url = this.buildUrl(cfg.baseUrl, path, opts.query);
    let payload: string | undefined;
    if (opts.body !== undefined) {
      payload = JSON.stringify(opts.body);
    }

    const attempts = opts.retry === false ? 0 : this.maxRetries;
    for (let attempt = 0; attempt <= attempts; attempt++) {
      const token = await this.resolveBearerToken(cfg, path);
      const headers: Record<string, string> = {
        Authorization: `Bearer ${token}`,
        Accept: "application/json",
        "User-Agent": USER_AGENT,
      };
      if (opts.compute && cfg.project) {
        headers["X-Breadboard-Project"] = cfg.project;
      }
      if (opts.idempotencyKey) {
        headers["Idempotency-Key"] = opts.idempotencyKey;
      }
      if (payload !== undefined) {
        headers["Content-Type"] = "application/json";
      }
      const res = await this.fetchImpl(url, {
        method,
        headers,
        body: payload,
        redirect: "error",
        signal: this.combineSignals(opts.timeoutMs ?? this.timeoutMs, opts.signal),
      });
      if (res.ok) {
        if (res.status === 204) return undefined as T;
        return (await res.json()) as T;
      }
      const err = await parseAPIError(res, opts.idempotencyKey);
      if (err.isRetryable && attempt < attempts) {
        const delay = Math.min(err.retryAfterMs ?? 0, MAX_RETRY_WAIT_MS);
        await sleep(delay, opts.signal);
        continue;
      }
      throw err;
    }
    throw new Error("unreachable retry exhaustion");
  }

  // ── Compute (/compute/*) ─────────────────────────────────────────────────

  computeHealth(signal?: AbortSignal): Promise<ComputeHealthResponse> {
    return this.requestJson("GET", "/compute/healthz", { compute: true, signal });
  }

  async createSandbox(
    req: CreateSandboxRequest,
    opts?: { idempotencyKey?: string; signal?: AbortSignal },
  ): Promise<SandboxResponse> {
    const idempotencyKey = validateIdempotencyKey(opts?.idempotencyKey);
    const box = await this.requestJson<SandboxResponse>("POST", "/compute/v1/sandboxes", {
      compute: true,
      body: req,
      idempotencyKey,
      signal: opts?.signal,
    });
    if (box?.id) this.forgetDirectUnavailable(box.id);
    return box;
  }

  getSandboxByCreateKey(key: string, signal?: AbortSignal): Promise<SandboxResponse> {
    return this.requestJson("GET", "/compute/v1/sandboxes/by-create-key", {
      compute: true,
      query: { key },
      signal,
    });
  }

  listSandboxes(
    params?: {
      limit?: number;
      cursor?: string;
      state?: string[];
      runtime?: SandboxRuntime;
    },
    signal?: AbortSignal,
  ): Promise<SandboxListResponse> {
    return this.requestJson("GET", "/compute/v1/sandboxes", {
      compute: true,
      query: params,
      signal,
    });
  }

  getSandbox(sandboxId: string, signal?: AbortSignal): Promise<SandboxResponse> {
    return this.requestJson("GET", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}`, {
      compute: true,
      signal,
    });
  }

  async waitSandbox(
    sandboxId: string,
    state: string | { untilState: "running" },
    waitS = 25,
    signal?: AbortSignal,
  ): Promise<SandboxResponse> {
    if (typeof state === "string" ? !state : state?.untilState !== "running") {
      throw new Error("specify a non-empty while_state or { untilState: 'running' }");
    }
    const box = await this.requestJson<SandboxResponse>(
      "GET",
      `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/wait`,
      {
        compute: true,
        query: typeof state === "string"
          ? { while_state: state, wait_s: waitS }
          : { until_state: state.untilState, wait_s: waitS },
        timeoutMs: Math.max(this.timeoutMs, (waitS + 15) * 1000),
        signal,
      },
    );
    this.forgetDirectUnavailable(sandboxId);
    return box;
  }

  getSandboxGPUStatus(sandboxId: string, signal?: AbortSignal): Promise<SandboxGPUStatus> {
    return this.requestJson("GET", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/gpu`, {
      compute: true,
      signal,
    });
  }

  getSandboxEvents(
    sandboxId: string,
    params?: { afterSeq?: number; waitS?: number },
    signal?: AbortSignal,
  ): Promise<SandboxLifecycleEventsResponse> {
    const waitS = params?.waitS ?? 0;
    return this.requestJson("GET", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/events`, {
      compute: true,
      query: { after_seq: params?.afterSeq ?? 0, wait_s: waitS },
      timeoutMs: Math.max(this.timeoutMs, (waitS + 15) * 1000),
      signal,
    });
  }

  setSandboxNetwork(
    sandboxId: string,
    req: SandboxNetworkRequest,
    waitS = 0,
    signal?: AbortSignal,
  ): Promise<SandboxNetworkResponse> {
    return this.requestJson("POST", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/network`, {
      compute: true,
      query: { wait_s: waitS },
      body: req,
      timeoutMs: Math.max(this.timeoutMs, (waitS + 15) * 1000),
      signal,
    });
  }

  extendSandbox(
    sandboxId: string,
    req: ExtendSandboxRequest,
    opts?: { idempotencyKey?: string; signal?: AbortSignal },
  ): Promise<SandboxResponse> {
    const sid = snapshots.validatePathSegment(sandboxId, "sandbox_id");
    const duration = typeof req?.duration === "string" ? req.duration.trim() : "";
    if (!duration) {
      throw new Error("duration is required");
    }
    if (
      req.expected_expires_ms !== undefined &&
      (!Number.isSafeInteger(req.expected_expires_ms) || req.expected_expires_ms <= 0)
    ) {
      throw new Error("expected_expires_ms must be a positive Unix timestamp in milliseconds");
    }
    const idempotencyKey = validateIdempotencyKey(opts?.idempotencyKey);
    const body: ExtendSandboxRequest =
      req.expected_expires_ms !== undefined
        ? { duration, expected_expires_ms: req.expected_expires_ms }
        : { duration };
    return this.requestJson("POST", `/compute/v1/sandboxes/${sid}/extend`, {
      compute: true,
      body,
      idempotencyKey,
      signal: opts?.signal,
    });
  }

  stopSandbox(sandboxId: string, signal?: AbortSignal): Promise<SandboxStopResponse> {
    this.forgetDirectUnavailable(sandboxId);
    return this.requestJson("POST", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/stop`, {
      compute: true,
      body: {},
      signal,
    });
  }

  /** Gracefully power off a sandbox while retaining its disk for snapshots. */
  poweroffSandbox(sandboxId: string, signal?: AbortSignal): Promise<SandboxResponse> {
    const sid = snapshots.validatePathSegment(sandboxId, "sandbox_id");
    this.forgetDirectUnavailable(sandboxId);
    return this.requestJson<SandboxResponse>("POST", `/compute/v1/sandboxes/${sid}/poweroff`, {
      compute: true,
      body: {},
      signal,
    });
  }

  /** Stop managed workloads without resetting the VM or its disk. Retry with the same key. */
  async quiesceSandbox(
    sandboxId: string,
    opts?: { idempotencyKey?: string; signal?: AbortSignal },
  ): Promise<ExecResponse> {
    const idempotencyKey = validateIdempotencyKey(opts?.idempotencyKey);
    let execution: ExecResponse;
    try {
      execution = await this.requestJson<ExecResponse>(
        "POST",
        `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/quiesce`,
        { compute: true, idempotencyKey, signal: opts?.signal },
      );
    } catch (cause) {
      if (cause instanceof RsiboxAPIError || opts?.signal?.aborted) throw cause;
      throw new QuiesceError("sandbox quiesce outcome is unknown", idempotencyKey, { cause });
    }
    if (
      !validExecutionIds(execution) ||
      execution.sandbox_id !== sandboxId ||
      execution.state !== "done" ||
      execution.exit_code !== 0 ||
      (execution.oom_killed !== false && execution.oom_killed !== null)
    ) {
      throw new QuiesceError("server did not confirm sandbox quiesce", idempotencyKey);
    }
    return execution;
  }

  execSandbox(
    sandboxId: string,
    req: ExecSandboxRequest,
    opts?: { idempotencyKey?: string; waitS?: number; signal?: AbortSignal },
  ): Promise<ExecCreatedResponse> {
    const waitS = opts?.waitS ?? 0;
    if (!Number.isFinite(waitS) || waitS < 0 || waitS > 25) {
      throw new Error("waitS must be between 0 and 25");
    }
    const idempotencyKey = validateIdempotencyKey(opts?.idempotencyKey);
    return this.requestJson("POST", `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/exec`, {
      compute: true,
      query: waitS ? { wait_s: waitS } : undefined,
      timeoutMs: waitS ? Math.max(this.timeoutMs, (waitS + 15) * 1000) : undefined,
      body: req,
      idempotencyKey,
      signal: opts?.signal,
    });
  }

  getExec(execId: string, waitS = 0, signal?: AbortSignal): Promise<ExecResponse> {
    return this.requestJson("GET", `/compute/v1/execs/${encodeURIComponent(execId)}`, {
      compute: true,
      query: { wait_s: waitS },
      timeoutMs: Math.max(this.timeoutMs, (waitS + 15) * 1000),
      signal,
    });
  }

  getExecOutput(
    execId: string,
    params?: { stdoutSince?: number; stderrSince?: number; waitS?: number },
    signal?: AbortSignal,
  ): Promise<ExecOutputResponse> {
    const waitS = params?.waitS ?? 0;
    return this.requestJson("GET", `/compute/v1/execs/${encodeURIComponent(execId)}/output`, {
      compute: true,
      query: {
        stdout_since: params?.stdoutSince ?? 0,
        stderr_since: params?.stderrSince ?? 0,
        wait_s: waitS,
      },
      timeoutMs: Math.max(this.timeoutMs, (waitS + 15) * 1000),
      signal,
    });
  }

  createSandboxPortConnection(
    sandboxId: string,
    port: number,
    opts?: { token?: string; timeoutMs?: number; signal?: AbortSignal },
  ): Promise<PortConnectionResponse> {
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      throw new RangeError("port must be an integer from 1 to 65535");
    }
    const sid = validateSandboxId(sandboxId);
    const body: PortConnectionRequest =
      opts?.token !== undefined ? { port, token: opts.token } : { port };
    return this.requestJson<PortConnectionResponse>(
      "POST",
      `/compute/v1/sandboxes/${sid}/port-connections`,
      {
        compute: true,
        body,
        timeoutMs: opts?.timeoutMs,
        signal: opts?.signal,
        retry: false,
      },
    );
  }

  setSandboxExposedPorts(
    sandboxId: string,
    ports: SandboxExposedPort[],
    signal?: AbortSignal,
  ): Promise<SandboxResponse> {
    const sid = validateSandboxId(sandboxId);
    const body: SetSandboxExposedPortsRequest = { ports };
    return this.requestJson<SandboxResponse>("PUT", `/compute/v1/sandboxes/${sid}/exposed-ports`, {
      compute: true,
      body,
      signal,
    });
  }

  createSandboxP2PSession(
    sandboxId: string,
    opts?: { timeoutMs?: number; signal?: AbortSignal },
  ): Promise<P2PSessionResponse> {
    const sid = validateSandboxId(sandboxId);
    return this.requestJson<P2PSessionResponse>(
      "POST",
      `/compute/v1/sandboxes/${sid}/p2p-sessions`,
      {
        compute: true,
        body: {},
        timeoutMs: opts?.timeoutMs ?? Math.max(this.timeoutMs, 25_000),
        signal: opts?.signal,
        retry: false,
      },
    );
  }

  connectSandboxP2PSession(
    sandboxId: string,
    sessionId: string,
    clientIce: P2PICEDescription,
    opts?: { timeoutMs?: number; signal?: AbortSignal },
  ): Promise<OkResponse> {
    const sid = validateSandboxId(sandboxId);
    const sessId = validateSessionId(sessionId);
    const body: P2PSessionConnectRequest = { client_ice: clientIce };
    return this.requestJson<OkResponse>(
      "POST",
      `/compute/v1/sandboxes/${sid}/p2p-sessions/${sessId}/connect`,
      {
        compute: true,
        body,
        timeoutMs: opts?.timeoutMs,
        signal: opts?.signal,
        retry: false,
      },
    );
  }

  renewSandboxP2PSession(
    sandboxId: string,
    sessionId: string,
    renewToken: string,
    opts?: { timeoutMs?: number; signal?: AbortSignal },
  ): Promise<P2PSessionRenewResponse> {
    const sid = validateSandboxId(sandboxId);
    const sessId = validateSessionId(sessionId);
    if (!isValidToken(renewToken)) {
      throw new Error("renewToken must be a valid opaque renewal token");
    }
    const body: P2PSessionRenewRequest = { token: renewToken };
    return this.requestJson<P2PSessionRenewResponse>(
      "POST",
      `/compute/v1/sandboxes/${sid}/p2p-sessions/${sessId}/renew`,
      {
        compute: true,
        body,
        timeoutMs: opts?.timeoutMs,
        signal: opts?.signal,
        retry: false,
      },
    );
  }

  async connectSandboxPort(
    sandboxId: string,
    port: number,
    opts?: Omit<SandboxPortConnectionOptions, "renewTicket">,
  ): Promise<SandboxPortConnection> {
    this.ensureOpen();
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      throw new RangeError("port must be an integer from 1 to 65535");
    }
    validateSandboxId(sandboxId);
    const connectTimeoutMs = opts?.connectTimeoutMs ?? 10_000;
    const connection = new SandboxPortConnection(
      (signal) =>
        this.createSandboxPortConnection(sandboxId, port, {
          timeoutMs: connectTimeoutMs,
          signal,
        }),
      `${sandboxId}:${port}`,
      {
        connectTimeoutMs,
        localPort: opts?.localPort,
        renewTicket: (previous, signal) =>
          this.createSandboxPortConnection(sandboxId, port, {
            token: previous.renew_token,
            timeoutMs: connectTimeoutMs,
            signal,
          }),
        onClose: () => {
          this.portConnections.delete(connection);
        },
      },
    );
    this.portConnections.add(connection);
    try {
      await connection.start();
    } catch (err) {
      this.portConnections.delete(connection);
      await connection.close();
      throw err;
    }
    return connection;
  }

  async close(): Promise<void> {
    this.closed = true;
    const active = Array.from(this.portConnections);
    this.portConnections.clear();
    await Promise.allSettled(active.map((conn) => conn.close()));
  }

  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }

  createSandboxDirectFileTransfer(
    sandboxId: string,
    req: DirectFileTransferRequest,
    signal?: AbortSignal,
  ): Promise<DirectFileTransferResponse> {
    return this.requestJson(
      "POST",
      `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/files/direct-transfer`,
      {
        compute: true,
        body: req,
        signal,
      },
    );
  }

  private isDirectUnavailable(sandboxId: string): boolean {
    const expiresAt = this.directUnavailable.get(sandboxId);
    if (expiresAt === undefined) return false;
    if (this.now() >= expiresAt) {
      this.directUnavailable.delete(sandboxId);
      return false;
    }
    return true;
  }

  private disableDirectTransfer(sandboxId: string): void {
    const now = this.now();
    for (const [sid, exp] of this.directUnavailable) {
      if (now >= exp) this.directUnavailable.delete(sid);
    }
    this.directUnavailable.delete(sandboxId);
    if (this.directUnavailable.size >= MAX_DIRECT_UNAVAILABLE) {
      const oldest = this.directUnavailable.keys().next().value;
      if (oldest !== undefined) this.directUnavailable.delete(oldest);
    }
    this.directUnavailable.set(sandboxId, now + DIRECT_UNAVAILABLE_TTL_MS);
  }

  private forgetDirectUnavailable(sandboxId: string): void {
    this.directUnavailable.delete(sandboxId);
  }

  private async tryDirectFileTransfer(
    sandboxId: string,
    req: DirectFileTransferRequest,
    baseUrl: string,
    signal?: AbortSignal,
  ): Promise<{ url: string; token: string } | null> {
    if (this.isDirectUnavailable(sandboxId)) return null;
    let ticket: DirectFileTransferResponse;
    try {
      ticket = await this.createSandboxDirectFileTransfer(sandboxId, req, signal);
    } catch (err: unknown) {
      if (
        err instanceof RsiboxAPIError &&
        (err.status === 404 || err.status === 405 || err.status === 501)
      ) {
        return null;
      }
      throw err;
    }

    if (ticket.available === false) {
      if (
        typeof ticket.reason === "string" &&
        CACHEABLE_DIRECT_UNAVAILABLE_REASONS.has(ticket.reason)
      ) {
        this.disableDirectTransfer(sandboxId);
      }
      return null;
    }
    if (ticket.available !== true || !ticket.url || !ticket.token) {
      return null;
    }
    this.forgetDirectUnavailable(sandboxId);
    if (!isValidToken(ticket.token)) {
      return null;
    }
    if (ticket.method && ticket.method.toUpperCase() !== req.op.toUpperCase()) {
      return null;
    }
    const validUrl = validateDirectTransferUrl(ticket.url, baseUrl);
    if (!validUrl) {
      return null;
    }
    return { url: validUrl, token: ticket.token };
  }

  async uploadFile(
    sandboxId: string,
    guestPath: string,
    data: Uint8Array | ArrayBuffer,
    opts?: { mode?: number; filename?: string; signal?: AbortSignal },
  ): Promise<FilePutResponse> {
    this.ensureOpen();
    const cfg = await this.getConfig();
    const path = normalizeGuestPath(guestPath);
    if (opts?.mode !== undefined) {
      if (!Number.isInteger(opts.mode) || opts.mode < 0 || opts.mode > 0o777) {
        throw new Error("file mode must be an integer between 0 and 0o777");
      }
    }
    const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
    const digest = await sha256Hex(bytes);
    const copy = new Uint8Array(bytes.byteLength);
    copy.set(bytes);

    const directReq: DirectFileTransferRequest =
      opts?.mode !== undefined ? { op: "put", path, mode: opts.mode } : { op: "put", path };
    const direct = bytes.byteLength < DIRECT_UPLOAD_MIN_BYTES
      ? null
      : await this.tryDirectFileTransfer(sandboxId, directReq, cfg.baseUrl, opts?.signal);
    if (direct) {
      // Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
      const res = await this.fetchImpl(direct.url, {
        method: "PUT",
        headers: {
          Authorization: `Bearer ${direct.token}`,
          Accept: "application/json",
          "User-Agent": USER_AGENT,
          "Content-Type": "application/octet-stream",
          "X-BB-File-Size": String(bytes.byteLength),
          "X-BB-File-SHA256": digest,
        },
        body: copy,
        redirect: "error",
        signal: opts?.signal,
      });
      if (!res.ok) throw await parseAPIError(res);
      const receipt = (await res.json()) as FilePutResponse | null;
      if (
        !receipt ||
        typeof receipt !== "object" ||
        receipt.size !== bytes.byteLength ||
        typeof receipt.sha256 !== "string" ||
        receipt.sha256.toLowerCase() !== digest
      ) {
        throw new Error(
          "upload receipt does not match source size and SHA-256; reconcile destination before retrying",
        );
      }
      return receipt;
    }

    const form = new FormData();
    const partName = opts?.filename ?? path.split("/").pop() ?? "file";
    form.append("file", new Blob([copy], { type: "application/octet-stream" }), partName);

    const uploadPath = `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/files`;
    const token = await this.resolveBearerToken(cfg, uploadPath);
    const headers: Record<string, string> = {
      Authorization: `Bearer ${token}`,
      Accept: "application/json",
      "User-Agent": USER_AGENT,
      "X-BB-File-Path": path,
      "X-BB-File-Size": String(bytes.byteLength),
      "X-BB-File-SHA256": digest,
    };
    if (cfg.project) headers["X-Breadboard-Project"] = cfg.project;
    if (opts?.mode !== undefined) {
      headers["X-BB-File-Mode"] = String(opts.mode);
    }

    const res = await this.fetchImpl(`${cfg.baseUrl}${uploadPath}`, {
        method: "POST",
        headers,
        body: form,
        redirect: "error",
        signal: opts?.signal,
      },
    );
    if (!res.ok) throw await parseAPIError(res);
    const receipt = (await res.json()) as FilePutResponse | null;
    if (
      !receipt ||
      typeof receipt !== "object" ||
      receipt.size !== bytes.byteLength ||
      typeof receipt.sha256 !== "string" ||
      receipt.sha256.toLowerCase() !== digest
    ) {
      throw new Error(
        "upload receipt does not match source size and SHA-256; reconcile destination before retrying",
      );
    }
    return receipt;
  }

  async downloadFile(
    sandboxId: string,
    guestPath: string,
    opts?: { onChunk?: (chunk: Uint8Array) => void | Promise<void>; signal?: AbortSignal },
  ): Promise<DownloadFileResult> {
    this.ensureOpen();
    const cfg = await this.getConfig();
    const path = normalizeGuestPath(guestPath);

    let res: Response;
    const direct = await this.tryDirectFileTransfer(
      sandboxId,
      { op: "get", path },
      cfg.baseUrl,
      opts?.signal,
    );
    if (direct) {
      // Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
      res = await this.fetchImpl(direct.url, {
        method: "GET",
        headers: {
          Authorization: `Bearer ${direct.token}`,
          Accept: "multipart/mixed",
          "User-Agent": USER_AGENT,
        },
        redirect: "error",
        signal: opts?.signal,
      });
    } else {
      const dlPath = `/compute/v1/sandboxes/${encodeURIComponent(sandboxId)}/files`;
      const token = await this.resolveBearerToken(cfg, dlPath);
      const url = this.buildUrl(cfg.baseUrl, dlPath, { path });
      const headers: Record<string, string> = {
        Authorization: `Bearer ${token}`,
        Accept: "multipart/mixed",
        "User-Agent": USER_AGENT,
      };
      if (cfg.project) headers["X-Breadboard-Project"] = cfg.project;

      res = await this.fetchImpl(url, {
        method: "GET",
        headers,
        redirect: "error",
        signal: opts?.signal,
      });
    }
    if (!res.ok) throw await parseAPIError(res);
    const boundary = parseBoundary(res.headers.get("content-type") ?? "");
    if (!res.body) throw new Error("download response has no body stream");
    return parseMultipartDownload(res.body, boundary, opts?.onChunk);
  }

  // ── Discovery (/v1/*) — 6 operations ──────────────────────────────────────

  getMe(signal?: AbortSignal): Promise<MeResponse> {
    return this.requestJson("GET", "/v1/me", { compute: false, signal });
  }

  listProjects(signal?: AbortSignal): Promise<ProjectListResponse> {
    return this.requestJson("GET", "/v1/projects", { compute: false, signal });
  }

  getProjectOffers(slug: string, signal?: AbortSignal): Promise<ProjectOffersResponse> {
    return this.requestJson("GET", `/v1/projects/${encodeURIComponent(slug)}/offers`, {
      compute: false,
      signal,
    });
  }

  listPrices(project?: string, signal?: AbortSignal): Promise<PriceListResponse> {
    return this.requestJson("GET", "/v1/prices", {
      compute: false,
      query: { project },
      signal,
    });
  }

  listHardware(project?: string, signal?: AbortSignal): Promise<HardwareListResponse> {
    return this.requestJson("GET", "/v1/hardware", {
      compute: false,
      query: { project },
      signal,
    });
  }

  getCredits(signal?: AbortSignal): Promise<CreditsResponse> {
    return this.requestJson("GET", "/v1/credits", { compute: false, signal });
  }

  // ── BYO Nodes (/v1/nodes*) — 4 operations ─────────────────────────────────

  createNodeEnrollTicket(
    req: CreateNodeEnrollTicketRequest,
    signal?: AbortSignal,
  ): Promise<NodeEnrollTicketResponse> {
    return this.requestJson("POST", "/v1/nodes/enroll-ticket", {
      compute: false,
      body: req,
      signal,
    });
  }

  listEnrolledNodes(
    params?: { org?: string; project?: string },
    signal?: AbortSignal,
  ): Promise<EnrolledNodeListResponse> {
    return this.requestJson("GET", "/v1/nodes", {
      compute: false,
      query: params,
      signal,
    });
  }

  /** Pass the listed region and revision to reject stale replacements with HTTP 409. */
  async setNodeProjects(
    node: string,
    projects: string[],
    orgOrOptions?: string | SetNodeProjectsOptions,
    signal?: AbortSignal,
  ): Promise<SetNodeProjectsResponse> {
    const { org, region, revision } =
      typeof orgOrOptions === "string" ? { org: orgOrOptions } : (orgOrOptions ?? {});
    if (region != null && (typeof region !== "string" || !/^[a-z0-9][a-z0-9-]{0,31}$/.test(region))) {
      throw new Error("invalid node region");
    }
    if (revision !== undefined && (!Number.isSafeInteger(revision) || revision < 0)) {
      throw new Error("revision must be a non-negative safe integer");
    }
    return this.requestJson("PUT", `/v1/nodes/${encodeURIComponent(node)}/projects`, {
      compute: false,
      query: { org, region: region ?? undefined },
      body: { projects, revision } satisfies SetNodeProjectsRequest,
      signal,
    });
  }

  unenrollNode(node: string, org?: string, signal?: AbortSignal): Promise<UnenrollNodeResponse> {
    return this.requestJson("DELETE", `/v1/nodes/${encodeURIComponent(node)}`, {
      compute: false,
      query: { org },
      signal,
    });
  }

  // ── Datasets (/v1/datasets*) — 4 operations ───────────────────────────────

  importDataset(
    req: ImportDatasetRequest,
    signal?: AbortSignal,
  ): Promise<ImportDatasetResponse> {
    return this.requestJson("POST", "/v1/datasets/import", {
      compute: false,
      body: req,
      signal,
    });
  }

  listDatasets(signal?: AbortSignal): Promise<DatasetListResponse> {
    return this.requestJson("GET", "/v1/datasets", {
      compute: false,
      signal,
    });
  }

  getDataset(id: string, signal?: AbortSignal): Promise<DatasetDetailResponse> {
    return this.requestJson("GET", `/v1/datasets/${encodeURIComponent(id)}`, {
      compute: false,
      signal,
    });
  }

  deleteDataset(id: string, signal?: AbortSignal): Promise<DeleteDatasetResponse> {
    return this.requestJson("DELETE", `/v1/datasets/${encodeURIComponent(id)}`, {
      compute: false,
      signal,
    });
  }

  // ── Snapshots (/v1/boxes/{id}/snapshots, /v1/snapshots*) ──────────────────

  createBoxSnapshot(
    boxId: string,
    req: CreateSnapshotRequest,
    signal?: AbortSignal,
  ): Promise<Snapshot> {
    return snapshots.createBoxSnapshot(this.volumeTransport(), boxId, req, signal);
  }

  listSnapshots(opts?: SnapshotOptions): Promise<SnapshotListResponse> {
    return snapshots.listSnapshots(this.volumeTransport(), opts);
  }

  getSnapshot(snapshotId: string, opts?: SnapshotOptions): Promise<Snapshot> {
    return snapshots.getSnapshot(this.volumeTransport(), snapshotId, opts);
  }

  deleteSnapshot(snapshotId: string, opts?: SnapshotOptions): Promise<DeleteSnapshotResponse> {
    return snapshots.deleteSnapshot(this.volumeTransport(), snapshotId, opts);
  }

  // ── Volumes (/v1/volumes*) ────────────────────────────────────────────────

  listVolumes(projectSlug?: string, signal?: AbortSignal): Promise<VolumeListResponse> {
    return volumes.listVolumes(this.volumeTransport(), projectSlug, signal);
  }

  createVolume(req: CreateVolumeRequest, signal?: AbortSignal): Promise<Volume> {
    return volumes.createVolume(this.volumeTransport(), req, signal);
  }

  getVolume(volumeId: string, projectSlug?: string, signal?: AbortSignal): Promise<Volume> {
    return volumes.getVolume(this.volumeTransport(), volumeId, projectSlug, signal);
  }

  resizeVolume(
    volumeId: string,
    req: ResizeVolumeRequest,
    signal?: AbortSignal,
  ): Promise<Volume> {
    return volumes.resizeVolume(this.volumeTransport(), volumeId, req, signal);
  }

  deleteVolume(
    volumeId: string,
    projectSlug?: string,
    signal?: AbortSignal,
  ): Promise<DeleteVolumeResponse> {
    return volumes.deleteVolume(this.volumeTransport(), volumeId, projectSlug, signal);
  }

  listVolumeFiles(
    volumeId: string,
    relPath = ".",
    signal?: AbortSignal,
  ): Promise<VolumeFileListResponse> {
    return volumes.listVolumeFiles(this.volumeTransport(), volumeId, relPath, signal);
  }

  mkdirVolume(volumeId: string, relPath: string, signal?: AbortSignal): Promise<void> {
    return volumes.mkdirVolume(this.volumeTransport(), volumeId, relPath, signal);
  }

  uploadVolumeFile(
    volumeId: string,
    relPath: string,
    data: Uint8Array | ArrayBuffer,
    opts?: UploadVolumeFileOptions,
  ): Promise<VolumeFileWriteResponse> {
    return volumes.uploadVolumeFile(this.volumeTransport(), volumeId, relPath, data, opts);
  }

  uploadVolumeFileChunked(
    volumeId: string,
    relPath: string,
    data: Uint8Array | ArrayBuffer,
    opts?: UploadVolumeFileChunkedOptions,
  ): Promise<number> {
    return volumes.uploadVolumeFileChunked(this.volumeTransport(), volumeId, relPath, data, opts);
  }

  downloadVolumeFile(
    volumeId: string,
    relPath: string,
    opts?: DownloadVolumeFileOptions,
  ): Promise<Uint8Array> {
    return volumes.downloadVolumeFile(this.volumeTransport(), volumeId, relPath, opts);
  }

  deleteVolumeFile(
    volumeId: string,
    relPath: string,
    opts?: { recursive?: boolean; signal?: AbortSignal },
  ): Promise<void> {
    return volumes.deleteVolumeFile(this.volumeTransport(), volumeId, relPath, opts);
  }

  // ── High-level helpers ────────────────────────────────────────────────────

  async waitUntilRunning(
    sandboxId: string,
    opts?: { timeoutMs?: number; initialState?: string; signal?: AbortSignal },
  ): Promise<SandboxResponse> {
    const timeoutMs = opts?.timeoutMs ?? 300_000;
    const deadline = Date.now() + timeoutMs;
    let sandbox = opts?.initialState === "running" ? await this.getSandbox(sandboxId, opts.signal) : undefined;
    while (true) {
      if (sandbox?.state === "running") {
        this.forgetDirectUnavailable(sandboxId);
        return sandbox;
      }
      const state = sandbox?.state ?? opts?.initialState;
      if (state && TERMINAL_SANDBOX_STATES.has(state)) {
        const detail = [sandbox?.state_reason_code, sandbox?.state_reason].filter(Boolean).join(" ");
        throw new Error(
          `sandbox ${sandboxId} entered terminal state "${state}"${detail ? `: ${detail}` : ""}`,
        );
      }
      const remainingMs = deadline - Date.now();
      if (remainingMs <= 0) {
        throw new Error(
          `sandbox ${sandboxId} did not reach running within ${timeoutMs}ms (last state: ${state ?? "unknown"})`,
        );
      }
      const waitS = Math.min(25, remainingMs / 1000);
      sandbox = await this.waitSandbox(sandboxId, { untilState: "running" }, waitS, opts?.signal);
    }
  }

  async waitUntilPoweredOff(
    sandboxId: string,
    opts?: { timeoutMs?: number; initialState?: string; signal?: AbortSignal },
  ): Promise<SandboxResponse> {
    const timeoutMs = opts?.timeoutMs ?? 300_000;
    const deadline = Date.now() + timeoutMs;
    let sandbox =
      !opts?.initialState || opts.initialState === "powered_off"
        ? await this.getSandbox(sandboxId, opts?.signal)
        : undefined;
    while (true) {
      if (sandbox?.state === "powered_off") {
        this.forgetDirectUnavailable(sandboxId);
        return sandbox;
      }
      const state = sandbox?.state ?? opts?.initialState;
      if (state && TERMINAL_SANDBOX_STATES.has(state)) {
        const detail = [sandbox?.state_reason_code, sandbox?.state_reason].filter(Boolean).join(" ");
        throw new Error(
          `sandbox ${sandboxId} entered terminal state "${state}"${detail ? `: ${detail}` : ""}`,
        );
      }
      const remainingMs = deadline - Date.now();
      if (remainingMs <= 0) {
        throw new Error(
          `sandbox ${sandboxId} did not reach powered_off within ${timeoutMs}ms (last state: ${state ?? "unknown"})`,
        );
      }
      const waitS = Math.min(25, remainingMs / 1000);
      sandbox = await this.waitSandbox(
        sandboxId,
        state || "powering_off",
        waitS,
        opts?.signal,
      );
    }
  }

  async runCommand(
    sandboxId: string,
    req: ExecSandboxRequest,
    opts?: {
      onStdout?: (chunk: string) => void;
      onStderr?: (chunk: string) => void;
      idempotencyKey?: string;
      signal?: AbortSignal;
    },
  ): Promise<RunCommandResult> {
    const deadline = req.timeout_s ? Date.now() + (req.timeout_s + 30) * 1000 : Infinity;
    const created = await this.execSandbox(sandboxId, req, {
      waitS: opts?.onStdout || opts?.onStderr ? 0 : 25,
      idempotencyKey: opts?.idempotencyKey,
      signal: opts?.signal,
    });
    if (!validExecutionIds(created)) throw new Error("server returned invalid execution IDs");
    let inline = inlineOutput(created);
    const execId = created.exec_id;
    const stdoutParts: string[] = [];
    const stderrParts: string[] = [];
    let stdoutSince = 0;
    let stderrSince = 0;

    while (true) {
      const began = Date.now();
      const waitS = inline ? 0 : Math.min(25, (deadline - began) / 1000);
      if (!inline && waitS <= 0) {
        throw new ExecWaitTimeout(`exec ${execId} did not finish within ${req.timeout_s}s`);
      }
      const page = inline ?? await this.getExecOutput(
        execId,
        { stdoutSince, stderrSince, waitS },
        opts?.signal,
      );
      inline = undefined;
      if (
        page?.exec?.exec_id !== execId ||
        page.exec.run_id !== created.run_id ||
        page.exec.sandbox_id !== sandboxId
      ) {
        throw new Error("server returned output for a different execution");
      }
      if (typeof page.output_complete !== "boolean") throw new Error("invalid output completion flag");
      if (!TERMINAL_EXEC_STATES.has(page.exec.state)) {
        if (page.exec.state !== "pending") throw new Error("server returned an unknown execution state");
        if (page.output_complete) throw new Error("server marked a non-terminal execution's output complete");
      }
      validateLogPage("stdout", page.stdout, stdoutSince);
      validateLogPage("stderr", page.stderr, stderrSince);

      for (const seg of page.stdout.segments) {
        stdoutParts.push(seg.data);
        opts?.onStdout?.(seg.data);
      }
      for (const seg of page.stderr.segments) {
        stderrParts.push(seg.data);
        opts?.onStderr?.(seg.data);
      }
      stdoutSince = page.stdout.next_since;
      stderrSince = page.stderr.next_since;

      if (page.output_complete) {
        return {
          execId: page.exec.exec_id,
          runId: page.exec.run_id,
          state: page.exec.state,
          exitCode: page.exec.exit_code,
          oomKilled: page.exec.oom_killed,
          stdout: stdoutParts.join(""),
          stderr: stderrParts.join(""),
        };
      }
      if (
        page.stdout.segments.length === 0 &&
        page.stderr.segments.length === 0 &&
        Date.now() - began < (waitS * 1000) / 2
      ) {
        await sleep(500, opts?.signal);
      }
    }
  }

  async packageSet(
    sandboxId: string,
    preset: string,
    opts?: {
      timeoutS?: number;
      onStdout?: (chunk: string) => void;
      onStderr?: (chunk: string) => void;
      signal?: AbortSignal;
    },
  ): Promise<RunCommandResult> {
    const box = await this.getSandbox(sandboxId, opts?.signal);
    if (box.state !== "running" || box.spec.runtime !== "sandbox-vm") {
      throw new Error("packageSet requires a running sandbox-vm");
    }
    const arch = (box.hardware?.cpu?.arch ?? "").toLowerCase();
    const required = arch === "arm64" || arch === "aarch64" ? ARCH_ARM_HOSTS : ARCH_X86_HOSTS;
    const origNetwork = box.network;
    const origHosts = [...(box.allowed_hosts ?? [])];
    const alreadyOk =
      origNetwork === "gateway" &&
      (origHosts.length === 0 ||
        origHosts.includes("*") ||
        required.every((h) => origHosts.includes(h)));

    const guestPreset = preset === "gpu" ? "accelerator" : preset;
    const execReq: ExecSandboxRequest = {
      cmd: ["bb-guest-agent", "package-set", guestPreset],
      user: "root",
      timeout_s: opts?.timeoutS ?? 1800,
    };

    if (alreadyOk) {
      return this.runCommand(sandboxId, execReq, opts);
    }

    const applyNetwork = async (
      network: SandboxNetworkMode,
      allowedHosts: string[],
      signal?: AbortSignal,
    ) => {
      const applied = await this.setSandboxNetwork(
        sandboxId,
        { network, allowed_hosts: allowedHosts },
        25,
        signal,
      );
      if (
        applied.network !== network ||
        JSON.stringify(applied.allowed_hosts) !== JSON.stringify(allowedHosts)
      ) {
        throw new Error("sandbox has not confirmed the requested network policy");
      }
    };

    const tempHosts = Array.from(new Set([...origHosts, ...required]));
    await applyNetwork("gateway", tempHosts, opts?.signal);
    let result: RunCommandResult | undefined;
    let primaryErr: unknown;
    let hasPrimaryErr = false;
    try {
      result = await this.runCommand(sandboxId, execReq, opts);
    } catch (err: unknown) {
      primaryErr = err;
      hasPrimaryErr = true;
    }

    let restoreErr: unknown;
    let hasRestoreErr = false;
    try {
      await applyNetwork(
        origNetwork,
        origNetwork === "gateway" ? origHosts : [],
        AbortSignal.timeout(60_000),
      );
    } catch (err: unknown) {
      restoreErr = err;
      hasRestoreErr = true;
    }

    if (hasPrimaryErr && hasRestoreErr) {
      throw new AggregateError(
        [primaryErr, restoreErr],
        "packageSet failed and restoring the sandbox network policy also failed",
      );
    }
    if (hasPrimaryErr) {
      throw primaryErr;
    }
    if (hasRestoreErr) {
      throw restoreErr;
    }
    return result!;
  }
}

export { RsiboxAPIError, ExecWaitTimeout, QuiesceError, PortConnectionError, SandboxPortConnection };
export type { SandboxPortConnectionOptions };
