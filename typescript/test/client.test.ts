import assert from "node:assert/strict";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { resolveOrigin, RsiboxAPIError, RsiboxClient, SDK_VERSION } from "../src/index.js";
import { isLoopbackHost } from "../src/auth.js";
import { closeServer, gateway, listen } from "./http.js";

function sampleSandbox(id = "sb_1", state = "running", network: "gateway" | "none" = "gateway") {
  return {
    id,
    name: "demo",
    project_id: "default",
    state,
    lifecycle_seq: 2,
    state_reason_code: null,
    state_reason: null,
    state_changed_ms: 1700000001000,
    created_ms: 1700000000000,
    terminated_ms: null,
    retry_count: 0,
    network,
    allowed_hosts: [] as string[],
    region: "us-west-1",
    hardware: {
      profile: "hw_01234567",
      cpu: { arch: "x86_64" },
      cpu_model: "epyc-9555",
      cpu_sockets: 1,
      gpu_model: "rtx5080",
      peer_group: null,
      memory_channels: 12,
      memory_speed_mhz: 6400,
    },
    tunnels: [{ port: 8080, host: "demo.example.net", tls_port: 443 }],
    spec: {
      runtime: "sandbox-vm" as const,
      cpu: { vcpus: 4, memory_mb: 8192, exclusive: true },
      accelerator: { model: "rtx5080", count: 1 },
      disk_mb: 20480,
      network,
    },
  };
}

function buildMultipartMixed(
  boundary: string,
  payload: Buffer,
  receipt?: { size: number; sha256: string },
): Buffer {
  const actual = receipt ?? {
    size: payload.length,
    sha256: crypto.createHash("sha256").update(payload).digest("hex"),
  };
  return Buffer.concat([
    Buffer.from(`--${boundary}\r\nContent-Type: application/octet-stream\r\n\r\n`, "ascii"),
    payload,
    Buffer.from(`\r\n--${boundary}\r\nContent-Type: application/json\r\n\r\n`, "ascii"),
    Buffer.from(JSON.stringify(actual), "utf8"),
    Buffer.from(`\r\n--${boundary}--\r\n`, "ascii"),
  ]);
}

it("preserves node region and revision zero and surfaces stale project writes once", async (t) => {
  const { client, requests } = await gateway(
    t,
    { body: { items: [{ node_id: "n1", region: "us-west-1", revision: 0 }], regions: ["us-west-1"] } },
    { body: { node_id: "n1", projects: [], revision: 1 } },
    { status: 409, headers: { "Retry-After": "0" }, body: { error: "conflict", message: "stale revision" } },
    { body: { node_id: "n1", projects: ["default"] } },
  );
  const list = await client.listEnrolledNodes({ org: "acme" });
  assert.deepEqual(list.regions, ["us-west-1"]);
  const node = list.items[0]!;
  const opts = { org: "acme", region: node.region, revision: node.revision };
  assert.equal((await client.setNodeProjects(node.node_id, [], opts)).revision, 1);
  assert.equal(requests[1]?.url, "/v1/nodes/n1/projects?org=acme&region=us-west-1");
  assert.deepEqual(JSON.parse(requests[1]!.body), { projects: [], revision: 0 });
  await assert.rejects(
    client.setNodeProjects(node.node_id, [], opts),
    (err: unknown) => err instanceof RsiboxAPIError && err.status === 409 && err.code === "conflict",
  );
  await client.setNodeProjects("n1", ["default"], "acme");
  assert.equal(requests[3]?.url, "/v1/nodes/n1/projects?org=acme");
  assert.deepEqual(JSON.parse(requests[3]!.body), { projects: ["default"] });
  for (const revision of [-1, 1.5, 2 ** 53]) {
    await assert.rejects(client.setNodeProjects("n1", [], { revision }), /revision/);
  }
  await assert.rejects(client.setNodeProjects("n1", [], { region: "us/west" }), /region/);
  assert.equal(requests.length, 4);
});

describe("RsiboxClient (TypeScript)", () => {
  let server: http.Server;
  let baseUrl = "";
  const requests: { method: string; path: string; headers: http.IncomingHttpHeaders; body: Buffer }[] = [];
  let retryOnce = 0;
  let execPolls = 0;
  let waitPolls = 0;
  let boxNetwork: "gateway" | "none" = "none";
  let boxHosts: string[] = [];
  const downloadBytes = Buffer.from("rsibox typescript download stream!\n".repeat(32), "utf8");
  let corruptReceipt = false;
  let truncateDownload = false;

  before(async () => {
    server = http.createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        const rawBody = Buffer.concat(chunks);
        const u = new URL(req.url ?? "/", "http://127.0.0.1");
        requests.push({ method: req.method ?? "GET", path: u.pathname, headers: req.headers, body: rawBody });

        const sendJson = (status: number, body: unknown, extraHeaders: Record<string, string> = {}) => {
          const buf = Buffer.from(JSON.stringify(body), "utf8");
          res.writeHead(status, {
            "Content-Type": "application/json",
            "Content-Length": String(buf.length),
            "X-Request-Id": "req_ts_01",
            ...extraHeaders,
          });
          res.end(buf);
        };

        if (retryOnce > 0) {
          retryOnce--;
          sendJson(
            503,
            { error: { code: "service_busy", detail: "Busy" } },
            { "X-BB-Error-Code": "service_busy", "Retry-After": "0.01" },
          );
          return;
        }

        const p = u.pathname;
        const m = req.method ?? "GET";

        if (m === "GET" && p === "/compute/healthz") {
          return sendJson(200, { ok: true, sandbox_features: ["ingress"] });
        }
        if (m === "POST" && p === "/compute/v1/sandboxes") {
          return sendJson(200, sampleSandbox("sb_created", "queued"));
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/by-create-key") {
          return sendJson(200, sampleSandbox("sb_recovered", "running"));
        }
        if (m === "GET" && p === "/compute/v1/sandboxes") {
          return sendJson(200, { items: [sampleSandbox("sb_1")], next_cursor: null });
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_1") {
          const box = sampleSandbox("sb_1", "running", boxNetwork);
          box.allowed_hosts = [...boxHosts];
          return sendJson(200, box);
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_boot") {
          return sendJson(200, sampleSandbox("sb_boot", "queued"));
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_boot/wait") {
          waitPolls++;
          return sendJson(200, sampleSandbox("sb_boot", waitPolls === 1 ? "starting" : "running"));
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_1/gpu") {
          return sendJson(200, { observed_ms: 1700000005000, devices: [{ model: "rtx5080", utilization_ratio: 0.5 }] });
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_1/events") {
          return sendJson(200, {
            items: [{ seq: 1, ts_ms: 1700000000000, state: "running", reason_code: null, reason: null }],
            truncated: false,
          });
        }
        if (m === "POST" && p === "/compute/v1/sandboxes/sb_1/network") {
          const body = JSON.parse(rawBody.toString("utf8")) as { network: "gateway" | "none"; allowed_hosts?: string[] };
          boxNetwork = body.network;
          boxHosts = body.allowed_hosts ?? [];
          return sendJson(200, { sandbox_id: "sb_1", network: boxNetwork, allowed_hosts: boxHosts });
        }
        if (m === "POST" && p === "/compute/v1/sandboxes/sb_1/stop") {
          return sendJson(200, { sandbox_id: "sb_1", state: "terminating" });
        }
        if (m === "POST" && p === "/compute/v1/sandboxes/sb_1/exec") {
          return sendJson(200, { exec_id: "exec_1", run_id: "run_1" });
        }
        if (m === "GET" && p === "/compute/v1/execs/exec_1") {
          return sendJson(200, {
            exec_id: "exec_1",
            run_id: "run_1",
            sandbox_id: "sb_1",
            state: "done",
            exit_code: 0,
            oom_killed: false,
          });
        }
        if (m === "GET" && p === "/compute/v1/execs/exec_1/output") {
          execPolls++;
          if (execPolls === 1) {
            return sendJson(200, {
              exec: { exec_id: "exec_1", run_id: "run_1", sandbox_id: "sb_1", state: "pending", exit_code: null, oom_killed: null },
              stdout: { segments: [{ id: 1, ts_ms: 1, timestamp: "2026-01-01T00:00:00Z", data: "hi " }], next_since: 1 },
              stderr: { segments: [], next_since: 0 },
              output_complete: false,
            });
          }
          return sendJson(200, {
            exec: { exec_id: "exec_1", run_id: "run_1", sandbox_id: "sb_1", state: "done", exit_code: 0, oom_killed: false },
            stdout: { segments: [{ id: 2, ts_ms: 2, timestamp: "2026-01-01T00:00:01Z", data: "there\n" }], next_since: 2 },
            stderr: { segments: [{ id: 1, ts_ms: 2, timestamp: "2026-01-01T00:00:01Z", data: "err\n" }], next_since: 1 },
            output_complete: true,
          });
        }
        if (m === "POST" && p === "/compute/v1/sandboxes/sb_1/files") {
          const ct = String(req.headers["content-type"] ?? "");
          const boundary = ct.split("boundary=")[1]?.trim().replace(/^"|"$/g, "") ?? "";
          const sep = Buffer.from("\r\n\r\n");
          const start = rawBody.indexOf(sep) + sep.length;
          const end = rawBody.lastIndexOf(Buffer.from(`\r\n--${boundary}`));
          const fileBytes = rawBody.subarray(start, end);
          const sha256 = crypto.createHash("sha256").update(fileBytes).digest("hex");
          return sendJson(200, { size: fileBytes.length, sha256 });
        }
        if (m === "GET" && p === "/compute/v1/sandboxes/sb_1/files") {
          const boundary = "tsdlboundary";
          const receipt = corruptReceipt ? { size: downloadBytes.length, sha256: "0".repeat(64) } : undefined;
          let wire = buildMultipartMixed(boundary, downloadBytes, receipt);
          if (truncateDownload) wire = wire.subarray(0, Math.floor(wire.length / 2));
          res.writeHead(200, {
            "Content-Type": `multipart/mixed; boundary="${boundary}"`,
            "Content-Length": String(wire.length),
          });
          res.end(wire);
          return;
        }
        if (m === "GET" && p === "/v1/me") {
          return sendJson(200, {
            user: { id: "usr_1", email: "dev@example.com", name: "Dev" },
            organization: { id: "org_1", name: "Acme", slug: "acme", role: "owner" },
            project_id: null,
            via: "api_key",
          });
        }
        if (m === "GET" && p === "/v1/projects") {
          return sendJson(200, {
            items: [{ id: "prj_1", slug: "default", name: "Default", created_at: 1, active_sandboxes: 1, api_keys: 1, spent_30d_micro: 0 }],
          });
        }
        if (m === "GET" && p === "/v1/projects/default/offers") {
          return sendJson(200, {
            project: "default",
            gpus: { models: ["rtx5080"], classes: ["cuda"], offered: ["rtx5080"], per_gpu_limits: [] },
            limits: { max_sandboxes: 5, max_accelerators: 2, max_vcpus: 32, max_memory_mb: 65536, max_life_seconds: 3600 },
          });
        }
        if (m === "GET" && p === "/v1/prices") {
          return sendJson(200, { currency: "USD", credits_per_usd: 1, items: [] });
        }
        if (m === "GET" && p === "/v1/hardware") {
          return sendJson(200, { items: [sampleSandbox().hardware] });
        }
        if (m === "GET" && p === "/v1/credits") {
          return sendJson(200, { next_expiry: null, balance_micro: 1000000, granted_micro: 1000000, spent_last_24h_micro: 0, ledger: [] });
        }
        if (m === "POST" && p === "/v1/nodes/enroll-ticket") {
          return sendJson(201, {
            node_id: "node_1",
            name: "worker-a",
            organization: "acme",
            project: "default",
            zone: "external",
            endpoint: "https://rsibox.ai",
            enroll_ticket: "tkt_example_1",
            expires_at_ms: 1700003600000,
          });
        }
        if (m === "GET" && p === "/v1/nodes") {
          return sendJson(200, { items: [] });
        }
        if (m === "PUT" && p === "/v1/nodes/worker-a/projects") {
          const body = JSON.parse(rawBody.toString("utf8")) as { projects: string[] };
          return sendJson(200, { node_id: "node_1", projects: body.projects });
        }
        if (m === "DELETE" && p === "/v1/nodes/worker-a") {
          return sendJson(200, { node_id: "node_1", name: "worker-a", status: "unenrolled" });
        }
        if (p === "/compute/v1/sandboxes/err_503") {
          return sendJson(503, { error: { code: "compute_unavailable", detail: "Disabled" } }, { "X-BB-Error-Code": "compute_unavailable" });
        }

        sendJson(404, { error: { code: "not_found", detail: "Not found" } });
      });
    });

    baseUrl = await listen(server);
  });

  after(async () => {
    await closeServer(server);
  });

  it("supports compute, discovery, node operations and file transfers", async () => {
    const client = new RsiboxClient({
      baseUrl,
      apiKey: "rsi_test_token_typescript_123",
      project: "default",
    });

    assert.equal((await client.computeHealth()).ok, true);
    assert.equal((await client.createSandbox({ name: "demo", spec: { network: "none" } })).id, "sb_created");
    assert.equal((await client.getSandboxByCreateKey("k1")).id, "sb_recovered");
    assert.equal((await client.listSandboxes({ limit: 10, state: ["running"] })).items.length, 1);
    assert.equal((await client.getSandbox("sb_1")).region, "us-west-1");
    assert.equal((await client.waitSandbox("sb_boot", "queued", 5)).state, "starting");
    assert.equal((await client.getSandboxGPUStatus("sb_1")).devices[0]?.model, "rtx5080");
    assert.equal((await client.getSandboxEvents("sb_1")).items.length, 1);
    assert.equal((await client.setSandboxNetwork("sb_1", { network: "gateway", allowed_hosts: [] }, 5)).network, "gateway");
    assert.equal((await client.stopSandbox("sb_1")).state, "terminating");
    assert.equal((await client.execSandbox("sb_1", { cmd: ["echo", "hi"] })).exec_id, "exec_1");
    assert.equal((await client.getExec("exec_1")).exit_code, 0);
    assert.equal((await client.getExecOutput("exec_1")).stdout.segments[0]?.data, "hi ");

    const putRes = await client.uploadFile("sb_1", "tmp/demo.txt", Buffer.from("hello ts"), { mode: 0o644 });
    assert.equal(putRes.size, 8);
    const dlRes = await client.downloadFile("sb_1", "tmp/demo.txt");
    assert.deepEqual(Buffer.from(dlRes.data), downloadBytes);

    assert.equal((await client.getMe()).organization?.slug, "acme");
    assert.equal((await client.listProjects()).items[0]?.slug, "default");
    assert.equal((await client.getProjectOffers("default")).project, "default");
    assert.equal((await client.listPrices("default")).currency, "USD");
    assert.equal((await client.listHardware("default")).items.length, 1);
    assert.equal((await client.getCredits()).balance_micro, 1000000);

    assert.equal((await client.createNodeEnrollTicket({ name: "worker-a" })).node_id, "node_1");
    assert.equal((await client.listEnrolledNodes({ org: "acme" })).items.length, 0);
    assert.deepEqual((await client.setNodeProjects("worker-a", ["default"], "acme")).projects, ["default"]);
    assert.equal((await client.unenrollNode("worker-a", "acme")).status, "unenrolled");
  });

  it("retries only on 429/502/503 with Retry-After and supports helpers", async () => {
    const client = new RsiboxClient({ baseUrl, apiKey: "rsi_test_token_typescript_123" });
    retryOnce = 1;
    const beforeCount = requests.length;
    const created = await client.createSandbox({ spec: { network: "none" } }, { idempotencyKey: "ts-idem-1" });
    assert.equal(created.id, "sb_created");
    assert.equal(requests.length - beforeCount, 2);
    assert.equal(requests[beforeCount]?.headers["idempotency-key"], "ts-idem-1");
    assert.equal(requests[beforeCount + 1]?.headers["idempotency-key"], "ts-idem-1");

    const noRetryBefore = requests.length;
    await assert.rejects(
      () => client.getSandbox("err_503"),
      (err: unknown) => err instanceof RsiboxAPIError && err.status === 503 && !err.isRetryable,
    );
    assert.equal(requests.length - noRetryBefore, 1);

    execPolls = 0;
    const outChunks: string[] = [];
    const runRes = await client.runCommand("sb_1", { cmd: ["echo", "hi"] }, { onStdout: (c) => outChunks.push(c) });
    assert.equal(runRes.stdout, "hi there\n");
    assert.equal(runRes.stderr, "err\n");
    assert.equal(outChunks.join(""), "hi there\n");

    // packageSet switches none -> gateway -> none; both "gpu" and "accelerator" map to guest "accelerator"
    for (const preset of ["gpu", "accelerator"] as const) {
      const reqStart = requests.length;
      execPolls = 0;
      boxNetwork = "none";
      boxHosts = [];
      const pkg = await client.packageSet("sb_1", preset);
      assert.equal(pkg.exitCode, 0);
      assert.equal(boxNetwork, "none");
      const execReq = requests
        .slice(reqStart)
        .find((r) => r.method === "POST" && r.path === "/compute/v1/sandboxes/sb_1/exec");
      assert.ok(execReq);
      assert.deepEqual(JSON.parse(execReq.body.toString("utf8")).cmd, [
        "bb-guest-agent",
        "package-set",
        "accelerator",
      ]);
    }
  });

  it("discovers session and project from XDG_CONFIG_HOME", async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "rsibox-ts-test-"));
    const prevXdg = process.env.XDG_CONFIG_HOME;
    const prevKey = process.env.RSIBOX_API_KEY;
    const prevProj = process.env.RSIBOX_PROJECT;
    const prevUrl = process.env.RSIBOX_API_URL;
    try {
      process.env.XDG_CONFIG_HOME = tmp;
      process.env.RSIBOX_API_URL = baseUrl;
      delete process.env.RSIBOX_API_KEY;
      delete process.env.RSIBOX_PROJECT;

      const dir = path.join(tmp, "rsibox");
      fs.mkdirSync(dir, { recursive: true });
      const sessHash = crypto.createHash("sha256").update(baseUrl).digest("hex");
      fs.writeFileSync(
        path.join(dir, `session-${sessHash}.json`),
        JSON.stringify({ access_token: "sess_ts_tok", expires_at: 9999999999, account: "usr_1/org_1" }),
      );
      const projScope = `${baseUrl}\0account\0usr_1/org_1`;
      const projHash = crypto.createHash("sha256").update(projScope).digest("hex");
      fs.writeFileSync(path.join(dir, `project-${projHash}.json`), JSON.stringify("team-beta"));

      const client = new RsiboxClient();
      await client.computeHealth();
      const last = requests[requests.length - 1];
      assert.equal(last?.headers.authorization, "Bearer sess_ts_tok");
      assert.equal(last?.headers["x-breadboard-project"], "team-beta");
    } finally {
      if (prevXdg === undefined) delete process.env.XDG_CONFIG_HOME;
      else process.env.XDG_CONFIG_HOME = prevXdg;
      if (prevKey === undefined) delete process.env.RSIBOX_API_KEY;
      else process.env.RSIBOX_API_KEY = prevKey;
      if (prevProj === undefined) delete process.env.RSIBOX_PROJECT;
      else process.env.RSIBOX_PROJECT = prevProj;
      if (prevUrl === undefined) delete process.env.RSIBOX_API_URL;
      else process.env.RSIBOX_API_URL = prevUrl;
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("rejects corrupted or truncated download receipts", async () => {
    const client = new RsiboxClient({ baseUrl, apiKey: "rsi_test_token_typescript_123" });
    corruptReceipt = true;
    await assert.rejects(() => client.downloadFile("sb_1", "tmp/file.bin"), /SHA-256/);
    corruptReceipt = false;
    truncateDownload = true;
    await assert.rejects(() => client.downloadFile("sb_1", "tmp/file.bin"), /incomplete/);
    truncateDownload = false;
  });

  it("uses direct-first file transfer without leaking credentials and falls back cleanly", async () => {
    const apiKey = "rsi_test_ts_secret_key_999";
    const putTicket = "ts_direct_put_ticket_01";
    const getTicket = "ts_direct_get_ticket_02";
    const nodeReqs: { method: string; path: string; headers: http.IncomingHttpHeaders; body: Buffer }[] = [];
    let nodeStored = Buffer.alloc(0);
    let nodeCorruptGet = false;
    let nodeLeaked = false;

    const nodeServer = http.createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        const rawBody = Buffer.concat(chunks);
        const u = new URL(req.url ?? "/", "http://127.0.0.1");
        nodeReqs.push({ method: req.method ?? "GET", path: u.pathname, headers: req.headers, body: rawBody });
        if (String(req.headers.authorization ?? "").includes(apiKey) || req.headers["x-breadboard-project"]) {
          nodeLeaked = true;
        }
        if (req.method === "PUT" && u.pathname === "/v1/direct-file") {
          if (req.headers.authorization !== `Bearer ${putTicket}`) {
            res.writeHead(401);
            res.end();
            return;
          }
          nodeStored = rawBody;
          const sha256 = crypto.createHash("sha256").update(rawBody).digest("hex");
          const out = Buffer.from(JSON.stringify({ size: rawBody.length, sha256 }), "utf8");
          res.writeHead(200, { "Content-Type": "application/json", "Content-Length": String(out.length) });
          res.end(out);
          return;
        }
        if (req.method === "GET" && u.pathname === "/v1/direct-file") {
          if (req.headers.authorization !== `Bearer ${getTicket}`) {
            res.writeHead(401);
            res.end();
            return;
          }
          const boundary = "tsdirectboundary";
          const receipt = nodeCorruptGet ? { size: nodeStored.length, sha256: "0".repeat(64) } : undefined;
          const wire = buildMultipartMixed(boundary, nodeStored, receipt);
          res.writeHead(200, {
            "Content-Type": `multipart/mixed; boundary="${boundary}"`,
            "Content-Length": String(wire.length),
          });
          res.end(wire);
          return;
        }
        res.writeHead(404);
        res.end();
      });
    });

    const nodeUrl = `${await listen(nodeServer)}/v1/direct-file`;

    let directMode: "available" | "unavailable" | "404" | "409" = "available";
    let legacyCalls = 0;
    let tickets = 0;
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

        const files = /^\/compute\/v1\/sandboxes\/(?:sb_dir|sb_other)(\/files.*)$/.exec(u.pathname)?.[1];
        if (req.method === "POST" && files === "/files/direct-transfer") {
          tickets++;
          const body = JSON.parse(rawBody.toString("utf8")) as { op: "put" | "get"; path: string; mode?: number };
          if (directMode === "404") return sendJson(404, { error: { code: "not_found", detail: "unsupported" } });
          if (directMode === "409") return sendJson(409, { error: { code: "sandbox_not_live", detail: "not live" } });
          if (directMode === "unavailable") return sendJson(200, { available: false, reason: "node_no_direct_file" });
          return sendJson(200, {
            available: true,
            url: nodeUrl,
            method: body.op === "get" ? "GET" : "PUT",
            token: body.op === "get" ? getTicket : putTicket,
            max_bytes: 1073741824,
          });
        }
        if (req.method === "POST" && files === "/files") {
          legacyCalls++;
          const ct = String(req.headers["content-type"] ?? "");
          const boundary = ct.split("boundary=")[1]?.trim().replace(/^"|"$/g, "") ?? "";
          const sep = Buffer.from("\r\n\r\n");
          const start = rawBody.indexOf(sep) + sep.length;
          const end = rawBody.lastIndexOf(Buffer.from(`\r\n--${boundary}`));
          const fileBytes = rawBody.subarray(start, end);
          const sha256 = crypto.createHash("sha256").update(fileBytes).digest("hex");
          return sendJson(200, { size: fileBytes.length, sha256 });
        }
        if (req.method === "GET" && files === "/files") {
          legacyCalls++;
          const fb = Buffer.from("legacy ts fallback");
          const wire = buildMultipartMixed("tsfbboundary", fb);
          res.writeHead(200, {
            "Content-Type": 'multipart/mixed; boundary="tsfbboundary"',
            "Content-Length": String(wire.length),
          });
          res.end(wire);
          return;
        }
        sendJson(404, { error: { code: "not_found", detail: "not found" } });
      });
    });

    const gwUrl = await listen(gwServer);

    try {
      const client = new RsiboxClient({ baseUrl: gwUrl, apiKey, project: "team-direct" });
      const payload = Buffer.alloc(64 * 1024, 0xab);
      const expectedSha = crypto.createHash("sha256").update(payload).digest("hex");

      // 1. Direct PUT + GET with 0 legacy /files calls and zero credential leaks.
      const putRes = await client.uploadFile("sb_dir", "tmp/direct.bin", payload, { mode: 0o640 });
      assert.equal(putRes.size, payload.length);
      assert.equal(putRes.sha256, expectedSha);
      assert.equal(legacyCalls, 0);
      assert.equal(nodeLeaked, false);
      assert.equal(nodeReqs[0]?.method, "PUT");
      assert.equal(nodeReqs[0]?.headers.authorization, `Bearer ${putTicket}`);
      assert.equal(nodeReqs[0]?.headers["content-type"], "application/octet-stream");
      assert.equal(nodeReqs[0]?.headers["x-bb-file-size"], String(payload.length));
      assert.equal(nodeReqs[0]?.headers["x-bb-file-sha256"], expectedSha);
      assert.equal(nodeReqs[0]?.headers["x-breadboard-project"], undefined);

      const dlRes = await client.downloadFile("sb_dir", "tmp/direct.bin");
      assert.deepEqual(Buffer.from(dlRes.data), payload);
      assert.equal(dlRes.sha256, expectedSha);
      assert.equal(legacyCalls, 0);
      assert.equal(nodeLeaked, false);
      assert.equal(nodeReqs[1]?.method, "GET");
      assert.equal(nodeReqs[1]?.headers.authorization, `Bearer ${getTicket}`);
      assert.equal(nodeReqs[1]?.headers["x-breadboard-project"], undefined);

      // 2. Corrupted direct GET receipt rejected.
      nodeCorruptGet = true;
      await assert.rejects(() => client.downloadFile("sb_dir", "tmp/direct.bin"), /SHA-256/);
      nodeCorruptGet = false;

      // 3. Small uploads skip tickets without disabling later direct transfers.
      const previous = tickets;
      const small = payload.subarray(1);
      assert.equal((await client.uploadFile("sb_dir", "tmp/small.bin", small)).size, small.length);
      assert.equal(tickets, previous);

      // 4. Explicit unavailability is shared by uploads and downloads for this sandbox.
      directMode = "unavailable";
      assert.equal((await client.uploadFile("sb_dir", "tmp/fb.bin", payload)).size, payload.length);
      directMode = "409";
      assert.equal(Buffer.from((await client.downloadFile("sb_dir", "tmp/fb.bin")).data).toString("utf8"), "legacy ts fallback");
      assert.equal(tickets, previous + 1);
      assert.equal(legacyCalls, 3);

      // 5. Other sandboxes still request tickets. A 404 is not cached.
      directMode = "404";
      assert.equal((await client.uploadFile("sb_other", "tmp/fb2.bin", payload)).size, payload.length);
      assert.equal(Buffer.from((await client.downloadFile("sb_other", "tmp/fb2.bin")).data).toString("utf8"), "legacy ts fallback");
      assert.equal(tickets, previous + 3);
      assert.equal(legacyCalls, 5);

      directMode = "409";
      await assert.rejects(
        () => client.downloadFile("sb_other", "tmp/err.bin"),
        (err: unknown) => err instanceof RsiboxAPIError && err.status === 409,
      );
      assert.equal(legacyCalls, 5);
    } finally {
      await closeServer(gwServer);
      await closeServer(nodeServer);
    }
  });

  it("clears cached configPromise on rejection so subsequent calls can recover", async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "rsibox-ts-cfg-"));
    const prevXdg = process.env.XDG_CONFIG_HOME;
    const prevKey = process.env.RSIBOX_API_KEY;
    const prevUrl = process.env.RSIBOX_API_URL;
    try {
      process.env.XDG_CONFIG_HOME = tmp;
      delete process.env.RSIBOX_API_KEY;
      delete process.env.RSIBOX_API_URL;

      const client = new RsiboxClient({ baseUrl });
      await assert.rejects(() => client.computeHealth());

      process.env.RSIBOX_API_KEY = "rsi_test_token_typescript_123";
      assert.equal((await client.computeHealth()).ok, true);
    } finally {
      if (prevXdg === undefined) delete process.env.XDG_CONFIG_HOME;
      else process.env.XDG_CONFIG_HOME = prevXdg;
      if (prevKey === undefined) delete process.env.RSIBOX_API_KEY;
      else process.env.RSIBOX_API_KEY = prevKey;
      if (prevUrl === undefined) delete process.env.RSIBOX_API_URL;
      else process.env.RSIBOX_API_URL = prevUrl;
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("restores network policy with a fresh signal when packageSet is aborted", async () => {
    const controller = new AbortController();
    let netCalls = 0;
    let restored = false;

    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const pathname = new URL(url).pathname;
      if (init?.method === "GET" && pathname === "/compute/v1/sandboxes/sb_1") {
        return new Response(JSON.stringify(sampleSandbox("sb_1", "running", "none")), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (init?.method === "POST" && pathname === "/compute/v1/sandboxes/sb_1/network") {
        netCalls++;
        const body = JSON.parse(String(init.body ?? "{}")) as {
          network: "gateway" | "none";
          allowed_hosts: string[];
        };
        if (netCalls === 2) {
          assert.equal(init.signal?.aborted, false);
          assert.equal(body.network, "none");
          restored = true;
        }
        return new Response(
          JSON.stringify({ sandbox_id: "sb_1", network: body.network, allowed_hosts: body.allowed_hosts }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (init?.method === "POST" && pathname === "/compute/v1/sandboxes/sb_1/exec") {
        controller.abort(new Error("caller aborted"));
        throw controller.signal.reason;
      }
      return new Response(JSON.stringify({ error: { code: "not_found", detail: "not found" } }), {
        status: 404,
        headers: { "Content-Type": "application/json" },
      });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });
    await assert.rejects(
      () => client.packageSet("sb_1", "docker", { signal: controller.signal }),
      /caller aborted/,
    );
    assert.equal(netCalls, 2);
    assert.equal(restored, true);
  });

  it("cancels unread download stream on early multipart parse failure", async () => {
    let cancelled = false;
    let pulled = false;

    const mockFetch: typeof globalThis.fetch = async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const pathname = new URL(url).pathname;
      if (pathname.endsWith("/files/direct-transfer")) {
        return new Response(JSON.stringify({ error: { code: "not_found", detail: "unsupported" } }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        });
      }
      const stream = new ReadableStream<Uint8Array>({
        pull(ctrl) {
          if (!pulled) {
            pulled = true;
            ctrl.enqueue(new TextEncoder().encode("not-a-valid-opening-boundary\r\n"));
          }
        },
        cancel() {
          cancelled = true;
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { "Content-Type": 'multipart/mixed; boundary="b1"' },
      });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });
    await assert.rejects(() => client.downloadFile("sb_1", "tmp/bad.bin"), /missing opening multipart boundary/);
    assert.equal(cancelled, true);
  });

  it("supports datasets import, list, get, and delete", async () => {
    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const pathname = new URL(url).pathname;
      if (init?.method === "POST" && pathname === "/v1/datasets/import") {
        const body = JSON.parse(String(init.body ?? "{}")) as Record<string, unknown>;
        assert.deepEqual(body, {
          name: "fineweb-edu",
          source_type: "huggingface",
          source_uri: "HuggingFaceFW/fineweb-edu",
          version: "v2",
        });
        return new Response(
          JSON.stringify({
            dataset: {
              id: "ds_01",
              org_id: "org_1",
              team_id: "org_1",
              name: "fineweb-edu",
              visibility: "private",
              source_type: "huggingface",
              source_uri: "HuggingFaceFW/fineweb-edu",
              size_bytes: 0,
              status: "pending",
              created_at: 1700000000000,
              updated_at: 1700000000000,
            },
            version: {
              id: "dsv_01",
              dataset_id: "ds_01",
              version: "v2",
              digest: null,
              size_bytes: 0,
              status: "pending",
              created_at: 1700000000000,
              ready_at: null,
            },
            import_job: {
              id: "dij_01",
              dataset_id: "ds_01",
              version_id: "dsv_01",
              org_id: "org_1",
              team_id: "org_1",
              source_type: "huggingface",
              source_uri: "HuggingFaceFW/fineweb-edu",
              status: "queued",
              error_message: null,
              created_at: 1700000000000,
              updated_at: 1700000000000,
            },
          }),
          { status: 202, headers: { "Content-Type": "application/json" } },
        );
      }
      if (init?.method === "GET" && pathname === "/v1/datasets") {
        return new Response(
          JSON.stringify({
            items: [
              {
                id: "ds_01",
                org_id: "org_1",
                team_id: "org_1",
                name: "fineweb-edu",
                visibility: "private",
                source_type: "huggingface",
                source_uri: "HuggingFaceFW/fineweb-edu",
                size_bytes: 1073741824,
                status: "ready",
                created_at: 1700000000000,
                updated_at: 1700000001000,
              },
            ],
            storage: {
              used_bytes: 1073741824,
              free_tier_bytes: 107374182400,
              billable_overage_bytes: 0,
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (init?.method === "GET" && pathname === "/v1/datasets/ds_01") {
        return new Response(
          JSON.stringify({
            dataset: {
              id: "ds_01",
              org_id: "org_1",
              team_id: "org_1",
              name: "fineweb-edu",
              visibility: "private",
              source_type: "huggingface",
              source_uri: "HuggingFaceFW/fineweb-edu",
              size_bytes: 1073741824,
              status: "ready",
              created_at: 1700000000000,
              updated_at: 1700000001000,
            },
            versions: [
              {
                id: "dsv_01",
                dataset_id: "ds_01",
                version: "v2",
                digest: "sha256:abc123",
                size_bytes: 1073741824,
                status: "ready",
                created_at: 1700000000000,
                ready_at: 1700000001000,
              },
            ],
            latest_import_job: null,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (init?.method === "DELETE" && pathname === "/v1/datasets/ds_01") {
        return new Response(
          JSON.stringify({ id: "ds_01", deleted: true, deleted_at: 1700000002000 }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({ error: "not_found", message: "Dataset not found" }), {
        status: 404,
        headers: { "Content-Type": "application/json" },
      });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });

    const imported = await client.importDataset({
      name: "fineweb-edu",
      source_type: "huggingface",
      source_uri: "HuggingFaceFW/fineweb-edu",
      version: "v2",
    });
    assert.equal(imported.dataset.id, "ds_01");
    assert.equal(imported.version.version, "v2");
    assert.equal(imported.import_job.status, "queued");

    const listed = await client.listDatasets();
    assert.equal(listed.items.length, 1);
    assert.equal(listed.storage.used_bytes, 1073741824);
    assert.equal(listed.storage.free_tier_bytes, 107374182400);
    assert.equal(listed.storage.billable_overage_bytes, 0);

    const detail = await client.getDataset("ds_01");
    assert.equal(detail.dataset.id, "ds_01");
    assert.equal(detail.versions.length, 1);
    assert.equal(detail.latest_import_job, null);

    const deleted = await client.deleteDataset("ds_01");
    assert.deepEqual(deleted, { id: "ds_01", deleted: true, deleted_at: 1700000002000 });
  });

  it("supports accelerator.arch in sandbox create and project offers", async () => {
    let seenCreateBody: Record<string, unknown> | undefined;
    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      const method = init?.method ?? "GET";
      if (method === "GET" && url.pathname === "/v1/projects/default/offers") {
        return new Response(
          JSON.stringify({
            project: "default",
            gpus: {
              models: ["rtx5080"],
              classes: ["cuda"],
              offered: ["rtx5080"],
              per_gpu_limits: [],
              available: [
                {
                  model: "rtx5080",
                  label: "Nvidia RTX 5080",
                  class: "cuda",
                  arch: "sm120",
                  free_gpus: 4,
                  total_gpus: 8,
                  max_per_node: 4,
                  available_nodes: 1,
                  credits_per_hour: 1.2,
                },
              ],
            },
            accelerator_arches: [
              {
                class: "cuda",
                arch: "sm120",
                free_gpus: 4,
                total_gpus: 8,
                max_per_node: 4,
                available_nodes: 1,
                models: ["rtx5080"],
              },
            ],
            limits: { max_sandboxes: 5, max_accelerators: 2, max_vcpus: 32, max_memory_mb: 65536, max_life_seconds: 3600 },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (method === "POST" && url.pathname === "/compute/v1/sandboxes") {
        seenCreateBody = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        return new Response(
          JSON.stringify({
            id: "sb_arch_1",
            project: "default",
            state: "creating",
            spec: {
              accelerator: { class: "cuda", arch: "sm120", count: 2 },
            },
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({ error: "not_found", message: "Not found" }), {
        status: 404,
        headers: { "Content-Type": "application/json" },
      });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      project: "default",
      fetch: mockFetch,
    });

    const offers = await client.getProjectOffers("default");
    assert.equal(offers.gpus.available?.[0]?.arch, "sm120");
    assert.equal(offers.accelerator_arches?.[0]?.class, "cuda");
    assert.equal(offers.accelerator_arches?.[0]?.arch, "sm120");
    assert.deepEqual(offers.accelerator_arches?.[0]?.models, ["rtx5080"]);

    const box = await client.createSandbox({
      spec: {
        accelerator: { class: "cuda", arch: "sm120", count: 2 },
      },
    });
    assert.deepEqual((seenCreateBody?.spec as Record<string, unknown>)?.accelerator, {
      class: "cuda",
      arch: "sm120",
      count: 2,
    });
    assert.equal(box.spec?.accelerator?.arch, "sm120");
  });

  it("enforces strict IPv4 loopback check in isLoopbackHost and resolveOrigin", () => {
    for (const host of ["localhost", "LOCALHOST", "127.0.0.1", "127.0.0.0", "127.255.255.255", "::1", "[::1]"]) {
      assert.equal(isLoopbackHost(host), true, `expected loopback for ${host}`);
    }
    for (const host of [
      "127.evil.com",
      "127.attacker.example",
      "127.0.0.1.nip.io",
      "127.999.0.1",
      "127.0.0.256",
      "127.01.0.1",
      "128.0.0.1",
      "[127.0.0.1]",
    ]) {
      assert.equal(isLoopbackHost(host), false, `expected non-loopback for ${host}`);
    }

    assert.equal(resolveOrigin("http://127.0.0.2:8080"), "http://127.0.0.2:8080");
    assert.equal(resolveOrigin("http://[::1]:8080"), "http://[::1]:8080");
    assert.throws(() => resolveOrigin("http://127.evil.com"), /HTTPS/);
    assert.throws(() => resolveOrigin("http://127.attacker.example"), /HTTPS/);
    assert.throws(() => resolveOrigin("http://127.0.0.1.nip.io"), /HTTPS/);
  });

  it("sends User-Agent and enforces redirect: error on JSON and gateway file requests", async () => {
    const seen: { pathname: string; redirect?: RequestRedirect; ua?: string }[] = [];
    const payload = Buffer.from("small payload", "utf8");
    const sha256 = crypto.createHash("sha256").update(payload).digest("hex");

    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      const headers = new Headers(init?.headers);
      seen.push({
        pathname: url.pathname,
        redirect: init?.redirect,
        ua: headers.get("user-agent") ?? undefined,
      });
      if (url.pathname === "/compute/healthz") {
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.pathname === "/compute/v1/sandboxes/sb_1/files/direct-transfer") {
        return new Response(JSON.stringify({ error: "not_found" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.pathname === "/compute/v1/sandboxes/sb_1/files" && init?.method === "POST") {
        return new Response(JSON.stringify({ size: payload.length, sha256 }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.pathname === "/compute/v1/sandboxes/sb_1/files" && init?.method === "GET") {
        const wire = buildMultipartMixed("uaboundary", payload);
        return new Response(new Uint8Array(wire), {
          status: 200,
          headers: { "Content-Type": 'multipart/mixed; boundary="uaboundary"' },
        });
      }
      return new Response(JSON.stringify({ error: "not_found" }), { status: 404 });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });
    await client.computeHealth();
    await client.uploadFile("sb_1", "tmp/a.txt", payload);
    await client.downloadFile("sb_1", "tmp/a.txt");

    assert.equal(seen.length, 4);
    for (const req of seen) {
      assert.equal(req.redirect, "error", `redirect: error missing for ${req.pathname}`);
      assert.equal(req.ua, `rsibox-ts/${SDK_VERSION}`, `User-Agent mismatch for ${req.pathname}`);
    }

    // Real HTTP 302 redirect must be rejected rather than followed.
    const redirectServer = http.createServer((req, res) => {
      if (req.url?.endsWith("/files/direct-transfer")) {
        res.writeHead(404, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "not_found" }));
        return;
      }
      res.writeHead(302, { Location: "http://127.0.0.1:1/redirected" });
      res.end();
    });
    const redirectUrl = await listen(redirectServer);
    try {
      const realClient = new RsiboxClient({
        baseUrl: redirectUrl,
        apiKey: "rsi_test_token_typescript_123",
      });
      await assert.rejects(() => realClient.computeHealth());
      await assert.rejects(() => realClient.uploadFile("sb_1", "tmp/a.txt", payload));
      await assert.rejects(() => realClient.downloadFile("sb_1", "tmp/a.txt"));
    } finally {
      await closeServer(redirectServer);
    }
  });

  it("rejects operations after close() and supports Symbol.asyncDispose", async () => {
    let fetchCalls = 0;
    const mockFetch: typeof globalThis.fetch = async () => {
      fetchCalls++;
      return new Response(JSON.stringify({ ok: true }), { status: 200 });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });
    await client.close();
    await assert.rejects(() => client.computeHealth(), /RsiboxClient is closed/);
    await assert.rejects(() => client.uploadFile("sb_1", "tmp/a.txt", Buffer.from("x")), /RsiboxClient is closed/);
    await assert.rejects(() => client.downloadFile("sb_1", "tmp/a.txt"), /RsiboxClient is closed/);
    await assert.rejects(() => client.connectSandboxPort("sb_1", 8080), /RsiboxClient is closed/);
    assert.equal(fetchCalls, 0);

    const disposable = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });
    await disposable[Symbol.asyncDispose]();
    await assert.rejects(() => disposable.computeHealth(), /RsiboxClient is closed/);
    assert.equal(fetchCalls, 0);
  });

  it("validates maxRetries, timeoutMs, and upload receipt sha256 type", async () => {
    assert.throws(() => new RsiboxClient({ maxRetries: -1 }), RangeError);
    assert.throws(() => new RsiboxClient({ maxRetries: 1.5 }), RangeError);
    assert.throws(() => new RsiboxClient({ maxRetries: Number.NaN }), RangeError);
    assert.throws(() => new RsiboxClient({ timeoutMs: 0 }), RangeError);
    assert.throws(() => new RsiboxClient({ timeoutMs: -10 }), RangeError);
    assert.throws(() => new RsiboxClient({ timeoutMs: Number.POSITIVE_INFINITY }), RangeError);
    assert.doesNotThrow(() => new RsiboxClient({ maxRetries: 0 }));

    const badReceiptClient = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: async () =>
        new Response(JSON.stringify({ size: 4, sha256: null }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
    });
    await assert.rejects(
      () => badReceiptClient.createSandboxPortConnection("sb_1", 8080, { timeoutMs: 0 }),
      RangeError,
    );
    await assert.rejects(
      () => badReceiptClient.createSandboxPortConnection("sb_1", 8080, { timeoutMs: Number.NaN }),
      RangeError,
    );
    await assert.rejects(
      () => badReceiptClient.uploadFile("sb_1", "tmp/a.txt", Buffer.from("test")),
      /upload receipt does not match/,
    );
  });

  it("surfaces both primary and rollback errors via AggregateError when packageSet restore fails", async () => {
    let netCalls = 0;
    const mockFetch: typeof globalThis.fetch = async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      if (init?.method === "GET" && url.pathname === "/compute/v1/sandboxes/sb_1") {
        return new Response(JSON.stringify(sampleSandbox("sb_1", "running", "none")), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (init?.method === "POST" && url.pathname === "/compute/v1/sandboxes/sb_1/network") {
        netCalls++;
        if (netCalls === 1) {
          const body = JSON.parse(String(init.body ?? "{}")) as {
            network: "gateway" | "none";
            allowed_hosts: string[];
          };
          return new Response(
            JSON.stringify({ sandbox_id: "sb_1", network: body.network, allowed_hosts: body.allowed_hosts }),
            { status: 200, headers: { "Content-Type": "application/json" } },
          );
        }
        return new Response(JSON.stringify({ error: "restore_failed", detail: "network restore failed" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (init?.method === "POST" && url.pathname === "/compute/v1/sandboxes/sb_1/exec") {
        return new Response(JSON.stringify({ error: "exec_failed", detail: "package install failed" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ error: "not_found" }), { status: 404 });
    };

    const client = new RsiboxClient({
      baseUrl: "http://127.0.0.1:1",
      apiKey: "rsi_test_token_typescript_123",
      fetch: mockFetch,
    });

    await assert.rejects(
      () => client.packageSet("sb_1", "docker"),
      (err: unknown) => {
        assert.ok(err instanceof AggregateError);
        assert.equal(err.errors.length, 2);
        assert.ok(err.errors[0] instanceof RsiboxAPIError);
        assert.equal(err.errors[0].code, "exec_failed");
        assert.ok(err.errors[1] instanceof RsiboxAPIError);
        assert.equal(err.errors[1].code, "restore_failed");
        return true;
      },
    );
    assert.equal(netCalls, 2);
  });

  it("manages exposed ports and P2P session signaling endpoints", async (t) => {
    const clientIce = {
      ufrag: "cu",
      pwd: "cp",
      candidates: ["candidate:1 1 udp 1 203.0.113.1 41000 typ srflx"],
    };
    const { client, requests: gwReqs } = await gateway(
      t,
      {
        body: {
          ...sampleSandbox("sb_1"),
          exposed_ports: [
            { port: 8888, name: "jupyter", protocol: "http" },
            { port: 8000, protocol: "tcp" },
          ],
        },
      },
      {
        body: {
          session_id: "p2p_abc",
          ice_servers: [{ urls: ["stun:198.51.100.1:3478"] }],
          node_ice: {
            ufrag: "nu",
            pwd: "np",
            candidates: ["candidate:1 1 udp 1 198.51.100.1 40000 typ srflx"],
          },
          tls_cert_sha256: "a".repeat(64),
          token: "tok_node_1",
          renew_token: "tok_renew_1",
          allowed_ports: [8888, 8000],
          expires_at: "2030-01-01T00:01:00Z",
          lease_expires_at: "2030-01-01T00:30:00Z",
        },
      },
      { body: { ok: true } },
      {
        body: {
          token: "tok_node_2",
          renew_token: "tok_renew_2",
          allowed_ports: [8888],
          expires_at: "2030-01-01T00:02:00Z",
          lease_expires_at: "2030-01-01T01:00:00Z",
        },
      },
    );

    const updated = await client.setSandboxExposedPorts("sb_1", [
      { port: 8888, name: "jupyter", protocol: "http" },
      { port: 8000, protocol: "tcp" },
    ]);
    assert.deepEqual(updated.exposed_ports, [
      { port: 8888, name: "jupyter", protocol: "http" },
      { port: 8000, protocol: "tcp" },
    ]);

    const offer = await client.createSandboxP2PSession("sb_1");
    assert.equal(offer.session_id, "p2p_abc");
    assert.deepEqual(offer.allowed_ports, [8888, 8000]);

    const connected = await client.connectSandboxP2PSession("sb_1", "p2p_abc", clientIce);
    assert.deepEqual(connected, { ok: true });

    const renewed = await client.renewSandboxP2PSession("sb_1", "p2p_abc", "tok_renew_1");
    assert.equal(renewed.token, "tok_node_2");
    assert.deepEqual(renewed.allowed_ports, [8888]);

    assert.throws(() => client.setSandboxExposedPorts("../bad", []), /sandboxId/);
    assert.throws(() => client.connectSandboxP2PSession("sb_1", "../bad", clientIce), /sessionId/);
    assert.throws(() => client.renewSandboxP2PSession("sb_1", "p2p_abc", "bad\ntoken"), /renewToken/);

    assert.deepEqual(
      gwReqs.map((r) => [r.method, r.url, JSON.parse(r.body)]),
      [
        [
          "PUT",
          "/compute/v1/sandboxes/sb_1/exposed-ports",
          {
            ports: [
              { port: 8888, name: "jupyter", protocol: "http" },
              { port: 8000, protocol: "tcp" },
            ],
          },
        ],
        ["POST", "/compute/v1/sandboxes/sb_1/p2p-sessions", {}],
        ["POST", "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/connect", { client_ice: clientIce }],
        ["POST", "/compute/v1/sandboxes/sb_1/p2p-sessions/p2p_abc/renew", { token: "tok_renew_1" }],
      ],
    );
  });
});
