"""Unit tests for the RSIBox Harbor environment adapter (zero external deps)."""

from __future__ import annotations

import asyncio
import importlib
import io
import logging
import shlex
import sys
import types
from enum import Enum
from pathlib import Path
from typing import Any, Literal

import pytest


def _page(eid: str, out: str = "", err: str = "", out_n: int = 0, err_n: int = 0, done: bool = True) -> dict[str, Any]:
    return {
        "exec": {"exec_id": eid, "run_id": "r1", "sandbox_id": "sb_1", "state": "done", "exit_code": 0, "oom_killed": False},
        "stdout": {"segments": [{"id": out_n, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": out}] if out else [], "next_since": out_n},
        "stderr": {"segments": [{"id": err_n, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": err}] if err else [], "next_since": err_n},
        "output_complete": done,
    }


def _install_stubs(monkeypatch: pytest.MonkeyPatch) -> tuple[Any, list[tuple[bytes, Path]]]:
    NetMode = Enum("NetworkMode", {"PUBLIC": "public", "NO_NETWORK": "no_network", "ALLOWLIST": "allowlist"})
    ResMode = Enum("ResourceMode", {"LIMIT": "limit"})

    class BaseEnvironment:
        _resource_limit_value = staticmethod(lambda *_a, **_kw: None)
        _mount_targets = staticmethod(lambda **_kw: [])
        _merge_env = _resolve_user = staticmethod(lambda v: v)
        _startup_env = staticmethod(lambda: {})
        is_main_service = staticmethod(lambda svc: svc in (None, "main"))
        _validate_definition = staticmethod(lambda: None)

        def __init__(self, env_dir: Path, name: str, session_id: str, trial_paths: Any, cfg: Any, **_kw: Any) -> None:
            self.environment_dir, self.environment_name, self.session_id, self.trial_paths, self.task_env_config = env_dir, name, session_id, trial_paths, cfg
            self.logger = logging.getLogger("rsibox.harbor.test")
            self.extra_docker_compose_paths, self._mounts, self._effective_gpus, self._effective_storage_mb, self._test_cb = [], [], 0, None, None
            self.network_policy = types.SimpleNamespace(network_mode=NetMode.PUBLIC, allowed_hosts=None)
            self._validate_definition()

        def _output_callback(self) -> Any:
            return self._test_cb

        async def ensure_dirs(self, _dirs: list[str]) -> None:
            pass

    extracted: list[tuple[bytes, Path]] = []
    specs: dict[str, dict[str, Any]] = {
        "harbor.environments.base": {"MAIN_SERVICE_NAME": "main", "BaseEnvironment": BaseEnvironment, "ExecResult": types.SimpleNamespace, "OutputStream": Literal["stdout", "stderr"], "ServiceOperationsUnsupportedError": type("Err", (Exception,), {})},
        "harbor.environments.capabilities": {"EnvironmentCapabilities": type("Caps", (), {"model_validate": classmethod(lambda _c, d: types.SimpleNamespace(**d))}), "EnvironmentResourceCapabilities": types.SimpleNamespace},
        "harbor.environments.definition": {"should_use_prebuilt_docker_image": lambda *_a, **_kw: True},
        "harbor.environments.docker": {"COMPOSE_PREBUILT_PATH": Path("/tmp/b.yaml"), "ENV_COMPOSE_NAME": "env.yaml", "self_bind_mount": lambda m: m},
        "harbor.environments.tar_transfer": {
            "pack_dir_to_bytes": lambda _d, *, compress=True: io.BytesIO(b"tar"),
            "extract_dir_from_bytes": lambda data, dst: extracted.append((data, Path(dst))),
            "remote_pack_command": lambda s, d: f"tar -czf {shlex.quote(d)} -C {shlex.quote(s)} .",
            "remote_unpack_command": lambda s, d: f"tar -xzf {shlex.quote(s)} -C {shlex.quote(d)}",
        },
        "harbor.models.task.config": {"EnvironmentConfig": types.SimpleNamespace, "NetworkMode": NetMode, "NetworkPolicy": types.SimpleNamespace, "normalize_allowed_hosts": list},
        "harbor.models.trial.config": {"ResourceMode": ResMode},
        "harbor.models.trial.paths": {"TrialPaths": types.SimpleNamespace},
    }
    for parent in ("harbor", "harbor.environments", "harbor.models", "harbor.models.task", "harbor.models.trial"):
        specs.setdefault(parent, {})
    if "yaml" not in sys.modules:
        specs["yaml"] = {"YAMLError": type("YAMLError", (Exception,), {}), "safe_load": lambda _t: {}}
    for name, attrs in specs.items():
        mod = types.ModuleType(name)
        mod.__dict__.update(attrs)
        monkeypatch.setitem(sys.modules, name, mod)
    monkeypatch.delitem(sys.modules, "rsibox.harbor", raising=False)
    return importlib.import_module("rsibox.harbor").RsiboxEnvironment, extracted


class FakeClient:
    put_file = staticmethod(lambda _s, _p, data, _m=None, **_kw: {"size": len(data), "sha256": "0" * 64})
    get_file = staticmethod(lambda _s, _p, **_kw: b"archive")

    def __init__(self, states: list[str] | None = None, pages: list[dict[str, Any]] | None = None) -> None:
        self.log: dict[str, list[Any]] = {k: [] for k in ("create", "wait", "stop", "exec", "get_exec", "out")}
        self.states, self.pages = states or ["done"], pages

    def create_sandbox(self, _spec: dict[str, Any], **kw: Any) -> dict[str, Any]:
        self.log["create"].append(kw)
        return {"id": "sb_1", "state": "requested"}

    def wait_until_running(self, _sid: str, **kw: Any) -> dict[str, Any]:
        self.log["wait"].append(kw)
        return {"id": "sb_1", "state": "running"}

    def stop_sandbox(self, sid: str) -> dict[str, Any]:
        self.log["stop"].append(sid)
        return {"sandbox_id": sid, "state": "terminating"}

    def exec_sandbox(self, _sid: str, cmd: list[str], **_kw: Any) -> dict[str, Any]:
        self.log["exec"].append(cmd[2])
        return {"exec_id": f"ex_{len(self.log['exec'])}", "run_id": "r1"}

    def get_exec(self, eid: str, *, wait_s: float = 0.0) -> dict[str, Any]:
        self.log["get_exec"].append(wait_s)
        st = self.states[min(len(self.log["get_exec"]) - 1, len(self.states) - 1)]
        return {"exec_id": eid, "run_id": "r1", "sandbox_id": "sb_1", "state": st, "exit_code": 0 if st == "done" else None, "oom_killed": False}

    def get_exec_output(self, eid: str, *, stdout_since: int = 0, stderr_since: int = 0, wait_s: float = 0.0) -> dict[str, Any]:
        self.log["out"].append(wait_s)
        if self.pages is not None:
            p = self.pages[min(len(self.log["out"]) - 1, len(self.pages) - 1)]
            return {**p, "exec": {**p["exec"], "exec_id": eid}}
        return _page(eid, out_n=stdout_since, err_n=stderr_since)


@pytest.fixture
def make_env(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> Any:
    env_cls, extracted = _install_stubs(monkeypatch)
    env_dir = tmp_path / "env"
    env_dir.mkdir()
    cfg = types.SimpleNamespace(build_timeout_sec=60.0, docker_image=None, gpu_types=None, workdir=None, system_packages=None)

    def _build(client: FakeClient, *, region: str | None = None, docker: bool = False) -> Any:
        env = env_cls(env_dir, "test-env", "sess_1", types.SimpleNamespace(), cfg, client=client, region=region)
        if docker:
            env._sandbox_id, env._docker_active, env._compose_project = "sb_1", True, "bb-test"
        return env

    return _build, extracted


@pytest.mark.parametrize("region", ["sg", None])
def test_start_region_initial_state_and_capabilities(make_env: Any, region: str | None) -> None:
    client = FakeClient()
    env = make_env[0](client, region=region)
    assert not env.capabilities.network_allowlist_ipv4_addresses and not env.capabilities.network_allowlist_ipv4_cidrs
    asyncio.run(env.start(force_build=False))
    assert client.log["create"] == ([{"region": region}] if region else [{}]) and client.log["wait"][0]["initial_state"] == "requested"


def test_exec_guest_non_streaming_and_streaming(make_env: Any) -> None:
    c1 = FakeClient(["pending", "done"], [_page("ex_1", "a ", "", 1, 0, False), _page("ex_1", "b\n", "e\n", 2, 1)])
    env1 = make_env[0](c1)
    env1._sandbox_id = "sb_1"
    res = asyncio.run(env1._exec_guest("echo ab"))
    assert (res.return_code, res.stdout, res.stderr) == (0, "a b\n", "e\n")
    assert len(c1.log["get_exec"]) == 2 and all(w > 0 for w in c1.log["get_exec"]) and c1.log["out"] == [0.0, 0.0]
    c2 = FakeClient(pages=[_page("ex_1", "hi\n", "", 1, 0)])
    env2 = make_env[0](c2)
    env2._sandbox_id, seen = "sb_1", []

    async def _cb(data: str, stream: str) -> None:
        seen.append((stream, data))

    env2._test_cb = _cb
    assert asyncio.run(env2._exec_guest("echo hi")).stdout == "hi\n" and seen == [("stdout", "hi\n")]
    assert c2.log["get_exec"] == [] and c2.log["out"][0] > 0


@pytest.mark.parametrize("delete", [True, False])
def test_stop_compose_down_behavior(make_env: Any, delete: bool) -> None:
    client = FakeClient()
    env = make_env[0](client, docker=True)
    asyncio.run(env.stop(delete=delete))
    assert client.log["stop"] == ["sb_1"] and env._sandbox_id is None and not env._docker_active
    assert (client.log["exec"] == []) if delete else (len(client.log["exec"]) == 1 and "down --remove-orphans" in client.log["exec"][0])


def test_docker_dir_transfers_batched(make_env: Any, tmp_path: Path) -> None:
    build_env, extracted = make_env
    src, dst = tmp_path / "src", tmp_path / "dst"
    src.mkdir()
    (src / "a.txt").write_text("hi", encoding="utf-8")
    c_up, c_dn = FakeClient(), FakeClient()
    asyncio.run(build_env(c_up, docker=True).upload_dir(src, "/app"))
    assert len(c_up.log["exec"]) == 1 and all(t in c_up.log["exec"][0] for t in ("trap ", "rm -rf", "mkdir -p", "tar -xzf", "docker compose", "main:/app"))
    asyncio.run(build_env(c_dn, docker=True).download_dir("/app", dst))
    assert len(c_dn.log["exec"]) == 2 and c_dn.log["exec"][1].startswith("rm -f ") and extracted == [(b"archive", dst)]
    assert all(t in c_dn.log["exec"][0] for t in ("trap ", "rm -rf", "mkdir -p", "docker compose", "main:/app/.", "tar -czf"))
