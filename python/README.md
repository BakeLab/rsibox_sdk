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

## CLI Quickstart

```bash
rsibox login                 # Sign in via browser (OAuth Device Flow) or verify RSIBOX_API_KEY
rsibox doctor                # Verify configuration, auth, API health, and project
rsibox project list          # List accessible projects
rsibox project offers        # Inspect available GPU models and limits

rsibox box create --accelerator rtx5080:1 --cores 4 --memory 16GiB --disk 50GiB
rsibox box ls
rsibox box exec <BOX_ID> -- nvidia-smi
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

### Private sandbox port forwarding (unreleased)

The upcoming private-port API creates a loopback listener for an authorized
sandbox TCP port. It requires the corresponding gateway/control-plane/node
support and direct reachability to the node, such as an existing NetBird network.
It is not part of the published 1.4 API and does not provide NAT traversal or a
control-plane data relay.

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

This first implementation does **not** support independent TCP half-close over
TLS: either direction reaching EOF closes the stream. Ordinary HTTP and WebSocket
connections work, but protocols that send a client FIN and then wait for a
response are unsupported. Received response bytes are drained before remote EOF
closes the local connection. This is not a claim of full TCP socket semantics.

Use the context manager or `connection.close()` to close the listener and active
streams. `client.close()` also closes its port contexts. Neither operation stops
the sandbox. There is no new CLI command or dependency on Jupyter.

Port tickets have a five-minute admission window. Active streams have a thirty-minute
node-enforced lease; the SDK renews every ten minutes without reconnecting. Temporary
network/server failures retry with backoff within the remaining lease. Authorization
refusal or lease expiry closes the stream. Renewals recheck current project access
and billing admission, and cannot revive an expired stream. This renews connection
authorization, not an expired login/API key; reauthenticate when required. Revocation
without an explicit sandbox stop is bounded by the remaining thirty-minute lease.
