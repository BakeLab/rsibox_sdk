# RSIBox SDK (1.7.0)

Official OpenAPI contract and client SDKs for the public RSIBox API (`https://rsibox.ai`):

- **OpenAPI specification**: [`openapi/rsibox.openapi.yaml`](openapi/rsibox.openapi.yaml) (public operations across `/compute/*`, `/v1/*`, and `/v1/nodes*`)
- **Go SDK**: [`go/`](go/) (`github.com/BakeLab/rsibox_sdk/go`, Go 1.26+, pure Go with built-in ICE+QUIC P2P port forwarding)
- **Go CLI**: [`cli/`](cli/) (`github.com/BakeLab/rsibox_sdk/cli`, builds the `rsibox` / `rsi` binary on top of `go/`)
- **Python SDK & PyPI package**: [`python/`](python/) (`rsibox`, Python 3.11+, bundles the native `rsibox`/`rsi` CLI and HTTP/2-enabled Python SDK powered by `httpx[http2]`, optional `harbor` extra)
- **TypeScript SDK**: [`typescript/`](typescript/) (`@rsibox/sdk`, Node 20+ / native `fetch`, zero runtime dependencies)

## Authentication & Project Resolution

All three SDKs resolve configuration identically to `rsibox login` and `rsibox project use`:

1. **Gateway origin**: explicit option → `RSIBOX_API_URL` → `https://rsibox.ai`
2. **Bearer token**: explicit option → `RSIBOX_API_KEY` → `~/.config/rsibox/session-<sha256(origin)>.json`
3. **Project slug**: explicit option → `RSIBOX_PROJECT` → `~/.config/rsibox/project-<sha256(scope)>.json`

## Quickstarts

### Go

```go
package main

import (
	"context"
	"fmt"
	"log"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func main() {
	ctx := context.Background()
	client, err := rsibox.NewClient()
	if err != nil {
		log.Fatal(err)
	}

	life := "15m"
	network := gen.None
	box, err := client.CreateSandbox(ctx, gen.CreateSandboxRequest{
		Spec: &gen.SandboxSpecRequest{Network: &network, Life: &life},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.StopSandbox(context.Background(), box.Id)

	if _, err := client.WaitUntilRunning(ctx, box.Id); err != nil {
		log.Fatal(err)
	}
	res, err := client.RunCommand(ctx, box.Id, gen.ExecSandboxRequest{Cmd: []string{"uname", "-a"}})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(res.Stdout)
}
```

### Python (3.11+)

```python
from rsibox import RsiboxClient

with RsiboxClient() as client:
    box = client.create_sandbox({"network": "none", "life": "15m"})
    try:
        client.wait_until_running(box["id"])
        res = client.run(box["id"], ["uname", "-a"])
        print(res.stdout)
    finally:
        client.stop_sandbox(box["id"])
```

### TypeScript (Node 20+)

```ts
import { RsiboxClient } from "@rsibox/sdk";

const client = new RsiboxClient();
const box = await client.createSandbox({ spec: { network: "none", life: "15m" } });
try {
  await client.waitUntilRunning(box.id);
  const res = await client.runCommand(box.id, { cmd: ["uname", "-a"] });
  console.log(res.stdout);
} finally {
  await client.stopSandbox(box.id);
}
```

## Accelerator Architecture Selection & Discovery

- **`GET /v1/projects/{slug}/offers`** (`rsibox project offers`): returns per-model `gpus.available[].arch` (e.g. `sm120`, `sm89`, `gfx1201`, `xe2`) and top-level `accelerator_arches` capacity summaries grouped by `(class, arch)`.
- **Create requests (`spec.accelerator`)**: target a GPU architecture within an accelerator class via `{ "class": "cuda", "arch": "sm120", "count": 1 }` (mutually exclusive with `model`; `arch` requires `class`). In the CLI, pass `--gpu class=cuda,arch=sm120:1`.

## Direct P2P & Private Port Forwarding and Jupyter

Expose guest loopback TCP/HTTP ports on create or dynamically with `exposed_ports` and forward them locally over an authenticated, certificate-pinned direct P2P ICE+QUIC session (with automatic TURN/TLS fallback, or private direct node fallback on older gateways). Works with both `network=gateway` and `network=none`, without public ingress or control-plane data relay:

```bash
rsibox box create --network none --expose 8888:jupyter:http --expose 8000:api:http
rsibox box expose <BOX_ID>                     # Inspect exposed ports
rsibox box expose <BOX_ID> 8888:jupyter:http   # Dynamically replace exposed ports
rsibox box expose <BOX_ID> --clear             # Unexpose all ports
rsibox box port-forward <BOX_ID> 8888 8000     # Multiplex multiple ports over ONE P2P QUIC session
rsibox box port-forward <BOX_ID> 0:8888 --expose
rsibox jupyter                                 # Create a sandbox, start Jupyter, and forward locally via P2P
rsibox jupyter <BOX_ID> --lab                  # Attach to an existing sandbox with JupyterLab UI
```

## Development

```bash
bash scripts/generate.sh --check          # Verify generated types match openapi/rsibox.openapi.yaml
bash scripts/check-public-boundary.sh     # Verify no secrets or internal-only symbols
```
