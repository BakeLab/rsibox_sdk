import assert from "node:assert/strict";
import crypto from "node:crypto";
import http from "node:http";
import { it } from "node:test";
import { QuiesceError, RsiboxAPIError, RsiboxClient } from "../src/index.js";
import { closeServer, gateway, listen } from "./http.js";

const box = "/compute/v1/sandboxes/sb_1";
const wait = `${box}/wait?until_state=running&wait_s=25`;
const ids = { exec_id: "exec_1", run_id: "run_1" };
const done = { ...ids, sandbox_id: "sb_1", state: "done", exit_code: 0, oom_killed: false };
const page = {
  exec: done,
  stdout: { segments: [{ data: "first" }], next_since: 1 },
  stderr: { segments: [{ data: "warn" }], next_since: 3 },
  output_complete: true,
};
const cmd = { cmd: ["echo", "first"] };

it("waits for running without an initial GET and reports terminal reasons", async (t) => {
  const { client, requests } = await gateway(t,
    { body: { state: "running" } },
    { body: { state: "failed", state_reason: "out of capacity" } },
    { status: 403, body: { error: "forbidden" } },
  );
  assert.equal((await client.waitUntilRunning("sb_1")).state, "running");
  await assert.rejects(client.waitUntilRunning("sb_1"), /failed.*out of capacity/);
  await assert.rejects(client.waitUntilRunning("sb_1"), (err) => err instanceof RsiboxAPIError && err.status === 403);
  assert.deepEqual(requests.map((r) => r.url), [wait, wait, wait]);
});

for (const status of [400, 422]) {
  it(`falls back once to while_state on ${status} and reuses a known state`, async (t) => {
    const initialState = status === 400 ? "requested" : undefined;
    const { client, requests } = await gateway(t,
      { status, body: { error: "invalid_request" } },
      ...(initialState ? [] : [{ body: { state: "requested" } }]),
      { body: { state: "creating" } },
      { body: { state: "running" } },
    );
    assert.equal((await client.waitUntilRunning("sb_1", { initialState })).state, "running");
    assert.deepEqual(requests.map((r) => r.url), [
      wait,
      ...(initialState ? [] : [box]),
      `${box}/wait?while_state=requested&wait_s=25`,
      `${box}/wait?while_state=creating&wait_s=25`,
    ]);
  });
}

it("consumes a complete inline page with one request and resumes both cursors on partial output", async (t) => {
  const { client, requests } = await gateway(t,
    { body: { ...ids, ...page } },
    { body: { ...ids, ...page, output_complete: false } },
    { body: {
      exec: done,
      stdout: { segments: [{ data: " last" }], next_since: 2 },
      stderr: { segments: [], next_since: 3 },
      output_complete: true,
    } },
  );
  const first = await client.runCommand("sb_1", cmd, { idempotencyKey: "once" });
  assert.equal(first.stdout, "first");
  assert.equal(first.stderr, "warn");
  assert.equal(requests.length, 1);
  assert.equal(requests[0]?.headers["idempotency-key"], "once");
  const resumed = await client.runCommand("sb_1", cmd);
  assert.equal(resumed.stdout, "first last");
  assert.equal(resumed.stderr, "warn");
  assert.deepEqual(requests.map((r) => [r.method, r.url]), [
    ["POST", `${box}/exec?wait_s=25`],
    ["POST", `${box}/exec?wait_s=25`],
    ["GET", "/compute/v1/execs/exec_1/output?stdout_since=1&stderr_since=3&wait_s=25"],
  ]);
});

it("streams without delaying callbacks and accepts IDs-only creation responses", async (t) => {
  const { client, requests } = await gateway(t, { body: ids }, { body: page }, { body: ids }, { body: page });
  const result = await client.runCommand("sb_1", cmd);
  assert.equal(result.stdout, "first");
  const chunks: string[] = [];
  await client.runCommand("sb_1", cmd, { onStderr: (chunk) => chunks.push(chunk) });
  assert.deepEqual(chunks, ["warn"]);
  const output = "/compute/v1/execs/exec_1/output?stdout_since=0&stderr_since=0&wait_s=25";
  assert.deepEqual(requests.map((r) => r.url), [`${box}/exec?wait_s=25`, output, `${box}/exec`, output]);
});

it("rejects malformed, inconsistent or non-advancing output before forwarding chunks", async (t) => {
  const invalid = [
    { ...ids, stdout: page.stdout },
    { ...ids, ...page, run_id: "different" },
    { ...ids, ...page, exec: { ...done, sandbox_id: "other" } },
    { ...ids, ...page, exec: { ...done, state: "pending" } },
    { ...ids, ...page, output_complete: "true" },
    { ...ids, ...page, stderr: { ...page.stderr, next_since: 0 } },
  ];
  const { client, requests } = await gateway(t, ...invalid.map((body) => ({ body })));
  const chunks: string[] = [];
  for (const _ of invalid) {
    await assert.rejects(client.runCommand("sb_1", cmd, { onStdout: (s) => chunks.push(s) }),
      /partial inline|different execution|non-terminal|completion flag|cursor/);
  }
  assert.equal(requests.length, invalid.length);
  assert.deepEqual(chunks, []);
});

it("never resubmits exec on 400 and preserves idempotencyKey", async (t) => {
  const { client, requests } = await gateway(t, { status: 400, body: { error: "unknown wait_s" } });
  await assert.rejects(
    client.runCommand("sb_1", cmd, { idempotencyKey: "once" }),
    (err: unknown) => err instanceof RsiboxAPIError && err.status === 400 && err.idempotencyKey === "once",
  );
  assert.equal(requests.length, 1);
  assert.equal(requests[0]?.url, `${box}/exec?wait_s=25`);
});

it("sends a bodyless quiesce with one key across retries and validates confirmation", async (t) => {
  const invalid = [
    { sandbox_id: "other" }, { exec_id: "" }, { run_id: null }, { state: "failed" },
    { exit_code: false }, { exit_code: 1 }, { oom_killed: true }, { oom_killed: undefined }, { oom_killed: 0 },
  ];
  const { client, requests } = await gateway(t,
    { status: 503, headers: { "Retry-After": "0" }, body: { error: "busy" } },
    { body: { ...done, sandbox_id: "sb/1", oom_killed: null } },
    { body: done },
    ...invalid.map((changes) => ({ body: { ...done, ...changes } })),
    { status: 502, body: { error: { code: "bad_gateway", detail: "down" } } },
  );
  await assert.rejects(client.quiesceSandbox("sb_1", { idempotencyKey: "" }), /Idempotency-Key/);
  assert.equal(requests.length, 0);
  assert.equal((await client.quiesceSandbox("sb/1")).oom_killed, null);
  assert.equal(requests.length, 2);
  const key = requests[0]?.headers["idempotency-key"];
  assert.ok(key);
  for (const request of requests) {
    assert.equal(request.method, "POST");
    assert.equal(request.url, "/compute/v1/sandboxes/sb%2F1/quiesce");
    assert.equal(request.body, "");
    assert.equal(request.headers["x-breadboard-project"], "team");
    assert.equal(request.headers["idempotency-key"], key);
  }
  assert.deepEqual(await client.quiesceSandbox("sb_1", { idempotencyKey: "verify" }), done);
  assert.equal(requests[2]?.headers["idempotency-key"], "verify");
  for (const [i] of invalid.entries()) {
    const idempotencyKey = `verify-${i}`;
    await assert.rejects(
      client.quiesceSandbox("sb_1", { idempotencyKey }),
      (err: unknown) => err instanceof QuiesceError && /quiesce/.test(err.message) && err.idempotencyKey === idempotencyKey,
    );
  }
  await assert.rejects(
    client.quiesceSandbox("sb_1", { idempotencyKey: "verify-http" }),
    (err: unknown) => err instanceof RsiboxAPIError && err.status === 502 && err.idempotencyKey === "verify-http",
  );

  // Transport failure wraps in QuiesceError carrying the retry key and cause.
  const dead = http.createServer();
  const deadUrl = await listen(dead);
  await closeServer(dead);
  const offline = new RsiboxClient({ baseUrl: deadUrl, apiKey: "rsi_test_token_typescript_123", project: "team" });
  await assert.rejects(
    offline.quiesceSandbox("sb_1", { idempotencyKey: "verify-net" }),
    (err: unknown) => err instanceof QuiesceError && err.idempotencyKey === "verify-net" && err.cause !== undefined,
  );
});

it("evicts direct-transfer unavailability cache when stopSandbox is called", async (t) => {
  const payload = Buffer.alloc(64 * 1024, 0xcd);
  const sha = crypto.createHash("sha256").update(payload).digest("hex");
  const { client, requests } = await gateway(t,
    { body: { available: false, reason: "node_no_direct_file" } },
    { body: { size: payload.length, sha256: sha } },
    { body: { size: payload.length, sha256: sha } },
    { body: { sandbox_id: "sb_1", state: "terminating" } },
    { body: { available: false, reason: "node_no_direct_file" } },
    { body: { size: payload.length, sha256: sha } },
  );
  await client.uploadFile("sb_1", "tmp/a.bin", payload);
  await client.uploadFile("sb_1", "tmp/a2.bin", payload);
  await client.stopSandbox("sb_1");
  await client.uploadFile("sb_1", "tmp/b.bin", payload);
  assert.deepEqual(
    requests.map((r) => `${r.method} ${r.url}`),
    [
      `POST ${box}/files/direct-transfer`,
      `POST ${box}/files`,
      `POST ${box}/files`,
      `POST ${box}/stop`,
      `POST ${box}/files/direct-transfer`,
      `POST ${box}/files`,
    ],
  );
});

it("enforces quiesce oom_killed contract matrix and idempotent replay", async (t) => {
  const missingOom = { exec_id: done.exec_id, run_id: done.run_id, sandbox_id: done.sandbox_id, state: done.state, exit_code: done.exit_code };
  const rejected = [
    { ...done, oom_killed: true },
    { ...done, oom_killed: "true" },
    { ...done, oom_killed: 0 },
    missingOom,
  ];
  const { client, requests } = await gateway(
    t,
    { status: 503, headers: { "Retry-After": "0" }, body: { error: { code: "service_busy", detail: "retry" } } },
    { body: { ...done, oom_killed: null } },
    { body: done },
    ...rejected.map((body) => ({ body })),
  );

  const replayed = await client.quiesceSandbox("sb_1", { idempotencyKey: "replay-1" });
  assert.equal(replayed.oom_killed, null);
  assert.equal(requests.length, 2);
  assert.equal(requests[0]?.headers["idempotency-key"], "replay-1");
  assert.equal(requests[1]?.headers["idempotency-key"], "replay-1");

  const okFalse = await client.quiesceSandbox("sb_1", { idempotencyKey: "ok-false" });
  assert.equal(okFalse.oom_killed, false);

  for (const [idx] of rejected.entries()) {
    const key = `rej-${idx}`;
    await assert.rejects(
      client.quiesceSandbox("sb_1", { idempotencyKey: key }),
      (err: unknown) => err instanceof QuiesceError && err.idempotencyKey === key,
    );
  }
});

it("does not permanently cache transient direct-transfer unavailability and invalidates capability cache on recovery", async (t) => {
  const putToken = "ts_direct_put_ticket_transient";
  let nodeUploads = 0;

  const nodeServer = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      if (req.method !== "PUT" || req.url !== "/v1/direct-file" || req.headers.authorization !== `Bearer ${putToken}`) {
        res.writeHead(401);
        res.end();
        return;
      }
      const raw = Buffer.concat(chunks);
      nodeUploads++;
      const sha256 = crypto.createHash("sha256").update(raw).digest("hex");
      const out = Buffer.from(JSON.stringify({ size: raw.length, sha256 }), "utf8");
      res.writeHead(200, { "Content-Type": "application/json", "Content-Length": String(out.length) });
      res.end(out);
    });
  });
  const nodeUrl = `${await listen(nodeServer)}/v1/direct-file`;
  t.after(() => closeServer(nodeServer));

  const ticketReplies = new Map<string, unknown[]>();
  const ticketProbes = new Map<string, number>();
  const cpUploads = new Map<string, number>();

  const gwServer = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const rawBody = Buffer.concat(chunks);
      const u = new URL(req.url ?? "/", "http://127.0.0.1");
      const sendJson = (status: number, body: unknown) => {
        const buf = Buffer.from(JSON.stringify(body), "utf8");
        res.writeHead(status, { "Content-Type": "application/json", "Content-Length": String(buf.length) });
        res.end(buf);
      };
      const m = /^\/compute\/v1\/sandboxes\/([^/]+)(\/.*)$/.exec(u.pathname);
      if (!m?.[1] || !m[2]) return sendJson(404, { error: { code: "not_found", detail: "not found" } });
      const sid = decodeURIComponent(m[1]);
      const tail = m[2];
      if (req.method === "POST" && tail === "/files/direct-transfer") {
        ticketProbes.set(sid, (ticketProbes.get(sid) ?? 0) + 1);
        const queue = ticketReplies.get(sid);
        if (queue && queue.length > 0) {
          return sendJson(200, queue.shift());
        }
        return sendJson(200, {
          available: true,
          url: nodeUrl,
          method: "PUT",
          token: putToken,
          max_bytes: 1073741824,
        });
      }
      if (req.method === "POST" && tail === "/files") {
        cpUploads.set(sid, (cpUploads.get(sid) ?? 0) + 1);
        const ct = String(req.headers["content-type"] ?? "");
        const boundary = ct.split("boundary=")[1]?.trim().replace(/^"|"$/g, "") ?? "";
        const sep = Buffer.from("\r\n\r\n");
        const start = rawBody.indexOf(sep) + sep.length;
        const end = rawBody.lastIndexOf(Buffer.from(`\r\n--${boundary}`));
        const fileBytes = rawBody.subarray(start, end);
        const sha256 = crypto.createHash("sha256").update(fileBytes).digest("hex");
        return sendJson(200, { size: fileBytes.length, sha256 });
      }
      if (req.method === "GET" && tail === "/wait") {
        return sendJson(200, { id: sid, state: "running" });
      }
      return sendJson(404, { error: { code: "not_found", detail: "not found" } });
    });
  });
  const baseUrl = await listen(gwServer);
  t.after(() => closeServer(gwServer));

  const client = new RsiboxClient({ baseUrl, apiKey: "rsi_test_token_typescript_123", project: "team" });
  const payload = Buffer.alloc(64 * 1024, 0xef);

  const transientCases: [string, unknown][] = [
    ["sb_offline", { available: false, reason: "node_offline" }],
    ["sb_creds", { available: false, reason: "node_credentials_unavailable" }],
    ["sb_empty_reason", { available: false, reason: "" }],
    ["sb_unknown_reason", { available: false, reason: "temporary_backend_error" }],
    ["sb_missing_avail", {}],
    ["sb_null_avail", { available: null }],
  ];
  for (const [sid, reply] of transientCases) {
    ticketReplies.set(sid, [reply]);
    const beforeNode = nodeUploads;
    assert.equal((await client.uploadFile(sid, "tmp/a.bin", payload)).size, payload.length);
    assert.equal(cpUploads.get(sid) ?? 0, 1);
    assert.equal(nodeUploads, beforeNode);

    // After node recovers, second upload MUST retry direct transfer and hit direct node.
    assert.equal((await client.uploadFile(sid, "tmp/b.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 2);
    assert.equal(cpUploads.get(sid) ?? 0, 1);
    assert.equal(nodeUploads, beforeNode + 1);
  }

  // Capability reasons ARE cached across transfers and invalidated on recovery wait.
  const capCases: [string, string, boolean][] = [
    ["sb_no_direct", "node_no_direct_file", true],
    ["sb_bad_domain", "invalid_tunnel_domain", false],
  ];
  for (const [sid, reason, useWaitUntil] of capCases) {
    ticketReplies.set(sid, [{ available: false, reason }]);
    const beforeNode = nodeUploads;
    assert.equal((await client.uploadFile(sid, "tmp/c1.bin", payload)).size, payload.length);
    assert.equal((await client.uploadFile(sid, "tmp/c2.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 1);
    assert.equal(cpUploads.get(sid) ?? 0, 2);
    assert.equal(nodeUploads, beforeNode);

    if (useWaitUntil) {
      assert.equal((await client.waitUntilRunning(sid)).state, "running");
    } else {
      assert.equal((await client.waitSandbox(sid, "starting", 5)).state, "running");
    }

    assert.equal((await client.uploadFile(sid, "tmp/c3.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 2);
    assert.equal(cpUploads.get(sid) ?? 0, 2);
    assert.equal(nodeUploads, beforeNode + 1);
  }
});

it("expires capability direct-transfer negative cache after bounded TTL using injectable clock", async (t) => {
  const putToken = "ts_direct_put_ticket_ttl";
  let nodeUploads = 0;

  const nodeServer = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      if (req.method !== "PUT" || req.url !== "/v1/direct-file" || req.headers.authorization !== `Bearer ${putToken}`) {
        res.writeHead(401);
        res.end();
        return;
      }
      const raw = Buffer.concat(chunks);
      nodeUploads++;
      const sha256 = crypto.createHash("sha256").update(raw).digest("hex");
      const out = Buffer.from(JSON.stringify({ size: raw.length, sha256 }), "utf8");
      res.writeHead(200, { "Content-Type": "application/json", "Content-Length": String(out.length) });
      res.end(out);
    });
  });
  const nodeUrl = `${await listen(nodeServer)}/v1/direct-file`;
  t.after(() => closeServer(nodeServer));

  const ticketReplies = new Map<string, unknown[]>();
  const ticketProbes = new Map<string, number>();
  const cpUploads = new Map<string, number>();

  const gwServer = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const rawBody = Buffer.concat(chunks);
      const u = new URL(req.url ?? "/", "http://127.0.0.1");
      const sendJson = (status: number, body: unknown) => {
        const buf = Buffer.from(JSON.stringify(body), "utf8");
        res.writeHead(status, { "Content-Type": "application/json", "Content-Length": String(buf.length) });
        res.end(buf);
      };
      const m = /^\/compute\/v1\/sandboxes\/([^/]+)(\/.*)$/.exec(u.pathname);
      if (!m?.[1] || !m[2]) return sendJson(404, { error: { code: "not_found", detail: "not found" } });
      const sid = decodeURIComponent(m[1]);
      const tail = m[2];
      if (req.method === "POST" && tail === "/files/direct-transfer") {
        ticketProbes.set(sid, (ticketProbes.get(sid) ?? 0) + 1);
        const queue = ticketReplies.get(sid);
        if (queue && queue.length > 0) {
          return sendJson(200, queue.shift());
        }
        return sendJson(200, {
          available: true,
          url: nodeUrl,
          method: "PUT",
          token: putToken,
          max_bytes: 1073741824,
        });
      }
      if (req.method === "POST" && tail === "/files") {
        cpUploads.set(sid, (cpUploads.get(sid) ?? 0) + 1);
        const ct = String(req.headers["content-type"] ?? "");
        const boundary = ct.split("boundary=")[1]?.trim().replace(/^"|"$/g, "") ?? "";
        const sep = Buffer.from("\r\n\r\n");
        const start = rawBody.indexOf(sep) + sep.length;
        const end = rawBody.lastIndexOf(Buffer.from(`\r\n--${boundary}`));
        const fileBytes = rawBody.subarray(start, end);
        const sha256 = crypto.createHash("sha256").update(fileBytes).digest("hex");
        return sendJson(200, { size: fileBytes.length, sha256 });
      }
      return sendJson(404, { error: { code: "not_found", detail: "not found" } });
    });
  });
  const baseUrl = await listen(gwServer);
  t.after(() => closeServer(gwServer));

  let fakeNow = 1_000_000;
  const client = new RsiboxClient({
    baseUrl,
    apiKey: "rsi_test_token_typescript_123",
    project: "team-ttl",
    now: () => fakeNow,
  });
  const payload = Buffer.alloc(64 * 1024, 0xaa);

  for (const [sid, reason] of [
    ["sb_ttl_no_direct", "node_no_direct_file"],
    ["sb_ttl_bad_domain", "invalid_tunnel_domain"],
  ] as const) {
    ticketReplies.set(sid, [{ available: false, reason }]);
    const beforeNode = nodeUploads;

    // Cached at t=fakeNow.
    assert.equal((await client.uploadFile(sid, "tmp/1.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 1);
    assert.equal(cpUploads.get(sid) ?? 0, 1);

    // Still cached at t+59s.
    fakeNow += 59_000;
    assert.equal((await client.uploadFile(sid, "tmp/2.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 1);
    assert.equal(cpUploads.get(sid) ?? 0, 2);

    // Expired at t+60s -> re-probes and uploads directly to node.
    fakeNow += 1_000;
    assert.equal((await client.uploadFile(sid, "tmp/3.bin", payload)).size, payload.length);
    assert.equal(ticketProbes.get(sid) ?? 0, 2);
    assert.equal(cpUploads.get(sid) ?? 0, 2);
    assert.equal(nodeUploads, beforeNode + 1);
  }
});
