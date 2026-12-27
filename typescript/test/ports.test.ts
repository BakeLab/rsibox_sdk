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
import { closeServer, listen } from "./http.js";

interface MockPortNode {
  url: string;
  certPin: string;
  connectCalls: number;
  renewCalls: number;
  sawToken: boolean;
  rejectRenew: boolean;
  close: () => Promise<void>;
}

async function startMockPortNode(preloadBanner = ""): Promise<MockPortNode> {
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
    close: async () => {},
  };

  const server = tls.createServer({ key, cert, ALPNProtocols: ["http/1.1"] }, (socket) => {
    sockets.add(socket);
    socket.once("close", () => sockets.delete(socket));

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
});
