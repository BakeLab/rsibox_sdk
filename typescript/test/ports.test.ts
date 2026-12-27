import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import tls from "node:tls";
import { describe, it } from "node:test";
import { PortConnectionError, RsiboxClient, SandboxPortConnection } from "../src/index.js";
import { parseTicket } from "../src/ports.js";
import { closeServer, listen } from "./http.js";

interface MockPortNode {
  url: string;
  certPin: string;
  connectCalls: number;
  renewCalls: number;
  sawToken: boolean;
  rejectRenew: boolean;
  onConnect?: (socket: tls.TLSSocket, rest: Buffer, rawSocket: net.Socket) => void;
  close: () => Promise<void>;
}

async function startMockPortNode(
  preloadBanner = "",
  opts?: { onConnect?: (socket: tls.TLSSocket, rest: Buffer, rawSocket: net.Socket) => void },
): Promise<MockPortNode> {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "rsibox-port-test-"));
  const keyPath = path.join(tmpDir, "node.key");
  const certPath = path.join(tmpDir, "node.crt");
  execFileSync("openssl", [
    "req",
    "-x509",
    "-newkey",
    "ec",
    "-pkeyopt",
    "ec_paramgen_curve:prime256v1",
    "-nodes",
    "-keyout",
    keyPath,
    "-out",
    certPath,
    "-days",
    "1",
    "-subj",
    "/CN=mock-port-node",
    "-addext",
    "subjectAltName=IP:127.0.0.1",
  ]);
  const key = fs.readFileSync(keyPath);
  const cert = fs.readFileSync(certPath);
  fs.rmSync(tmpDir, { recursive: true, force: true });

  const x509 = new crypto.X509Certificate(cert);
  const certPin = crypto.createHash("sha256").update(x509.raw).digest("hex");

  const sockets = new Set<tls.TLSSocket>();
  const state: MockPortNode = {
    url: "",
    certPin,
    connectCalls: 0,
    renewCalls: 0,
    sawToken: false,
    rejectRenew: false,
    onConnect: opts?.onConnect,
    close: async () => {},
  };

  const secureContext = tls.createSecureContext({ key, cert });
  const server = net.createServer((rawSocket) => {
    rawSocket.on("error", () => {});
    const socket = new tls.TLSSocket(rawSocket, {
      isServer: true,
      secureContext,
      ALPNProtocols: ["http/1.1"],
    });
    sockets.add(socket);
    socket.on("error", () => {});
    socket.once("close", () => sockets.delete(socket));

    socket.once("secure", () => {
      let buf = Buffer.alloc(0);
      const sep = Buffer.from("\r\n\r\n", "ascii");
      const onData = (chunk: Buffer) => {
        buf = Buffer.concat([buf, chunk]);
        const idx = buf.indexOf(sep);
        if (idx === -1) return;
        socket.off("data", onData);

        const head = buf.subarray(0, idx).toString("latin1");
        const rest = buf.subarray(idx + 4);
        const lines = head.split("\r\n");
        const reqParts = (lines[0] ?? "").split(" ");
        const method = reqParts[0] ?? "";
        const headers: Record<string, string> = {};
        for (const line of lines.slice(1)) {
          const colon = line.indexOf(":");
          if (colon > 0) {
            headers[line.slice(0, colon).trim().toLowerCase()] = line.slice(colon + 1).trim();
          }
        }
        if (headers["proxy-authorization"] || headers["authorization"]) {
          state.sawToken = true;
        }

        if (method === "CONNECT") {
          state.connectCalls += 1;
          if (!headers["proxy-authorization"]?.startsWith("Bearer tok_")) {
            socket.end("HTTP/1.1 401 Unauthorized\r\n\r\n");
            return;
          }
          if (state.onConnect) {
            state.onConnect(socket, rest, rawSocket);
            return;
          }
          socket.write(
            `HTTP/1.1 200 Connection Established\r\nCache-Control: no-store\r\n\r\n${preloadBanner}`,
          );
          if (rest.length > 0) {
            socket.write(rest);
          }
          socket.on("data", (data: Buffer) => {
            if (!socket.destroyed) socket.write(data);
          });
          return;
        }

        if (method === "POST") {
          state.renewCalls += 1;
          if (state.rejectRenew) {
            socket.end("HTTP/1.1 409 Conflict\r\n\r\n");
            return;
          }
          if (!headers["authorization"]?.startsWith("Bearer tok_renew_")) {
            socket.end("HTTP/1.1 401 Unauthorized\r\n\r\n");
            return;
          }
          socket.end("HTTP/1.1 204 No Content\r\n\r\n");
          return;
        }

        socket.end("HTTP/1.1 400 Bad Request\r\n\r\n");
      };
      socket.on("data", onData);
    });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
  const addr = server.address();
  assert.ok(addr && typeof addr !== "string");
  state.url = `https://127.0.0.1:${addr.port}`;
  state.close = async () => {
    for (const s of sockets) s.destroy();
    await new Promise<void>((resolve) => server.close(() => resolve()));
  };
  return state;
}

function readExact(socket: net.Socket, len: number, timeoutMs = 3000): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    let total = 0;
    const timer = setTimeout(() => {
      cleanup();
      reject(new Error(`timed out reading ${len} bytes (got ${total})`));
    }, timeoutMs);
    const cleanup = () => {
      clearTimeout(timer);
      socket.off("data", onData);
      socket.off("error", onErr);
      socket.off("close", onClose);
    };
    const onErr = (err: Error) => {
      cleanup();
      reject(err);
    };
    const onClose = () => {
      cleanup();
      reject(new Error("socket closed early"));
    };
    const onData = (chunk: Buffer) => {
      chunks.push(chunk);
      total += chunk.length;
      if (total >= len) {
        cleanup();
        resolve(Buffer.concat(chunks, total).subarray(0, len));
      }
    };
    socket.on("data", onData);
    socket.once("error", onErr);
    socket.once("close", onClose);
  });
}

describe("SandboxPortConnection (TypeScript)", () => {
  it("forwards loopback TCP over pinned TLS CONNECT with preloaded banner", async () => {
    const node = await startMockPortNode("HELLO:");
    let cpCalls = 0;
    const gw = http.createServer((req, res) => {
      if (req.method !== "POST" || req.url !== "/compute/v1/sandboxes/sb_ts_1/port-connections") {
        res.writeHead(404);
        res.end();
        return;
      }
      cpCalls += 1;
      const now = Date.now();
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(
        JSON.stringify({
          url: node.url,
          tls_cert_sha256: node.certPin,
          authority: "sb_ts_1:8888",
          token: "tok_initial",
          renew_token: "rtok_1",
          connection_id: "conn_ts_1",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        }),
      );
    });
    const baseUrl = await listen(gw);

    const client = new RsiboxClient({ baseUrl, apiKey: "rsi_ts_port_key", project: "default" });
    try {
      const fwd = await client.connectSandboxPort("sb_ts_1", 8888);
      assert.match(fwd.url, /^http:\/\/127\.0\.0\.1:\d+$/);

      const sock = net.createConnection({ host: fwd.host, port: fwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      sock.write("world");
      const got = await readExact(sock, "HELLO:world".length);
      assert.equal(got.toString("utf8"), "HELLO:world");
      sock.destroy();

      fwd.check();
      assert.equal(cpCalls, 1);
      assert.equal(node.connectCalls, 1);
      await client.close();
      assert.throws(() => fwd.url, /not open/);
    } finally {
      await closeServer(gw);
      await node.close();
    }
  });

  it("rejects TLS certificate pin mismatch before transmitting token", async () => {
    const node = await startMockPortNode();
    const wrongPin = node.certPin === "0".repeat(64) ? "1".repeat(64) : "0".repeat(64);
    const fwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: node.url,
          tls_cert_sha256: wrongPin,
          authority: "sb_ts_2:8888",
          token: "tok_must_never_leak",
          renew_token: "rtok_1",
          connection_id: "conn_ts_2",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        };
      },
      "sb_ts_2:8888",
    );
    await fwd.start();
    try {
      const sock = net.createConnection({ host: fwd.host, port: fwd.port });
      await new Promise<void>((resolve) => {
        sock.once("close", () => resolve());
        sock.once("error", () => resolve());
      });
      assert.throws(
        () => fwd.check(),
        (err: unknown) => err instanceof PortConnectionError && /pin/.test(err.message),
      );
      assert.equal(node.sawToken, false);
    } finally {
      await fwd.close();
      await node.close();
    }
  });

  it("renews lease automatically and closes stream on non-transient refusal", async () => {
    const node = await startMockPortNode();
    let renewSeq = 0;
    const fwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: node.url,
          tls_cert_sha256: node.certPin,
          authority: "sb_ts_3:8888",
          token: "tok_initial",
          renew_token: "rtok_0",
          connection_id: "conn_ts_3",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 600).toISOString(),
        };
      },
      "sb_ts_3:8888",
      {
        renewTicket: async (prev) => {
          renewSeq += 1;
          const now = Date.now();
          return {
            ...prev,
            token: `tok_renew_${renewSeq}`,
            renew_token: `rtok_${renewSeq}`,
            expires_at: new Date(now + 300_000).toISOString(),
            lease_expires_at: new Date(now + 600).toISOString(),
          };
        },
      },
    );
    await fwd.start();
    try {
      const sock = net.createConnection({ host: fwd.host, port: fwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });

      const deadline = Date.now() + 3000;
      while (node.renewCalls < 1 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 25));
      }
      assert.ok(node.renewCalls >= 1, "expected at least one node lease renewal");

      sock.write("ping");
      const pong = await readExact(sock, 4);
      assert.equal(pong.toString("utf8"), "ping");

      node.rejectRenew = true;
      await new Promise<void>((resolve) => {
        sock.once("close", () => resolve());
        sock.once("error", () => resolve());
      });
      assert.throws(
        () => fwd.check(),
        (err: unknown) => err instanceof PortConnectionError && err.status === 409,
      );
    } finally {
      await fwd.close();
      await node.close();
    }
  });

  it("handles early local RST without crashing, aborts ticket mint, and keeps check() clean", async () => {
    let mintStarted = false;
    let mintAborted = false;
    let markMintStarted!: () => void;
    const mintStartedPromise = new Promise<void>((resolve) => {
      markMintStarted = resolve;
    });
    let markMintAborted!: () => void;
    const mintAbortedPromise = new Promise<void>((resolve) => {
      markMintAborted = resolve;
    });

    const fwd = new SandboxPortConnection(
      (signal) =>
        new Promise((_resolve, reject) => {
          mintStarted = true;
          markMintStarted();
          const onAbort = () => {
            mintAborted = true;
            markMintAborted();
            reject(signal?.reason ?? new Error("aborted"));
          };
          if (signal?.aborted) {
            onAbort();
            return;
          }
          signal?.addEventListener("abort", onAbort, { once: true });
        }),
      "sb_ts_rst:8888",
      { connectTimeoutMs: 5_000 },
    );
    await fwd.start();
    try {
      const sock = net.createConnection({ host: fwd.host, port: fwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      await mintStartedPromise;
      assert.equal(mintStarted, true);

      // Force immediate TCP RST before connectRemote completes.
      sock.resetAndDestroy();
      await Promise.race([
        mintAbortedPromise,
        new Promise<never>((_, reject) =>
          setTimeout(() => reject(new Error("timed out waiting for mintTicket abort")), 2_000),
        ),
      ]);
      assert.equal(mintAborted, true);
      fwd.check();
    } finally {
      await fwd.close();
    }

    // Also verify a mid-stream local client RST does not poison check().
    const node = await startMockPortNode("OK");
    const liveFwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: node.url,
          tls_cert_sha256: node.certPin,
          authority: "sb_ts_rst_live:8888",
          token: "tok_rst_live",
          renew_token: "rtok_rst_live",
          connection_id: "conn_ts_rst_live",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        };
      },
      "sb_ts_rst_live:8888",
    );
    await liveFwd.start();
    try {
      const sock = net.createConnection({ host: liveFwd.host, port: liveFwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      const banner = await readExact(sock, 2);
      assert.equal(banner.toString("utf8"), "OK");
      sock.resetAndDestroy();
      await new Promise((r) => setTimeout(r, 30));
      liveFwd.check();
    } finally {
      await liveFwd.close();
      await node.close();
    }
  });

  it("parses explicit :443 and canonical IPv6 tickets and rejects malformed ticket URLs", () => {
    const now = Date.now();
    const base = {
      tls_cert_sha256: "a".repeat(64),
      authority: "sb_ts_url:8888",
      token: "tok_valid",
      renew_token: "rtok_valid",
      connection_id: "conn_ts_url",
      expires_at: new Date(now + 300_000).toISOString(),
      lease_expires_at: new Date(now + 1_800_000).toISOString(),
    };

    const p443 = parseTicket({ ...base, url: "https://node.example.com:443" }, "sb_ts_url:8888");
    assert.deepEqual(
      { host: p443.host, port: p443.port, netloc: p443.netloc },
      { host: "node.example.com", port: 443, netloc: "node.example.com:443" },
    );

    const pIPv4 = parseTicket({ ...base, url: "https://127.0.0.1:443" }, "sb_ts_url:8888");
    assert.deepEqual(
      { host: pIPv4.host, port: pIPv4.port, netloc: pIPv4.netloc },
      { host: "127.0.0.1", port: 443, netloc: "127.0.0.1:443" },
    );

    const pV6Default = parseTicket({ ...base, url: "https://[::1]:443" }, "sb_ts_url:8888");
    assert.deepEqual(
      { host: pV6Default.host, port: pV6Default.port, netloc: pV6Default.netloc },
      { host: "::1", port: 443, netloc: "[::1]:443" },
    );

    const pV6Custom = parseTicket({ ...base, url: "https://[2001:db8::1]:8443" }, "sb_ts_url:8888");
    assert.deepEqual(
      { host: pV6Custom.host, port: pV6Custom.port, netloc: pV6Custom.netloc },
      { host: "2001:db8::1", port: 8443, netloc: "[2001:db8::1]:8443" },
    );

    const invalidUrls = [
      "https://node.example.com",
      "https://[::1]",
      "https://node.example.com:443/",
      "https://node.example.com:443/path",
      "https://node.example.com:443?q=1",
      "https://node.example.com:443#frag",
      "https://user:pass@node.example.com:443",
      " https://node.example.com:443",
      "https://node.example.com:443\r\n",
      "https://node.example.com:0",
      "https://node.example.com:0443",
      "https://node.example.com:65536",
      "http://127.0.0.1:443",
    ];
    for (const url of invalidUrls) {
      assert.throws(
        () => parseTicket({ ...base, url }, "sb_ts_url:8888"),
        PortConnectionError,
        `expected rejection for ${JSON.stringify(url)}`,
      );
    }
  });

  it("drains large buffered Connection: close responses without truncation on remote EOF", async () => {
    const body = crypto.randomBytes(2 * 1024 * 1024);
    const expectedHttp = Buffer.concat([
      Buffer.from(
        `HTTP/1.1 200 OK\r\nContent-Length: ${body.length}\r\nConnection: close\r\n\r\n`,
        "ascii",
      ),
      body,
    ]);
    const expectedSha = crypto.createHash("sha256").update(expectedHttp).digest("hex");

    const node = await startMockPortNode("", {
      onConnect: (socket) => {
        socket.write("HTTP/1.1 200 Connection Established\r\n\r\n");
        let reqBuf = "";
        const onReq = (chunk: Buffer) => {
          reqBuf += chunk.toString("latin1");
          if (!reqBuf.includes("\r\n\r\n")) return;
          socket.off("data", onReq);
          // Write the full response and immediately close the remote TLS stream.
          socket.end(expectedHttp);
        };
        socket.on("data", onReq);
      },
    });

    const fwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: node.url,
          tls_cert_sha256: node.certPin,
          authority: "sb_ts_drain:8888",
          token: "tok_drain",
          renew_token: "rtok_drain",
          connection_id: "conn_ts_drain",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        };
      },
      "sb_ts_drain:8888",
    );
    await fwd.start();
    try {
      const sock = net.createConnection({ host: fwd.host, port: fwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      sock.write("GET /big HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n");

      const chunks: Buffer[] = [];
      let pausedOnce = false;
      const received = await new Promise<Buffer>((resolve, reject) => {
        sock.on("data", (chunk: Buffer) => {
          chunks.push(chunk);
          // Briefly apply backpressure so bytes remain buffered when remote sends EOF.
          if (!pausedOnce) {
            pausedOnce = true;
            sock.pause();
            setTimeout(() => sock.resume(), 30);
          }
        });
        sock.once("end", () => resolve(Buffer.concat(chunks)));
        sock.once("error", reject);
      });

      assert.equal(received.length, expectedHttp.length);
      assert.equal(crypto.createHash("sha256").update(received).digest("hex"), expectedSha);
      fwd.check();
    } finally {
      await fwd.close();
      await node.close();
    }
  });

  it("records remote mid-stream errors while rejecting invalid HTTP/1.1 header framing", async () => {
    // 1. Invalid header line ending (bare LF) rejected.
    const badNode = await startMockPortNode("", {
      onConnect: (socket) => {
        socket.end("HTTP/1.1 200 OK\nBad: header\r\n\r\n");
      },
    });
    const badFwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: badNode.url,
          tls_cert_sha256: badNode.certPin,
          authority: "sb_ts_hdr:8888",
          token: "tok_hdr",
          renew_token: "rtok_hdr",
          connection_id: "conn_ts_hdr",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        };
      },
      "sb_ts_hdr:8888",
    );
    await badFwd.start();
    try {
      const sock = net.createConnection({ host: badFwd.host, port: badFwd.port });
      await new Promise<void>((resolve) => {
        sock.once("close", () => resolve());
        sock.once("error", () => resolve());
      });
      assert.throws(
        () => badFwd.check(),
        (err: unknown) => err instanceof PortConnectionError && /Invalid node HTTP response/.test(err.message),
      );
    } finally {
      await badFwd.close();
      await badNode.close();
    }

    // 2. Remote abrupt RST mid-stream is recorded in check().
    const rstNode = await startMockPortNode("", {
      onConnect: (socket, _rest, rawSocket) => {
        socket.write("HTTP/1.1 200 Connection Established\r\n\r\nREADY");
        socket.once("data", () => {
          rawSocket.resetAndDestroy();
        });
      },
    });
    const rstFwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: rstNode.url,
          tls_cert_sha256: rstNode.certPin,
          authority: "sb_ts_err:8888",
          token: "tok_err",
          renew_token: "rtok_err",
          connection_id: "conn_ts_err",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 1_800_000).toISOString(),
        };
      },
      "sb_ts_err:8888",
    );
    await rstFwd.start();
    try {
      const sock = net.createConnection({ host: rstFwd.host, port: rstFwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      const ready = await readExact(sock, 5);
      assert.equal(ready.toString("utf8"), "READY");
      sock.write("trigger");
      await new Promise<void>((resolve) => {
        sock.once("close", () => resolve());
        sock.once("error", () => resolve());
      });
      // Give the remote error event a tick to propagate.
      await new Promise((r) => setTimeout(r, 25));
      assert.throws(() => rstFwd.check(), PortConnectionError);
    } finally {
      await rstFwd.close();
      await rstNode.close();
    }
  });

  it("caches closePromise, aborts concurrent start(), and cancels in-flight renewal on close()", async () => {
    const concurrentFwd = new SandboxPortConnection(
      async () => {
        throw new Error("should not mint");
      },
      "sb_ts_race:8888",
    );
    const startPromise = concurrentFwd.start();
    const close1 = concurrentFwd.close();
    const close2 = concurrentFwd.close();
    assert.equal(close1, close2);
    await assert.rejects(() => startPromise, /closed/);
    await close1;

    const node = await startMockPortNode();
    let renewStarted!: () => void;
    const renewStartedPromise = new Promise<void>((resolve) => {
      renewStarted = resolve;
    });
    let renewAborted = false;

    const renewFwd = new SandboxPortConnection(
      async () => {
        const now = Date.now();
        return {
          url: node.url,
          tls_cert_sha256: node.certPin,
          authority: "sb_ts_renew_abort:8888",
          token: "tok_initial",
          renew_token: "rtok_0",
          connection_id: "conn_ts_renew_abort",
          expires_at: new Date(now + 300_000).toISOString(),
          lease_expires_at: new Date(now + 300).toISOString(),
        };
      },
      "sb_ts_renew_abort:8888",
      {
        renewTicket: (_prev, signal) =>
          new Promise((_resolve, reject) => {
            renewStarted();
            const onAbort = () => {
              renewAborted = true;
              reject(signal?.reason ?? new Error("aborted"));
            };
            if (signal?.aborted) {
              onAbort();
              return;
            }
            signal?.addEventListener("abort", onAbort, { once: true });
          }),
      },
    );
    await renewFwd.start();
    try {
      const sock = net.createConnection({ host: renewFwd.host, port: renewFwd.port });
      await new Promise<void>((resolve, reject) => {
        sock.once("connect", resolve);
        sock.once("error", reject);
      });
      await renewStartedPromise;
      await renewFwd.close();
      assert.equal(renewAborted, true);
      sock.destroy();
    } finally {
      await renewFwd.close();
      await node.close();
    }
  });
});
