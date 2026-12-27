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
  renewTicket?: (previous: PortConnectionResponse) => Promise<PortConnectionResponse>;
}

interface ParsedTicket {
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

function parseTicket(ticket: PortConnectionResponse, authority: string): ParsedTicket {
  let parsed: URL;
  try {
    parsed = new URL(ticket.url);
  } catch {
    throw new PortConnectionError("Invalid or expired node connection ticket");
  }
  const portNum = Number(parsed.port);
  const expiresMs = Date.parse(ticket.expires_at);
  const valid =
    parsed.protocol === "https:" &&
    parsed.hostname.length > 0 &&
    parsed.port.length > 0 &&
    Number.isInteger(portNum) &&
    portNum >= 1 &&
    portNum <= 65535 &&
    parsed.origin === ticket.url &&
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

  return {
    host: parsed.hostname.replace(/^\[|\]$/g, ""),
    port: portNum,
    netloc: parsed.host,
    pinHex: ticket.tls_cert_sha256,
    token: ticket.token,
  };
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

function withTimeout<T>(promise: Promise<T>, timeoutMs: number, message: string): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new PortConnectionError(message));
    }, timeoutMs);
    timer.unref?.();
    promise.then(
      (val) => {
        clearTimeout(timer);
        resolve(val);
      },
      (err: unknown) => {
        clearTimeout(timer);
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
): Promise<tls.TLSSocket> {
  return new Promise((resolve, reject) => {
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

    const fail = (err: Error) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      socket.destroy();
      reject(err);
    };

    const timer = setTimeout(() => {
      fail(new PortConnectionError("Timed out establishing node TLS connection"));
    }, timeoutMs);
    timer.unref?.();

    socket.once("error", (err) => {
      fail(
        err instanceof PortConnectionError
          ? err
          : new PortConnectionError("Failed to connect to node TLS endpoint", { cause: err }),
      );
    });

    socket.once("secureConnect", () => {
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
      clearTimeout(timer);
      resolve(socket);
    });
  });
}

function readNodeHTTPStatus(
  socket: tls.TLSSocket,
  expectedStatus: number,
  timeoutMs: number,
): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    let settled = false;
    const chunks: Buffer[] = [];
    let total = 0;
    const sep = Buffer.from("\r\n\r\n", "ascii");

    const cleanup = () => {
      clearTimeout(timer);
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

    const timer = setTimeout(() => {
      fail(new PortConnectionError("Timed out reading node HTTP response"));
    }, timeoutMs);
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
      const firstLine = head.split("\r\n", 1)[0] ?? "";
      const parts = firstLine.split(" ");
      if (parts.length < 2 || parts[0] !== "HTTP/1.1" || !/^\d{3}$/.test(parts[1] ?? "")) {
        fail(new PortConnectionError("Invalid node HTTP response"));
        return;
      }
      const status = Number(parts[1]);
      if (status !== expectedStatus) {
        fail(
          new PortConnectionError(`Node refused the port connection request (HTTP ${status})`, {
            status,
          }),
        );
        return;
      }
      settled = true;
      cleanup();
      resolve(rest);
    };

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
  private readonly mintTicket: () => Promise<PortConnectionResponse>;
  private readonly renewTicket?: (prev: PortConnectionResponse) => Promise<PortConnectionResponse>;
  private readonly authority: string;
  private readonly connectTimeoutMs: number;
  private readonly requestedLocalPort: number;
  private server: net.Server | null = null;
  private started = false;
  private closed = false;
  private lastError: Error | null = null;
  private readonly activeConnections = new Set<{ close: () => void }>();
  private readonly onCloseCallback?: () => void;

  constructor(
    mintTicket: () => Promise<PortConnectionResponse>,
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
    if (this.started || this.closed) {
      throw new Error("Port connection cannot be reused");
    }
    const server = net.createServer((socket) => {
      this.handleLocalSocket(socket);
    });
    this.server = server;

    await new Promise<void>((resolve, reject) => {
      const onError = (err: Error) => {
        server.off("listening", onListening);
        reject(err);
      };
      const onListening = () => {
        server.off("error", onError);
        const addr = server.address();
        if (!addr || typeof addr === "string") {
          reject(new Error("Unexpected local listener address"));
          return;
        }
        this._port = addr.port;
        this.started = true;
        resolve();
      };
      server.once("error", onError);
      server.once("listening", onListening);
      server.listen(this.requestedLocalPort, this.host);
    });
    return this;
  }

  async close(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    this.onCloseCallback?.();
    for (const active of Array.from(this.activeConnections)) {
      active.close();
    }
    this.activeConnections.clear();
    const server = this.server;
    this.server = null;
    if (!server) return;
    await new Promise<void>((resolve) => {
      server.close(() => resolve());
    });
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
      local.destroy();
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
        local.destroy();
        remote?.destroy();
        this.activeConnections.delete(entry);
      },
    };
    this.activeConnections.add(entry);

    void (async () => {
      try {
        const connected = await this.connectRemote();
        if (finished || this.closed) {
          connected.socket.destroy();
          return;
        }
        remote = connected.socket;

        if (connected.rest.length > 0) {
          local.write(connected.rest);
        }

        const shutdownBoth = () => entry.close();
        local.once("close", shutdownBoth);
        local.once("end", shutdownBoth);
        local.once("error", shutdownBoth);
        remote.once("close", shutdownBoth);
        remote.once("end", shutdownBoth);
        remote.once("error", shutdownBoth);

        local.pipe(remote);
        remote.pipe(local);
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

  private async connectRemote(): Promise<{
    socket: tls.TLSSocket;
    rest: Buffer;
    ticket: PortConnectionResponse;
  }> {
    const ticket = await withTimeout(
      this.mintTicket(),
      this.connectTimeoutMs,
      "Timed out authorizing sandbox port connection",
    );
    const parsed = parseTicket(ticket, this.authority);
    const socket = await openPinnedTLS(parsed.host, parsed.port, parsed.pinHex, this.connectTimeoutMs);
    try {
      const req =
        `CONNECT ${this.authority} HTTP/1.1\r\n` +
        `Host: ${this.authority}\r\n` +
        `Proxy-Authorization: Bearer ${parsed.token}\r\n\r\n`;
      const statusPromise = readNodeHTTPStatus(socket, 200, this.connectTimeoutMs);
      socket.write(req, "ascii");
      const rest = await statusPromise;
      return { socket, rest, ticket };
    } catch (err) {
      socket.destroy();
      throw err;
    }
  }

  private async renewOnce(previous: PortConnectionResponse): Promise<PortConnectionResponse> {
    if (!this.renewTicket) {
      throw new PortConnectionError("No lease renewal callback is configured");
    }
    const ticket = await withTimeout(
      this.renewTicket(previous),
      this.connectTimeoutMs,
      "Timed out renewing sandbox port connection",
    );
    if (
      ticket.url !== previous.url ||
      ticket.tls_cert_sha256 !== previous.tls_cert_sha256 ||
      ticket.authority !== previous.authority ||
      ticket.connection_id !== previous.connection_id
    ) {
      throw new PortConnectionError("Connection identity changed during renewal");
    }
    const parsed = parseTicket(ticket, this.authority);
    const socket = await openPinnedTLS(parsed.host, parsed.port, parsed.pinHex, this.connectTimeoutMs);
    try {
      const req =
        `POST /v1/port-connections/${ticket.connection_id}/renew HTTP/1.1\r\n` +
        `Host: ${parsed.netloc}\r\n` +
        `Authorization: Bearer ${parsed.token}\r\n` +
        "Content-Length: 0\r\n" +
        "Connection: close\r\n\r\n";
      const statusPromise = readNodeHTTPStatus(socket, 204, this.connectTimeoutMs);
      socket.write(req, "ascii");
      await statusPromise;
      return ticket;
    } finally {
      socket.destroy();
    }
  }

  private async maintainLease(initial: PortConnectionResponse, signal: AbortSignal): Promise<void> {
    let ticket = initial;
    let deadline = Date.now() + leaseRemainingMs(ticket);
    let delay = Math.min(MAX_RENEW_INTERVAL_MS, (deadline - Date.now()) / 3);
    let backoff = 1000;

    while (!signal.aborted) {
      let remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new PortConnectionError("Connection lease expired before renewal succeeded");
      }
      await sleepAbortable(Math.min(delay, remaining), signal);
      if (signal.aborted) return;

      remaining = deadline - Date.now();
      if (remaining <= 0) continue;

      try {
        const renewed = await withTimeout(
          this.renewOnce(ticket),
          Math.min(this.connectTimeoutMs, remaining),
          "Timed out renewing sandbox port connection",
        );
        ticket = renewed;
        deadline = Date.now() + leaseRemainingMs(ticket);
        delay = Math.min(MAX_RENEW_INTERVAL_MS, (deadline - Date.now()) / 3);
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
