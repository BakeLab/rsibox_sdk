import crypto from "node:crypto";
import net from "node:net";
import tls from "node:tls";
import { isValidToken } from "./auth.js";
import { RsiboxAPIError } from "./errors.js";
import type { components } from "./schema.js";

export type PortConnectionResponse = components["schemas"]["PortConnectionResponse"];

const DEFAULT_CONNECT_TIMEOUT_MS = 10_000;
const MAX_CONNECT_TIMEOUT_MS = 60_000;
const MAX_LEASE_REMAINING_MS = 1_805_000;
const MAX_RENEW_INTERVAL_MS = 600_000;
const MAX_CONCURRENT_CONNECTIONS = 32;
const MAX_HEADER_BYTES = 8192;

const SANDBOX_ID_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/;
const CONNECTION_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;
const PIN_HEX_RE = /^[0-9a-f]{64}$/;
const HEADER_FIELD_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+:[^\r\n]*$/;
const STATUS_LINE_RE = /^HTTP\/1\.1 ([0-9]{3})(?: [^\r\n]*)?$/;
const TRANSIENT_STATUSES = new Set([408, 429, 500, 502, 503, 504]);

export class PortConnectionError extends Error {
  override readonly name = "PortConnectionError";
  readonly status?: number;

  constructor(message: string, opts?: { status?: number; cause?: unknown }) {
    super(message, opts?.cause !== undefined ? { cause: opts.cause } : undefined);
    this.status = opts?.status;
  }
}

export interface SandboxPortConnectionOptions {
  connectTimeoutMs?: number;
  localPort?: number;
  renewTicket?: (
    previous: PortConnectionResponse,
    signal?: AbortSignal,
  ) => Promise<PortConnectionResponse>;
}

export interface ParsedTicket {
  host: string;
  port: number;
  netloc: string;
  pinHex: string;
  token: string;
}

function validateAuthority(authority: string): void {
  const idx = authority.lastIndexOf(":");
  if (idx <= 0 || idx === authority.length - 1) {
    throw new Error("Invalid sandbox port authority");
  }
  const id = authority.slice(0, idx);
  const portStr = authority.slice(idx + 1);
  if (!SANDBOX_ID_RE.test(id) || !/^[1-9][0-9]{0,4}$/.test(portStr)) {
    throw new Error("Invalid sandbox port authority");
  }
  const port = Number(portStr);
  if (port < 1 || port > 65535) {
    throw new Error("Invalid sandbox port authority");
  }
}

function leaseRemainingMs(ticket: PortConnectionResponse): number {
  if (typeof ticket.lease_expires_at !== "string") {
    throw new PortConnectionError("Invalid or expired connection lease");
  }
  const expiryMs = Date.parse(ticket.lease_expires_at);
  if (!Number.isFinite(expiryMs)) {
    throw new PortConnectionError("Invalid or expired connection lease");
  }
  const remaining = expiryMs - Date.now();
  if (!(remaining > 0 && remaining <= MAX_LEASE_REMAINING_MS)) {
    throw new PortConnectionError("Invalid or expired connection lease");
  }
  return remaining;
}

export function parseTicket(ticket: PortConnectionResponse, authority: string): ParsedTicket {
  if (
    !ticket ||
    typeof ticket !== "object" ||
    typeof ticket.url !== "string" ||
    typeof ticket.expires_at !== "string" ||
    typeof ticket.lease_expires_at !== "string"
  ) {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  const rawUrl = ticket.url;
  if (!rawUrl.startsWith("https://") || /[\u0000-\u0020\u007f-\u009f]/.test(rawUrl)) {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  const rawAuthority = rawUrl.slice("https://".length);
  if (!rawAuthority || /[/?#@\\]/.test(rawAuthority)) {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  let rawHost: string;
  let rawPort: string;
  if (rawAuthority.startsWith("[")) {
    const match = /^(\[[^\]]+\]):([1-9][0-9]{0,4})$/.exec(rawAuthority);
    if (!match) {
      throw new PortConnectionError("Invalid or expired node connection ticket");
    }
    rawHost = match[1]!;
    rawPort = match[2]!;
  } else {
    const colonIdx = rawAuthority.indexOf(":");
    if (
      colonIdx <= 0 ||
      rawAuthority.indexOf(":", colonIdx + 1) !== -1 ||
      rawAuthority.includes("[") ||
      rawAuthority.includes("]")
    ) {
      throw new PortConnectionError("Invalid or expired node connection ticket");
    }
    rawHost = rawAuthority.slice(0, colonIdx);
    rawPort = rawAuthority.slice(colonIdx + 1);
    if (!/^[1-9][0-9]{0,4}$/.test(rawPort)) {
      throw new PortConnectionError("Invalid or expired node connection ticket");
    }
  }

  const portNum = Number(rawPort);
  if (!Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  const expectedPort = portNum === 443 ? "" : String(portNum);
  const expiresMs = Date.parse(ticket.expires_at);
  const valid =
    parsed.protocol === "https:" &&
    parsed.hostname.length > 0 &&
    parsed.hostname === rawHost.toLowerCase() &&
    parsed.port === expectedPort &&
    parsed.pathname === "/" &&
    !parsed.username &&
    !parsed.password &&
    !parsed.search &&
    !parsed.hash &&
    ticket.authority === authority &&
    typeof ticket.tls_cert_sha256 === "string" &&
    PIN_HEX_RE.test(ticket.tls_cert_sha256) &&
    typeof ticket.token === "string" &&
    isValidToken(ticket.token) &&
    typeof ticket.connection_id === "string" &&
    CONNECTION_ID_RE.test(ticket.connection_id) &&
    Number.isFinite(expiresMs) &&
    expiresMs > Date.now() &&
    leaseRemainingMs(ticket) > 0;

  if (!valid) {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }

  const host =
    parsed.hostname.startsWith("[") && parsed.hostname.endsWith("]")
      ? parsed.hostname.slice(1, -1)
      : parsed.hostname;
  const netloc = host.includes(":") ? `[${host}]:${portNum}` : `${host}:${portNum}`;

  return {
    host,
    port: portNum,
    netloc,
    pinHex: ticket.tls_cert_sha256,
    token: ticket.token,
  };
}

function safeDestroy(socket: net.Socket | null | undefined): void {
  if (!socket || socket.destroyed) return;
  if (socket.listenerCount("error") === 0) {
    socket.on("error", () => {});
  }
  socket.destroy();
}

function abortReasonError(signal: AbortSignal): Error {
  return signal.reason instanceof Error
    ? signal.reason
    : new PortConnectionError("Port connection aborted");
}

function sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
  if (ms <= 0 || signal.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    timer.unref?.();
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function createOperationAbort(
  timeoutMs: number,
  timeoutMessage: string,
  parentSignal?: AbortSignal,
): { signal: AbortSignal; cleanup: () => void } {
  const ac = new AbortController();
  const onParentAbort = () => {
    ac.abort(parentSignal ? abortReasonError(parentSignal) : new PortConnectionError("Port connection closed"));
  };
  if (parentSignal?.aborted) {
    onParentAbort();
    return { signal: ac.signal, cleanup: () => {} };
  }
  parentSignal?.addEventListener("abort", onParentAbort, { once: true });
  const timer = setTimeout(() => {
    ac.abort(new PortConnectionError(timeoutMessage));
  }, Math.max(0, timeoutMs));
  timer.unref?.();
  return {
    signal: ac.signal,
    cleanup: () => {
      clearTimeout(timer);
      parentSignal?.removeEventListener("abort", onParentAbort);
    },
  };
}

function raceAbort<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
  if (signal.aborted) {
    promise.catch(() => {});
    return Promise.reject(abortReasonError(signal));
  }
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => {
      reject(abortReasonError(signal));
    };
    signal.addEventListener("abort", onAbort, { once: true });
    promise.then(
      (val) => {
        signal.removeEventListener("abort", onAbort);
        resolve(val);
      },
      (err: unknown) => {
        signal.removeEventListener("abort", onAbort);
        reject(err);
      },
    );
  });
}

function openPinnedTLS(
  host: string,
  port: number,
  pinHex: string,
  timeoutMs: number,
  signal?: AbortSignal,
): Promise<tls.TLSSocket> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(abortReasonError(signal));
      return;
    }
    let settled = false;
    const expectedPin = Buffer.from(pinHex, "hex");
    const socket = tls.connect({
      host,
      port,
      servername: net.isIP(host) === 0 ? host : undefined,
      minVersion: "TLSv1.2",
      ALPNProtocols: ["http/1.1"],
      rejectUnauthorized: false,
    });

    const cleanup = () => {
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
      socket.off("error", onError);
      socket.off("secureConnect", onSecureConnect);
    };

    const fail = (err: Error) => {
      if (settled) return;
      settled = true;
      cleanup();
      safeDestroy(socket);
      reject(err);
    };

    const onAbort = () => {
      fail(signal ? abortReasonError(signal) : new PortConnectionError("Port connection aborted"));
    };

    const onError = (err: Error) => {
      fail(
        err instanceof PortConnectionError
          ? err
          : new PortConnectionError("Failed to connect to node TLS endpoint", { cause: err }),
      );
    };

    const onSecureConnect = () => {
      if (settled) return;
      const cert = socket.getPeerCertificate(false);
      const raw = cert?.raw;
      if (!raw || raw.length === 0) {
        fail(new PortConnectionError("Node TLS certificate does not match the authorized pin"));
        return;
      }
      const actual = crypto.createHash("sha256").update(raw).digest();
      if (actual.length !== expectedPin.length || !crypto.timingSafeEqual(actual, expectedPin)) {
        fail(new PortConnectionError("Node TLS certificate does not match the authorized pin"));
        return;
      }
      const alpn = socket.alpnProtocol;
      if (alpn && alpn !== "http/1.1") {
        fail(new PortConnectionError("Node did not negotiate HTTP/1.1"));
        return;
      }
      settled = true;
      cleanup();
      resolve(socket);
    };

    const timer = setTimeout(() => {
      fail(new PortConnectionError("Timed out establishing node TLS connection"));
    }, Math.max(0, timeoutMs));
    timer.unref?.();

    signal?.addEventListener("abort", onAbort, { once: true });
    socket.once("error", onError);
    socket.once("secureConnect", onSecureConnect);
  });
}

function readNodeHTTPStatus(
  socket: tls.TLSSocket,
  expectedStatus: number,
  timeoutMs: number,
  signal?: AbortSignal,
): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(abortReasonError(signal));
      return;
    }
    let settled = false;
    const chunks: Buffer[] = [];
    let total = 0;
    const sep = Buffer.from("\r\n\r\n", "ascii");

    const cleanup = () => {
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
      socket.off("data", onData);
      socket.off("error", onError);
      socket.off("end", onClose);
      socket.off("close", onClose);
    };

    const fail = (err: Error) => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(err);
    };

    const onAbort = () => {
      fail(signal ? abortReasonError(signal) : new PortConnectionError("Port connection aborted"));
    };

    const timer = setTimeout(() => {
      fail(new PortConnectionError("Timed out reading node HTTP response"));
    }, Math.max(0, timeoutMs));
    timer.unref?.();

    const onError = (err: Error) => {
      fail(new PortConnectionError("Invalid node HTTP response", { cause: err }));
    };

    const onClose = () => {
      fail(new PortConnectionError("Invalid node HTTP response"));
    };

    const onData = (chunk: Buffer) => {
      chunks.push(chunk);
      total += chunk.length;
      const combined = chunks.length === 1 ? chunks[0]! : Buffer.concat(chunks, total);
      const sepIdx = combined.indexOf(sep);
      if (sepIdx === -1) {
        if (total > MAX_HEADER_BYTES) {
          fail(new PortConnectionError("Node HTTP response header too large"));
        }
        return;
      }
      if (sepIdx + 4 > MAX_HEADER_BYTES) {
        fail(new PortConnectionError("Node HTTP response header too large"));
        return;
      }
      const head = combined.subarray(0, sepIdx).toString("latin1");
      const rest = combined.subarray(sepIdx + 4);
      const lines = head.split("\r\n");
      const statusMatch = STATUS_LINE_RE.exec(lines[0] ?? "");
      if (!statusMatch) {
        fail(new PortConnectionError("Invalid node HTTP response"));
        return;
      }
      for (let i = 1; i < lines.length; i++) {
        const line = lines[i]!;
        if (/[\r\n]/.test(line) || !HEADER_FIELD_RE.test(line)) {
          fail(new PortConnectionError("Invalid node HTTP response"));
          return;
        }
      }
      const status = Number(statusMatch[1]);
      if (status !== expectedStatus) {
        fail(
          new PortConnectionError(`Node refused the port connection request (HTTP ${status})`, {
            status,
          }),
        );
        return;
      }
      settled = true;
      // Pause before resolving so buffered tunnel bytes and EOF wait for piping.
      socket.pause();
      cleanup();
      resolve(rest);
    };

    signal?.addEventListener("abort", onAbort, { once: true });
    socket.on("data", onData);
    socket.once("error", onError);
    socket.once("end", onClose);
    socket.once("close", onClose);
  });
}

function isTransientPortError(err: unknown): boolean {
  if (err instanceof RsiboxAPIError) {
    return TRANSIENT_STATUSES.has(err.status);
  }
  if (err instanceof PortConnectionError) {
    if (err.status !== undefined) {
      return TRANSIENT_STATUSES.has(err.status);
    }
    return err.message.startsWith("Timed out") || err.message.startsWith("Failed to connect");
  }
  return err instanceof Error && (err.name === "TimeoutError" || "code" in err);
}

/**
 * Loopback TCP listener forwarding each accepted local connection over an
 * authenticated, certificate-pinned TLS CONNECT tunnel to the sandbox node.
 * Closing stops forwarding without stopping the sandbox.
 */
export class SandboxPortConnection {
  readonly host = "127.0.0.1";
  private _port = 0;
  private readonly mintTicket: (signal?: AbortSignal) => Promise<PortConnectionResponse>;
  private readonly renewTicket?: (
    prev: PortConnectionResponse,
    signal?: AbortSignal,
  ) => Promise<PortConnectionResponse>;
  private readonly authority: string;
  private readonly connectTimeoutMs: number;
  private readonly requestedLocalPort: number;
  private server: net.Server | null = null;
  private listenPromise: Promise<number> | null = null;
  private closePromise: Promise<void> | null = null;
  private started = false;
  private closed = false;
  private lastError: Error | null = null;
  private readonly activeConnections = new Set<{ close: () => void }>();
  private readonly onCloseCallback?: () => void;

  constructor(
    mintTicket: (signal?: AbortSignal) => Promise<PortConnectionResponse>,
    authority: string,
    opts?: SandboxPortConnectionOptions & { onClose?: () => void },
  ) {
    const connectTimeoutMs = opts?.connectTimeoutMs ?? DEFAULT_CONNECT_TIMEOUT_MS;
    if (!Number.isFinite(connectTimeoutMs) || connectTimeoutMs <= 0 || connectTimeoutMs > MAX_CONNECT_TIMEOUT_MS) {
      throw new RangeError("connectTimeoutMs must be greater than zero and at most 60000");
    }
    const localPort = opts?.localPort ?? 0;
    if (!Number.isInteger(localPort) || localPort < 0 || localPort > 65535) {
      throw new RangeError("localPort must be an integer between 0 and 65535");
    }
    validateAuthority(authority);
    this.mintTicket = mintTicket;
    this.renewTicket = opts?.renewTicket;
    this.authority = authority;
    this.connectTimeoutMs = connectTimeoutMs;
    this.requestedLocalPort = localPort;
    this.onCloseCallback = opts?.onClose;
  }

  get port(): number {
    return this._port;
  }

  get url(): string {
    if (!this.started || this.closed) {
      throw new Error("Port connection is not open");
    }
    return `http://${this.host}:${this._port}`;
  }

  check(): void {
    if (this.lastError !== null) {
      throw this.lastError;
    }
  }

  async start(): Promise<this> {
    if (this.started || this.closed || this.server !== null) {
      throw new Error("Port connection cannot be reused");
    }
    const server = net.createServer((socket) => {
      this.handleLocalSocket(socket);
    });
    this.server = server;

    const listenPromise = new Promise<number>((resolve, reject) => {
      const onError = (err: Error) => {
        server.off("listening", onListening);
        reject(err);
      };
      const onListening = () => {
        server.off("error", onError);
        server.on("error", (err) => {
          if (!this.closed) {
            this.recordError(err);
          }
        });
        const addr = server.address();
        if (!addr || typeof addr === "string") {
          reject(new Error("Unexpected local listener address"));
          return;
        }
        resolve(addr.port);
      };
      server.once("error", onError);
      server.once("listening", onListening);
      server.listen(this.requestedLocalPort, this.host);
    });
    this.listenPromise = listenPromise;

    let boundPort: number;
    try {
      boundPort = await listenPromise;
    } catch (err) {
      if (this.server === server) {
        this.server = null;
      }
      server.close(() => {});
      throw err;
    } finally {
      if (this.listenPromise === listenPromise) {
        this.listenPromise = null;
      }
    }

    if (this.closed) {
      await this.close();
      throw new Error("Port connection is closed");
    }

    this._port = boundPort;
    this.started = true;
    return this;
  }

  close(): Promise<void> {
    if (this.closePromise) return this.closePromise;
    this.closed = true;
    this.onCloseCallback?.();
    for (const active of Array.from(this.activeConnections)) {
      active.close();
    }
    this.activeConnections.clear();

    const pendingListen = this.listenPromise;
    this.closePromise = (async () => {
      if (pendingListen) {
        await pendingListen.catch(() => {});
      }
      const server = this.server;
      this.server = null;
      if (!server) return;
      await new Promise<void>((resolve) => {
        server.close(() => resolve());
      });
    })();
    return this.closePromise;
  }

  async [Symbol.asyncDispose](): Promise<void> {
    await this.close();
  }

  private recordError(err: unknown): void {
    if (err instanceof PortConnectionError || err instanceof RsiboxAPIError) {
      this.lastError = err;
    } else {
      this.lastError = new PortConnectionError(
        "Sandbox port connection failed; check node reachability and authorization",
        { cause: err },
      );
    }
  }

  private handleLocalSocket(local: net.Socket): void {
    if (this.closed || this.activeConnections.size >= MAX_CONCURRENT_CONNECTIONS) {
      safeDestroy(local);
      if (!this.closed) {
        this.lastError = new PortConnectionError("Too many concurrent local port connections");
      }
      return;
    }
    // Pause incoming local bytes until the TLS CONNECT tunnel is established.
    local.pause();

    const ac = new AbortController();
    let remote: tls.TLSSocket | null = null;
    let finished = false;
    const entry = {
      close: () => {
        if (finished) return;
        finished = true;
        ac.abort();
        safeDestroy(local);
        safeDestroy(remote);
        this.activeConnections.delete(entry);
      },
    };

    // Attach local error/close handlers before connectRemote so early client
    // resets abort ticket minting immediately without crashing Node or poisoning check().
    local.on("error", () => {
      entry.close();
    });
    local.once("close", () => {
      entry.close();
    });

    if (local.destroyed || local.readableEnded || local.writableEnded) {
      entry.close();
      return;
    }
    this.activeConnections.add(entry);

    void (async () => {
      try {
        const connected = await this.connectRemote(ac.signal);
        if (
          finished ||
          this.closed ||
          local.destroyed ||
          local.readableEnded ||
          local.writableEnded ||
          connected.socket.destroyed ||
          connected.socket.writableEnded ||
          (connected.socket.readableEnded && connected.rest.length === 0)
        ) {
          safeDestroy(connected.socket);
          return;
        }
        remote = connected.socket;

        remote.on("error", (err) => {
          if (!finished && !ac.signal.aborted && !this.closed) {
            this.recordError(err);
          }
          entry.close();
        });
        remote.once("close", () => {
          if (local.destroyed || local.writableFinished) {
            entry.close();
          } else if (!local.writableEnded) {
            local.end();
          }
        });
        local.once("finish", () => {
          entry.close();
        });

        if (connected.rest.length > 0) {
          local.write(connected.rest);
        }

        local.pipe(remote);
        remote.pipe(local);
        if (remote.readableEnded && !local.writableEnded) {
          local.end();
        }
        local.resume();

        await this.maintainLease(connected.ticket, ac.signal);
      } catch (err: unknown) {
        if (!ac.signal.aborted && !this.closed) {
          this.recordError(err);
        }
      } finally {
        entry.close();
      }
    })();
  }

  private async connectRemote(signal: AbortSignal): Promise<{
    socket: tls.TLSSocket;
    rest: Buffer;
    ticket: PortConnectionResponse;
  }> {
    const deadline = performance.now() + this.connectTimeoutMs;
    const remaining = (timeoutMessage: string) => {
      const left = deadline - performance.now();
      if (left <= 0) {
        throw new PortConnectionError(timeoutMessage);
      }
      return left;
    };

    const mintOp = createOperationAbort(
      remaining("Timed out authorizing sandbox port connection"),
      "Timed out authorizing sandbox port connection",
      signal,
    );
    let ticket: PortConnectionResponse;
    try {
      ticket = await raceAbort(this.mintTicket(mintOp.signal), mintOp.signal);
    } finally {
      mintOp.cleanup();
    }
    const parsed = parseTicket(ticket, this.authority);
    const socket = await openPinnedTLS(
      parsed.host,
      parsed.port,
      parsed.pinHex,
      remaining("Timed out establishing node TLS connection"),
      signal,
    );
    try {
      const req =
        `CONNECT ${this.authority} HTTP/1.1\r\n` +
        `Host: ${this.authority}\r\n` +
        `Proxy-Authorization: Bearer ${parsed.token}\r\n\r\n`;
      const statusPromise = readNodeHTTPStatus(
        socket,
        200,
        remaining("Timed out reading node HTTP response"),
        signal,
      );
      socket.write(req, "ascii");
      const rest = await statusPromise;
      return { socket, rest, ticket };
    } catch (err) {
      safeDestroy(socket);
      throw err;
    }
  }

  private async renewOnce(
    previous: PortConnectionResponse,
    timeoutMs: number,
    signal: AbortSignal,
  ): Promise<PortConnectionResponse> {
    if (!this.renewTicket) {
      throw new PortConnectionError("No lease renewal callback is configured");
    }
    const deadline = performance.now() + timeoutMs;
    const remaining = (timeoutMessage: string) => {
      const left = deadline - performance.now();
      if (left <= 0) {
        throw new PortConnectionError(timeoutMessage);
      }
      return left;
    };

    const renewOp = createOperationAbort(
      remaining("Timed out renewing sandbox port connection"),
      "Timed out renewing sandbox port connection",
      signal,
    );
    let ticket: PortConnectionResponse;
    try {
      ticket = await raceAbort(this.renewTicket(previous, renewOp.signal), renewOp.signal);
    } finally {
      renewOp.cleanup();
    }
    if (
      ticket.url !== previous.url ||
      ticket.tls_cert_sha256 !== previous.tls_cert_sha256 ||
      ticket.authority !== previous.authority ||
      ticket.connection_id !== previous.connection_id
    ) {
      throw new PortConnectionError("Connection identity changed during renewal");
    }
    const parsed = parseTicket(ticket, this.authority);
    const socket = await openPinnedTLS(
      parsed.host,
      parsed.port,
      parsed.pinHex,
      remaining("Timed out establishing node TLS connection"),
      signal,
    );
    try {
      const req =
        `POST /v1/port-connections/${ticket.connection_id}/renew HTTP/1.1\r\n` +
        `Host: ${parsed.netloc}\r\n` +
        `Authorization: Bearer ${parsed.token}\r\n` +
        "Content-Length: 0\r\n" +
        "Connection: close\r\n\r\n";
      const statusPromise = readNodeHTTPStatus(
        socket,
        204,
        remaining("Timed out reading node HTTP response"),
        signal,
      );
      socket.write(req, "ascii");
      await statusPromise;
      return ticket;
    } finally {
      safeDestroy(socket);
    }
  }

  private async maintainLease(initial: PortConnectionResponse, signal: AbortSignal): Promise<void> {
    let ticket = initial;
    let deadline = performance.now() + leaseRemainingMs(ticket);
    let delay = Math.min(MAX_RENEW_INTERVAL_MS, (deadline - performance.now()) / 3);
    let backoff = 1000;

    while (!signal.aborted) {
      let remaining = deadline - performance.now();
      if (remaining <= 0) {
        throw new PortConnectionError("Connection lease expired before renewal succeeded");
      }
      await sleepAbortable(Math.min(delay, remaining), signal);
      if (signal.aborted) return;

      remaining = deadline - performance.now();
      if (remaining <= 0) continue;

      try {
        const renewed = await this.renewOnce(
          ticket,
          Math.min(this.connectTimeoutMs, remaining),
          signal,
        );
        ticket = renewed;
        deadline = performance.now() + leaseRemainingMs(ticket);
        delay = Math.min(MAX_RENEW_INTERVAL_MS, (deadline - performance.now()) / 3);
        backoff = 1000;
      } catch (err: unknown) {
        if (signal.aborted) return;
        if (!isTransientPortError(err)) {
          throw err;
        }
        delay = Math.min(backoff, 60_000);
        backoff = Math.min(backoff * 2, 60_000);
      }
    }
  }
}
