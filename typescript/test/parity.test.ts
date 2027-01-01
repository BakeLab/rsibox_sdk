import assert from "node:assert/strict";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  DEFAULT_BASE_URL,
  resolveConfig,
  RsiboxAPIError,
  RsiboxClient,
  WorkloadCredential,
} from "../src/index.js";
import { closeServer, gateway, listen } from "./http.js";

test("extendSandbox sends duration, expected_expires_ms, and Idempotency-Key", async (t) => {
  const { client, requests } = await gateway(t, {
    body: {
      id: "sb_ext1",
      name: "demo",
      project_id: "proj_1",
      state: "running",
      lifecycle_seq: 4,
      state_reason_code: null,
      state_reason: null,
      state_changed_ms: 1700000001000,
      created_ms: 1700000000000,
      terminated_ms: null,
      retry_count: 0,
      network: "gateway",
      allowed_hosts: [],
      spec: {
        runtime: "sandbox-vm",
        cpu: { vcpus: 4, memory_mb: 8192 },
        disk_mb: 20480,
        network: "gateway",
        expires_ms: 1700010800000,
      },
    },
  });

  const res = await client.extendSandbox(
    "sb_ext1",
    { duration: " 2h ", expected_expires_ms: 1700003600000 },
    { idempotencyKey: "ext-key-1" },
  );
  assert.equal(res.id, "sb_ext1");
  assert.equal(res.spec.expires_ms, 1700010800000);
  assert.equal(requests.length, 1);
  assert.equal(requests[0]?.method, "POST");
  assert.equal(requests[0]?.url, "/compute/v1/sandboxes/sb_ext1/extend");
  assert.equal(requests[0]?.headers["idempotency-key"], "ext-key-1");
  assert.deepEqual(JSON.parse(requests[0]!.body), {
    duration: "2h",
    expected_expires_ms: 1700003600000,
  });

  assert.throws(() => client.extendSandbox("..", { duration: "1h" }), /invalid sandbox_id/);
  assert.throws(() => client.extendSandbox("sb_ext1", { duration: "  " }), /duration is required/);
  assert.throws(
    () => client.extendSandbox("sb_ext1", { duration: "1h", expected_expires_ms: 0 }),
    /expected_expires_ms/,
  );
});

test("snapshots CRUD and createSandbox snapshot_id", async (t) => {
  const { client, requests } = await gateway(
    t,
    {
      status: 202,
      body: {
        id: "snp_0123456789abcdef0123",
        name: "pre-train-v1",
        state: "creating",
        size_bytes: 0,
        billed_gib: 0,
        virtual_disk_mb: 51200,
        arch: "x86_64",
        source_box_id: "box_abc123",
        region: "us-west",
        created_at: 1700000000000,
        ready_at: null,
      },
    },
    {
      body: {
        items: [
          {
            id: "snp_0123456789abcdef0123",
            name: "pre-train-v1",
            state: "ready",
            size_bytes: 2147483648,
            billed_gib: 2,
            virtual_disk_mb: 51200,
            arch: "x86_64",
            created_at: 1700000000000,
            ready_at: 1700000010000,
          },
        ],
      },
    },
    {
      body: {
        id: "snp_0123456789abcdef0123",
        name: "pre-train-v1",
        state: "ready",
        size_bytes: 2147483648,
        billed_gib: 2,
        virtual_disk_mb: 51200,
        arch: "x86_64",
        created_at: 1700000000000,
        ready_at: 1700000010000,
      },
    },
    {
      body: { ok: true, id: "snp_0123456789abcdef0123", deleted_at: 1700000020000 },
    },
    {
      status: 201,
      body: {
        id: "box_restored",
        name: "restored",
        project_id: "proj_1",
        state: "requested",
        lifecycle_seq: 1,
        state_reason_code: null,
        state_reason: null,
        state_changed_ms: 1700000030000,
        created_ms: 1700000030000,
        terminated_ms: null,
        retry_count: 0,
        network: "gateway",
        allowed_hosts: [],
        spec: {
          runtime: "sandbox-vm",
          cpu: { vcpus: 4, memory_mb: 8192 },
          disk_mb: 51200,
          network: "gateway",
        },
      },
    },
    {
      status: 409,
      body: { error: { code: "sandbox_not_stopped", detail: "Stop box first" } },
    },
  );

  const snap = await client.createBoxSnapshot("box_abc123", { name: " pre-train-v1 " });
  assert.equal(snap.id, "snp_0123456789abcdef0123");
  assert.equal(requests[0]?.url, "/v1/boxes/box_abc123/snapshots");
  assert.deepEqual(JSON.parse(requests[0]!.body), { name: "pre-train-v1" });

  const listed = await client.listSnapshots();
  assert.equal(listed.items.length, 1);
  assert.equal(requests[1]?.url, "/v1/snapshots?project=team");

  const got = await client.getSnapshot(snap.id, { project: "override-proj" });
  assert.equal(got.size_bytes, 2147483648);
  assert.equal(requests[2]?.url, "/v1/snapshots/snp_0123456789abcdef0123?project=override-proj");

  const del = await client.deleteSnapshot(snap.id);
  assert.equal(del.ok, true);
  assert.equal(requests[3]?.url, "/v1/snapshots/snp_0123456789abcdef0123?project=team");

  const restored = await client.createSandbox({
    name: "restored",
    snapshot_id: "snp_0123456789abcdef0123",
  });
  assert.equal(restored.id, "box_restored");
  assert.equal(JSON.parse(requests[4]!.body).snapshot_id, "snp_0123456789abcdef0123");

  await assert.rejects(
    () => client.createBoxSnapshot("box_running", { name: "snap1" }),
    (err: unknown) => err instanceof RsiboxAPIError && err.status === 409,
  );
  assert.throws(() => client.createBoxSnapshot("", { name: "snap1" }), /invalid box_id/);
  assert.throws(() => client.createBoxSnapshot("box_abc123", { name: "  " }), /name is required/);
  await assert.rejects(() => client.getSnapshot(".."), /invalid snapshot_id/);
});

test("volumes CRUD, file upload/chunked, download, mkdir, and delete", async (t) => {
  const uploads: { query: URLSearchParams; data: Buffer }[] = [];
  const server = http.createServer((req, res) => {
    void (async () => {
      const chunks: Buffer[] = [];
      for await (const chunk of req) {
        chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
      }
      const body = Buffer.concat(chunks);
      const url = new URL(req.url ?? "/", "http://127.0.0.1");
      assert.equal(url.searchParams.get("project"), "research");

      if (req.method === "POST" && url.pathname === "/v1/volumes") {
        const parsed = JSON.parse(body.toString("utf8"));
        assert.deepEqual(parsed, { name: "checkpoints", size_gib: 100, project: "research" });
        res.writeHead(201, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            id: "vol_0123456789abcdef0123",
            name: "checkpoints",
            size_gib: 100,
            state: "ready",
            created_ms: 1700000000000,
          }),
        );
        return;
      }
      if (req.method === "GET" && url.pathname === "/v1/volumes") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            items: [{ id: "vol_0123456789abcdef0123", size_gib: 100, created_ms: 1700000000000 }],
          }),
        );
        return;
      }
      if (req.method === "GET" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ id: "vol_0123456789abcdef0123", size_gib: 100, created_ms: 1700000000000 }));
        return;
      }
      if (req.method === "PATCH" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123") {
        const parsed = JSON.parse(body.toString("utf8"));
        assert.deepEqual(parsed, { size_gib: 200, project: "research" });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            id: "vol_0123456789abcdef0123",
            size_gib: 200,
            generation: 2,
            created_ms: 1700000000000,
          }),
        );
        return;
      }
      if (req.method === "DELETE" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ ok: true, id: "vol_0123456789abcdef0123", released_ms: 1700003600000 }));
        return;
      }
      if (req.method === "GET" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123/files") {
        if (url.searchParams.get("download") === "1") {
          assert.equal(url.searchParams.get("path"), "models/weights.bin");
          res.writeHead(200, { "Content-Type": "application/octet-stream" });
          res.end(Buffer.from("weights-payload"));
          return;
        }
        assert.equal(url.searchParams.get("path"), ".");
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ path: ".", entries: [{ name: "models", type: "dir" }] }));
        return;
      }
      if (req.method === "POST" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123/mkdir") {
        assert.deepEqual(JSON.parse(body.toString("utf8")), { path: "models/v2" });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      if (req.method === "PUT" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123/files") {
        uploads.push({ query: url.searchParams, data: body });
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            ok: true,
            path: url.searchParams.get("path"),
            offset: Number(url.searchParams.get("offset")),
            bytes: body.byteLength,
          }),
        );
        return;
      }
      if (req.method === "DELETE" && url.pathname === "/v1/volumes/vol_0123456789abcdef0123/files") {
        assert.equal(url.searchParams.get("path"), "models/v2");
        assert.equal(url.searchParams.get("recursive"), "true");
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      res.writeHead(500);
      res.end("unexpected");
    })();
  });
  const baseUrl = await listen(server);
  t.after(() => closeServer(server));

  const client = new RsiboxClient({ baseUrl, apiKey: "rsi_test_key", project: "research" });

  const vol = await client.createVolume({ name: "checkpoints", size_gib: 100 });
  assert.equal(vol.id, "vol_0123456789abcdef0123");
  assert.equal((await client.listVolumes()).items.length, 1);
  assert.equal((await client.getVolume(vol.id)).size_gib, 100);
  assert.equal((await client.resizeVolume(vol.id, { size_gib: 200 })).generation, 2);

  const files = await client.listVolumeFiles(vol.id, "/");
  assert.equal(files.entries[0]?.name, "models");

  await client.mkdirVolume(vol.id, "/models/v2");

  const writeRes = await client.uploadVolumeFile(
    vol.id,
    "/models/weights.bin",
    new TextEncoder().encode("abc"),
    { ifNoneMatch: "*", expectedMtimeMs: 1700000000000 },
  );
  assert.equal(writeRes.bytes, 3);
  assert.equal(uploads[0]?.query.get("if_none_match"), "*");
  assert.equal(uploads[0]?.query.get("expected_mtime_ms"), "1700000000000");

  const total = await client.uploadVolumeFileChunked(
    vol.id,
    "models/big.bin",
    new TextEncoder().encode("0123456789"),
    { chunkSize: 4 },
  );
  assert.equal(total, 10);
  const staged = uploads.slice(1);
  assert.equal(staged.length, 3);
  const uid = staged[0]?.query.get("upload_id");
  assert.ok(uid);
  assert.deepEqual(
    staged.map((u) => u.query.get("final")),
    ["0", "0", "1"],
  );
  assert.equal(Buffer.concat(staged.map((u) => u.data)).toString("utf8"), "0123456789");

  const downloaded = await client.downloadVolumeFile(vol.id, "/models/weights.bin");
  assert.equal(new TextDecoder().decode(downloaded), "weights-payload");

  await client.deleteVolumeFile(vol.id, "/models/v2", { recursive: true });
  assert.equal((await client.deleteVolume(vol.id)).ok, true);

  await assert.rejects(() => client.resizeVolume(vol.id, { size_gib: 0 }), /size_gib/);
  await assert.rejects(() => client.mkdirVolume(vol.id, "///"), /path is required/);
});

test("WorkloadCredential caching, scope enforcement, fail-closed, and resolveConfig precedence", async (t) => {
  let now = 1_700_000_000;
  let calls = 0;

  const cred = new WorkloadCredential(
    async () => {
      calls++;
      return JSON.stringify({ token: `bbw1.proof${calls}`, expires_at: now + 55 });
    },
    () => now,
  );

  await assert.rejects(
    () => cred.authorizeUrl("https://other.example", "/compute/v1/sandboxes", DEFAULT_BASE_URL),
    /project compute at rsibox\.ai/,
  );
  await assert.rejects(
    () => cred.authorizeUrl(DEFAULT_BASE_URL, "/v1/volumes", DEFAULT_BASE_URL),
    /project compute at rsibox\.ai/,
  );
  assert.equal(calls, 0);

  assert.equal(
    await cred.authorizeUrl(DEFAULT_BASE_URL, "/compute/v1/sandboxes", DEFAULT_BASE_URL),
    "bbw1.proof1",
  );
  assert.equal(
    await cred.authorizeUrl(DEFAULT_BASE_URL, "/compute/v1/sandboxes", DEFAULT_BASE_URL),
    "bbw1.proof1",
  );
  assert.equal(calls, 1);

  now += 50;
  assert.equal(
    await cred.authorizeUrl(DEFAULT_BASE_URL, "/compute/v1/sandboxes", DEFAULT_BASE_URL),
    "bbw1.proof2",
  );
  assert.equal(calls, 2);

  for (const raw of [
    "secret",
    JSON.stringify({ token: "bbw1.secret", expires_at: 1 }),
    JSON.stringify({ token: "other.secret", expires_at: now + 50 }),
    null,
  ]) {
    const bad = new WorkloadCredential(
      async () => {
        if (raw === null) throw new Error("secret diagnostic");
        return raw;
      },
      () => now,
    );
    await assert.rejects(
      () => bad.token(),
      (err: unknown) => err instanceof Error && !err.message.includes("secret"),
    );
  }

  // Test resolveConfig credential precedence
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "rsibox-workload-"));
  const origEnv = {
    XDG_CONFIG_HOME: process.env.XDG_CONFIG_HOME,
    RSIBOX_API_URL: process.env.RSIBOX_API_URL,
    RSIBOX_API_KEY: process.env.RSIBOX_API_KEY,
    RSIBOX_PROJECT: process.env.RSIBOX_PROJECT,
  };
  t.after(() => {
    for (const [k, v] of Object.entries(origEnv)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    fs.rmSync(tmpDir, { recursive: true, force: true });
  });

  process.env.XDG_CONFIG_HOME = tmpDir;
  delete process.env.RSIBOX_API_URL;
  delete process.env.RSIBOX_API_KEY;
  delete process.env.RSIBOX_PROJECT;

  await assert.rejects(
    () => resolveConfig({ baseUrl: "https://other.example" }, () => true),
    /no RSIBox credentials/,
  );
  await assert.rejects(() => resolveConfig({}, () => false), /no RSIBox credentials/);

  const cfgWorkload = await resolveConfig({}, () => true);
  assert.ok(cfgWorkload.workload);
  assert.equal(cfgWorkload.token, "");
  assert.equal(cfgWorkload.project, undefined);

  const digest = crypto.createHash("sha256").update(DEFAULT_BASE_URL).digest("hex");
  const sessionDir = path.join(tmpDir, "rsibox");
  fs.mkdirSync(sessionDir, { recursive: true });
  fs.writeFileSync(
    path.join(sessionDir, `session-${digest}.json`),
    JSON.stringify({ access_token: "saved_tok" }),
  );

  const cfgSaved = await resolveConfig({}, () => true);
  assert.equal(cfgSaved.workload, undefined);
  assert.equal(cfgSaved.token, "saved_tok");

  process.env.RSIBOX_API_KEY = "env_tok";
  const cfgEnv = await resolveConfig({}, () => true);
  assert.equal(cfgEnv.workload, undefined);
  assert.equal(cfgEnv.token, "env_tok");

  const cfgExplicit = await resolveConfig({ apiKey: "explicit_tok" }, () => true);
  assert.equal(cfgExplicit.workload, undefined);
  assert.equal(cfgExplicit.token, "explicit_tok");
});

test("poweroffSandbox and waitUntilPoweredOff", async (t) => {
  const makeBox = (state: string) => ({
    id: "sb_pwr1",
    name: "demo",
    project_id: "proj_1",
    state,
    lifecycle_seq: 5,
    state_reason_code: null,
    state_reason: null,
    state_changed_ms: 1700000001000,
    created_ms: 1700000000000,
    terminated_ms: null,
    retry_count: 0,
    network: "gateway",
    allowed_hosts: [],
    spec: {
      runtime: "sandbox-vm",
      cpu: { vcpus: 4, memory_mb: 8192 },
      disk_mb: 20480,
      network: "gateway",
    },
  });

  const { client, requests } = await gateway(
    t,
    { body: makeBox("powering_off") },
    { body: makeBox("powering_off") },
    { body: makeBox("powered_off") },
    {
      status: 409,
      body: { error: { code: "sandbox_not_poweroffable", detail: "Already terminated" } },
    },
  );

  const res = await client.poweroffSandbox("sb_pwr1");
  assert.equal(res.id, "sb_pwr1");
  assert.equal(res.state, "powering_off");
  assert.equal(requests[0]?.method, "POST");
  assert.equal(requests[0]?.url, "/compute/v1/sandboxes/sb_pwr1/poweroff");
  assert.deepEqual(JSON.parse(requests[0]!.body), {});

  const off = await client.waitUntilPoweredOff("sb_pwr1", { timeoutMs: 10_000 });
  assert.equal(off.state, "powered_off");
  assert.equal(requests[1]?.url, "/compute/v1/sandboxes/sb_pwr1");
  assert.ok(
    (requests[2]?.url ?? "").startsWith(
      "/compute/v1/sandboxes/sb_pwr1/wait?while_state=powering_off&wait_s=",
    ),
  );

  await assert.rejects(
    () => client.poweroffSandbox("sb_dead"),
    (err: unknown) => err instanceof RsiboxAPIError && err.status === 409,
  );
  assert.throws(() => client.poweroffSandbox(".."), /invalid sandbox_id/);
});
