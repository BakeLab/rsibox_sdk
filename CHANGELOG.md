# Changelog

All notable user-facing changes to the RSIBox SDK and CLI are documented here.

## [1.7.0] - 2026-12-28

### New Features

- **Direct multiplexed P2P port exposure (`exposed_ports`)**: Added user-declared `exposed_ports` on sandbox create (`--expose PORT[:NAME][:tcp|http]`), dynamic port updates (`PUT /compute/v1/sandboxes/{id}/exposed-ports`, `rsibox box expose`), and pure-Go ICE+QUIC P2P sessions with certificate pinning and automatic TURN/TLS fallback (#42).
- **Multi-port `box port-forward` & zero-VPN `rsibox jupyter`**: Upgraded `rsibox box port-forward` to multiplex multiple ports over a single P2P QUIC session (`--transport auto|p2p|private`, `--expose`) and `rsibox jupyter` to automatically expose and forward Jupyter over P2P (#37, #39, #42).
- **Python & TypeScript SDK parity**: Added `set_sandbox_exposed_ports` / `create_sandbox_p2p_session` / `connect_sandbox_p2p_session` / `renew_sandbox_p2p_session` (and TypeScript camelCase equivalents + private port connection contexts) across all three SDKs (#38, #43).

### Security & Reliability

- **Cross-SDK hardening**: Hardened TypeScript port-forwarding socket/server lifecycle, `:443`/IPv6 ticket parsing, strict IPv4 loopback checks, Go/Python retry & header-bound enforcement, canonical `jupyter_remote.sh` bootstrap security (`umask 077`, atomic token swap, proxy-bypass health probes), and OpenAPI 3.0.3 schema hygiene (#40, #41).

## [1.6.0] - 2026-12-25

### New Features

- **Accelerator architecture selection & discovery**: Added `accelerator.arch` selection and architecture discovery in GPU offers across OpenAPI, Go, Python, TypeScript SDKs, and the `rsibox` CLI (#32).

### Harbor & Reliability

- **Async sandbox lifecycle hardening**: Simplified async sandbox creation and cancellation in Harbor and prevented leaked paid sandboxes when an event loop shuts down mid-creation (#35).
- **Docker-in-VM memory headroom**: Applied guest VM memory overhead above container `mem_limit` exclusively in Docker-in-VM mode so container workloads do not OOM while bare VM sizing stays exact (#33, #34).
- **Harbor networking & mount compatibility**: Advertised IPv4 allowlist capabilities, exported legacy mount environment variables, and enforced network policy before `compose up` (#30).

### Breaking / Cleanup

- **Removed legacy `while_state` wait fallback**: Standardized sandbox waiting on `until_state` across Go, Python, and TypeScript SDKs, and deduplicated CLI auth helpers (#31).

## [1.5.0] - 2026-12-23

### New Features

- **Data API**: Added dataset listing, inspection, import, and deletion across OpenAPI, Go, Python, TypeScript SDKs, and the `rsibox` CLI (#18).
- **GPU discovery and selection**: Unified GPU naming with `--gpu` and the `package-set gpu` preset (#19); added live GPU discovery (`rsibox gpus`) and interactive `--gpu select` (#20).
- **Dynamic GPU allocation**: Added `--allow-gpu-dynamic-allocation` to `rsibox box create` and `allow_gpu_dynamic_allocation` across OpenAPI, Go, Python, and TypeScript SDKs (#26).
- **Multi-node sandbox groups**: Added multi-node sandbox group APIs in the Go SDK and the `rsibox group` CLI (#21).
- **Guest-side S3 mounting**: Added `--s3-mount` to `rsibox box create` for mounting S3 buckets inside sandboxes (#22).
- **Node-project optimistic locking**: Added region and revision fields for optimistic locking on node-project updates across SDKs and CLI (#17).
- **Direct sandbox port contexts**: Added direct sandbox port connection contexts with automatic lease renewal (#7).

### Performance, Parity, and Reliability

- Switched the Python SDK to `httpx[http2]` and reduced Harbor round-trip overhead (#10).
- Added inline exec output, `wait` `until_state`, sandbox `quiesce`, direct-transfer caching, and Harbor batch startup across Python, Go, TypeScript, and CLI (#11, #14).
- Added shared Harbor verifier handoff via sandbox quiesce (#12) and switched guest `system_packages` installation in Harbor to `pacman -Syu` (#16).
- Eliminated concurrency races, consolidated lifecycle context managers, rejected quiesce on `oom_killed` sandboxes, bounded the direct-transfer negative cache, and synced `memory_limit_mb` (#13, #15).

### API and CLI Cleanup

- Removed user-facing `fabric_ip` exposure from sandbox group output across CLI and SDKs (#27).
- Dropped legacy/internal response fields (`fabric_group`, `deleted_at`, `billed_cents`, `credits.balance`, `nodes.project`) from OpenAPI, Go, Python, TypeScript SDKs, and CLI (#28).

### Packaging and Release Infrastructure

- Included SDK licenses and complete npm package contents (#9).

## [1.4.0] - 2026-12-11

### Python SDK

- Lower the minimum Python version from **3.14 to 3.11**.
- Replace CLI subprocess calls with a **direct HTTP client** using only the Python standard library.
- Support explicit API URL, API key, and project configuration while continuing to read credentials and project settings saved by the CLI.
- Add typed interfaces for projects, GPU offers, pricing, hardware, credits, and node management.
- Add `wait_until_running()` and `run()`. The latter returns a `RunResult` containing execution state, exit code, stdout, and stderr.
- Support streaming file uploads and downloads, direct-transfer tickets with fallback where supported, and size/SHA-256 verification.
- Keep Harbor integration optional through `rsibox[harbor]`, requiring Python 3.12+ and Harbor 0.27.0.

### API and SDKs

- Provide the public OpenAPI specification and Go, Python, and TypeScript SDKs with consistent authentication and project resolution.
- Add an optional `region` field to sandbox responses. This exposes region metadata returned by the service; it does not introduce region selection during creation.
- Unify execution terminal-state handling and output collection. Restore the public `ExecState` enum, its `terminal` property, and compatibility imports from `rsibox.wire`. Canonical execution states are `pending`, `done`, `failed`, and `cancelled`; timeouts are failures, not a separate state.
- Fix `rsibox enroll NAME` to print working Linux node bootstrap instructions instead of unsupported `--endpoint` and `--ticket` CLI flags. Run the generated snippet in a root shell on the node; it passes the one-time ticket to curl and the updater through stdin.

### Packaging and Security

- Build release CLI binaries with **Go 1.27.5**, addressing standard-library vulnerabilities in the previous build toolchain.
- Scan the actual CLI binary inside every release wheel before publication. Scan both architecture slices of macOS universal2 binaries.
- Continue providing native CLI wheels for **Linux x86_64/ARM64, macOS universal2, and Windows x64**, including `rsibox` and `rsi`.
- Document that the source distribution contains only the Python SDK. Install a supported platform wheel to obtain the CLI.

### Python API Migration from 1.3.0

**This release includes incompatible Python API changes.**

| Previous API | API in 1.4.0 |
|---|---|
| `client.exec(...)` returns an execution ID | `client.exec_sandbox(...)` returns a response; read `response["exec_id"]` |
| `client.exec_output(...)` | `client.get_exec_output(...)` |
| Manually wait for execution and collect output | Optionally use `client.run(...)`, returning `RunResult` |
| `wait_sandbox(id, state, wait_s)` | Pass the third argument by keyword: `wait_s=...` |
| `put_file(...)` returns `None` | Returns an upload response |

Review these usages before upgrading applications that depend on the Python SDK.

### Release Validation

Validation below applies to merged commit `1b240b1`, including the execution-state and node enrollment fixes.

- All eight standard CI checks passed ([run 48803809497](https://github.com/BakeLab/rsibox_sdk/actions/runs/48803809497)).
- All four platform wheels and the source distribution built successfully in the non-publishing release rehearsal ([run 48804046411](https://github.com/BakeLab/rsibox_sdk/actions/runs/48804046411)). Scans of the actual bundled CLI binaries passed, including both macOS universal2 slices.
- Installation smoke tests passed on Linux x86_64, macOS, and Windows.
- Linux ARM64 was cross-built and scanned; native installation was not tested.
- Windows smoke tests invoked executables by absolute path; PATH lookup was not tested.
- The release rehearsal used `publish=false`; its publication job was skipped.
