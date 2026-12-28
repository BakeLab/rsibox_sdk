# rsibox

Official CLI (`rsibox` / `rsi`) and HTTP/2-enabled Python 3.11+ SDK (`httpx[http2]`) for [RSIBox](https://rsibox.ai) cloud GPU sandboxes.

## Install

```bash
pip install rsibox
# or install as a standalone CLI tool with uv:
uv tool install rsibox
```

Platform wheels include the native CLI. The source distribution (sdist) contains
only the Python SDK; installing it does not install `rsibox` or `rsi` commands.
Use a supported platform wheel when you need the CLI.

Optional Harbor adapter (Python 3.12+):

```bash
pip install "rsibox[harbor]"
```

### Shared verifier handoff

For a trusted single-step Harbor 0.27.0 task using `RsiboxEnvironment` and a shared
verifier, opt in before running the trial. Harbor [collects artifacts before
verification](https://github.com/harbor-framework/harbor/blob/v0.27.0/src/harbor/trial/single_step.py#L34-L50).

```python
from harbor.trial.trial import Trial

trial = await Trial.create(config)
trial.agent_environment.enable_shared_verifier_handoff(trial, restore=restore_checkpoint)
result = await trial.run()
```

Provide an async `restore_checkpoint(environment)` that restores and verifies this
trial's workspace and required agent artifacts from a trusted external checkpoint.
Return `True` only when complete. On a failed handoff the SDK requests shutdown,
creates a fresh VM, and calls this function once. An unconfirmed restore aborts
verification and shuts down the replacement.

On success the original VM retains its disk. The guest checks GPU idleness during
quiesce. The SDK confirms the verifier network policy before restarting the single
local Docker main container. Custom `DOCKER_*` settings are unsupported for this
handoff, and sidecars stay stopped. Use a main entrypoint that is safe to restart
and keeps the GPU free, and save any required process state to disk before handoff.
Use a fresh trial and VM for each task. Shared verification provides no isolation
from agent changes to disk; use separate verification when that isolation is required.

## CLI Quickstart

```bash
rsibox login                 # Sign in via browser (OAuth Device Flow) or verify RSIBOX_API_KEY
rsibox doctor                # Verify configuration, auth, API health, and project
rsibox project list          # List accessible projects
rsibox project offers        # Inspect available GPU models, accelerator architectures, and limits

rsibox box create --gpu rtx5080:1 --cores 4 --memory 16GiB --disk 50GiB --expose 8888:jupyter:http --expose 8000:api:http
rsibox box create --gpu class=cuda,arch=sm120:1 --cores 4 --memory 16GiB --disk 50GiB
rsibox box ls
rsibox box exec <BOX_ID> -- nvidia-smi
rsibox box expose <BOX_ID> 8888:jupyter:http 6006:tensorboard:http
rsibox box port-forward <BOX_ID> 8888 8000     # Multiplex multiple ports over ONE P2P QUIC session
rsibox jupyter                                 # Create a sandbox, start Jupyter, and forward locally via P2P
rsibox jupyter <BOX_ID> --lab                  # Attach to an existing sandbox with JupyterLab UI
```

`rsi` is installed alongside `rsibox` as a short alias (`rsi --version`, `rsi box ls`).

## Python SDK Quickstart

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

## Authentication & Project Resolution

Both the CLI and SDK resolve credentials in the same order:

1. **Gateway origin**: explicit option → `RSIBOX_API_URL` → `https://rsibox.ai`
2. **Bearer token**: explicit option → `RSIBOX_API_KEY` → `~/.config/rsibox/session-<sha256(origin)>.json`
3. **Project slug**: explicit option / `--project` → `RSIBOX_PROJECT` → `~/.config/rsibox/project-<sha256(scope)>.json`

### Direct P2P & private sandbox port forwarding and Jupyter

`rsibox box port-forward` and `rsibox jupyter` create local `127.0.0.1` loopback
listeners for sandbox TCP/HTTP ports over an authenticated, certificate-pinned
direct P2P ICE+QUIC session (with automatic TURN/TLS fallback when behind strict
NAT/firewalls), or fall back to private direct node connections when targeting
older gateways. Both work with `network=gateway` and `network=none` and never
relay traffic through the control plane.

```bash
rsibox box create --network none --expose 8888:jupyter:http --expose 8000:api:http
rsibox box expose <BOX_ID>                     # View exposed ports
rsibox box expose <BOX_ID> 8888:jupyter:http   # Dynamically update exposed ports
rsibox box expose <BOX_ID> --clear             # Unexpose all ports
rsibox box port-forward <BOX_ID> 8888 8000     # Multiplex multiple ports over ONE P2P QUIC session
rsibox box port-forward <BOX_ID> 0:8888 --expose
rsibox jupyter                                 # Create a Linux sandbox and launch Jupyter via P2P
rsibox jupyter <BOX_ID> --lab                  # Attach with JupyterLab UI
```

```python
import urllib.request
from rsibox import RsiboxClient

with RsiboxClient() as client:
    with client.connect_sandbox_port("SANDBOX_ID", 8080) as connection:
        print(urllib.request.urlopen(connection.url + "/health").read())
        connection.check()
```

The listener binds only `127.0.0.1` and starts when entering the context. Each
incoming connection requests a fresh, single-use ticket through the authenticated
gateway. The SDK verifies the node TLS certificate against the control plane's
certificate pin before sending that ticket. API credentials are never sent to the
node. HTTP and WebSocket traffic is passed through without protocol rewriting;
application authentication remains necessary.

Entering the context does not probe the remote service. Connection failures close
the affected stream; call `connection.check()` to surface the latest background
error. The SDK does not replay application bytes or transparently reconnect an
existing stream. An application's new connection obtains a new ticket.

Independent TCP half-close over TLS is not supported: either direction reaching
EOF closes the stream. Ordinary HTTP and WebSocket connections work, but
protocols that send a client FIN and then wait for a response are unsupported.
Received response bytes are drained before remote EOF closes the local
connection.

Use the context manager or `connection.close()` to close the listener and active
streams. `client.close()` also closes its port contexts. Neither operation stops
the sandbox.

Port tickets have a five-minute admission window. Active streams have a thirty-minute
node-enforced lease; the SDK renews every ten minutes without reconnecting. Temporary
network/server failures retry with backoff within the remaining lease. Authorization
refusal or lease expiry closes the stream. Renewals recheck current project access
and billing admission, and cannot revive an expired stream. This renews connection
authorization, not an expired login/API key; reauthenticate when required. Revocation
without an explicit sandbox stop is bounded by the remaining thirty-minute lease.
