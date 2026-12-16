"""Official Harbor custom environment: ``rsibox.harbor:RsiboxEnvironment``.

Install the RSIBox SDK's ``harbor`` extra (requires Python 3.12+). Provider options
belong in the job's ``environment.kwargs``; ``system_packages`` is a list of Arch
package names.
"""

from __future__ import annotations

import asyncio
import json
import math
import re
import shlex
import stat
import sys
import time
import tomllib
import uuid
from http import HTTPStatus
from pathlib import Path, PurePosixPath
from typing import Any

import yaml
from harbor.environments.base import (
    MAIN_SERVICE_NAME,
    BaseEnvironment,
    ExecResult,
    OutputStream,
    ServiceOperationsUnsupportedError,
)
from harbor.environments.capabilities import (
    EnvironmentCapabilities,
    EnvironmentResourceCapabilities,
)
from harbor.environments.definition import should_use_prebuilt_docker_image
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

from ._types import ExecState, SandboxNetworkMode
from .client import RsiboxClient
from .errors import ExecWaitTimeout, RsiboxAPIError

if sys.version_info >= (3, 12):
    from typing import override
else:

    def override(method: Any, /) -> Any:
        return method


_DEFAULT_WORKDIR = "/workspace"
_TERMINAL_SANDBOX_STATES = frozenset({"failed", "terminated"})
_PACKAGE_NAME = re.compile(r"[a-z0-9][a-z0-9+@._-]*")
_NETWORK_MODES = {
    NetworkMode.PUBLIC: SandboxNetworkMode.gateway,
    NetworkMode.NO_NETWORK: SandboxNetworkMode.none,
    NetworkMode.ALLOWLIST: SandboxNetworkMode.gateway,
}
_NETWORK_SWITCH_WINDOW_SEC = 20.0
_NETWORK_SWITCH_TIMEOUT_SEC = 60.0
_OUTPUT_STREAMS: tuple[OutputStream, ...] = ("stdout", "stderr")


def _remote_file_path(path: str) -> str:
    normalized = PurePosixPath(path)
    if normalized.is_absolute():
        normalized = normalized.relative_to("/")
    if str(normalized) in ("", "."):
        raise ValueError("RSIBox file paths must name a file")
    return str(normalized)


def _guest_temp_path(prefix: str) -> str:
    return f"/tmp/.hb-{prefix}-{uuid.uuid4().hex}"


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
        self._docker_active = False
        self._compose_project = ""
        self._compose_dir = "/var/lib/harbor-bb/compose"
        self._environment_guest_dir = "/var/lib/harbor-bb/environment"
        self._docker_image = ""
        self._mounts_file = f"{self._compose_dir}/mounts.json"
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
                if (
                    applied.get("network") != mode.value
                    or list(applied.get("allowed_hosts") or []) != allowed_hosts
                ):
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
        await asyncio.to_thread(
            self._client.wait_until_running,
            sandbox_id,
            timeout_s=self.task_env_config.build_timeout_sec,
            initial_state=initial_state,
        )

        docker = bool(
            self.task_env_config.docker_image
            or (self.environment_dir / "Dockerfile").is_file()
            or self._compose_files()
        )
        if docker:
            await self._setup_command("bb-guest-agent package-set docker")
        elif self._effective_gpus > 0:
            await self._setup_command("bb-guest-agent package-set accelerator")
        if self._system_packages:
            await self._setup_command(
                "pacman -S --needed --noconfirm -- " + shlex.join(self._system_packages)
            )
        workdir = self.task_env_config.workdir or _DEFAULT_WORKDIR
        await self._setup_command(f"mkdir -p {shlex.quote(workdir)}")
        await self.ensure_dirs(self._mount_targets(writable_only=True))
        if self.environment_dir.is_dir() and any(self.environment_dir.iterdir()):
            await self.upload_dir(
                self.environment_dir, self._environment_guest_dir if docker else workdir
            )
        if docker:
            await self._start_docker_environment(force_build=force_build)
        if self.network_policy.network_mode != NetworkMode.PUBLIC:
            await self._apply_network_policy(self.network_policy)

    async def _setup_command(self, command: str) -> None:
        result = await self._exec_guest(command, cwd="/", user="root")
        if result.return_code:
            raise RuntimeError(f"RSIBox setup failed: {result.stderr or result.stdout}")

    @override
    async def stop(self, delete: bool) -> None:
        if self._sandbox_id is None:
            return
        sandbox_id = self._sandbox_id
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
            await asyncio.to_thread(self._client.stop_sandbox, sandbox_id)
            self._sandbox_id = None
            self._docker_active = False

    @override
    async def exec(
        self,
        command: str,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: int | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        if self._docker_active:
            parts = ["exec", "-T"]
            if bool(cwd):
                parts.extend(["-w", cwd])
            for key, value in (self._merge_env(env) or {}).items():
                parts.extend(["-e", f"{key}={value}"])
            resolved_user = self._resolve_user(user)
            if resolved_user is not None:
                parts.extend(["-u", str(resolved_user)])
            parts.extend([MAIN_SERVICE_NAME, "bash", "-lc", command])
            return await self._compose(parts, timeout_sec)
        return await self._exec_guest(command, cwd, env, timeout_sec, user)

    async def _exec_guest(
        self,
        command: str,
        cwd: str | None = None,
        env: dict[str, str] | None = None,
        timeout_sec: float | None = None,
        user: str | int | None = None,
    ) -> ExecResult:
        sandbox_id = self._require_sandbox_id()
        timeout = math.ceil(
            timeout_sec if timeout_sec is not None else self.task_env_config.build_timeout_sec
        )
        created = await asyncio.to_thread(
            self._client.exec_sandbox,
            sandbox_id,
            ["/bin/bash", "-c", command],
            cwd=cwd or self.task_env_config.workdir or _DEFAULT_WORKDIR,
            env=self._merge_env(env),
            user=self._resolve_user(user),
            timeout_s=timeout,
        )
        exec_id = created["exec_id"]
        callback = self._output_callback()
        output: dict[OutputStream, list[str]] = {stream: [] for stream in _OUTPUT_STREAMS}
        cursors = dict.fromkeys(_OUTPUT_STREAMS, 0)
        deadline = time.monotonic() + timeout + 30
        if callback is None:
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise ExecWaitTimeout(f"RSIBox exec {exec_id} did not finish in {timeout}s")
                began, wait_s = time.monotonic(), min(25.0, remaining)
                try:
                    async with asyncio.timeout(remaining):
                        execution = await asyncio.to_thread(self._client.get_exec, exec_id, wait_s=wait_s)
                except TimeoutError:
                    await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                    continue
                if execution["exec_id"] != exec_id:
                    raise RuntimeError("RSIBox returned status for a different execution")
                if ExecState(execution["state"]).terminal:
                    break
                if time.monotonic() - began < wait_s / 2:
                    await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))

        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise ExecWaitTimeout(f"RSIBox exec {exec_id} did not finish in {timeout}s")
            began = time.monotonic()
            wait_s = 0.0 if callback is None else min(25.0, remaining)
            try:
                async with asyncio.timeout(remaining):
                    page = await asyncio.to_thread(
                        self._client.get_exec_output,
                        exec_id,
                        stdout_since=cursors["stdout"],
                        stderr_since=cursors["stderr"],
                        wait_s=wait_s,
                    )
            except TimeoutError:
                await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))
                continue

            execution = page["exec"]
            if execution["exec_id"] != exec_id:
                raise RuntimeError("RSIBox returned output for a different execution")
            if page["output_complete"] and not ExecState(execution["state"]).terminal:
                raise RuntimeError("RSIBox marked a pending execution's output complete")

            for stream in _OUTPUT_STREAMS:
                logs = page[stream]
                since = cursors[stream]
                next_since = logs["next_since"]
                segments = logs["segments"]
                if next_since < since or (segments and next_since == since):
                    raise RuntimeError("RSIBox log cursor did not advance")
                for segment in segments:
                    output[stream].append(segment["data"])
                    if callback is not None:
                        await callback(segment["data"], stream)
                cursors[stream] = next_since

            if page["output_complete"]:
                exit_code = execution["exit_code"]
                return ExecResult(
                    stdout="".join(output["stdout"]),
                    stderr="".join(output["stderr"]),
                    return_code=exit_code if exit_code is not None else -1,
                )
            if (
                not page["stdout"]["segments"]
                and not page["stderr"]["segments"]
                and (wait_s == 0.0 or time.monotonic() - began < wait_s / 2)
            ):
                await asyncio.sleep(min(0.5, max(0.0, deadline - time.monotonic())))

    def _compose_files(self) -> list[Path]:
        files = [
            self.environment_dir / name for name in ("docker-compose.yaml", "docker-compose.yml")
        ]
        return [path for path in files if path.is_file()] + self.extra_docker_compose_paths

    async def _start_docker_environment(self, *, force_build: bool = False) -> None:
        use_prebuilt = should_use_prebuilt_docker_image(
            self.environment_dir,
            docker_image=self.task_env_config.docker_image,
            force_build=force_build,
        )
        self._compose_project = (
            "bb-"
            + "".join(c.lower() if c.isalnum() else "-" for c in self.session_id).strip("-")[:48]
        )
        self._docker_image = self.task_env_config.docker_image or ""
        if not use_prebuilt:
            self._docker_image = f"rsibox-harbor:{self._compose_project}"
            command = ["docker", "build", "--progress=plain", "--pull"]
            if force_build:
                command.append("--no-cache")
            command.extend(
                [
                    "--tag",
                    self._docker_image,
                    "--file",
                    f"{self._environment_guest_dir}/Dockerfile",
                    self._environment_guest_dir,
                ]
            )
            result = await self._exec_guest(shlex.join(command), cwd="/", user="root")
            if result.return_code:
                raise RuntimeError(f"Docker image build failed: {result.stderr or result.stdout}")
        await self._setup_command(
            shlex.join(["mkdir", "-p", self._compose_dir, self._environment_guest_dir])
        )
        await self.upload_file(COMPOSE_PREBUILT_PATH, f"{self._compose_dir}/base.yaml")
        for index, path in enumerate(self._compose_files()):
            await self.upload_file(path, f"{self._compose_dir}/overlay-{index}.yaml")
        mounts = [
            self_bind_mount(mount) if mount.get("type") == "bind" else mount
            for mount in self._mounts
        ]
        await asyncio.to_thread(
            self._client.put_file,
            self._require_sandbox_id(),
            _remote_file_path(self._mounts_file),
            json.dumps({"services": {MAIN_SERVICE_NAME: {"volumes": mounts}}}).encode(),
            0o600,
            timeout_s=self.task_env_config.build_timeout_sec,
        )
        env_path = f"{self._compose_dir}/{ENV_COMPOSE_NAME}"
        main_service: dict[str, Any] = {"environment": self._startup_env()}
        if self._effective_gpus > 0:
            gpu = await self._exec_guest("test -c /dev/nvidiactl", cwd="/", user="root")
            if gpu.return_code == 0:
                main_service["deploy"] = {
                    "resources": {
                        "reservations": {
                            "devices": [
                                {
                                    "driver": "nvidia",
                                    "count": self._effective_gpus,
                                    "capabilities": ["gpu"],
                                }
                            ]
                        }
                    }
                }
            elif gpu.return_code == 1:
                main_service["devices"] = ["breadboard.dev/gpu=all"]
            else:
                raise RuntimeError(
                    f"Failed to detect guest GPU devices: {gpu.stderr or gpu.stdout}"
                )
        if self.task_env_config.workdir:
            main_service["working_dir"] = self.task_env_config.workdir
        env_compose = json.dumps(
            {"services": {MAIN_SERVICE_NAME: main_service}},
            indent=2,
        ).encode()
        await asyncio.to_thread(
            self._client.put_file,
            self._require_sandbox_id(),
            _remote_file_path(env_path),
            env_compose,
            0o600,
            timeout_s=self.task_env_config.build_timeout_sec,
        )
        self._docker_active = True
        result = await self._compose(
            [
                "up",
                "--detach",
                "--wait",
                "--pull",
                "always" if use_prebuilt and force_build else "missing",
                "--no-build",
            ],
            self.task_env_config.build_timeout_sec,
        )
        if result.return_code:
            self._docker_active = False
            raise RuntimeError(
                f"Docker Compose failed to start Harbor environment: {result.stderr or result.stdout}"
            )
        await self._upload_environment_dir_after_start()

    def _compose_command(self, args: list[str]) -> str:
        files = [f"{self._compose_dir}/base.yaml"]
        files.extend(
            f"{self._compose_dir}/overlay-{i}.yaml" for i, _ in enumerate(self._compose_files())
        )
        files.extend([self._mounts_file, f"{self._compose_dir}/{ENV_COMPOSE_NAME}"])
        command_parts = [
            "docker",
            "compose",
            "-p",
            self._compose_project,
            "--project-directory",
            self._environment_guest_dir,
        ]
        for compose_file in files:
            command_parts.extend(["-f", compose_file])
        command_parts.extend(args)
        return shlex.join(command_parts)

    def _compose_env(self) -> dict[str, str]:
        return {**self._startup_env(), "PREBUILT_IMAGE_NAME": self._docker_image}

    async def _compose(self, args: list[str], timeout_sec: float | None = None, *, cleanup_file: str | None = None) -> ExecResult:
        command = self._compose_command(args)
        if cleanup_file is not None:
            cleanup = shlex.join(["rm", "-f", "--", cleanup_file])
            command = f"trap {shlex.quote(cleanup)} EXIT; {command}"
        return await self._exec_guest(command, cwd="/", env=self._compose_env(), timeout_sec=timeout_sec)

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
            return await self.exec(command, cwd=cwd, env=env, timeout_sec=timeout_sec, user=user)
        self._require_compose_service(service)
        parts = ["exec", "-T"]
        if bool(cwd):
            parts.extend(["-w", cwd])
        for key, value in (env or {}).items():
            parts.extend(["-e", f"{key}={value}"])
        if user is not None:
            parts.extend(["-u", str(user)])
        parts.extend([service or "", "sh", "-c", command])
        return await self._compose(parts, timeout_sec)

    @override
    async def stop_service(self, service: str) -> None:
        self._require_compose_service(service)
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
            result = await self._exec_guest(f"rm -f {shlex.quote(path)}", cwd="/")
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
                f"&& tar -xzf {shlex.quote(remote_tar)} -C {shlex.quote(staging)} && {compose_cp}"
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
