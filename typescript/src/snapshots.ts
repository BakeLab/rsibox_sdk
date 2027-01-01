import type { components } from "./schema.js";

export type Snapshot = components["schemas"]["Snapshot"];
export type SnapshotListResponse = components["schemas"]["SnapshotListResponse"];
export type CreateSnapshotRequest = components["schemas"]["CreateSnapshotRequest"];
export type DeleteSnapshotResponse = components["schemas"]["DeleteSnapshotResponse"];

export interface SnapshotOptions {
  project?: string;
  signal?: AbortSignal;
}

export interface SnapshotTransport {
  requestJson<T>(
    method: string,
    path: string,
    opts: {
      compute: boolean;
      query?: Record<string, string | number | boolean | string[] | undefined>;
      body?: unknown;
      signal?: AbortSignal;
      retry?: boolean;
    },
  ): Promise<T>;
  resolveProject(explicit?: string): Promise<string | undefined>;
}

export function validatePathSegment(val: string, name: string): string {
  if (!val || val === "." || val === "..") {
    throw new Error(`invalid ${name}`);
  }
  for (let i = 0; i < val.length; i++) {
    const code = val.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) {
      throw new Error(`invalid ${name}`);
    }
  }
  return encodeURIComponent(val);
}

export async function projectQuery(
  transport: SnapshotTransport,
  explicit?: string,
): Promise<Record<string, string> | undefined> {
  const slug = await transport.resolveProject(explicit);
  return slug ? { project: slug } : undefined;
}

export function createBoxSnapshot(
  transport: SnapshotTransport,
  boxId: string,
  req: CreateSnapshotRequest,
  signal?: AbortSignal,
): Promise<Snapshot> {
  const bid = validatePathSegment(boxId, "box_id");
  const name = typeof req?.name === "string" ? req.name.trim() : "";
  if (!name) {
    throw new Error("name is required");
  }
  return transport.requestJson<Snapshot>("POST", `/v1/boxes/${bid}/snapshots`, {
    compute: false,
    body: { name } satisfies CreateSnapshotRequest,
    signal,
    retry: false,
  });
}

export async function listSnapshots(
  transport: SnapshotTransport,
  opts?: SnapshotOptions,
): Promise<SnapshotListResponse> {
  return transport.requestJson<SnapshotListResponse>("GET", "/v1/snapshots", {
    compute: false,
    query: await projectQuery(transport, opts?.project),
    signal: opts?.signal,
  });
}

export async function getSnapshot(
  transport: SnapshotTransport,
  snapshotId: string,
  opts?: SnapshotOptions,
): Promise<Snapshot> {
  const sid = validatePathSegment(snapshotId, "snapshot_id");
  return transport.requestJson<Snapshot>("GET", `/v1/snapshots/${sid}`, {
    compute: false,
    query: await projectQuery(transport, opts?.project),
    signal: opts?.signal,
  });
}

export async function deleteSnapshot(
  transport: SnapshotTransport,
  snapshotId: string,
  opts?: SnapshotOptions,
): Promise<DeleteSnapshotResponse> {
  const sid = validatePathSegment(snapshotId, "snapshot_id");
  return transport.requestJson<DeleteSnapshotResponse>("DELETE", `/v1/snapshots/${sid}`, {
    compute: false,
    query: await projectQuery(transport, opts?.project),
    signal: opts?.signal,
  });
}
