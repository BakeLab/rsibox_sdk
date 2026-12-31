# RSIBox SDK (1.7.0)

Official OpenAPI contract and client SDKs for the public RSIBox API (`https://rsibox.ai`):

- **OpenAPI specification**: [`openapi/rsibox.openapi.yaml`](openapi/rsibox.openapi.yaml) (public operations across `/compute/*`, `/v1/*`, and `/v1/nodes*`)
- **Go SDK**: [`go/`](go/) (`github.com/BakeLab/rsibox_sdk/go`, Go 1.26+, pure Go with built-in sandbox port forwarding)
- **Go CLI**: [`cli/`](cli/) (`github.com/BakeLab/rsibox_sdk/cli`, builds the `rsibox` / `rsi` binary on top of `go/`)
- **Python SDK & PyPI package**: [`python/`](python/) (`rsibox`, Python 3.11+, bundles the native `rsibox`/`rsi` CLI and HTTP/2-enabled Python SDK powered by `httpx[http2]`, optional `harbor` extra)
- **TypeScript SDK**: [`typescript/`](typescript/) (`@rsibox/sdk`, Node 20+ / native `fetch`, zero runtime dependencies)

## Authentication & Project Resolution

All three SDKs resolve configuration identically to `rsibox login` and `rsibox project use`:

1. **Gateway origin**: explicit option → `RSIBOX_API_URL` → `https://rsibox.ai`
2. **Bearer token**: explicit option → `RSIBOX_API_KEY` → `~/.config/rsibox/session-<sha256(origin)>.json`
3. **Project slug**: explicit option → `RSIBOX_PROJECT` → `~/.config/rsibox/project-<sha256(scope)>.json`

## Recursive Boxes

Use `rsi box create --recursive` for a trusted Box. Install the current `rsi`
CLI in the guest if needed. With no API key or saved login, the CLI and Go SDK
use the guest agent to obtain a short-lived proof for compute at `https://rsibox.ai`.
The proof stays in memory. Account and API key management require a user credential.

```sh
# On your machine, using the Linux CLI matching the guest architecture
a=$(rsi box create --name runner-a --recursive | cut -f1)
rsi box upload --mode 0755 "$a" ./rsi-linux usr/local/bin/rsi
rsi box exec "$a" -- /usr/local/bin/rsi doctor

# Run the next create from A with its own Box identity
rsi box exec "$a" -- /usr/local/bin/rsi box create --name worker
rsi box exec "$a" -- /usr/local/bin/rsi box create --name runner-b --recursive
```

Repeat the CLI installation on runner-b if needed. Start the successor independently
and verify it is ready before using it to stop runner-a.

Every process with guest broker access in a recursive Box can use the creator's
project compute access and incur charges. Ordinary children receive no such access.
Each Box has an independent lifetime. A Box cannot use its own proof to stop or
quiesce itself. Use a different recursive Box or the original user login to stop it.
Existing explicit credentials and saved sessions take precedence.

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

## Local Port Forwarding & Jupyter

Declare guest TCP/HTTP ports on create or update them dynamically with `exposed_ports` and forward them to `127.0.0.1` on your machine. Works with both `network=gateway` and `network=none`, without public endpoints or a VPN:

```bash
rsibox box create --network none --expose 8888:jupyter:http --expose 8000:api:http
rsibox box expose <BOX_ID>                     # Inspect exposed ports
rsibox box expose <BOX_ID> 8888:jupyter:http   # Update exposed ports on a running box
rsibox box expose <BOX_ID> --clear             # Clear all exposed ports
rsibox box port-forward <BOX_ID> 8888 8000     # Forward one or more ports to localhost
rsibox box port-forward <BOX_ID> 0:8888 --expose
rsibox jupyter                                 # Create a sandbox, start Jupyter, and open locally
rsibox jupyter <BOX_ID> --lab                  # Attach to an existing sandbox with JupyterLab UI
```

## Development

```bash
bash scripts/generate.sh --check          # Verify generated types match openapi/rsibox.openapi.yaml
bash scripts/check-public-boundary.sh     # Verify no secrets or internal-only symbols
```
