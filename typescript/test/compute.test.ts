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
    { body: { available: false } },
    { body: { size: payload.length, sha256: sha } },
    { body: { sandbox_id: "sb_1", state: "terminating" } },
    { body: { available: false } },
    { body: { size: payload.length, sha256: sha } },
  );
  await client.uploadFile("sb_1", "tmp/a.bin", payload);
  await client.stopSandbox("sb_1");
  await client.uploadFile("sb_1", "tmp/a.bin", payload);
  assert.deepEqual(
    requests.map((r) => `${r.method} ${r.url}`),
    [
      `POST ${box}/files/direct-transfer`,
      `POST ${box}/files`,
      `POST ${box}/stop`,
      `POST ${box}/files/direct-transfer`,
      `POST ${box}/files`,
    ],
  );
});
