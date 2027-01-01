import { parseAPIError } from "./errors.js";
import type { components } from "./schema.js";
import { projectQuery, type SnapshotTransport, validatePathSegment } from "./snapshots.js";

export type VolumeAttachment = components["schemas"]["VolumeAttachment"];
export type Volume = components["schemas"]["Volume"];
export type VolumeListResponse = components["schemas"]["VolumeListResponse"];
export type CreateVolumeRequest = components["schemas"]["CreateVolumeRequest"];
export type ResizeVolumeRequest = components["schemas"]["ResizeVolumeRequest"];
export type DeleteVolumeResponse = components["schemas"]["DeleteVolumeResponse"];
export type VolumeFileEntry = components["schemas"]["VolumeFileEntry"];
export type VolumeFileListResponse = components["schemas"]["VolumeFileListResponse"];
export type VolumeFileWriteResponse = components["schemas"]["VolumeFileWriteResponse"];
export type MkdirVolumeRequest = components["schemas"]["MkdirVolumeRequest"];

export const VOLUME_FILE_CHUNK_SIZE = 32 * 1024 * 1024;

export interface UploadVolumeFileOptions {
  offset?: number;
  uploadId?: string;
  final?: boolean;
  ifNoneMatch?: string;
  expectedMtimeMs?: number;
  signal?: AbortSignal;
}

export interface UploadVolumeFileChunkedOptions {
  chunkSize?: number;
  uploadId?: string;
  ifNoneMatch?: string;
  expectedMtimeMs?: number;
  signal?: AbortSignal;
}

export interface DownloadVolumeFileOptions {
  onChunk?: (chunk: Uint8Array) => void | Promise<void>;
  signal?: AbortSignal;
}

export interface VolumeTransport extends SnapshotTransport {
  rawRequest(
    method: string,
    path: string,
    opts: {
      query?: Record<string, string | number | boolean | string[] | undefined>;
      headers?: Record<string, string>;
      body?: BodyInit;
      signal?: AbortSignal;
    },
  ): Promise<Response>;
}

function normalizeVolumeRelPath(raw: string, allowRoot: boolean): string {
  const p = typeof raw === "string" ? raw.trim().replace(/^\/+/, "") : "";
  if (!p && allowRoot) return ".";
  return p;
}

function randomHex(bytes: number): string {
  const arr = new Uint8Array(bytes);
  globalThis.crypto.getRandomValues(arr);
  return Array.from(arr, (b) => b.toString(16).padStart(2, "0")).join("");
}

async function volumeQuery(
  transport: VolumeTransport,
  extra: Record<string, string>,
): Promise<Record<string, string>> {
  const base = (await projectQuery(transport)) ?? {};
  return { ...base, ...extra };
}

export async function listVolumes(
  transport: VolumeTransport,
  projectSlug?: string,
  signal?: AbortSignal,
): Promise<VolumeListResponse> {
  return transport.requestJson<VolumeListResponse>("GET", "/v1/volumes", {
    compute: false,
    query: await projectQuery(transport, projectSlug),
    signal,
  });
}

export async function createVolume(
  transport: VolumeTransport,
  req: CreateVolumeRequest,
  signal?: AbortSignal,
): Promise<Volume> {
  if (!Number.isInteger(req.size_gib) || req.size_gib < 1) {
    throw new Error("size_gib must be >= 1");
  }
  const project = await transport.resolveProject(req.project);
  const body: CreateVolumeRequest = { ...req };
  if (project) {
    body.project = project;
  }
  return transport.requestJson<Volume>("POST", "/v1/volumes", {
    compute: false,
    query: project ? { project } : undefined,
    body,
    signal,
    retry: false,
  });
}

export async function getVolume(
  transport: VolumeTransport,
  volumeId: string,
  projectSlug?: string,
  signal?: AbortSignal,
): Promise<Volume> {
  const vid = validatePathSegment(volumeId, "volume_id");
  return transport.requestJson<Volume>("GET", `/v1/volumes/${vid}`, {
    compute: false,
    query: await projectQuery(transport, projectSlug),
    signal,
  });
}

export async function resizeVolume(
  transport: VolumeTransport,
  volumeId: string,
  req: ResizeVolumeRequest,
  signal?: AbortSignal,
): Promise<Volume> {
  const vid = validatePathSegment(volumeId, "volume_id");
  if (!Number.isInteger(req.size_gib) || req.size_gib < 1) {
    throw new Error("size_gib must be >= 1");
  }
  const project = await transport.resolveProject(req.project);
  const body: ResizeVolumeRequest = { ...req };
  if (project) {
    body.project = project;
  }
  return transport.requestJson<Volume>("PATCH", `/v1/volumes/${vid}`, {
    compute: false,
    query: project ? { project } : undefined,
    body,
    signal,
    retry: false,
  });
}

export async function deleteVolume(
  transport: VolumeTransport,
  volumeId: string,
  projectSlug?: string,
  signal?: AbortSignal,
): Promise<DeleteVolumeResponse> {
  const vid = validatePathSegment(volumeId, "volume_id");
  return transport.requestJson<DeleteVolumeResponse>("DELETE", `/v1/volumes/${vid}`, {
    compute: false,
    query: await projectQuery(transport, projectSlug),
    signal,
  });
}

export async function listVolumeFiles(
  transport: VolumeTransport,
  volumeId: string,
  relPath = ".",
  signal?: AbortSignal,
): Promise<VolumeFileListResponse> {
  const vid = validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, true);
  return transport.requestJson<VolumeFileListResponse>("GET", `/v1/volumes/${vid}/files`, {
    compute: false,
    query: await volumeQuery(transport, { path: normalized }),
    signal,
  });
}

export async function mkdirVolume(
  transport: VolumeTransport,
  volumeId: string,
  relPath: string,
  signal?: AbortSignal,
): Promise<void> {
  const vid = validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, false);
  if (!normalized) {
    throw new Error("path is required");
  }
  await transport.requestJson<unknown>("POST", `/v1/volumes/${vid}/mkdir`, {
    compute: false,
    query: await projectQuery(transport),
    body: { path: normalized } satisfies MkdirVolumeRequest,
    signal,
    retry: false,
  });
}

export async function uploadVolumeFile(
  transport: VolumeTransport,
  volumeId: string,
  relPath: string,
  data: Uint8Array | ArrayBuffer,
  opts?: UploadVolumeFileOptions,
): Promise<VolumeFileWriteResponse> {
  const vid = validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, false);
  if (!normalized) {
    throw new Error("path is required");
  }
  const offset = opts?.offset ?? 0;
  if (!Number.isSafeInteger(offset) || offset < 0) {
    throw new Error("offset must be >= 0");
  }
  if (
    opts?.expectedMtimeMs !== undefined &&
    (!Number.isSafeInteger(opts.expectedMtimeMs) || opts.expectedMtimeMs < 0)
  ) {
    throw new Error("expected_mtime_ms must be >= 0");
  }

  const params: Record<string, string> = {
    path: normalized,
    offset: String(offset),
  };
  const uploadId = opts?.uploadId?.trim();
  if (uploadId) {
    params.upload_id = uploadId;
    params.final = opts?.final ? "1" : "0";
  }
  const ifNoneMatch = opts?.ifNoneMatch?.trim();
  if (ifNoneMatch) {
    params.if_none_match = ifNoneMatch;
  }
  if (opts?.expectedMtimeMs !== undefined && opts.expectedMtimeMs > 0) {
    params.expected_mtime_ms = String(opts.expectedMtimeMs);
  }

  const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);

  const res = await transport.rawRequest("PUT", `/v1/volumes/${vid}/files`, {
    query: await volumeQuery(transport, params),
    headers: {
      Accept: "application/json",
      "Content-Type": "application/octet-stream",
    },
    body: copy,
    signal: opts?.signal,
  });
  if (!res.ok) {
    throw await parseAPIError(res);
  }
  const text = await res.text();
  if (!text) return {};
  return JSON.parse(text) as VolumeFileWriteResponse;
}

export async function uploadVolumeFileChunked(
  transport: VolumeTransport,
  volumeId: string,
  relPath: string,
  data: Uint8Array | ArrayBuffer,
  opts?: UploadVolumeFileChunkedOptions,
): Promise<number> {
  validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, false);
  if (!normalized) {
    throw new Error("path is required");
  }
  if (
    opts?.expectedMtimeMs !== undefined &&
    (!Number.isSafeInteger(opts.expectedMtimeMs) || opts.expectedMtimeMs < 0)
  ) {
    throw new Error("expected_mtime_ms must be >= 0");
  }
  const chunkSize =
    opts?.chunkSize && opts.chunkSize > 0 ? opts.chunkSize : VOLUME_FILE_CHUNK_SIZE;
  const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
  let uploadId = opts?.uploadId?.trim() || "";

  if (bytes.byteLength === 0) {
    await uploadVolumeFile(transport, volumeId, normalized, bytes, {
      offset: 0,
      uploadId: uploadId || undefined,
      final: Boolean(uploadId),
      ifNoneMatch: opts?.ifNoneMatch,
      expectedMtimeMs: opts?.expectedMtimeMs,
      signal: opts?.signal,
    });
    return 0;
  }

  if (bytes.byteLength > chunkSize && !uploadId) {
    uploadId = randomHex(16);
  }

  let offset = 0;
  while (offset < bytes.byteLength) {
    const end = Math.min(offset + chunkSize, bytes.byteLength);
    const hasMore = end < bytes.byteLength;
    const chunk = bytes.subarray(offset, end);
    await uploadVolumeFile(transport, volumeId, normalized, chunk, {
      offset,
      uploadId: uploadId || undefined,
      final: uploadId ? !hasMore : undefined,
      ifNoneMatch: opts?.ifNoneMatch,
      expectedMtimeMs: opts?.expectedMtimeMs,
      signal: opts?.signal,
    });
    offset = end;
  }
  return offset;
}

export async function downloadVolumeFile(
  transport: VolumeTransport,
  volumeId: string,
  relPath: string,
  opts?: DownloadVolumeFileOptions,
): Promise<Uint8Array> {
  const vid = validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, false);
  if (!normalized) {
    throw new Error("path is required");
  }
  const res = await transport.rawRequest("GET", `/v1/volumes/${vid}/files`, {
    query: await volumeQuery(transport, { path: normalized, download: "1" }),
    signal: opts?.signal,
  });
  if (!res.ok) {
    throw await parseAPIError(res);
  }
  if (opts?.onChunk && res.body) {
    const reader = res.body.getReader();
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) break;
        if (value && value.byteLength > 0) {
          await opts.onChunk(value);
        }
      }
    } finally {
      reader.releaseLock();
    }
    return new Uint8Array(0);
  }
  return new Uint8Array(await res.arrayBuffer());
}

export async function deleteVolumeFile(
  transport: VolumeTransport,
  volumeId: string,
  relPath: string,
  opts?: { recursive?: boolean; signal?: AbortSignal },
): Promise<void> {
  const vid = validatePathSegment(volumeId, "volume_id");
  const normalized = normalizeVolumeRelPath(relPath, false);
  if (!normalized) {
    throw new Error("path is required");
  }
  await transport.requestJson<unknown>("DELETE", `/v1/volumes/${vid}/files`, {
    compute: false,
    query: await volumeQuery(transport, {
      path: normalized,
      recursive: opts?.recursive ? "true" : "false",
    }),
    signal: opts?.signal,
  });
}
