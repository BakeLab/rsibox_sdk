export const GUEST_AGENT = "/usr/bin/bb-guest-agent";

const WORKLOAD_UNAVAILABLE_MSG =
  "Box identity unavailable or expired. Use a Box created with --recursive or supply an API key";
const WORKLOAD_SCOPE_MSG = "Box identity is only available for project compute at rsibox.ai";

function isValidToken(token: string): boolean {
  if (!token) return false;
  for (let i = 0; i < token.length; i++) {
    const code = token.charCodeAt(i);
    if (code < 0x21 || code > 0x7e) return false;
  }
  return true;
}

export async function hasGuestAgent(): Promise<boolean> {
  if (typeof process === "undefined" || !process.versions?.node || process.platform !== "linux") {
    return false;
  }
  try {
    const fs = await import("node:fs");
    const st = fs.statSync(GUEST_AGENT);
    return st.isFile() && (st.mode & 0o111) !== 0;
  } catch {
    return false;
  }
}

export async function requestWorkloadProof(): Promise<string> {
  if (typeof process === "undefined" || !process.versions?.node) {
    throw new Error(WORKLOAD_UNAVAILABLE_MSG);
  }
  const { execFile } = await import("node:child_process");
  return new Promise<string>((resolve, reject) => {
    execFile(
      GUEST_AGENT,
      ["secret", "request", "@bb-workload", "--path", "/v1/workload/identity"],
      { timeout: 5_000, encoding: "utf8" },
      (err, stdout) => {
        if (err) {
          reject(err);
          return;
        }
        resolve(stdout);
      },
    );
  });
}

export class WorkloadCredential {
  private readonly requestProof: () => Promise<string>;
  private readonly nowSec: () => number;
  private cachedToken = "";
  private cachedExpiresAt = 0;
  private inflight: Promise<string> | null = null;

  constructor(
    requestProof: () => Promise<string> = requestWorkloadProof,
    nowSec: () => number = () => Math.floor(Date.now() / 1000),
  ) {
    this.requestProof = requestProof;
    this.nowSec = nowSec;
  }

  async token(): Promise<string> {
    if (this.cachedExpiresAt > this.nowSec() + 10) {
      return this.cachedToken;
    }
    if (this.inflight) {
      return this.inflight;
    }
    const pending = this.refresh().finally(() => {
      if (this.inflight === pending) {
        this.inflight = null;
      }
    });
    this.inflight = pending;
    return pending;
  }

  private async refresh(): Promise<string> {
    let raw: string;
    try {
      raw = await this.requestProof();
    } catch {
      throw new Error(WORKLOAD_UNAVAILABLE_MSG);
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch {
      throw new Error(WORKLOAD_UNAVAILABLE_MSG);
    }
    const now = this.nowSec();
    const obj = parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
    const tok = obj?.token;
    const exp = obj?.expires_at;
    if (
      typeof tok !== "string" ||
      !tok.startsWith("bbw1.") ||
      !isValidToken(tok) ||
      typeof exp !== "number" ||
      !Number.isSafeInteger(exp) ||
      exp <= now ||
      exp > now + 60
    ) {
      throw new Error(WORKLOAD_UNAVAILABLE_MSG);
    }
    this.cachedToken = tok;
    this.cachedExpiresAt = exp;
    return tok;
  }

  async authorizeUrl(baseUrl: string, path: string, defaultBaseUrl: string): Promise<string> {
    if (baseUrl !== defaultBaseUrl || !path.startsWith("/compute/")) {
      throw new Error(WORKLOAD_SCOPE_MSG);
    }
    return this.token();
  }
}
