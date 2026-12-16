import assert from "node:assert/strict";
import { once } from "node:events";
import http from "node:http";
import type { TestContext } from "node:test";
import { RsiboxClient } from "../src/index.js";

export async function listen(server: http.Server): Promise<string> {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const addr = server.address();
  assert(addr && typeof addr === "object");
  return `http://127.0.0.1:${addr.port}`;
}

export async function closeServer(server: http.Server): Promise<void> {
  server.closeIdleConnections?.();
  await new Promise<void>((resolve) => server.close(() => resolve()));
}

interface Reply {
  status?: number;
  headers?: Record<string, string>;
  body: unknown;
}

export async function gateway(t: TestContext, ...replies: Reply[]) {
  const requests: { method?: string; url?: string; headers: http.IncomingHttpHeaders; body: string }[] = [];
  const server = http.createServer((req, res) => {
    void (async () => {
      try {
        let body = "";
        req.setEncoding("utf8");
        for await (const chunk of req) body += chunk;
        requests.push({ method: req.method, url: req.url, headers: req.headers, body });
        const reply = replies.shift() ?? { status: 500, body: { error: "unexpected request" } };
        res.writeHead(reply.status ?? 200, { "Content-Type": "application/json", ...reply.headers });
        res.end(JSON.stringify(reply.body));
      } catch {
        res.destroy();
      }
    })();
  });
  const baseUrl = await listen(server);
  t.after(() => closeServer(server));
  const client = new RsiboxClient({ baseUrl, apiKey: "rsi_test_token_typescript_123", project: "team" });
  return { client, requests };
}
