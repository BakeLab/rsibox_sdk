"""Generated Python 3.11+ wire types from openapi/rsibox.openapi.yaml.

Do not edit manually; run scripts/generate.sh.
"""

from __future__ import annotations

from enum import StrEnum
from typing import Literal, NotRequired, TypedDict


class ComputeErrorResponse(TypedDict):
    error: ComputeErrorBody


class ComputeErrorBody(TypedDict):
    code: str
    detail: str
    details: NotRequired[GpuRatioDetails]


class AccountErrorResponse(TypedDict):
    error: str
    message: str
    field: NotRequired[str]
    details: NotRequired[GpuRatioDetails]


class ResourceLimits(TypedDict):
    vcpus: int
    memory_mb: int
    disk_mb: int


class GpuRatioLimitEntry(TypedDict):
    vcpus: int
    memory_mb: int
    disk_mb: int
    exceeded: list[str]


class GpuRatioDetails(TypedDict):
    gpu_count: int
    requested: ResourceLimits
    limits: list[GpuRatioLimitEntry]


class ComputeHealthResponse(TypedDict):
    ok: bool
    sandbox_features: NotRequired[list[str]]


class SandboxRuntime(StrEnum):
    sandbox_vm = "sandbox-vm"


class SandboxNetworkMode(StrEnum):
    gateway = "gateway"
    none = "none"


class AcceleratorClass(StrEnum):
    cuda = "cuda"
    rocm = "rocm"
    xpu = "xpu"
    mps = "mps"


AcceleratorRequest = TypedDict(
    "AcceleratorRequest",
    {
        "model": NotRequired[str],
        "class": NotRequired[AcceleratorClass],
        "arch": NotRequired[str],
        "count": NotRequired[int],
    },
)


class CpuRequest(TypedDict):
    vcpus: NotRequired[int]
    memory_mb: NotRequired[int]
    memory_limit_mb: NotRequired[int]
    exclusive: NotRequired[bool]


class HardwareRequest(TypedDict):
    profile: NotRequired[str]
    cpu_model: NotRequired[str]
    cpu_sockets: NotRequired[int]
    memory_channels: NotRequired[int]
    memory_speed_mhz: NotRequired[int]


class HardwareCPU(TypedDict):
    arch: str


class Hardware(TypedDict):
    profile: str | None
    cpu: NotRequired[HardwareCPU]
    cpu_model: str | None
    cpu_sockets: int | None
    gpu_model: str | None
    peer_group: NotRequired[str | None]
    memory_channels: int | None
    memory_speed_mhz: int | None


class SandboxIngress(TypedDict):
    ports: list[int]
    allow_cidrs: list[str]


class SandboxTunnel(TypedDict):
    port: int
    host: str
    tls_port: int


class SandboxVolumeMount(TypedDict):
    volume_id: str
    mount_path: str
    read_only: NotRequired[bool]
    shared_rw: NotRequired[bool]


class SandboxSpecRequest(TypedDict):
    recursive: NotRequired[bool]
    runtime: NotRequired[SandboxRuntime]
    cpu: NotRequired[CpuRequest]
    accelerator: NotRequired[AcceleratorRequest]
    disk_mb: NotRequired[int]
    network: NotRequired[SandboxNetworkMode]
    allowed_hosts: NotRequired[list[str]]
    life: NotRequired[str]
    allow_gpu_dynamic_allocation: NotRequired[bool]
    hardware: NotRequired[HardwareRequest]
    ingress: NotRequired[SandboxIngress]
    exposed_ports: NotRequired[list[SandboxExposedPort]]
    volume_mounts: NotRequired[list[SandboxVolumeMount]]


class CreateSandboxRequest(TypedDict):
    name: NotRequired[str]
    snapshot_id: NotRequired[str]
    spec: NotRequired[SandboxSpecRequest]


class SandboxCpuSpec(TypedDict):
    vcpus: NotRequired[int]
    memory_mb: NotRequired[int]
    memory_limit_mb: NotRequired[int | None]
    exclusive: NotRequired[bool]


class SandboxSpec(TypedDict):
    runtime: SandboxRuntime
    cpu: SandboxCpuSpec
    accelerator: NotRequired[AcceleratorRequest | None]
    disk_mb: int
    network: SandboxNetworkMode
    allowed_hosts: NotRequired[list[str]]
    life: NotRequired[str]
    allow_gpu_dynamic_allocation: NotRequired[bool]
    expires_ms: NotRequired[int]
    ingress: NotRequired[SandboxIngress]
    exposed_ports: NotRequired[list[SandboxExposedPort]]
    volume_mounts: NotRequired[list[SandboxVolumeMount]]


class SandboxResponse(TypedDict):
    id: str
    name: str
    project_id: str
    state: str
    lifecycle_seq: int
    state_reason_code: str | None
    state_reason: str | None
    state_changed_ms: int
    created_ms: int
    terminated_ms: int | None
    retry_count: int
    network: SandboxNetworkMode
    allowed_hosts: list[str]
    hardware: NotRequired[Hardware | None]
    tunnels: NotRequired[list[SandboxTunnel]]
    exposed_ports: NotRequired[list[SandboxExposedPort]]
    region: NotRequired[str | None]
    spec: SandboxSpec


class SandboxListResponse(TypedDict):
    items: list[SandboxResponse]
    next_cursor: str | None


class SandboxGPUTelemetry(TypedDict):
    model: str
    utilization_ratio: NotRequired[float]
    memory_used_bytes: NotRequired[int]
    memory_total_bytes: NotRequired[int]
    sampled_ms: NotRequired[int]
    peer_group: NotRequired[str | None]


class SandboxGPUStatus(TypedDict):
    observed_ms: int
    devices: list[SandboxGPUTelemetry]


class SandboxLifecycleEvent(TypedDict):
    seq: int
    ts_ms: int
    state: str
    reason_code: str | None
    reason: str | None


class SandboxLifecycleEventsResponse(TypedDict):
    items: list[SandboxLifecycleEvent]
    truncated: bool


class SandboxNetworkRequest(TypedDict):
    network: SandboxNetworkMode
    allowed_hosts: NotRequired[list[str]]


class SandboxNetworkResponse(TypedDict):
    sandbox_id: str
    network: SandboxNetworkMode
    allowed_hosts: list[str]


class ExtendSandboxRequest(TypedDict):
    duration: str
    expected_expires_ms: NotRequired[int]


class SandboxStopResponse(TypedDict):
    sandbox_id: str
    state: str


class ExecSandboxRequest(TypedDict):
    cmd: list[str]
    cwd: NotRequired[str]
    env: NotRequired[dict[str, str]]
    user: NotRequired[str]
    timeout_s: NotRequired[int]


class ExecCreatedResponse(TypedDict):
    exec_id: str
    run_id: str
    exec: NotRequired[ExecResponse]
    stdout: NotRequired[LogPage]
    stderr: NotRequired[LogPage]
    output_complete: NotRequired[bool]


class ExecState(StrEnum):
    pending = "pending"
    done = "done"
    failed = "failed"
    cancelled = "cancelled"

    @property
    def terminal(self) -> bool:
        return self in (ExecState.done, ExecState.failed, ExecState.cancelled,)


class ExecResponse(TypedDict):
    exec_id: str
    run_id: str
    sandbox_id: str
    state: ExecState
    exit_code: int | None
    oom_killed: bool | None


class LogSegment(TypedDict):
    id: int
    ts_ms: int
    timestamp: str
    data: str


class LogPage(TypedDict):
    segments: list[LogSegment]
    next_since: int


class ExecOutputResponse(TypedDict):
    exec: ExecResponse
    stdout: LogPage
    stderr: LogPage
    output_complete: bool


class FilePutResponse(TypedDict):
    size: int
    sha256: str


class FileDownloadReceipt(TypedDict):
    size: int
    sha256: str


class PortConnectionRequest(TypedDict):
    port: int
    token: NotRequired[str]


class PortConnectionResponse(TypedDict):
    url: str
    tls_cert_sha256: str
    authority: str
    token: str
    expires_at: str
    connection_id: str
    renew_token: str
    lease_expires_at: str


class OkResponse(TypedDict):
    ok: bool


class SandboxExposedPortProtocol(StrEnum):
    tcp = "tcp"
    http = "http"


class SandboxExposedPort(TypedDict):
    port: int
    name: NotRequired[str]
    protocol: NotRequired[SandboxExposedPortProtocol]


class SetSandboxExposedPortsRequest(TypedDict):
    ports: list[SandboxExposedPort]


class P2PICEServer(TypedDict):
    urls: list[str]
    username: NotRequired[str]
    credential: NotRequired[str]


class P2PICEDescription(TypedDict):
    ufrag: str
    pwd: str
    candidates: list[str]


class P2PSessionResponse(TypedDict):
    session_id: str
    ice_servers: list[P2PICEServer]
    node_ice: P2PICEDescription
    tls_cert_sha256: str
    token: str
    renew_token: str
    allowed_ports: list[int]
    expires_at: str
    lease_expires_at: str


class P2PSessionConnectRequest(TypedDict):
    client_ice: P2PICEDescription


class P2PSessionRenewRequest(TypedDict):
    token: str


class P2PSessionRenewResponse(TypedDict):
    token: str
    renew_token: str
    allowed_ports: list[int]
    expires_at: str
    lease_expires_at: str


class DirectFileTransferRequest(TypedDict):
    op: Literal["put", "get"]
    path: str
    mode: NotRequired[int | None]


class DirectFileTransferResponse(TypedDict):
    available: bool
    reason: NotRequired[str]
    url: NotRequired[str]
    method: NotRequired[Literal["PUT", "GET"]]
    token: NotRequired[str]
    expires_at: NotRequired[str]
    max_bytes: NotRequired[int]


class UserSummary(TypedDict):
    id: str
    email: str
    name: str


class OrganizationSummary(TypedDict):
    id: str
    name: str
    slug: str
    role: str | None
    byo_fleets_enabled: NotRequired[bool]
    fleets_visible: NotRequired[bool]


class MeResponse(TypedDict):
    user: UserSummary | None
    organization: OrganizationSummary | None
    project_id: str | None
    via: str
    staff: NotRequired[bool]


class Project(TypedDict):
    id: str
    slug: str
    name: str
    created_at: int
    active_sandboxes: int
    api_keys: int
    spent_30d_micro: int


class ProjectListResponse(TypedDict):
    items: list[Project]


AvailableGpuOffer = TypedDict(
    "AvailableGpuOffer",
    {
        "model": str,
        "label": str,
        "class": str,
        "arch": NotRequired[str | None],
        "free_gpus": int,
        "total_gpus": int,
        "max_per_node": int,
        "available_nodes": int,
        "credits_per_hour": NotRequired[float | None],
    },
)


AvailableAcceleratorArchOffer = TypedDict(
    "AvailableAcceleratorArchOffer",
    {
        "class": AcceleratorClass,
        "arch": str,
        "free_gpus": int,
        "total_gpus": int,
        "max_per_node": int,
        "available_nodes": int,
        "models": list[str],
    },
)


class ProjectGPUOffers(TypedDict):
    models: list[str]
    classes: list[str]
    offered: list[str]
    available: NotRequired[list[AvailableGpuOffer]]
    per_gpu_limits: list[ResourceLimits]


class ProjectLimits(TypedDict):
    max_sandboxes: int
    max_accelerators: int | None
    max_vcpus: int | None
    max_memory_mb: int | None
    max_life_seconds: int | None


class ProjectOffersResponse(TypedDict):
    project: str
    gpus: ProjectGPUOffers
    accelerator_arches: NotRequired[list[AvailableAcceleratorArchOffer]]
    limits: ProjectLimits


class GpuAvailability(StrEnum):
    low = "low"
    mid = "mid"
    high = "high"


class PriceItem(TypedDict):
    sku: str
    kind: str
    label: str
    unit: str
    micro_per_hour: int
    availability: NotRequired[GpuAvailability | None]


class PriceListResponse(TypedDict):
    currency: str
    credits_per_usd: float
    items: list[PriceItem]


class HardwareListResponse(TypedDict):
    items: list[Hardware]


class CreditExpiry(TypedDict):
    expires_at: int
    amount_micro: int


class CreditLedgerEntry(TypedDict):
    id: str
    kind: str
    amount_micro: int
    note: str | None
    created_at: int
    expires_at: int | None
    remaining_micro: int | None


class CreditsResponse(TypedDict):
    project_id: NotRequired[str]
    next_expiry: NotRequired[CreditExpiry | None]
    balance_micro: NotRequired[int]
    granted_micro: NotRequired[int]
    spent_last_24h_micro: int
    my_spent_30d_micro: NotRequired[int]
    ledger: NotRequired[list[CreditLedgerEntry]]


class CreateNodeEnrollTicketRequest(TypedDict):
    name: str
    org: NotRequired[str]
    project: NotRequired[str]
    reissue: NotRequired[bool]


class NodeEnrollTicketResponse(TypedDict):
    node_id: str
    name: str
    organization: str
    project: str
    zone: str
    endpoint: str
    enroll_ticket: str
    expires_at_ms: int


class EnrolledNodeBox(TypedDict):
    id: str
    name: str | None
    state: str
    project: str


class EnrolledNodeGPU(TypedDict):
    model: str
    arch: NotRequired[str]
    count: int


class EnrolledNode(TypedDict):
    node_id: str
    name: str
    organization: str
    projects: list[str]
    revision: NotRequired[int]
    region: NotRequired[str | None]
    zone: str
    online: bool
    last_seen_at_ms: int | None
    draining: bool | None
    allocated_vcpus: int | None
    allocated_memory_mb: int | None
    boxes: list[EnrolledNodeBox]
    vcpus: int
    memory_mb: int
    gpus: list[EnrolledNodeGPU]


class EnrolledNodeListResponse(TypedDict):
    items: list[EnrolledNode]
    regions: NotRequired[list[str]]


class SetNodeProjectsRequest(TypedDict):
    projects: list[str]
    revision: NotRequired[int]


class SetNodeProjectsResponse(TypedDict):
    node_id: str
    projects: list[str]
    revision: NotRequired[int]


class UnenrollNodeResponse(TypedDict):
    node_id: str
    name: str
    status: str


class DatasetSourceType(StrEnum):
    huggingface = "huggingface"
    url = "url"
    s3 = "s3"


class DatasetVisibility(StrEnum):
    public = "public"
    private = "private"


class DatasetStatus(StrEnum):
    pending = "pending"
    importing = "importing"
    ready = "ready"
    failed = "failed"


class DatasetImportJobStatus(StrEnum):
    queued = "queued"
    running = "running"
    succeeded = "succeeded"
    failed = "failed"


class Dataset(TypedDict):
    id: str
    org_id: NotRequired[str | None]
    team_id: NotRequired[str | None]
    name: str
    visibility: DatasetVisibility
    source_type: DatasetSourceType
    source_uri: str
    size_bytes: int
    status: DatasetStatus
    created_at: int
    updated_at: int


class DatasetVersion(TypedDict):
    id: str
    dataset_id: str
    version: str
    digest: str | None
    size_bytes: int
    status: DatasetStatus
    created_at: int
    ready_at: int | None


class DatasetImportJob(TypedDict):
    id: str
    dataset_id: str
    version_id: str
    org_id: NotRequired[str]
    team_id: NotRequired[str]
    source_type: DatasetSourceType
    source_uri: str
    status: DatasetImportJobStatus
    error_message: str | None
    created_at: int
    updated_at: int


class DatasetStorage(TypedDict):
    used_bytes: int
    free_tier_bytes: int
    billable_overage_bytes: int


class ImportDatasetRequest(TypedDict):
    name: str
    source_type: DatasetSourceType
    source_uri: str
    version: NotRequired[str]


class ImportDatasetResponse(TypedDict):
    dataset: Dataset
    version: DatasetVersion
    import_job: DatasetImportJob


class DatasetListResponse(TypedDict):
    items: list[Dataset]
    storage: DatasetStorage


class DatasetDetailResponse(TypedDict):
    dataset: Dataset
    versions: list[DatasetVersion]
    latest_import_job: NotRequired[DatasetImportJob | None]


class DeleteDatasetResponse(TypedDict):
    id: str
    deleted: bool
    deleted_at: int


class VolumeAttachment(TypedDict):
    mount_path: str
    read_only: bool
    attached_ms: NotRequired[int]


class Volume(TypedDict):
    id: str
    name: NotRequired[str | None]
    kind: NotRequired[str]
    size_gib: int
    used_bytes: NotRequired[int | None]
    available_bytes: NotRequired[int | None]
    region: NotRequired[str | None]
    read_only: NotRequired[bool]
    state: NotRequired[str]
    generation: NotRequired[int]
    created_ms: int
    updated_ms: NotRequired[int]
    attachments: NotRequired[list[VolumeAttachment]]


class VolumeListResponse(TypedDict):
    items: list[Volume]


class CreateVolumeRequest(TypedDict):
    name: NotRequired[str]
    kind: NotRequired[str]
    size_gib: int
    region: NotRequired[str]
    read_only: NotRequired[bool]
    project: NotRequired[str]


class ResizeVolumeRequest(TypedDict):
    size_gib: int
    project: NotRequired[str]


class DeleteVolumeResponse(TypedDict):
    ok: bool
    id: str
    released_ms: NotRequired[int]


class VolumeFileEntry(TypedDict):
    name: str
    path: NotRequired[str]
    type: str
    size: NotRequired[int]
    mode: NotRequired[str]
    mtime_ms: NotRequired[int]


class VolumeFileListResponse(TypedDict):
    path: str
    entries: list[VolumeFileEntry]
    truncated: NotRequired[bool]


class VolumeFileWriteResponse(TypedDict):
    ok: NotRequired[bool]
    path: NotRequired[str]
    offset: NotRequired[int]
    bytes: NotRequired[int]
    size: NotRequired[int]


class MkdirVolumeRequest(TypedDict):
    path: str


class Snapshot(TypedDict):
    id: str
    name: str
    state: str
    size_bytes: int
    billed_gib: int
    virtual_disk_mb: int
    arch: str
    gpu_vendor: NotRequired[str | None]
    gpu_model: NotRequired[str | None]
    source_box_id: NotRequired[str | None]
    region: NotRequired[str | None]
    created_at: int
    ready_at: NotRequired[int | None]


class SnapshotListResponse(TypedDict):
    items: list[Snapshot]


class CreateSnapshotRequest(TypedDict):
    name: str


class DeleteSnapshotResponse(TypedDict):
    ok: bool
    id: str
    deleted_at: NotRequired[int]


class GroupRoleSpec(TypedDict):
    role: str
    count: int
    spec: SandboxSpecRequest


class CreateGroupRequest(TypedDict):
    name: NotRequired[str]
    region: NotRequired[str]
    fail_fast: NotRequired[bool]
    require_same_fabric_group: NotRequired[bool]
    roles: list[GroupRoleSpec]


class GroupPeer(TypedDict):
    rank: int
    role: str
    sandbox_id: str


class GroupResponse(TypedDict):
    group_id: str
    project_id: str
    name: str
    fail_fast: bool
    created_ms: int
    world_size: int
    master_addr: NotRequired[str | None]
    master_port: int
    peers: list[GroupPeer]
    members: list[SandboxResponse]


class GroupListResponse(TypedDict):
    items: list[GroupResponse]


class GroupStopResult(TypedDict):
    sandbox_id: str
    state: NotRequired[str]
    code: NotRequired[str]
    error: NotRequired[str]


class DeleteGroupResponse(TypedDict):
    group_id: str
    results: list[GroupStopResult]


__all__ = [
    "ComputeErrorResponse",
    "ComputeErrorBody",
    "AccountErrorResponse",
    "ResourceLimits",
    "GpuRatioLimitEntry",
    "GpuRatioDetails",
    "ComputeHealthResponse",
    "SandboxRuntime",
    "SandboxNetworkMode",
    "AcceleratorClass",
    "AcceleratorRequest",
    "CpuRequest",
    "HardwareRequest",
    "HardwareCPU",
    "Hardware",
    "SandboxIngress",
    "SandboxTunnel",
    "SandboxVolumeMount",
    "SandboxSpecRequest",
    "CreateSandboxRequest",
    "SandboxCpuSpec",
    "SandboxSpec",
    "SandboxResponse",
    "SandboxListResponse",
    "SandboxGPUTelemetry",
    "SandboxGPUStatus",
    "SandboxLifecycleEvent",
    "SandboxLifecycleEventsResponse",
    "SandboxNetworkRequest",
    "SandboxNetworkResponse",
    "ExtendSandboxRequest",
    "SandboxStopResponse",
    "ExecSandboxRequest",
    "ExecCreatedResponse",
    "ExecState",
    "ExecResponse",
    "LogSegment",
    "LogPage",
    "ExecOutputResponse",
    "FilePutResponse",
    "FileDownloadReceipt",
    "PortConnectionRequest",
    "PortConnectionResponse",
    "OkResponse",
    "SandboxExposedPortProtocol",
    "SandboxExposedPort",
    "SetSandboxExposedPortsRequest",
    "P2PICEServer",
    "P2PICEDescription",
    "P2PSessionResponse",
    "P2PSessionConnectRequest",
    "P2PSessionRenewRequest",
    "P2PSessionRenewResponse",
    "DirectFileTransferRequest",
    "DirectFileTransferResponse",
    "UserSummary",
    "OrganizationSummary",
    "MeResponse",
    "Project",
    "ProjectListResponse",
    "AvailableGpuOffer",
    "AvailableAcceleratorArchOffer",
    "ProjectGPUOffers",
    "ProjectLimits",
    "ProjectOffersResponse",
    "GpuAvailability",
    "PriceItem",
    "PriceListResponse",
    "HardwareListResponse",
    "CreditExpiry",
    "CreditLedgerEntry",
    "CreditsResponse",
    "CreateNodeEnrollTicketRequest",
    "NodeEnrollTicketResponse",
    "EnrolledNodeBox",
    "EnrolledNodeGPU",
    "EnrolledNode",
    "EnrolledNodeListResponse",
    "SetNodeProjectsRequest",
    "SetNodeProjectsResponse",
    "UnenrollNodeResponse",
    "DatasetSourceType",
    "DatasetVisibility",
    "DatasetStatus",
    "DatasetImportJobStatus",
    "Dataset",
    "DatasetVersion",
    "DatasetImportJob",
    "DatasetStorage",
    "ImportDatasetRequest",
    "ImportDatasetResponse",
    "DatasetListResponse",
    "DatasetDetailResponse",
    "DeleteDatasetResponse",
    "VolumeAttachment",
    "Volume",
    "VolumeListResponse",
    "CreateVolumeRequest",
    "ResizeVolumeRequest",
    "DeleteVolumeResponse",
    "VolumeFileEntry",
    "VolumeFileListResponse",
    "VolumeFileWriteResponse",
    "MkdirVolumeRequest",
    "Snapshot",
    "SnapshotListResponse",
    "CreateSnapshotRequest",
    "DeleteSnapshotResponse",
    "GroupRoleSpec",
    "CreateGroupRequest",
    "GroupPeer",
    "GroupResponse",
    "GroupListResponse",
    "GroupStopResult",
    "DeleteGroupResponse",
]
