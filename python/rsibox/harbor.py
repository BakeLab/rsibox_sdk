"""Official Harbor custom environment: ``rsibox.harbor:RsiboxEnvironment``.

Install the RSIBox SDK's ``harbor`` extra (requires Python 3.12+). Provider options
belong in the job's ``environment.kwargs``; ``system_packages`` is a list of Arch
package names.
"""

from __future__ import annotations

import asyncio
import io
import json
import math
import posixpath
import re
import shlex
import stat
import sys
import tarfile
import time
import tomllib
import uuid
from collections.abc import Awaitable, Callable
from http import HTTPStatus
from pathlib import Path, PurePosixPath
from typing import TYPE_CHECKING, Any

import yaml
from harbor.environments.base import (
    MAIN_SERVICE_NAME,
    BaseEnvironment,
    ExecResult,
    ServiceOperationsUnsupportedError,
)
from harbor.environments.capabilities import (
    EnvironmentCapabilities,
    EnvironmentResourceCapabilities,
)
from harbor.environments.definition import (
    should_upload_environment_dir,
    should_use_prebuilt_docker_image,
)
from harbor.environments.docker import (
    COMPOSE_PREBUILT_PATH,
    ENV_COMPOSE_NAME,
    self_bind_mount,
)
from harbor.environments.tar_transfer import (
    extract_dir_from_bytes,
    pack_dir_to_bytes,
    remote_pack_command,
    remote_unpack_command,
)
from harbor.models.task.config import (
    EnvironmentConfig,
    NetworkMode,
    NetworkPolicy,
    normalize_allowed_hosts,
)
from harbor.models.trial.config import ResourceMode
from harbor.models.trial.paths import TrialPaths

from ._types import SandboxNetworkMode
from .client import RsiboxClient, _ExecOutput
from .errors import ExecWaitTimeout, RsiboxAPIError

if TYPE_CHECKING:
    from harbor.trial.single_step import SingleStepTrial

if sys.version_info >= (3, 12):
    from typing import override
else:

    def override(method: Any, /) -> Any:
        return method


_DEFAULT_WORKDIR = "/workspace"
_DOCKER_ROOT = "/var/lib/harbor-bb"
_PACKAGE_NAME = re.compile(r"[a-z0-9][a-z0-9+@._-]*")
_CONTAINER_ID_RE = re.compile(r"[a-f0-9]{64}")
_NETWORK_MODES = {
    NetworkMode.PUBLIC: SandboxNetworkMode.gateway,
    NetworkMode.NO_NETWORK: SandboxNetworkMode.none,
    NetworkMode.ALLOWLIST: SandboxNetworkMode.gateway,
}
_NETWORK_SWITCH_WINDOW_SEC = 20.0
_NETWORK_SWITCH_TIMEOUT_SEC = 60.0


def _safe_env_tar_filter(info: tarfile.TarInfo) -> tarfile.TarInfo:
    name = info.name.lstrip("./")
    if info.name.startswith("/") or ".." in PurePosixPath(info.name).parts:
        raise ValueError(f"Unsafe tar member path in environment directory: {info.name!r}")
    if info.isdev() or info.isfifo():
        raise ValueError(f"Unsupported special file in environment directory: {info.name!r}")
    if info.issym() or info.islnk():
        target = info.linkname
        if not target or target.startswith("/"):
            raise ValueError(f"Unsafe link in environment directory: {info.name!r} -> {target!r}")
        base = posixpath.dirname(name) if info.issym() else ""
        resolved = posixpath.normpath(posixpath.join(base, target))
        if resolved != "environment" and not resolved.startswith("environment/"):
            raise ValueError(f"Link escapes environment directory: {info.name!r} -> {target!r}")
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    return info


def _remote_file_path(path: str) -> str:
    normalized = PurePosixPath(path)
    if normalized.is_absolute():
        normalized = normalized.relative_to("/")
    if str(normalized) in ("", "."):
        raise ValueError("RSIBox file paths must name a file")
    return str(normalized)


def _guest_temp_path(prefix: str) -> str:
    return f"/tmp/.hb-{prefix}-{uuid.uuid4().hex}"


def _has_custom_docker_env(env: dict[str, str]) -> bool:
    return any(key.startswith("DOCKER_") for key in env)


def _reject_task_packages(environment_dir: Path, config: EnvironmentConfig) -> None:
    message = (
        "task.environment.system_packages is unsupported; move its pacman "
        "list to job.environment.kwargs.system_packages for the RSIBox provider"
    )
    if getattr(config, "system_packages", None) is not None:
        raise ValueError(message)
    task_file = environment_dir.parent / "task.toml"
    if task_file.is_file():
        with task_file.open("rb") as source:
            environment = tomllib.load(source).get("environment", {})
        if "system_packages" in environment:
            raise ValueError(message)


class RsiboxEnvironment(BaseEnvironment):
    """Harbor environment backed by the pure-HTTP :class:`rsibox.RsiboxClient`."""

    def __init__(
        self,
        environment_dir: Path,
        environment_name: str,
        session_id: str,
        trial_paths: TrialPaths,
        task_env_config: EnvironmentConfig,
        *,
        client: RsiboxClient | None = None,
        base_url: str | None = None,
        api_key: str | None = None,
        project: str | None = None,
        region: str | None = None,
        system_packages: list[str] | None = None,
        **kwargs: Any,
    ) -> None:
        _reject_task_packages(environment_dir, task_env_config)
        if system_packages is not None and (
            not isinstance(system_packages, list)
            or any(
                not isinstance(name, str) or not _PACKAGE_NAME.fullmatch(name)
                for name in system_packages
            )
        ):
            raise ValueError("system_packages must be a list of Arch package names")
        if kwargs.get("stream", False):
            raise ValueError("RSIBox Harbor environment does not support stream=True")
        self._region = region
        self._system_packages = list(system_packages or [])
        self._client = (
            client
            if client is not None
            else RsiboxClient(base_url=base_url, api_key=api_key, project=project)
        )
        self._sandbox_id: str | None = None
        self._handoff_enabled = False
        self._force_build = False
        self._docker_active = False
        self._main_container_id: str | None = None
        self._compose_project = ""
        self._compose_dir = f"{_DOCKER_ROOT}/compose"
        self._environment_guest_dir = f"{_DOCKER_ROOT}/environment"
        self._docker_image = ""
        self._overlay_count = 0
        super().__init__(
            environment_dir,
            environment_name,
            session_id,
            trial_paths,
            task_env_config,
            **kwargs,
        )

    @staticmethod
    @override
    def type() -> str:
        return "rsibox"

    @property
    @override
    def capabilities(self) -> EnvironmentCapabilities:
        return EnvironmentCapabilities.model_validate(
            {
                "gpus": True,
                "docker_compose": True,
                "disable_internet": True,
                "dynamic_network_policy": True,
                "network_allowlist": True,
                "network_allowlist_hostnames": True,
                "network_allowlist_wildcard_hostnames": True,
                "network_allowlist_ipv4_addresses": False,
                "network_allowlist_ipv4_cidrs": False,
            }
        )

    @classmethod
    @override
    def resource_capabilities(cls) -> EnvironmentResourceCapabilities:
        return EnvironmentResourceCapabilities(cpu_limit=True, memory_limit=True)

    @override
    async def _apply_network_policy(self, network_policy: NetworkPolicy) -> None:
        mode = _NETWORK_MODES[network_policy.network_mode]
        allowed_hosts: list[str] = []
        if network_policy.network_mode is NetworkMode.ALLOWLIST:
            if network_policy.allowed_hosts:
                allowed_hosts = list(
                    dict.fromkeys(normalize_allowed_hosts(network_policy.allowed_hosts))
                )
            else:
                mode = SandboxNetworkMode.none
        sandbox_id = self._require_sandbox_id()
        deadline = time.monotonic() + _NETWORK_SWITCH_TIMEOUT_SEC
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                break
            try:
                applied = await asyncio.to_thread(
                    self._client.set_sandbox_network,
                    sandbox_id,
                    mode.value,
                    allowed_hosts=allowed_hosts,
                    wait_s=min(_NETWORK_SWITCH_WINDOW_SEC, remaining),
                )
                if not isinstance(applied, dict):
                    raise RuntimeError("RSIBox has not confirmed the requested network policy")
                hosts = applied.get("allowed_hosts")
                if self._handoff_enabled:
                    if applied.get("sandbox_id") != sandbox_id:
                        raise RuntimeError("Network confirmation belongs to another sandbox")
                else:
                    hosts = list(hosts or [])
                if applied.get("network") != mode.value or hosts != allowed_hosts:
                    raise RuntimeError("RSIBox has not confirmed the requested network policy")
                return
            except RsiboxAPIError as error:
                if error.status != HTTPStatus.GATEWAY_TIMEOUT:
                    raise
        raise TimeoutError(
            f"RSIBox sandbox {sandbox_id} did not reach network mode "
            f"{mode.value!r} within {_NETWORK_SWITCH_TIMEOUT_SEC}s"
        )

    @override
    def _validate_definition(self) -> None:
        if (
            not math.isfinite(self.task_env_config.build_timeout_sec)
            or self.task_env_config.build_timeout_sec <= 0
        ):
            raise ValueError("RSIBox build_timeout_sec must be positive and finite")
        dockerfile = self.environment_dir / "Dockerfile"
        compose_files = self._compose_files()
        if compose_files and not (self.task_env_config.docker_image or dockerfile.is_file()):
            raise ValueError(
                "RSIBox Compose tasks require task.environment.docker_image "
                "or environment/Dockerfile."
            )
        for compose_path in compose_files:
            try:
                definition = yaml.safe_load(compose_path.read_text()) or {}
            except yaml.YAMLError as error:
                raise ValueError(f"Invalid Docker Compose file {compose_path}: {error}") from error
            services = definition.get("services", {}) if isinstance(definition, dict) else {}
            if isinstance(services, dict) and any(
                isinstance(service, dict) and "build" in service for service in services.values()
            ):
                raise ValueError(
                    f"RSIBox does not support Compose build entries in {compose_path}; "
                    "use environment/Dockerfile for main and prebuilt images for sidecars."
                )
        if self._effective_gpus > 0 and len(self.task_env_config.gpu_types or []) != 1:
            raise ValueError(
                "RSIBox GPU tasks require exactly one entry in task.environment.gpu_types."
            )
        self._sandbox_spec()

    def _require_sandbox_id(self) -> str:
        if self._sandbox_id is None:
            raise RuntimeError(
                "RSIBox sandbox is not running. Call start() before using the environment."
            )
        return self._sandbox_id

    def _sandbox_spec(self) -> dict[str, Any]:
        spec: dict[str, Any] = {
            "runtime": "sandbox-vm",
            "network": SandboxNetworkMode.gateway.value,
            "allowed_hosts": [],
        }
        cpu: dict[str, int] = {}
        cpu_limit = self._resource_limit_value("cpu", auto_mode=ResourceMode.LIMIT)
        memory_limit = self._resource_limit_value("memory", auto_mode=ResourceMode.LIMIT)
        if cpu_limit is not None:
            if not math.isfinite(cpu_limit) or cpu_limit <= 0 or int(cpu_limit) != cpu_limit:
                raise ValueError("RSIBox CPU limits require a positive whole number of vCPUs")
            cpu["vcpus"] = int(cpu_limit)
        if memory_limit is not None:
            cpu.update(memory_mb=memory_limit, memory_limit_mb=memory_limit)
        if cpu:
            spec["cpu"] = cpu
        if self._effective_storage_mb is not None:
            spec["disk_mb"] = self._effective_storage_mb
        if self._effective_gpus > 0:
            spec["accelerator"] = {
                "model": (self.task_env_config.gpu_types or [])[0],
                "count": self._effective_gpus,
            }
        return spec

    @override
    async def start(self, force_build: bool) -> None:
        if self._sandbox_id is not None:
            raise RuntimeError("Stop the existing RSIBox sandbox before starting again")
        self._force_build = force_build
        create_kwargs: dict[str, Any] = {"region": self._region} if self._region is not None else {}
        allocation = asyncio.create_task(
            asyncio.to_thread(self._client.create_sandbox, self._sandbox_spec(), **create_kwargs)
        )
        try:
            async with asyncio.timeout(self.task_env_config.build_timeout_sec):
                created = await asyncio.shield(allocation)
                sandbox_id = created.get("id")
                if not isinstance(sandbox_id, str) or not sandbox_id:
                    raise RuntimeError("RSIBox did not return a sandbox id")
                self._sandbox_id = sandbox_id
                raw_state = created.get("state")
                await self._prepare_sandbox(force_build, initial_state=raw_state if isinstance(raw_state, str) and raw_state else None)
        except BaseException:
            if self._sandbox_id is None:
                try:
                    created = await asyncio.shield(allocation)
                    sandbox_id = created.get("id")
                    if isinstance(sandbox_id, str) and sandbox_id:
                        self._sandbox_id = sandbox_id
                except Exception:
                    self.logger.exception("Could not recover RSIBox allocation result")
            try:
                await self.stop(delete=True)
            except Exception:
                self.logger.exception("Failed to stop RSIBox sandbox during startup cleanup")
            raise

    async def _prepare_sandbox(self, force_build: bool, *, initial_state: str | None = None) -> None:
        sandbox_id = self._require_sandbox_id()
        if initial_state != "running":
            # Operator clients may predate the initial_state hint.
            hint = {"initial_state": initial_state} if isinstance(self._client, RsiboxClient) else {}
            await asyncio.to_thread(
                self._client.wait_until_running,
                sandbox_id,
                timeout_s=self.task_env_config.build_timeout_sec,
                **hint,
            )

        docker = bool(
            self.task_env_config.docker_image
            or (self.environment_dir / "Dockerfile").is_file()
            or self._compose_files()
        )
        setup = ["set -e"]
        if docker:
            setup.append("bb-guest-agent package-set docker")
        elif self._effective_gpus > 0:
            setup.append("bb-guest-agent package-set accelerator")
        if self._system_packages:
            setup.append("pacman -S --needed --noconfirm -- " + shlex.join(self._system_packages))
        workdir = self.task_env_config.workdir or _DEFAULT_WORKDIR
        setup.append(shlex.join(["mkdir", "-p", "--", workdir]))
        if mounts := self._mount_targets(writable_only=True):
            setup.append(f"({self._ensure_dirs_command(mounts, chmod=True)})")
        if docker:
            await self._start_docker_environment(setup, force_build=force_build)
        else:
            result = await self._exec_guest("\n".join(setup))
            if result.return_code:
                raise RuntimeError(f"RSIBox setup failed: {result.stderr or result.stdout}")
            if self.environment_dir.is_dir() and any(self.environment_dir.iterdir()):
                await self.upload_dir(self.environment_dir, workdir)
        if self.network_policy.network_mode != NetworkMode.PUBLIC:
            await self._apply_network_policy(self.network_policy)

    def enable_shared_verifier_handoff(
        self,
        trial: SingleStepTrial,
        *,
        restore: Callable[[RsiboxEnvironment], Awaitable[bool]],
    ) -> None:
        """Register once before trial.run(). Restore must confirm a complete task checkpoint."""
        from harbor.models.task.verifier_mode import (
            VerifierEnvironmentMode,
            resolve_task_verifier_mode,
        )
        from harbor.trial.hooks import TrialEvent, TrialHookEvent
        from harbor.trial.single_step import SingleStepTrial

        if self._handoff_enabled or self._sandbox_id is not None:
            raise RuntimeError("Register the verifier handoff once before starting the trial")
        if (
            not isinstance(trial, SingleStepTrial)
            or trial.agent_environment is not self
            or getattr(self, "context_id", None) != trial.id
            or trial.config.verifier.disable
            or not callable(getattr(trial, "_network_plan", None))
            or resolve_task_verifier_mode(trial.task.config) != VerifierEnvironmentMode.SHARED
        ):
            raise ValueError("Handoff requires this environment's single-step shared verifier")
        if not callable(restore) or not callable(getattr(self._client, "quiesce_sandbox", None)):
            raise TypeError("Handoff requires a restore callback and a quiesce-capable client")

        # Harbor 0.27 emits VERIFICATION_START after collecting artifacts and before
        # applying the verifier network policy. Apply it before restarting any container.
        trial_id = trial.id
        pending = True

        async def handoff(event: TrialHookEvent) -> None:
            nonlocal pending
            if (
                not pending
                or event.trial_id != trial_id
                or getattr(self, "context_id", None) != trial_id
                or trial.agent_environment is not self
            ):
                raise RuntimeError("Verifier handoff was already used or belongs to another trial")
            pending = False
            await self._handoff_to_verifier(trial._network_plan().verifier_phase, restore)

        trial.add_hook(TrialEvent.VERIFICATION_START, handoff)
        self._handoff_enabled = True

    async def _handoff_to_verifier(
        self, policy: NetworkPolicy, restore: Callable[[RsiboxEnvironment], Awaitable[bool]]
    ) -> None:
        sandbox_id = self._require_sandbox_id()
        docker = self._docker_active
        cid, self._main_container_id = self._main_container_id, None
        try:
            if docker and (not cid or not _CONTAINER_ID_RE.fullmatch(cid)):
                raise RuntimeError("Verifier requires one local main container")
            execution = await asyncio.to_thread(self._client.quiesce_sandbox, sandbox_id)
            if (
                not isinstance(execution, dict)
                or execution.get("sandbox_id") != sandbox_id
                or not isinstance(execution.get("exec_id"), str)
                or not execution["exec_id"]
                or not isinstance(execution.get("run_id"), str)
                or not execution["run_id"]
                or execution.get("state") != "done"
                or type(execution.get("exit_code")) is not int
                or execution["exit_code"] != 0
                or execution.get("oom_killed") not in (False, None)
            ):
                raise RuntimeError("Sandbox quiesce was not confirmed")
            await self._activate_verifier(policy, cid)
            return
        except BaseException as error:
            await self.stop(delete=True)
            if not isinstance(error, Exception):
                raise
            self.logger.warning(
                "Shared verifier handoff failed (%s); restoring on a fresh sandbox", error
            )

        await self.start(force_build=self._force_build)
        try:
            replacement = self._require_sandbox_id()
            if replacement == sandbox_id or self._docker_active != docker:
                raise RuntimeError("Verifier recovery requires a fresh matching sandbox")
            replacement_cid, self._main_container_id = self._main_container_id, None
            if self._docker_active:
                stopped = await self._compose(["stop", "--timeout", "1"], 60)
                if stopped.return_code:
                    raise RuntimeError("Could not stop replacement Compose services")
            await self._activate_verifier(policy, replacement_cid)
            if (
                await restore(self) is not True
                or self._sandbox_id != replacement
                or self.network_policy != policy
            ):
                raise RuntimeError("Verifier workspace restoration was not confirmed")
        except BaseException:
            await self.stop(delete=True)
            raise

    async def _activate_verifier(self, policy: NetworkPolicy, cid: str | None) -> None:
        if self.network_policy == policy:
            await self._apply_network_policy(policy)
        else:
            await self.set_network_policy(policy)
        if not self._docker_active:
            return
        if not cid or not _CONTAINER_ID_RE.fullmatch(cid):
            raise RuntimeError("Verifier requires one local main container")
        compose_env = self._compose_env()
        if _has_custom_docker_env(compose_env):
            raise ValueError("Shared verifier handoff requires the sandbox's local Docker daemon")
        # Start the original writable layer only. Compose up can replace it or start sidecars.
        identify = self._compose_command(["ps", "-q", MAIN_SERVICE_NAME])
        command = (
            f"set -e\ndocker start {cid} >/dev/null\n"
            f'test "$({identify})" = {cid}\n'
            f'test "$(docker ps -q --no-trunc)" = {cid}\n'
            f"docker exec {cid} sh -c :"
        )
        result = await self._exec_guest(command, env=compose_env, timeout_sec=60)
        if result.return_code:
            raise RuntimeError("Could not resume the original main container alone")
        self._main_container_id = cid

    @override
    async def stop(self, delete: bool) -> None:
        if self._sandbox_id is None:
            return
        sandbox_id = self._sandbox_id
        self._main_container_id = None
        if not delete:
            self.logger.debug("RSIBox cannot detach sandboxes; stopping despite delete=False.")
        try:
            if self._docker_active and not delete:
                result = await self._compose(["down", "--remove-orphans"], 60)
                if result.return_code:
                    self.logger.warning(
                        "docker compose down failed: %s", result.stderr or result.stdout
                    )
        finally:
            stopped = await asyncio.to_thread(self._client.stop_sandbox, sandbox_id)
            if self._handoff_enabled and (
                not isinstance(stopped, dict)
                or stopped.get("sandbox_id") != sandbox_id
                or stopped.get("state") not in {"terminating", "terminated", "failed"}
            ):
                raise RuntimeError("Sandbox termination was not confirmed")
            self._sandbox_id = None
            self._docker_active = False
            self._main_container_id = None
            self._compose_project = ""
            self._docker_image = ""
            self._overlay_count = 0

    @override
    async def exec(
        self,
        command: str,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: int | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        return await self.service_exec(command, cwd=cwd, env=env, timeout_sec=timeout_sec, user=user)

    async def _exec_guest(
        self,
        command: str,
        cwd: str = "/",
        env: dict[str, str] | None = None,
        timeout_sec: float | None = None,
        user: str | int | None = "root",
    ) -> ExecResult:
        sandbox_id = self._require_sandbox_id()
        timeout = math.ceil(
            timeout_sec if timeout_sec is not None else self.task_env_config.build_timeout_sec
        )
        callback = self._output_callback()
        deadline = time.monotonic() + timeout + 30
        created = await asyncio.to_thread(
            self._client.exec_sandbox,
            sandbox_id,
            ["/bin/bash", "-c", command],
            cwd=cwd,
            env=env,
            user=user,
            timeout_s=timeout,
            wait_s=25.0 if callback is None else 0.0,
        )
        output = _ExecOutput(sandbox_id, created)
        while output.result is None:
            began = time.monotonic()
            inline = output.inline
            if inline is not None:
                page, wait_s = inline, 0.0
            else:
                remaining = deadline - began
                if remaining <= 0:
                    raise ExecWaitTimeout(f"RSIBox exec {output.exec_id} did not finish in {timeout}s")
                wait_s = min(25.0, remaining)
                try:
                    async with asyncio.timeout(remaining):
                        page = await asyncio.to_thread(output.fetch, self._client, wait_s)
                except TimeoutError:
                    await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                    continue
            chunks = output.consume(page)
            if callback is not None:
                for stream, chunk in chunks:
                    await callback(chunk, stream)
            if not chunks and inline is None and not output.result and time.monotonic() - began < wait_s / 2:
                await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))

        result = output.result
        return ExecResult(
            stdout=result.stdout,
            stderr=result.stderr,
            return_code=result.exit_code if result.exit_code is not None else -1,
        )

    def _compose_files(self) -> list[Path]:
        files = [
            self.environment_dir / name for name in ("docker-compose.yaml", "docker-compose.yml")
        ]
        return [path for path in files if path.is_file()] + self.extra_docker_compose_paths

    def _docker_archive(self, overlays: list[Path], startup_env: dict[str, str]) -> bytes:
        mounts = [
            self_bind_mount(mount) if mount.get("type") == "bind" else mount
            for mount in self._mounts
        ]
        # Compose resolves bare keys from process env; keep values out of the archive.
        main: dict[str, Any] = {"environment": list(startup_env), "volumes": mounts}
        if self.task_env_config.workdir:
            main["working_dir"] = self.task_env_config.workdir
        files = {"base.yaml": COMPOSE_PREBUILT_PATH.read_bytes()}
        files.update({f"overlay-{i}.yaml": path.read_bytes() for i, path in enumerate(overlays)})
        if self._effective_gpus > 0:
            device = {"driver": "nvidia", "count": self._effective_gpus, "capabilities": ["gpu"]}
            deploy = {"resources": {"reservations": {"devices": [device]}}}
            files["nvidia.json"] = json.dumps({"services": {MAIN_SERVICE_NAME: {**main, "deploy": deploy}}}).encode()
            main["devices"] = ["breadboard.dev/gpu=all"]
        files[ENV_COMPOSE_NAME] = json.dumps({"services": {MAIN_SERVICE_NAME: main}}).encode()

        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w:gz", compresslevel=3) as tar:
            if self.environment_dir.is_dir():
                tar.add(self.environment_dir.resolve(), arcname="environment", filter=_safe_env_tar_filter)
            for name, data in files.items():
                member = tarfile.TarInfo(f"compose/{name}")
                member.size, member.mode = len(data), 0o600
                tar.addfile(member, io.BytesIO(data))
        return archive.getvalue()

    async def _start_docker_environment(self, setup: list[str], *, force_build: bool) -> None:
        self._main_container_id = None
        use_prebuilt = should_use_prebuilt_docker_image(
            self.environment_dir,
            docker_image=self.task_env_config.docker_image,
            force_build=force_build,
        )
        self._compose_project = (
            "bb-"
            + "".join(c.lower() if c.isalnum() else "-" for c in self.session_id).strip("-")[:48]
        )
        overlays = self._compose_files()
        self._overlay_count = len(overlays)
        remote = f"{_guest_temp_path('start')}.tar.gz"
        startup_env = self._startup_env()
        custom_docker = _has_custom_docker_env(startup_env)
        if self._handoff_enabled and custom_docker:
            raise ValueError("Shared verifier handoff requires the sandbox's local Docker daemon")
        archive = await asyncio.to_thread(self._docker_archive, overlays, startup_env)
        await asyncio.to_thread(
            self._client.put_file,
            self._require_sandbox_id(),
            _remote_file_path(remote),
            archive,
            0o600,
            timeout_s=self.task_env_config.build_timeout_sec,
        )
        setup.extend([
            shlex.join(["rm", "-rf", "--", self._compose_dir, self._environment_guest_dir]),
            shlex.join(["mkdir", "-p", "--", self._compose_dir, self._environment_guest_dir]),
            shlex.join(["tar", "--no-same-owner", "-xzf", remote, "-C", _DOCKER_ROOT]),
        ])
        if self._effective_gpus > 0:
            select_gpu = shlex.join(["mv", f"{self._compose_dir}/nvidia.json", f"{self._compose_dir}/{ENV_COMPOSE_NAME}"])
            setup.append(f"if test -c /dev/nvidiactl; then {select_gpu}; fi")

        self._docker_image = self.task_env_config.docker_image or ""
        if not use_prebuilt:
            self._docker_image = f"rsibox-harbor:{self._compose_project}"
            command = ["docker", "build", "--progress=plain", "--pull"]
            if force_build:
                command.append("--no-cache")
            command.extend([
                "--tag", self._docker_image,
                "--file", f"{self._environment_guest_dir}/Dockerfile",
                self._environment_guest_dir,
            ])
            setup.append(shlex.join(command))
        pull = "always" if use_prebuilt and force_build else "missing"
        setup.append(self._compose_command(["up", "--detach", "--wait", "--pull", pull, "--no-build"]))
        if self._enable_environment_dir_upload and should_upload_environment_dir(
            self.environment_dir, docker_image=self.task_env_config.docker_image
        ):
            cp = self._compose_command(["cp", f"{self._environment_guest_dir}/."])
            if workdir := self.task_env_config.workdir:
                setup.append(f"{cp} {shlex.quote(f'{MAIN_SERVICE_NAME}:{workdir}')}")
            else:
                pwd = self._compose_command(["exec", "-T", MAIN_SERVICE_NAME, "bash", "-lc", "pwd"])
                setup.append(f"workdir=$({pwd})")
                setup.append(f'{cp} "{MAIN_SERVICE_NAME}:${{workdir:-/}}"')

        cleanup = shlex.join(["rm", "-f", "--", remote])
        identify = self._compose_command(["ps", "-q", MAIN_SERVICE_NAME])
        script = [
            f"trap {shlex.quote(cleanup)} EXIT",
            "{",
            *setup,
            "} >&2",
            f'if cid=$({identify}); then printf "%s\\n" "$cid"; fi',
        ]
        result = await self._exec_guest(
            "\n".join(script), env={**startup_env, "PREBUILT_IMAGE_NAME": self._docker_image}
        )
        if result.return_code:
            detail = (result.stderr or result.stdout or "").strip()
            msg = f"Docker setup failed (exit {result.return_code})"
            raise RuntimeError(f"{msg}: {detail}" if detail else msg)
        # Keep using docker compose when a custom DOCKER_* endpoint is configured.
        cid = (result.stdout or "").strip()
        if _CONTAINER_ID_RE.fullmatch(cid) and not custom_docker:
            self._main_container_id = cid
        self._docker_active = True

    def _compose_command(self, args: list[str]) -> str:
        files = ["base.yaml", *(f"overlay-{i}.yaml" for i in range(self._overlay_count)), ENV_COMPOSE_NAME]
        command_parts = [
            "docker",
            "compose",
            "-p",
            self._compose_project,
            "--project-directory",
            self._environment_guest_dir,
        ]
        for compose_file in files:
            command_parts.extend(["-f", f"{self._compose_dir}/{compose_file}"])
        command_parts.extend(args)
        return shlex.join(command_parts)

    def _compose_env(self) -> dict[str, str]:
        return {**self._startup_env(), "PREBUILT_IMAGE_NAME": self._docker_image}

    async def _compose(self, args: list[str], timeout_sec: float | None = None, *, cleanup_file: str | None = None) -> ExecResult:
        command = self._compose_command(args)
        if cleanup_file is not None:
            cleanup = shlex.join(["rm", "-f", "--", cleanup_file])
            command = f"trap {shlex.quote(cleanup)} EXIT; {command}"
        return await self._exec_guest(command, env=self._compose_env(), timeout_sec=timeout_sec)

    def _require_compose_service(self, service: str | None) -> None:
        if not self._docker_active:
            raise ServiceOperationsUnsupportedError(
                f"RSIBox is not running a Docker Compose task, so it cannot target "
                f"compose service {service!r}."
            )

    @override
    async def service_exec(
        self,
        command: str,
        *,
        service: str | None = None,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: int | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        if self.is_main_service(service):
            user = self._resolve_user(user)
            env = self._merge_env(env)
            if not self._docker_active:
                workdir = cwd or self.task_env_config.workdir or _DEFAULT_WORKDIR
                return await self._exec_guest(command, workdir, env, timeout_sec, user)
            service = MAIN_SERVICE_NAME
            shell = ["bash", "-lc"]
        else:
            self._require_compose_service(service)
            shell = ["sh", "-c"]

        for attempt in range(2):
            cid = self._main_container_id if service == MAIN_SERVICE_NAME else None
            parts = ["docker", "exec", "-i"] if cid else ["exec", "-T"]
            if cwd:
                parts.extend(["-w", cwd])
            if user is not None:
                parts.extend(["-u", str(user)])
            guest_env = {} if cid else self._compose_env()
            args = [shlex.join(parts) if cid else self._compose_command(parts)]
            # Keep exec env values out of the shell command and isolate CLI vars like DOCKER_HOST.
            for index, (key, value) in enumerate((env or {}).items()):
                if not key or "=" in key or "\0" in key:
                    raise ValueError("Invalid container environment variable name")
                alias = f"RSIBOX_EXEC_{index}"
                while alias in guest_env:
                    alias = f"_{alias}"
                guest_env[alias] = value
                args.append(f'-e {shlex.quote(key)}="${{{alias}}}"')
            args.append(shlex.join([cid or service or "", *shell, command]))
            result = await self._exec_guest(" ".join(args), env=guest_env, timeout_sec=timeout_sec)
            err = result.stderr or ""
            if cid and result.return_code and "Error response from daemon:" in err and (cid in err or cid[:12] in err):
                self._main_container_id = None
                if attempt == 0 and "No such container" in err:
                    continue
            return result
        raise AssertionError("unreachable")  # pragma: no cover

    @override
    async def stop_service(self, service: str) -> None:
        self._require_compose_service(service)
        if self.is_main_service(service):
            self._main_container_id = None
        result = await self._compose(["stop", service], 60)
        if result.return_code:
            raise RuntimeError(
                f"docker compose stop {service} failed: {result.stderr or result.stdout}"
            )

    @override
    async def service_download_file(
        self, source_path: str, target_path: Path | str, *, service: str | None = None
    ) -> None:
        if self.is_main_service(service):
            await self.download_file(source_path, target_path)
            return
        self._require_compose_service(service)
        if service is None:
            raise ValueError("A Compose service is required")
        await self._download_compose_file(source_path, target_path, service)

    async def _download_compose_file(
        self, source_path: str, target_path: Path | str, service: str
    ) -> None:
        remote = _guest_temp_path("download")
        try:
            result = await self._compose(["cp", f"{service}:{source_path}", remote], 60)
            if result.return_code:
                raise RuntimeError(
                    f"Docker Compose file download failed: {result.stderr or result.stdout}"
                )
            await self._download_guest_file(remote, target_path)
        finally:
            await self._remove_transfer_file(remote)

    @override
    async def service_download_dir(
        self, source_dir: str, target_dir: Path | str, *, service: str | None = None
    ) -> None:
        if self.is_main_service(service):
            await self.download_dir(source_dir, target_dir)
            return
        self._require_compose_service(service)
        remote = _guest_temp_path("service-dir")
        archive_path = f"{remote}.tar.gz"
        try:
            await self._exec_guest(f"mkdir -p {shlex.quote(remote)}", cwd="/")
            result = await self._compose(["cp", f"{service}:{source_dir}/.", remote], 120)
            if result.return_code:
                raise RuntimeError(
                    f"Docker Compose service directory download failed: {result.stderr or result.stdout}"
                )
            result = await self._exec_guest(remote_pack_command(remote, archive_path), cwd="/")
            if result.return_code:
                raise RuntimeError(
                    f"Could not archive service directory: {result.stderr or result.stdout}"
                )
            data = await asyncio.to_thread(
                self._client.get_file,
                self._require_sandbox_id(),
                _remote_file_path(archive_path),
                timeout_s=self.task_env_config.build_timeout_sec,
            )
            await asyncio.to_thread(extract_dir_from_bytes, data, target_dir)
        finally:
            await self._exec_guest(
                f"rm -rf {shlex.quote(remote)} {shlex.quote(archive_path)}", cwd="/"
            )

    @override
    async def upload_file(self, source_path: Path | str, target_path: str) -> None:
        source = Path(source_path)
        data, mode = await asyncio.to_thread(
            lambda: (source.read_bytes(), stat.S_IMODE(source.stat().st_mode))
        )
        if self._docker_active:
            remote = _guest_temp_path("upload")
            await asyncio.to_thread(
                self._client.put_file,
                self._require_sandbox_id(),
                _remote_file_path(remote),
                data,
                mode,
                timeout_s=self.task_env_config.build_timeout_sec,
            )
            try:
                result = await self._compose(
                    ["cp", remote, f"{MAIN_SERVICE_NAME}:{target_path}"],
                    60,
                    cleanup_file=remote,
                )
            except BaseException:
                await self._remove_transfer_file(remote)
                raise
            if result.return_code:
                raise RuntimeError(
                    f"Docker Compose file upload failed: {result.stderr or result.stdout}"
                )
            return
        await asyncio.to_thread(
            self._client.put_file,
            self._require_sandbox_id(),
            _remote_file_path(target_path),
            data,
            mode,
            timeout_s=self.task_env_config.build_timeout_sec,
        )

    @override
    async def download_file(self, source_path: str, target_path: Path | str) -> None:
        if self._docker_active:
            await self._download_compose_file(source_path, target_path, MAIN_SERVICE_NAME)
        else:
            await self._download_guest_file(source_path, target_path)

    async def _download_guest_file(self, source_path: str, target_path: Path | str) -> None:
        data = await asyncio.to_thread(
            self._client.get_file,
            self._require_sandbox_id(),
            _remote_file_path(source_path),
            timeout_s=self.task_env_config.build_timeout_sec,
        )
        target = Path(target_path)

        def write() -> None:
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)

        await asyncio.to_thread(write)

    async def _remove_transfer_file(self, path: str) -> None:
        try:
            result = await self._exec_guest(shlex.join(["rm", "-f", "--", path]), cwd="/")
        except Exception as error:
            self.logger.warning(f"Failed to remove transfer file {path!r}: {error}")
            return
        if result.return_code != 0:
            self.logger.warning(
                f"Failed to remove transfer file {path!r}: {result.stderr or result.stdout}"
            )

    @override
    async def upload_dir(self, source_dir: Path | str, target_dir: str) -> None:
        remote_tar = f"{_guest_temp_path('upload')}.tar.gz"
        archive = await asyncio.to_thread(pack_dir_to_bytes, source_dir, compress=True)
        await asyncio.to_thread(
            self._client.put_file,
            self._require_sandbox_id(),
            _remote_file_path(remote_tar),
            archive.getvalue(),
            None,
            timeout_s=self.task_env_config.build_timeout_sec,
        )
        if self._docker_active:
            staging = _guest_temp_path("upload-dir")
            cleanup = shlex.join(["rm", "-rf", "--", staging, remote_tar])
            compose_cp = self._compose_command(["cp", f"{staging}/.", f"{MAIN_SERVICE_NAME}:{target_dir}"])
            command = (
                f"trap {shlex.quote(cleanup)} EXIT; mkdir -p {shlex.quote(staging)} "
                f"&& tar --no-same-owner -xzf {shlex.quote(remote_tar)} -C {shlex.quote(staging)} && {compose_cp}"
            )
            try:
                result = await self._exec_guest(command, cwd="/", env=self._compose_env(), timeout_sec=120)
            except BaseException:
                await self._remove_transfer_file(remote_tar)
                raise
            if result.return_code:
                raise RuntimeError(f"Docker Compose directory upload failed: {result.stderr or result.stdout}")
            return
        try:
            result = await self.exec(remote_unpack_command(remote_tar, target_dir))
            if result.return_code != 0:
                raise RuntimeError(
                    f"Failed to extract upload archive into {target_dir!r}: {result.stderr or result.stdout}"
                )
        finally:
            await self._remove_transfer_file(remote_tar)

    @override
    async def download_dir(self, source_dir: str, target_dir: Path | str) -> None:
        remote_tar = f"{_guest_temp_path('download')}.tar.gz"
        try:
            if self._docker_active:
                staging = _guest_temp_path("download-dir")
                cleanup = shlex.join(["rm", "-rf", "--", staging])
                compose_cp = self._compose_command(["cp", f"{MAIN_SERVICE_NAME}:{source_dir}/.", staging])
                command = (
                    f"trap {shlex.quote(cleanup)} EXIT; mkdir -p {shlex.quote(staging)} "
                    f"&& {compose_cp} && ({remote_pack_command(staging, remote_tar)})"
                )
                result = await self._exec_guest(command, cwd="/", env=self._compose_env(), timeout_sec=120)
            else:
                result = await self.exec(remote_pack_command(source_dir, remote_tar))
            if result.return_code != 0:
                raise RuntimeError(
                    f"Failed to create download archive for {source_dir!r}: "
                    f"{result.stderr or result.stdout}"
                )
            data = await asyncio.to_thread(
                self._client.get_file,
                self._require_sandbox_id(),
                _remote_file_path(remote_tar),
                timeout_s=self.task_env_config.build_timeout_sec,
            )
            await asyncio.to_thread(extract_dir_from_bytes, data, target_dir)
        finally:
            await self._remove_transfer_file(remote_tar)
