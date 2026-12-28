# @rsibox/sdk

Official TypeScript SDK for the [RSIBox](https://rsibox.ai) public API. Targets Node.js 20.4+ using native `fetch` with zero runtime dependencies.

## Install

```bash
npm install @rsibox/sdk
```

## Quickstart

```ts
import { RsiboxClient } from "@rsibox/sdk";

await using client = new RsiboxClient();
const box = await client.createSandbox({ spec: { network: "none", life: "15m" } });
try {
  await client.waitUntilRunning(box.id);
  const res = await client.runCommand(box.id, { cmd: ["uname", "-a"] });
  console.log(res.stdout);
} finally {
  await client.stopSandbox(box.id);
}
```

## Authentication & Project Resolution

Credentials and project scope are resolved identically to `rsibox login` and `rsibox project use`:

1. **Gateway origin**: `options.baseUrl` -> `RSIBOX_API_URL` -> `https://rsibox.ai` (HTTP is permitted only on loopback hosts)
2. **Bearer token**: `options.apiKey` -> `RSIBOX_API_KEY` -> `~/.config/rsibox/session-<sha256(origin)>.json`
3. **Project slug**: `options.project` -> `RSIBOX_PROJECT` -> `~/.config/rsibox/project-<sha256(scope)>.json`

## Private Sandbox Port Forwarding

`client.connectSandboxPort(sandboxId, port)` binds a local `127.0.0.1` TCP listener that forwards each incoming connection over an authenticated, certificate-pinned TLS `CONNECT` tunnel directly to the sandbox node.

```ts
import { RsiboxClient } from "@rsibox/sdk";

await using client = new RsiboxClient();
await using conn = await client.connectSandboxPort("SANDBOX_ID", 8080);

const res = await fetch(`${conn.url}/health`);
console.log(await res.text());
conn.check();
```

- Each incoming local TCP connection mints a fresh single-use ticket through the authenticated gateway and verifies the node's TLS leaf certificate pin before sending it.
- Active stream leases renew automatically in the background without reconnecting. Call `conn.check()` to surface the latest background stream or renewal error.
- Closing `conn` or `client` stops forwarding and closes active streams without stopping the sandbox.
- For user-declared port exposure and P2P ICE+QUIC session signaling, use `client.setSandboxExposedPorts(sandboxId, ports)` and `client.createSandboxP2PSession` / `connectSandboxP2PSession` / `renewSandboxP2PSession` (or invoke the native `rsibox box port-forward` CLI for end-to-end multiplexed P2P forwarding).
