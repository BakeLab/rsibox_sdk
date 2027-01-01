import { hasGuestAgent, WorkloadCredential } from "./workload.js";

export const DEFAULT_BASE_URL = "https://rsibox.ai";

const ACCOUNT_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;
const PROJECT_SLUG_RE = /^[a-z0-9][a-z0-9-]{0,38}$/;
export const IDEMPOTENCY_KEY_RE = /^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$/;

export interface ResolvedConfig {
  baseUrl: string;
  token: string;
  project?: string;
  workload?: WorkloadCredential;
}

export interface AuthOptions {
  baseUrl?: string;
  apiKey?: string;
  project?: string;
}

export function isLoopbackHost(hostname: string): boolean {
  const lower = hostname.toLowerCase();
  if (lower === "localhost" || lower === "::1" || lower === "[::1]") {
    return true;
  }
  const parts = lower.split(".");
  if (parts.length !== 4 || parts[0] !== "127") {
    return false;
  }
  for (let i = 1; i < 4; i++) {
    const part = parts[i]!;
    if (!/^(?:0|[1-9]\d{0,2})$/.test(part)) {
      return false;
    }
    const num = Number(part);
    if (num < 0 || num > 255) {
      return false;
    }
  }
  return true;
}

export function isValidToken(token: string): boolean {
  if (!token) return false;
  for (let i = 0; i < token.length; i++) {
    const code = token.charCodeAt(i);
    if (code < 0x21 || code > 0x7e) return false;
  }
  return true;
}

export function resolveOrigin(raw?: string): string {
  const envUrl = typeof process !== "undefined" ? process.env?.RSIBOX_API_URL : undefined;
  const value = (raw ?? envUrl ?? DEFAULT_BASE_URL).trim() || DEFAULT_BASE_URL;
  let parsed: URL;
  try {
    parsed = new URL(value);
  } catch {
    throw new Error("RSIBOX_API_URL must be an HTTPS gateway origin (HTTP is allowed on loopback hosts)");
  }
  if (parsed.username || parsed.password || parsed.search || parsed.hash) {
    throw new Error("RSIBOX_API_URL must be an origin without credentials, query, or fragment");
  }
  if (parsed.pathname !== "" && parsed.pathname !== "/") {
    throw new Error("RSIBOX_API_URL must be an origin without a path");
  }
  if (parsed.protocol === "https:") {
    // ok
  } else if (parsed.protocol === "http:") {
    if (!isLoopbackHost(parsed.hostname)) {
      throw new Error("RSIBOX_API_URL must use HTTPS except on loopback hosts");
    }
  } else {
    throw new Error("RSIBOX_API_URL must use https (or http on loopback hosts)");
  }
  return `${parsed.protocol}//${parsed.host.toLowerCase()}`;
}

interface NodeFS {
  readFileSync(path: string, enc: "utf8"): string;
}
interface NodePath {
  isAbsolute(p: string): boolean;
  join(...parts: string[]): string;
}
interface NodeOS {
  homedir(): string;
}
interface NodeCrypto {
  createHash(alg: string): { update(data: string): { digest(enc: "hex"): string } };
}

interface NodeModules {
  fs: NodeFS;
  path: NodePath;
  os: NodeOS;
  crypto: NodeCrypto;
}

async function loadNodeModules(): Promise<NodeModules | null> {
  if (typeof process === "undefined" || !process.versions?.node) return null;
  try {
    const [fs, path, os, crypto] = await Promise.all([
      import("node:fs"),
      import("node:path"),
      import("node:os"),
      import("node:crypto"),
    ]);
    return { fs, path, os, crypto };
  } catch {
    return null;
  }
}

function configDir(node: NodeModules): string {
  const xdg = process.env.XDG_CONFIG_HOME ?? "";
  if (xdg) {
    if (!node.path.isAbsolute(xdg)) {
      throw new Error("XDG_CONFIG_HOME must be absolute");
    }
    return node.path.join(xdg, "rsibox");
  }
  return node.path.join(node.os.homedir(), ".config", "rsibox");
}

function statePath(node: NodeModules, kind: string, scope: string): string {
  const digest = node.crypto.createHash("sha256").update(scope).digest("hex");
  return node.path.join(configDir(node), `${kind}-${digest}.json`);
}

function readJsonFile(node: NodeModules, filePath: string): { found: boolean; data?: unknown } {
  try {
    const raw = node.fs.readFileSync(filePath, "utf8");
    return { found: true, data: JSON.parse(raw) };
  } catch (err: unknown) {
    if (err && typeof err === "object" && "code" in err && (err as { code?: string }).code === "ENOENT") {
      return { found: false };
    }
    throw err;
  }
}

export async function resolveConfig(
  options: AuthOptions = {},
  guestAvailable: () => boolean | Promise<boolean> = hasGuestAgent,
): Promise<ResolvedConfig> {
  const origin = resolveOrigin(options.baseUrl);
  const env = typeof process !== "undefined" ? process.env : undefined;
  const node = await loadNodeModules();

  let token = options.apiKey ?? "";
  let scope = "";
  let workload: WorkloadCredential | undefined;

  if (token) {
    if (!isValidToken(token)) throw new Error("invalid RSIBox API key");
    scope = `${origin}\0${token}`;
  } else if (env?.RSIBOX_API_KEY) {
    token = env.RSIBOX_API_KEY;
    if (!isValidToken(token)) throw new Error("invalid RSIBOX_API_KEY");
    scope = `${origin}\0${token}`;
  } else if (node) {
    const sessionPath = statePath(node, "session", origin);
    const loaded = readJsonFile(node, sessionPath);
    if (!loaded.found) {
      if (origin === DEFAULT_BASE_URL && (await guestAvailable())) {
        workload = new WorkloadCredential();
      } else {
        throw new Error("no RSIBox credentials found; run rsibox login or set RSIBOX_API_KEY");
      }
    } else {
      const obj = loaded.data as Record<string, unknown> | null;
      if (!obj || typeof obj !== "object" || typeof obj.access_token !== "string" || !isValidToken(obj.access_token)) {
        throw new Error("invalid RSIBox session; run rsibox login");
      }
      token = obj.access_token;
      const acct = typeof obj.account === "string" ? obj.account : "";
      const slash = acct.indexOf("/");
      if (
        slash > 0 &&
        ACCOUNT_ID_RE.test(acct.slice(0, slash)) &&
        ACCOUNT_ID_RE.test(acct.slice(slash + 1))
      ) {
        scope = `${origin}\0account\0${acct}`;
      } else {
        scope = `${origin}\0${token}`;
      }
    }
  } else {
    throw new Error("RSIBox apiKey is required in non-Node environments");
  }

  let project = options.project || env?.RSIBOX_PROJECT || undefined;
  if (!project && !workload && node && scope) {
    const projectPath = statePath(node, "project", scope);
    const loaded = readJsonFile(node, projectPath);
    if (loaded.found) {
      if (typeof loaded.data !== "string" || !PROJECT_SLUG_RE.test(loaded.data)) {
        throw new Error("invalid saved RSIBox project; choose one with rsibox project use SLUG");
      }
      project = loaded.data;
    }
  }
  if (project !== undefined && !PROJECT_SLUG_RE.test(project)) {
    throw new Error(`invalid project slug "${project}"`);
  }

  return { baseUrl: origin, token, project, workload };
}
