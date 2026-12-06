from pydantic import BaseModel, field_validator, model_validator
from typing import Literal, Optional, List
from datetime import datetime
from enum import Enum


class ProjectType(str, Enum):
    user = "user"       # created directly by the user via POST /projects
    plugin = "plugin"   # created from a (normal) plugin
    system = "system"   # created from a system plugin — hidden from the web UI


class TokenRole(str, Enum):
    admin = "admin"   # full API access — the default, and what every pre-roles token is
    guest = "guest"   # bound to one project: redeploy, restart, env, logs, versions, rollback


def validate_project_slug(v: str) -> str:
    """Project names must be DNS-safe slugs (used in subdomains + container names)."""
    import re
    if not re.match(r'^[a-z0-9][a-z0-9-]*[a-z0-9]$', v) and len(v) > 1:
        # Spell out the likely cause — the name becomes a subdomain + container name,
        # so it must be a DNS-safe slug: lowercase letters, digits and hyphens only.
        problems = []
        if v != v.lower():
            problems.append("no uppercase letters")
        if "_" in v:
            problems.append("no underscores (use '-')")
        if " " in v:
            problems.append("no spaces (use '-')")
        if v[:1] == "-" or v[-1:] == "-":
            problems.append("no leading/trailing hyphen")
        detail = ("name '%s' is not a valid project name — it must be a DNS-safe slug: "
                  "lowercase letters, digits and hyphens only" % v)
        if problems:
            detail += " (" + "; ".join(problems) + ")"
        raise ValueError(detail)
    return v


def validate_custom_domain(v: str) -> str:
    """A custom domain must be a valid fully-qualified hostname (e.g. app.acme.com).

    Lowercased; ≤253 chars; at least one dot; each label 1-63 chars, alphanumeric or
    hyphen with no leading/trailing hyphen. This is the hostname used verbatim for nginx
    server_name + the Let's Encrypt cert path."""
    import re
    v = v.strip().lower().rstrip(".")
    label = r'(?!-)[a-z0-9-]{1,63}(?<!-)'
    if len(v) > 253 or not re.match(rf'^{label}(\.{label})+$', v):
        raise ValueError("custom_domain must be a valid fully-qualified domain (e.g. app.acme.com)")
    return v


# ── Requests ──────────────────────────────────────────────────────────────────

def validate_env_content(v: str) -> str:
    """Reject .env text freeholdy could not turn into a KEY=value file docker can read.

    Delegates to env_service.parse, which reports each problem with its line number."""
    from app.services import env_service  # lazy: services import schemas

    _, errors = env_service.parse(v or "")
    if errors:
        raise ValueError("invalid .env content:\n  - " + "\n  - ".join(errors))
    return v


class DeployMode(str, Enum):
    dockerfile = "dockerfile"   # single container, one Dockerfile (the default)
    compose = "compose"         # multi-container, one docker-compose.yml


class SetDomainRequest(BaseModel):
    """Set or clear a component's custom domain. None/empty clears it (reverts to the
    auto-generated subdomain)."""
    custom_domain: Optional[str] = None

    @field_validator("custom_domain")
    @classmethod
    def domain_must_be_fqdn(cls, v: Optional[str]) -> Optional[str]:
        if v is None or v.strip() == "":
            return None
        return validate_custom_domain(v)


class DomainChangeRequest(BaseModel):
    """Move the server to a new base domain (POST /system/domain)."""
    domain: str
    # Re-base every project's auto subdomain onto the new domain and re-run nginx + certbot.
    # Off: existing projects keep serving at their current hosts; only new ones use the new
    # base. System projects (the web UI) and freeholdy-help are moved either way.
    reconfigure_projects: bool = True
    # Clear custom domains so those projects serve at their auto subdomain under the new base.
    reassign_custom_domains: bool = False

    @field_validator("domain")
    @classmethod
    def domain_must_be_fqdn(cls, v: str) -> str:
        return validate_custom_domain(v)


class DomainJob(BaseModel):
    status: Literal["running", "done", "error"]
    phase: str                      # preflight | switch | projects | webui | done
    message: str = ""
    old_domain: str
    new_domain: str
    reconfigure_projects: bool
    reassign_custom_domains: bool
    started_at: str
    finished_at: Optional[str] = None
    log: List[str] = []


class DomainInfoResponse(BaseModel):
    base_domain: str
    api_domain: str
    ui_domain: str
    job: Optional[DomainJob] = None


class PluginAddRequest(BaseModel):
    project_name: str

    @field_validator("project_name")
    @classmethod
    def name_must_be_slug(cls, v: str) -> str:
        return validate_project_slug(v)


def validate_git_url(v: str) -> str:
    """Accept an HTTP(S), ssh://, or scp-like (git@host:path) clone URL.

    The URL is handed to `git clone` as argv (never a shell string), so this is format
    validation, not injection defense. SSH URLs are accepted but rely on the server's
    own SSH keys — credential management is a future improvement."""
    import re
    v = v.strip()
    https = r"^https?://[^\s]+$"
    ssh = r"^ssh://[^\s]+$"
    scp = r"^[^\s/@]+@[^\s/:]+:[^\s]+$"   # git@github.com:owner/repo.git
    if not (re.match(https, v) or re.match(ssh, v) or re.match(scp, v)):
        raise ValueError("git_url must be an http(s)://, ssh://, or git@host:path clone URL")
    return v


class GitAddRequest(BaseModel):
    name: str
    git_url: str
    branch: Optional[str] = None
    # Optional dotenv text stored before the project is provisioned, so the FIRST container
    # start already has it (see `projects.py::apply_deploy_env`). Omitted/blank leaves any
    # stored env untouched — clearing is DELETE /projects/{name}/env.
    env: Optional[str] = None

    @field_validator("name")
    @classmethod
    def name_must_be_slug(cls, v: str) -> str:
        return validate_project_slug(v)

    @field_validator("git_url")
    @classmethod
    def git_url_must_be_valid(cls, v: str) -> str:
        return validate_git_url(v)

    @field_validator("env")
    @classmethod
    def env_must_parse(cls, v: Optional[str]) -> Optional[str]:
        return v if v is None else validate_env_content(v)


class GitKeyResponse(BaseModel):
    """The server's GitHub SSH public key (GET /git/key). Add the key to GitHub to clone
    private repos over SSH."""
    public_key: str
    created: bool          # True if the keypair was generated by this call
    key_path: str          # server-side path of the private key
    instructions: str      # human-readable "add to GitHub" steps


# ── Responses ─────────────────────────────────────────────────────────────────

class ContainerInfo(BaseModel):
    """The single container of a dockerfile-mode project."""
    exposed: bool = True                   # False = headless (no EXPOSE): no port, no nginx
    subdomain: Optional[str] = None        # effective hostname served (custom domain if set, else auto subdomain)
    custom_domain: Optional[str] = None    # the override, when one is set
    local_port: Optional[int] = None
    container_port: Optional[int] = None
    image_name: Optional[str] = None
    container_name: Optional[str] = None
    ssl_enabled: bool = False
    websocket: bool = False
    container_status: str = "not_found"   # running | exited | not_found | no_image | error
    env_count: int = 0                    # variables in the project's stored .env file


class ServiceInfo(BaseModel):
    """One service of a compose-mode project. `exposed` services publish a TCP port and
    have a subdomain/port/nginx endpoint; unexposed ones (host networking, UDP-only, or
    internal-only) have those fields null and are tracked only for status + exec."""
    name: str
    exposed: bool = True
    subdomain: Optional[str] = None        # effective hostname served (custom domain if set, else auto subdomain); null when unexposed
    custom_domain: Optional[str] = None    # the override, when one is set
    local_port: Optional[int] = None       # null when unexposed
    container_port: Optional[int] = None   # null when unexposed
    container_name: str
    ssl_enabled: bool = False
    websocket: bool = False
    container_status: str = "not_found"
    env_count: int = 0                     # variables in this service's own .env file
    proxy: str = "http"                    # "http" (nginx vhost) | "tcp" (nginx stream: label freeholdy.proxy=tcp)
    sni_port: Optional[int] = None         # tcp only: shared TLS/SNI port reaching `subdomain` (null until its cert exists)
    public_port: Optional[int] = None      # tcp only: dedicated public passthrough port, if configured


class VolumeInfo(BaseModel):
    """One docker volume belonging to a project. Derived from docker on every request —
    nothing about volumes is stored (see app/services/volume_service.py)."""
    name: str                              # the docker volume name, e.g. ws-chat_chat-data
    label: str                             # friendly name: the compose key, or an anonymous
                                           # volume's mount target (/var/lib/postgresql/data)
    services: List[str] = []               # the project's services that mount it
    exists: bool = True                    # False = declared in the compose file, not created yet
    external: bool = False                 # compose `external: true` — never deleted by a teardown
    anonymous: bool = False                # created by an image's VOLUME instruction (64-hex name)
    size_bytes: Optional[int] = None       # null unless size_status == "ok"
    size_status: str = "unknown"           # ok | pending (being measured in the background) | unknown


class ProjectResponse(BaseModel):
    name: str
    type: str
    deploy_mode: str                       # dockerfile | compose
    created_at: datetime
    # The origin a git deploy recorded, so clients can show what `redeploy` will pull.
    # NULL = not git-backed (deployed from files) → POST /{name}/redeploy is a 400.
    # Any embedded credentials are stripped on the way out (projects.py::public_git_url).
    git_url: Optional[str] = None
    git_branch: Optional[str] = None       # None = the repo's default branch
    # Manual card order for the web UI (PUT /projects/order). Lower sorts first; the list
    # endpoint already returns projects in this order, so a client only needs it to echo
    # the arrangement back when it reorders.
    display_order: int = 0
    # How the project was last deployed: folder | git | image | plugin (None = pending).
    source: Optional[str] = None
    # created_at of the newest version (None = never deployed). Sort key for the web UI.
    last_deployed_at: Optional[datetime] = None
    container: Optional[ContainerInfo] = None   # dockerfile mode
    services: List[ServiceInfo] = []            # compose mode
    # Sizes here come from volume_service's cache: a cold one reports size_status "pending"
    # and is filled in the background, so listing projects never blocks on `du` of a large
    # volume. GET /projects/{name}/volumes always returns measured sizes.
    volumes: List[VolumeInfo] = []


class DockerJobStatusResponse(BaseModel):
    """Returned by every async docker endpoint and by GET /status."""
    status: str                     # running | done | error | aborted | no_job | waiting_interactive
    operation: Optional[str] = None # build | start | stop | exec | provision | install
    message: str
    logs: str = ""
    exit_code: Optional[int] = None


class UploadCompleteRequest(BaseModel):
    """Body of POST /projects/{name}/upload/complete.

    `upload_id`/`total_size` were previously separate embedded Body params; a single model
    accepts the identical JSON object, so existing clients are unaffected."""
    upload_id: str
    total_size: Optional[int] = None
    # Optional dotenv text stored before provisioning, so the FIRST container start already
    # has it. Omitted/blank leaves any stored env untouched.
    env: Optional[str] = None
    # "files" (default): the staged data is a zip of a project tree. "image": it is a
    # `docker save` archive — deployed by `docker load` + tag instead of `docker build`.
    kind: Literal["files", "image"] = "files"
    # Image only, and one of the two is required: the container port nginx proxies to (the
    # user picks it — see POST .../upload/inspect-image), or headless (no port, no nginx).
    container_port: Optional[int] = None
    headless: bool = False
    # Image only: WebSocket upgrade headers in nginx. None → the archive's scanned hint.
    websocket: Optional[bool] = None

    @field_validator("env")
    @classmethod
    def env_must_parse(cls, v: Optional[str]) -> Optional[str]:
        return v if v is None else validate_env_content(v)

    @model_validator(mode="after")
    def image_needs_port_choice(self):
        if self.kind == "image":
            if self.headless and self.container_port is not None:
                raise ValueError("Pass either container_port or headless, not both")
            if not self.headless and self.container_port is None:
                raise ValueError("An image deploy needs container_port (or headless: true)")
            if self.container_port is not None and not 1 <= self.container_port <= 65535:
                raise ValueError("container_port must be 1..65535")
        return self


class ImageInspectRequest(BaseModel):
    """Body of POST /projects/{name}/upload/inspect-image."""
    upload_id: str
    total_size: Optional[int] = None


class ImageInspectResponse(BaseModel):
    """What a staged image archive declares — the facts a Dockerfile scan gives a
    dockerfile project, for the client to confirm (port choice, WebSocket)."""
    ports: List[int] = []          # TCP ports the image EXPOSEs (incl. base images), sorted
    udp_ports: List[int] = []      # UDP EXPOSEs — informational, nginx cannot proxy them
    websocket: bool = False        # hint scanned from history/labels/env/cmd
    architecture: Optional[str] = None
    os: Optional[str] = None
    repo_tags: List[str] = []


class UploadResponse(BaseModel):
    status: str                    # ok | error
    message: str
    count: int                     # files written this upload
    files: List[str] = []          # relative paths written
    deploy_mode: str               # pending | dockerfile | compose (after autodetect)
    provisioned: bool = False      # whether a manifest was found and the project wired up
    project: Optional[ProjectResponse] = None  # refreshed project view when provisioned
    # Set when a manifest was provisioned: the build+run job was auto-launched (like git
    # deploy); connect to `ws_path` (WS /projects/{name}/deploy) to stream it. Absent for a
    # plain file sync (no manifest).
    ws_path: Optional[str] = None
    job: Optional[DockerJobStatusResponse] = None


class PluginResponse(BaseModel):
    name: str
    description: str
    about: str = ""     # long-form Markdown (ABOUT.md); empty when the plugin ships none
    deploy_mode: str = "dockerfile"       # dockerfile | compose
    container_port: Optional[int] = None  # dockerfile-mode only
    has_install: bool   # whether the plugin ships an install.sh
    interactive: bool = False  # install.sh runs interactively over a WebSocket session
    type: str           # project type this plugin creates (user | plugin | system); "system" is hidden in the web UI


class PluginAddResponse(BaseModel):
    status: str          # ok | error
    message: str
    project: ProjectResponse
    job: DockerJobStatusResponse
    # Set when job.status == "waiting_interactive": the WebSocket path the client must
    # connect to in order to run install.sh interactively (see routers/plugins.py).
    ws_path: Optional[str] = None


class ContainerResponse(BaseModel):
    status: str
    message: str


class ExecResponse(BaseModel):
    status: str
    output: str
    exit_code: int


class SslResponse(BaseModel):
    status: str
    message: str
    ssl_enabled: bool


class ProjectDeleteResponse(BaseModel):
    status: str           # ok | partial
    message: str
    details: List[str]    # per-step log of what was done / skipped — names every volume
                          # removed or kept, since that is the destructive part


# ── Volumes ─────────────────────────────────────────────────────────────────────

class VolumesResponse(BaseModel):
    """GET /projects/{name}/volumes — measured sizes, unlike the project list's cache."""
    project: str
    volumes: List[VolumeInfo] = []
    total_bytes: int = 0          # sum over volumes with a known size


class VolumeDownloadResponse(BaseModel):
    """POST /projects/{name}/volumes/{volume}/download — the tar is staged server-side and
    fetched in pieces, mirroring the chunked upload in reverse."""
    status: str                   # ok | error
    message: str
    download_id: str
    filename: str                 # suggested client-side filename
    size: int                     # bytes of the staged tar


class VolumeUploadCompleteRequest(BaseModel):
    """Body of POST /projects/{name}/volumes/{volume}/upload/complete."""
    upload_id: str
    total_size: Optional[int] = None


class VolumeRestoreResponse(BaseModel):
    """The restore runs as a job under the project's own job key, so it reports like a
    restart: poll /status (or /compose/status), or stream `ws_path`."""
    status: str                   # running | error
    operation: str = "volume_restore"
    message: str
    volume: str
    ws_path: Optional[str] = None
    # Where to poll for this job. The restore registers under the project's own job key, and
    # that key differs by mode (compose:{name} vs freeholdy_{name}), which the two status
    # endpoints mirror — so the server names the right one rather than the client guessing.
    status_path: Optional[str] = None


# ── API tokens / roles ──────────────────────────────────────────────────────────

def validate_project_list(v: List[str]) -> List[str]:
    """Validate a list of project names, de-duplicated, order preserved."""
    seen, out = set(), []
    for name in v or []:
        validate_project_slug(name)
        if name not in seen:
            seen.add(name)
            out.append(name)
    return out


class CreateTokenRequest(BaseModel):
    """POST /tokens — mint a token. The plaintext is returned once and never again."""
    name: str                                # label, e.g. "gitlab-ci"
    role: TokenRole = TokenRole.admin        # admin (full access) | guest (scoped projects)
    projects: List[str] = []                 # required for guest, rejected for admin

    @field_validator("name")
    @classmethod
    def name_must_be_present(cls, v: str) -> str:
        v = (v or "").strip()
        if not v:
            raise ValueError("name must not be empty")
        return v

    @field_validator("projects")
    @classmethod
    def projects_must_be_slugs(cls, v: List[str]) -> List[str]:
        return validate_project_list(v)

    @model_validator(mode="after")
    def projects_match_role(self) -> "CreateTokenRequest":
        # A guest token with no projects could do nothing, and a scoped admin token would
        # silently ignore the scope — reject both rather than guess. Model-level because an
        # omitted `projects` never reaches a field validator.
        if self.role == TokenRole.guest and not self.projects:
            raise ValueError("a guest token must name at least one project to scope it to")
        if self.role == TokenRole.admin and self.projects:
            raise ValueError("an admin token cannot be scoped to projects")
        return self


class SetTokenProjectsRequest(BaseModel):
    """PUT /tokens/{id}/projects — replace a guest token's scope wholesale.

    An empty list is allowed: it leaves the token able to authenticate but not to act,
    which is the same state it reaches when its last project is deleted."""
    projects: List[str] = []

    @field_validator("projects")
    @classmethod
    def projects_must_be_slugs(cls, v: List[str]) -> List[str]:
        return validate_project_list(v)


class TokenResponse(BaseModel):
    """A token row — never carries the hash, and never the plaintext."""
    id: int
    name: str
    role: TokenRole
    projects: List[str] = []        # the projects a guest token may act on; empty for admin
    active: bool
    created_at: Optional[datetime] = None


class TokenCreateResponse(TokenResponse):
    """POST /tokens — as TokenResponse, plus the one-and-only sight of the plaintext."""
    token: str


# ── Versions / blue-green backups ───────────────────────────────────────────────

class VersionInfo(BaseModel):
    """One deployed version of a project (dockerfile or compose)."""
    version: int
    status: str                          # active | inactive | archived (compose: never inactive)
    image_name: Optional[str] = None     # None for compose (per-service tags are deterministic)
    container_name: Optional[str] = None # None for compose
    local_port: Optional[int] = None     # None once archived (port freed)
    container_status: str = "not_found"  # running | exited | not_found | error
    created_at: datetime
    # How many backup archives capture this version — drives the web UI's 💾 badge and tells
    # a client whether "roll back and restore this version's data too" is available at all.
    backup_count: int = 0


class VersionsResponse(BaseModel):
    project: str
    backup_limit: int
    version_counter: int                 # last version number assigned
    counts: dict                         # {"active": int, "inactive": int, "archived": int}
    versions: List[VersionInfo] = []     # newest first


class SetBackupLimitRequest(BaseModel):
    limit: int

    @field_validator("limit")
    @classmethod
    def limit_must_be_positive(cls, v: int) -> int:
        if v < 1:
            raise ValueError("limit must be >= 1")
        return v


class ReorderProjectsRequest(BaseModel):
    """PUT /projects/order — the full desired order of the projects the caller can see.

    A partial list is well defined: the named projects take positions 0..N-1 and every
    other project is pushed below them, keeping its relative order. That is what lets the
    web UI send only what it renders (it filters `type: "system"` projects out)."""
    names: List[str]


class ReorderResponse(BaseModel):
    status: str           # ok
    message: str


class RollbackRequest(BaseModel):
    version: int
    # Also put this version's volume contents and env files back, read from a backup archive.
    # Off by default: a plain rollback swaps code + images and deliberately leaves data alone.
    restore_data: bool = False
    # Which archive to read. None picks the newest `ok` backup of this version.
    backup_id: Optional[int] = None


class RollbackResponse(BaseModel):
    status: str          # ok | error
    message: str
    job: DockerJobStatusResponse
    ws_path: Optional[str] = None   # WS /projects/{name}/deploy — stream the rollback job


class SetEnvRequest(BaseModel):
    """The whole .env file, as text. Stored verbatim (comments and blank lines kept);
    freeholdy renders the normalized KEY=value form when a container starts."""
    content: str = ""

    @field_validator("content")
    @classmethod
    def content_must_parse(cls, v: str) -> str:
        return validate_env_content(v)


class LogsResponse(BaseModel):
    """A snapshot of what a container printed — the last N lines, not a live follow."""
    project: str
    service: Optional[str] = None    # null = project level (the container for dockerfile
                                     # mode; the whole stack for compose)
    container: Optional[str] = None  # null for a compose stack-wide tail
    tail: int                        # lines requested
    lines: int                       # lines actually returned
    content: str = ""
    status: str = "ok"               # ok | error
    message: str = ""


class EnvResponse(BaseModel):
    project: str
    service: Optional[str] = None   # null = project-level (the container's env for dockerfile
                                    # mode; the shared file for compose)
    content: str = ""
    keys: List[str] = []            # variable names only — never the values
    updated_at: Optional[datetime] = None
    applied: bool = True            # False → edited since the container last started;
                                    # POST /projects/{name}/restart to apply
    status: str = "ok"              # ok | error
    message: str = ""


# ── Backups ─────────────────────────────────────────────────────────────────────

def validate_cron_expr(v: str) -> str:
    """A five-field cron expression, checked with the same library the scheduler evaluates it
    with — so a schedule the API accepts is one that will actually fire."""
    from croniter import croniter   # lazy: keeps schemas importable without the dependency
    expression = (v or "").strip()
    if not croniter.is_valid(expression):
        raise ValueError(
            f"'{expression}' is not a valid cron expression — five fields "
            f"(minute hour day month weekday), e.g. '0 3 * * *' for 03:00 daily"
        )
    return expression


class BackupInfo(BaseModel):
    """One backup archive. `project` is None for the freeholdy database's own backups."""
    id: int
    project: Optional[str] = None
    version: Optional[int] = None        # the ProjectVersion this archive captured
    kind: str = "manual"                 # manual | scheduled | deploy
    imported: bool = False               # arrived by upload rather than made here
    filename: str
    size_bytes: Optional[int] = None
    sha256: Optional[str] = None
    has_images: bool = False
    has_volumes: bool = False
    has_env: bool = False
    has_project: bool = False
    status: str = "creating"             # creating | ok | error
    message: str = ""
    target_name: Optional[str] = None
    remote_status: str = "none"          # none | pending | ok | error
    remote_path: Optional[str] = None
    created_at: Optional[datetime] = None


class BackupsResponse(BaseModel):
    project: Optional[str] = None        # None = the database scope
    backups: List[BackupInfo] = []       # newest first
    total_bytes: int = 0


class CreateBackupRequest(BaseModel):
    # Which version's images to capture. None = the active one.
    version: Optional[int] = None
    # None falls back to the scope's stored config.
    include_volumes: Optional[bool] = None
    # None uploads when a target is configured; False keeps the archive local.
    upload: Optional[bool] = None


class BackupCreateResponse(BaseModel):
    status: str                          # ok | error
    message: str
    backup: Optional[BackupInfo] = None
    job: Optional[DockerJobStatusResponse] = None
    ws_path: Optional[str] = None        # WS /projects/{name}/backup


class BackupUploadCompleteRequest(BaseModel):
    upload_id: str
    total_size: Optional[int] = None


class BackupImportResponse(BaseModel):
    """The result of importing an uploaded archive: a new **archived** version the client
    activates with the ordinary rollback endpoint."""
    status: str                          # ok | error
    message: str
    version: int                         # the version number the archive was minted as
    project: str
    job: Optional[DockerJobStatusResponse] = None
    ws_path: Optional[str] = None        # WS /projects/{name}/deploy


class BackupConfigResponse(BaseModel):
    project: Optional[str] = None        # None = the database scope
    enabled: bool = False
    schedule_cron: Optional[str] = None
    on_deploy: bool = False
    keep_local: int = 5
    keep_remote: int = 0                 # 0 = never prune at the destination
    target_name: Optional[str] = None
    include_volumes: bool = True
    last_run_at: Optional[datetime] = None
    last_status: Optional[str] = None
    last_message: str = ""


class SetBackupConfigRequest(BaseModel):
    """Every field is optional — an omitted one keeps its stored value, so a client can
    toggle one setting without having to read-modify-write the whole config."""
    enabled: Optional[bool] = None
    schedule_cron: Optional[str] = None  # "" clears the timer
    on_deploy: Optional[bool] = None
    keep_local: Optional[int] = None
    keep_remote: Optional[int] = None
    target_name: Optional[str] = None    # "" clears the destination
    include_volumes: Optional[bool] = None

    @field_validator("schedule_cron")
    @classmethod
    def check_cron(cls, v: Optional[str]) -> Optional[str]:
        if v is None or not v.strip():
            return v
        return validate_cron_expr(v)

    @field_validator("keep_local")
    @classmethod
    def check_keep_local(cls, v: Optional[int]) -> Optional[int]:
        if v is not None and v < 1:
            raise ValueError("keep_local must be >= 1")
        return v

    @field_validator("keep_remote")
    @classmethod
    def check_keep_remote(cls, v: Optional[int]) -> Optional[int]:
        if v is not None and v < 0:
            raise ValueError("keep_remote must be >= 0 (0 = keep everything remotely)")
        return v


class BackupTargetInfo(BaseModel):
    """A destination declared in the server's `.env`. Secrets are never included — the API
    reports only whether a password or key is present."""
    name: str
    type: str                            # rsync | ftp | ftps
    host: str
    port: Optional[str] = None
    user: Optional[str] = None
    path: Optional[str] = None
    has_password: bool = False
    has_ssh_key: bool = False


class BackupTargetsResponse(BaseModel):
    targets: List[BackupTargetInfo] = []


class BackupTargetTestResponse(BaseModel):
    status: str                          # ok | error
    name: str
    message: str
