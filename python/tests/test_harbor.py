"""Unit tests for the RSIBox Harbor environment adapter (zero external deps)."""

from __future__ import annotations

import asyncio
import importlib
import io
import logging
import shlex
import sys
import tarfile
import types
from enum import Enum
from pathlib import Path
from typing import Any
from unittest.mock import AsyncMock, Mock, create_autospec

import pytest

from rsibox import RsiboxAPIError, RsiboxClient


def _page(eid: str, out: str = "", err: str = "", out_n: int = 0, err_n: int = 0, done: bool = True, rc: int = 0) -> dict[str, Any]:
    return {
        "exec": {"exec_id": eid, "run_id": "r1", "sandbox_id": "sb_1", "state": "done" if done else "pending", "exit_code": rc if done else None, "oom_killed": False},
        "stdout": {"segments": [{"id": out_n, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": out}] if out else [], "next_since": out_n},
        "stderr": {"segments": [{"id": err_n, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": err}] if err else [], "next_since": err_n},
        "output_complete": done,
    }


def _install_stubs(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> tuple[Any, list[tuple[bytes, Path]]]:
    NetMode = Enum("NetworkMode", {"PUBLIC": "public", "NO_NETWORK": "no_network", "ALLOWLIST": "allowlist"})
    ResMode = Enum("ResourceMode", {"LIMIT": "limit"})

    class BaseEnvironment:
        _resource_limit_value = staticmethod(lambda *_a, **_kw: None)
        _mount_targets = staticmethod(lambda **_kw: [])
        _merge_env = staticmethod(lambda v: v)
        _enable_environment_dir_upload = True
        default_user = None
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

        def _resolve_user(self, user: str | int | None) -> str | int | None:
            return self.default_user if user is None else user

        async def set_network_policy(self, policy: Any) -> None:
            await self._apply_network_policy(policy)
            self.network_policy = policy

    extracted: list[tuple[bytes, Path]] = []
    prebuilt = tmp_path / "compose-prebuilt.yaml"
    prebuilt.write_text("services:\n  main:\n    image: ${PREBUILT_IMAGE_NAME}\n")
    specs: dict[str, dict[str, Any]] = {
        "harbor.environments.base": {"MAIN_SERVICE_NAME": "main", "BaseEnvironment": BaseEnvironment, "ExecResult": types.SimpleNamespace, "ServiceOperationsUnsupportedError": type("Err", (Exception,), {})},
        "harbor.environments.capabilities": {"EnvironmentCapabilities": type("Caps", (), {"model_validate": classmethod(lambda _c, d: types.SimpleNamespace(**d))}), "EnvironmentResourceCapabilities": types.SimpleNamespace},
        "harbor.environments.definition": {"should_use_prebuilt_docker_image": lambda *_a, **_kw: True, "should_upload_environment_dir": lambda src, **_kw: any(src.iterdir())},
        "harbor.environments.docker": {"COMPOSE_PREBUILT_PATH": prebuilt, "ENV_COMPOSE_NAME": "env.yaml", "self_bind_mount": lambda m: m},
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
    get_file = staticmethod(lambda _s, _p, **_kw: b"archive")

    def __init__(self, pages: list[dict[str, Any]] | None = None, *, state: str = "requested") -> None:
        self.log: dict[str, list[Any]] = {k: [] for k in ("create", "wait", "stop", "exec", "options", "out", "put")}
        self.pages, self.state = pages, state

    def put_file(self, _sid: str, path: str, data: bytes, mode: int | None = None, **_kw: Any) -> None:
        self.log["put"].append((path, data, mode))

    def create_sandbox(self, _spec: dict[str, Any], **kw: Any) -> dict[str, Any]:
        self.log["create"].append(kw)
        return {"id": "sb_1", "state": self.state}

    def wait_until_running(self, _sid: str, **kw: Any) -> dict[str, Any]:
        self.log["wait"].append(kw)
        return {"id": "sb_1", "state": "running"}

    def stop_sandbox(self, sid: str) -> dict[str, Any]:
        self.log["stop"].append(sid)
        return {"sandbox_id": sid, "state": "terminating"}

    def exec_sandbox(self, _sid: str, cmd: list[str], **kw: Any) -> dict[str, Any]:
        self.log["exec"].append(cmd[2])
        self.log["options"].append(kw)
        return {"exec_id": f"ex_{len(self.log['exec'])}", "run_id": "r1"}

    def get_exec_output(self, eid: str, *, stdout_since: int = 0, stderr_since: int = 0, wait_s: float = 0.0) -> dict[str, Any]:
        self.log["out"].append((stdout_since, stderr_since, wait_s))
        if self.pages is not None:
            p = self.pages[min(len(self.log["out"]) - 1, len(self.pages) - 1)]
            return {**p, "exec": {**p["exec"], "exec_id": eid}}
        return _page(eid, out_n=stdout_since, err_n=stderr_since)


@pytest.fixture
def make_env(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> Any:
    env_cls, extracted = _install_stubs(monkeypatch, tmp_path)
    env_dir = tmp_path / "env"
    env_dir.mkdir()
    def _build(client: Any, *, region: str | None = None, docker: bool = False) -> Any:
        cfg = types.SimpleNamespace(build_timeout_sec=60.0, docker_image=None, gpu_types=None, workdir=None, system_packages=None)
        env = env_cls(env_dir, "test-env", "sess_1", types.SimpleNamespace(), cfg, client=client, region=region)
        if docker:
            env._sandbox_id, env._docker_active, env._compose_project = "sb_1", True, "bb-test"
        return env

    return _build, extracted


@pytest.fixture
def shared_trial(make_env: Any, monkeypatch: pytest.MonkeyPatch) -> Any:
    mode = Enum("VerifierEnvironmentMode", ["SHARED", "SEPARATE"])
    step = type("SingleStepTrial", (types.SimpleNamespace,), {})
    event = Enum("TrialEvent", ["VERIFICATION_START"])
    specs = {
        "harbor.models.task.verifier_mode": {
            "VerifierEnvironmentMode": mode,
            "resolve_task_verifier_mode": lambda cfg: cfg.mode,
        },
        "harbor.trial.hooks": {"TrialEvent": event, "TrialHookEvent": types.SimpleNamespace},
        "harbor.trial.single_step": {"SingleStepTrial": step},
    }
    for name, attrs in specs.items():
        module = types.ModuleType(name)
        module.__dict__.update(attrs)
        monkeypatch.setitem(sys.modules, name, module)

    client = create_autospec(RsiboxClient, instance=True)
    client.quiesce_sandbox.return_value = _page("quiesce")["exec"]
    client.set_sandbox_network.side_effect = lambda sid, network, **kw: {
        "sandbox_id": sid,
        "network": network,
        "allowed_hosts": kw["allowed_hosts"],
    }
    client.stop_sandbox.side_effect = lambda sid: {"sandbox_id": sid, "state": "terminating"}
    client.create_sandbox.return_value = {"id": "sb_2", "state": "running"}

    def inline(sid: str, *args: Any, **kwargs: Any) -> dict[str, Any]:
        page = _page("ex_1")
        page["exec"]["sandbox_id"] = sid
        return {"exec_id": "ex_1", "run_id": "r1", **page}

    client.exec_sandbox.side_effect = inline
    env = make_env[0](client)
    env.context_id = "trial-1"
    policy = types.SimpleNamespace(
        network_mode=type(env.network_policy.network_mode).NO_NETWORK, allowed_hosts=None
    )
    trial = step(
        id=env.context_id,
        agent_environment=env,
        task=types.SimpleNamespace(config=types.SimpleNamespace(mode=mode.SHARED)),
        config=types.SimpleNamespace(verifier=types.SimpleNamespace(disable=False)),
        add_hook=Mock(),
        _network_plan=lambda: types.SimpleNamespace(verifier_phase=policy),
    )
    return trial, env, client, AsyncMock(return_value=True)


def test_shared_handoff_requires_explicit_same_trial_registration(shared_trial: Any) -> None:
    trial, env, client, restore = shared_trial
    with pytest.raises(TypeError, match="restore"):
        env.enable_shared_verifier_handoff(trial, restore=None)
    cfg = trial.task.config
    cfg.mode = type(cfg.mode).SEPARATE
    with pytest.raises(ValueError, match="shared"):
        env.enable_shared_verifier_handoff(trial, restore=restore)
    cfg.mode = type(cfg.mode).SHARED
    trial.add_hook.assert_not_called()
    env.enable_shared_verifier_handoff(trial, restore=restore)
    event, hook = trial.add_hook.call_args.args
    assert event.name == "VERIFICATION_START"
    with pytest.raises(RuntimeError, match="once"):
        env.enable_shared_verifier_handoff(trial, restore=restore)
    with pytest.raises(RuntimeError, match="another trial"):
        asyncio.run(hook(types.SimpleNamespace(trial_id="other")))
    client.quiesce_sandbox.assert_not_called()


@pytest.mark.parametrize("docker", [False, True])
def test_shared_handoff_keeps_workspace_and_starts_only_original_main(
    shared_trial: Any, docker: bool
) -> None:
    trial, env, client, restore = shared_trial
    env.enable_shared_verifier_handoff(trial, restore=restore)
    env._sandbox_id, env._docker_active = "sb_1", docker
    cid = "a" * 64
    if docker:
        env._main_container_id = cid
    hook = trial.add_hook.call_args.args[1]
    request = types.SimpleNamespace(trial_id=trial.id)
    asyncio.run(hook(request))
    assert env._sandbox_id == "sb_1"
    assert [call[0] for call in client.method_calls] == [
        "quiesce_sandbox",
        "set_sandbox_network",
        *(["exec_sandbox"] if docker else []),
    ]
    client.quiesce_sandbox.assert_called_once_with("sb_1")
    assert client.set_sandbox_network.call_args.args == ("sb_1", "none")
    if docker:
        command = client.exec_sandbox.call_args.args[1][-1]
        assert f"docker start {cid}" in command and "ps -q main" in command
        assert "docker ps -q --no-trunc" in command and "up --detach" not in command
        assert env._main_container_id == cid
    with pytest.raises(RuntimeError, match="already used"):
        asyncio.run(hook(request))
    restore.assert_not_awaited()


@pytest.mark.parametrize("confirmed", [True, False])
@pytest.mark.parametrize(
    "quiesce_outcome",
    [
        TimeoutError("quiesce timeout"),
        RsiboxAPIError("not_found", "unsupported", 404),
        RsiboxAPIError("conflict", "isolation disabled", 409),
        RsiboxAPIError("bad_gateway", "guest error", 502),
        {"sandbox_id": "other"},
        {"state": "failed"},
        {"exit_code": 1},
        {"oom_killed": True},
    ],
)
def test_handoff_failure_rebuilds_once_and_requires_restored_checkpoint(
    shared_trial: Any, confirmed: bool, quiesce_outcome: Any
) -> None:
    trial, env, client, restore = shared_trial
    env.enable_shared_verifier_handoff(trial, restore=restore)
    env._sandbox_id = "sb_1"
    if isinstance(quiesce_outcome, Exception):
        client.quiesce_sandbox.side_effect = quiesce_outcome
    else:
        client.quiesce_sandbox.return_value = {**client.quiesce_sandbox.return_value, **quiesce_outcome}
    restore.return_value = confirmed
    hook = trial.add_hook.call_args.args[1]
    handoff = hook(types.SimpleNamespace(trial_id=trial.id))
    if confirmed:
        asyncio.run(handoff)
        assert env._sandbox_id == "sb_2"
    else:
        with pytest.raises(RuntimeError, match="restoration"):
            asyncio.run(handoff)
        assert env._sandbox_id is None
    assert [call[0] for call in client.method_calls] == [
        "quiesce_sandbox",
        "stop_sandbox",
        "create_sandbox",
        "exec_sandbox",
        "set_sandbox_network",
        *([] if confirmed else ["stop_sandbox"]),
    ]
    assert client.set_sandbox_network.call_args.args == ("sb_2", "none")
    restore.assert_awaited_once_with(env)


def test_handoff_docker_recovery_resets_state_and_rejects_custom_docker_env(shared_trial: Any) -> None:
    trial, env, client, restore = shared_trial
    env.enable_shared_verifier_handoff(trial, restore=restore)
    env.task_env_config.docker_image = "ubuntu:24.04"
    env._startup_env = lambda: {"DOCKER_CONTEXT": "custom-endpoint"}
    with pytest.raises(ValueError, match="local Docker daemon"):
        asyncio.run(env.start(force_build=False))
    env._startup_env = lambda: {}
    cid2 = "b" * 64
    calls = 0

    def docker_exec(sid: str, *args: Any, **kwargs: Any) -> dict[str, Any]:
        nonlocal calls
        calls += 1
        page = _page(f"ex_{calls}", out=f"{cid2}\n" if calls == 1 else "", out_n=1 if calls == 1 else 0)
        page["exec"]["sandbox_id"] = sid
        return {"exec_id": f"ex_{calls}", "run_id": "r1", **page}

    client.exec_sandbox.side_effect = docker_exec
    env._sandbox_id, env._docker_active, env._main_container_id = "sb_1", True, None
    env._compose_project, env._docker_image, env._overlay_count = "bb-old", "old:img", 2
    asyncio.run(trial.add_hook.call_args.args[1](types.SimpleNamespace(trial_id=trial.id)))
    client.quiesce_sandbox.assert_not_called()
    assert env._sandbox_id == "sb_2" and env._main_container_id == cid2
    assert env._compose_project == "bb-sess-1" and env._docker_image == "ubuntu:24.04" and env._overlay_count == 0
    assert any("stop --timeout 1" in c.args[1][-1] for c in client.exec_sandbox.call_args_list)
    assert f"docker start {cid2}" in client.exec_sandbox.call_args_list[-1].args[1][-1]
    restore.assert_awaited_once_with(env)


def test_handoff_cancellation_stops_without_recreating(shared_trial: Any) -> None:
    trial, env, client, restore = shared_trial
    env.enable_shared_verifier_handoff(trial, restore=restore)
    env._sandbox_id = "sb_1"
    client.quiesce_sandbox.side_effect = asyncio.CancelledError()
    with pytest.raises(asyncio.CancelledError):
        asyncio.run(trial.add_hook.call_args.args[1](types.SimpleNamespace(trial_id=trial.id)))
    client.stop_sandbox.assert_called_once_with("sb_1")
    client.create_sandbox.assert_not_called()
    restore.assert_not_awaited()


def test_handoff_requires_network_and_stop_confirmation_for_the_bound_vm(shared_trial: Any) -> None:
    trial, env, client, restore = shared_trial
    env.enable_shared_verifier_handoff(trial, restore=restore)
    env._sandbox_id = "sb_1"
    client.set_sandbox_network.side_effect = None
    client.set_sandbox_network.return_value = {
        "sandbox_id": "other",
        "network": "none",
        "allowed_hosts": [],
    }
    client.stop_sandbox.side_effect = None
    client.stop_sandbox.return_value = {"sandbox_id": "other", "state": "terminating"}
    with pytest.raises(RuntimeError, match="termination"):
        asyncio.run(trial.add_hook.call_args.args[1](types.SimpleNamespace(trial_id=trial.id)))
    client.stop_sandbox.assert_called_once_with("sb_1")
    client.create_sandbox.assert_not_called()
    assert env._sandbox_id == "sb_1"
    restore.assert_not_awaited()


@pytest.mark.parametrize("region", ["sg", None])
def test_start_region_initial_state_and_capabilities(make_env: Any, region: str | None) -> None:
    client = create_autospec(RsiboxClient, instance=True)
    client.create_sandbox.return_value = {"id": "sb_1", "state": "requested"}
    client.exec_sandbox.return_value = {"exec_id": "ex_1", "run_id": "r1", **_page("ex_1")}
    env = make_env[0](client, region=region)
    assert not env.capabilities.network_allowlist_ipv4_addresses and not env.capabilities.network_allowlist_ipv4_cidrs
    asyncio.run(env.start(force_build=False))
    assert client.create_sandbox.call_args.kwargs == ({"region": region} if region else {})
    client.wait_until_running.assert_called_once_with("sb_1", timeout_s=60.0, initial_state="requested")
    assert client.exec_sandbox.call_args.kwargs["wait_s"] == 25.0
    client.get_exec.assert_not_called()
    client.get_exec_output.assert_not_called()


@pytest.mark.parametrize("state", ["requested", "running"])
def test_operator_wait_and_running_skip(make_env: Any, state: str) -> None:
    client = FakeClient(state=state)
    asyncio.run(make_env[0](client).start(force_build=False))
    assert client.log["wait"] == ([] if state == "running" else [{"timeout_s": 60.0}])


def test_exec_guest_non_streaming_and_streaming(make_env: Any) -> None:
    c1 = FakeClient([_page("ex_1", "a ", "early ", 1, 3, False), _page("ex_1", "b\n", "e\n", 2, 4)])
    env1 = make_env[0](c1)
    env1._sandbox_id = "sb_1"
    res = asyncio.run(env1._exec_guest("echo ab"))
    assert (res.return_code, res.stdout, res.stderr) == (0, "a b\n", "early e\n")
    assert c1.log["options"][0]["wait_s"] == 25.0 and [(o, e) for o, e, _ in c1.log["out"]] == [(0, 0), (1, 3)]
    assert all(w > 0 for _, _, w in c1.log["out"])
    c2 = FakeClient([_page("ex_1", "hi\n", "", 1, 0)])
    env2 = make_env[0](c2)
    env2._sandbox_id, seen = "sb_1", []

    async def _cb(data: str, stream: str) -> None:
        seen.append((stream, data))

    env2._test_cb = _cb
    assert asyncio.run(env2._exec_guest("echo hi")).stdout == "hi\n" and seen == [("stdout", "hi\n")]
    assert c2.log["options"][0]["wait_s"] == 0.0 and c2.log["out"][0][2] > 0


@pytest.mark.parametrize("custom_endpoint", [False, True])
def test_docker_startup_archive_and_cid_caching(make_env: Any, custom_endpoint: bool) -> None:
    cid = "a" * 64
    client = FakeClient([_page("ex_1", cid + "\n", out_n=1)])
    env = make_env[0](client)
    env.task_env_config.docker_image, env.task_env_config.workdir = "ubuntu:24.04", "/project"
    if custom_endpoint:
        env._startup_env = lambda: {"DOCKER_CONTEXT": "custom-endpoint"}
    (env.environment_dir / "input.txt").write_text("data")
    asyncio.run(env.start(force_build=False))
    assert len(client.log["put"]) == len(client.log["exec"]) == 1
    path, archive, mode = client.log["put"][0]
    cmd = client.log["exec"][0]
    assert mode == 0o600 and path in cmd and "up --detach --wait" in cmd and "custom-endpoint" not in cmd
    assert "cp /var/lib/harbor-bb/environment/. main:/project" in cmd
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as tar:
        assert {"compose/base.yaml", "compose/env.yaml", "environment/input.txt"} <= set(tar.getnames())
        member = tar.extractfile("compose/env.yaml")
        assert member is not None and b"custom-endpoint" not in member.read()
    client.pages = None
    asyncio.run(env.exec("probe"))
    assert ("docker compose" in client.log["exec"][1] and cid not in client.log["exec"][1]) if custom_endpoint else (client.log["exec"][1] == f"docker exec -i {cid} bash -lc probe")
    asyncio.run(env.stop(delete=True))
    assert env._main_container_id is None


def test_docker_safety_diagnostics_and_cid_invalidation(make_env: Any) -> None:
    cid = "c" * 64
    # 1. Reject symlinks escaping environment_dir when building archive.
    env = make_env[0](FakeClient())
    (env.environment_dir / "escape").symlink_to("../compose/env.yaml")
    with pytest.raises(ValueError, match="escapes"):
        env._docker_archive([], {})
    (env.environment_dir / "escape").unlink()
    # 2. Preserve stderr diagnostics when docker setup fails.
    fail_client = FakeClient([_page("ex_1", err="image pull denied\n", err_n=1, rc=1)])
    env_fail = make_env[0](fail_client)
    env_fail.task_env_config.docker_image = "bad:image"
    with pytest.raises(RuntimeError, match="image pull denied"):
        asyncio.run(env_fail.start(force_build=False))
    # 3. Stale CID invalidates and falls back to docker compose exec on No such container.
    stale_client = FakeClient([_page("ex_1", err=f"Error response from daemon: No such container: {cid}\n", err_n=1, rc=1), _page("ex_2", out="recovered\n", out_n=1)])
    env_stale = make_env[0](stale_client, docker=True)
    env_stale._main_container_id = cid
    res = asyncio.run(env_stale.exec("probe"))
    assert (res.return_code, res.stdout) == (0, "recovered\n") and env_stale._main_container_id is None
    assert stale_client.log["exec"][0].startswith(f"docker exec -i {cid} ") and "docker compose" in stale_client.log["exec"][1]
    # 4. stop_service('main') clears cached CID.
    env_stale._main_container_id = cid
    stale_client.pages = None
    asyncio.run(env_stale.stop_service("main"))
    assert env_stale._main_container_id is None


@pytest.mark.parametrize("cid", [None, "b" * 64])
def test_compose_separates_container_identity_and_env_from_guest(make_env: Any, cid: str | None) -> None:
    client = FakeClient()
    env = make_env[0](client, docker=True)
    env._main_container_id, env.default_user = cid, "image-only-user"
    value = "sentinel with 'quotes' $HOME\nand newlines"
    asyncio.run(env.exec("run tests", cwd="/work dir", env={"DOCKER_HOST": value}))
    asyncio.run(env.service_exec("query", service="db", env={"DB_ENV": value}))
    for cmd, opts in zip(client.log["exec"], client.log["options"], strict=True):
        assert value not in cmd and opts["user"] == "root" and opts["cwd"] == "/"
        assert "DOCKER_HOST" not in opts["env"] and opts["env"]["RSIBOX_EXEC_0"] == value
    main, sidecar = map(shlex.split, client.log["exec"])
    assert main[main.index("exec") :] == ["exec", "-i" if cid else "-T", "-w", "/work dir", "-u", "image-only-user", "-e", "DOCKER_HOST=${RSIBOX_EXEC_0}", cid or "main", "bash", "-lc", "run tests"]
    assert "image-only-user" not in sidecar and sidecar[-6:] == ["-e", "DB_ENV=${RSIBOX_EXEC_0}", "db", "sh", "-c", "query"]
    with pytest.raises(ValueError, match="variable name"):
        asyncio.run(env.exec("invalid", env={"key=invalid": value}))
    assert len(client.log["exec"]) == 2


@pytest.mark.parametrize("delete", [True, False])
def test_stop_compose_down_behavior(make_env: Any, delete: bool) -> None:
    client = FakeClient()
    env = make_env[0](client, docker=True)
    env._docker_image, env._overlay_count = "ubuntu:24.04", 2
    asyncio.run(env.stop(delete=delete))
    assert client.log["stop"] == ["sb_1"] and env._sandbox_id is None and not env._docker_active
    assert env._compose_project == "" and env._docker_image == "" and env._overlay_count == 0
    assert (client.log["exec"] == []) if delete else (len(client.log["exec"]) == 1 and "down --remove-orphans" in client.log["exec"][0])


def test_docker_dir_transfers_batched(make_env: Any, tmp_path: Path) -> None:
    build_env, extracted = make_env
    src, dst = tmp_path / "src", tmp_path / "dst"
    src.mkdir()
    (src / "a.txt").write_text("hi", encoding="utf-8")
    c_up, c_dn = FakeClient(), FakeClient()
    asyncio.run(build_env(c_up, docker=True).upload_dir(src, "/app"))
    assert len(c_up.log["put"]) == 1 and len(c_up.log["exec"]) == 1 and all(t in c_up.log["exec"][0] for t in ("trap ", "rm -rf", "mkdir -p", "tar --no-same-owner -xzf", "docker compose", "main:/app"))
    asyncio.run(build_env(c_dn, docker=True).download_dir("/app", dst))
    assert len(c_dn.log["exec"]) == 2 and c_dn.log["exec"][1].startswith("rm -f ") and extracted == [(b"archive", dst)]
    assert all(t in c_dn.log["exec"][0] for t in ("trap ", "rm -rf", "mkdir -p", "docker compose", "main:/app/.", "tar -czf"))
