"""domain_service.py — move the whole server to a new base domain.

`BASE_DOMAIN` is set once by install.sh and baked into several places: the server's `.env`,
the API vhost (`{NGINX_SITES_AVAILABLE}/freeholdy.conf`, written by install.sh, not by
nginx_service), `scripts/cert-manager.sh`, every project's auto subdomain, and the web UI
bundle (`plugins/webui/install.sh` writes `VITE_API_URL=https://api.{BASE_DOMAIN}` before
the build). A change is one background job that walks all of them:

  preflight  HTTP vhost answering BOTH api.{old} and api.{new} → issue the api.{new} cert.
             A failed issuance means DNS for the new domain does not reach this box yet, so
             the job restores the old vhost and stops with nothing else changed. That is
             what makes the full cut-over below safe.
  switch     api.{new}-only vhost (SSL); `.env` BASE_DOMAIN; `settings.BASE_DOMAIN` and the
             CORS origin list updated in memory; cert-manager.sh's api.* entry.
  projects   re-base auto subdomains (`x.{old}` → `x.{new}`), optionally clear custom
             domains, re-run nginx + certbot per project (`projects.reapply_nginx`).
             System projects (the web UI) and freeholdy-help are always moved.
  webui      re-stage the webui plugin and blue/green redeploy it, so its bundle is rebuilt
             against https://api.{new}; the old bundle serves until the new one is live.

One job at a time, held in this module (it is server-wide, not a project's job). The
in-memory CORS list keeps the old UI origins too, so a web UI tab still open on the old
domain can keep polling the API until the server restarts.
"""
import logging
import os
import re
import subprocess
import threading
import time
from datetime import datetime
from typing import Optional

from app.config import settings
from app.models.database import SessionLocal
from app.models.orm import Project
from app.services import compose_service, docker_service, nginx_service, plugin_service

logger = logging.getLogger(__name__)

API_CONF_NAME = "freeholdy.conf"          # install.sh's vhost for api.{domain}
ALWAYS_MOVE = {"freeholdy-help"}          # besides every type == "system" project
PHASES = ["preflight", "switch", "projects", "webui", "done"]
WEBUI_DEPLOY_TIMEOUT = 30 * 60

_lock = threading.Lock()
_job: Optional[dict] = None


def _repo_root() -> str:
    return os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))


def env_file_path() -> str:
    return os.path.join(_repo_root(), ".env")


# ── job record ─────────────────────────────────────────────────────────────────

def current_job() -> Optional[dict]:
    with _lock:
        return dict(_job, log=list(_job["log"])) if _job else None


def _log(msg: str) -> None:
    logger.info("domain change: %s", msg)
    with _lock:
        if _job is not None:
            _job["log"].append(msg)


def _phase(phase: str) -> None:
    with _lock:
        if _job is not None:
            _job["phase"] = phase
    _log(f"── {phase} ──")


def _finish(status: str, message: str) -> None:
    with _lock:
        if _job is not None:
            _job["status"] = status
            _job["message"] = message
            _job["finished_at"] = datetime.utcnow().isoformat()
            if status == "done":
                _job["phase"] = "done"
    _log(message)


def start(new_domain: str, reconfigure_projects: bool, reassign_custom_domains: bool) -> dict:
    """Start the change job. Raises ValueError when one is already running or the domain is
    unchanged (the router maps those to 409 / 400)."""
    global _job
    old = settings.BASE_DOMAIN
    if new_domain == old:
        raise ValueError(f"'{new_domain}' is already the base domain")
    with _lock:
        if _job is not None and _job["status"] == "running":
            raise RuntimeError("a base domain change is already running")
        _job = {
            "status": "running", "phase": "preflight", "message": "",
            "old_domain": old, "new_domain": new_domain,
            "reconfigure_projects": reconfigure_projects,
            "reassign_custom_domains": reassign_custom_domains,
            "started_at": datetime.utcnow().isoformat(), "finished_at": None,
            "log": [],
        }
    threading.Thread(
        target=_run, args=(old, new_domain, reconfigure_projects, reassign_custom_domains),
        daemon=True,
    ).start()
    return current_job()


# ── API vhost ─────────────────────────────────────────────────────────────────

_PROXY_LOCATION = """    location / {{
        proxy_pass         http://127.0.0.1:{port};
        proxy_set_header   Host              $host;
        proxy_set_header   X-Real-IP         $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
        # WebSocket support (interactive plugin installs); long read timeout so an
        # idle install session isn't cut off while the user thinks / certbot runs.
        proxy_http_version 1.1;
        proxy_set_header   Upgrade           $http_upgrade;
        proxy_set_header   Connection        "upgrade";
        proxy_read_timeout 3600s;
    }}
"""

_ACME_LOCATION = """    location /.well-known/acme-challenge/ {{
        root {webroot};
    }}
"""


def _http_block(host: str) -> str:
    return (
        "server {\n    listen 80;\n"
        f"    server_name {host};\n\n"
        "    # Chunked uploads send ~1 MiB pieces; this gives headroom over nginx's 1m default.\n"
        "    client_max_body_size 8m;\n\n"
        + _ACME_LOCATION.format(webroot=settings.CERTBOT_WEBROOT) + "\n"
        + _PROXY_LOCATION.format(port=settings.PORT)
        + "}\n"
    )


def _ssl_blocks(host: str) -> str:
    return (
        "server {\n    listen 80;\n"
        f"    server_name {host};\n\n"
        + _ACME_LOCATION.format(webroot=settings.CERTBOT_WEBROOT) + "\n"
        "    location / {\n        return 301 https://$host$request_uri;\n    }\n}\n\n"
        "server {\n    listen 443 ssl;\n"
        f"    server_name {host};\n\n"
        f"    ssl_certificate     /etc/letsencrypt/live/{host}/fullchain.pem;\n"
        f"    ssl_certificate_key /etc/letsencrypt/live/{host}/privkey.pem;\n"
        "    ssl_protocols       TLSv1.2 TLSv1.3;\n\n"
        "    # Chunked uploads send ~1 MiB pieces; this gives headroom over nginx's 1m default.\n"
        "    client_max_body_size 8m;\n\n"
        + _PROXY_LOCATION.format(port=settings.PORT)
        + "}\n"
    )


def _api_conf_paths() -> tuple[str, str]:
    return (os.path.join(settings.NGINX_SITES_AVAILABLE, API_CONF_NAME),
            os.path.join(settings.NGINX_SITES_ENABLED, API_CONF_NAME))


def _read_api_conf() -> Optional[str]:
    path, _ = _api_conf_paths()
    try:
        with open(path) as f:
            return f.read()
    except OSError:
        return None


def _write_root_file(path: str, content: str) -> None:
    """install.sh writes the API vhost as root; the server user can only replace it through
    sudo (the sites dirs are sticky, so it cannot unlink + recreate it either)."""
    try:
        with open(path, "w") as f:
            f.write(content)
        return
    except OSError:
        pass
    r = subprocess.run(["sudo", "-n", "tee", path], input=content, text=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    if r.returncode != 0:
        raise OSError(f"cannot write {path}: {r.stderr.strip()}")


def _apply_api_conf(content: str, previous: Optional[str]) -> None:
    """Write the API vhost, `nginx -t`, reload. On a failed test the previous file is put
    back (so a running nginx is never left broken) and OSError is raised."""
    path, link = _api_conf_paths()
    _write_root_file(path, content)
    if not os.path.lexists(link):
        subprocess.run(["sudo", "-n", "ln", "-sf", path, link], capture_output=True)
    ok, msg = nginx_service.test_config()
    if not ok:
        if previous is not None:
            _write_root_file(path, previous)
            nginx_service.reload()
        raise OSError(f"nginx config test failed: {msg}")
    nginx_service.reload()


# ── .env and cert-manager.sh ────────────────────────────────────────────────────

def _write_env_base_domain(new_domain: str) -> None:
    path = env_file_path()
    try:
        with open(path) as f:
            lines = f.read().splitlines()
    except FileNotFoundError:
        lines = []
    out, replaced = [], False
    for line in lines:
        if re.match(r"^\s*(export\s+)?BASE_DOMAIN\s*=", line):
            if not replaced:
                out.append(f"BASE_DOMAIN={new_domain}")
                replaced = True
            continue
        out.append(line)
    if not replaced:
        out.append(f"BASE_DOMAIN={new_domain}")
    with open(path, "w") as f:
        f.write("\n".join(out) + "\n")


def _update_cert_manager(new_api: str) -> None:
    """Same edit install.sh makes: point the fixed-domain list at the new api host."""
    path = os.path.join(_repo_root(), "scripts", "cert-manager.sh")
    try:
        with open(path) as f:
            text = f.read()
        text = re.sub(r'^( *)"api\.[^"]*"', rf'\1"{new_api}"', text, flags=re.M)
        with open(path, "w") as f:
            f.write(text)
    except OSError as e:
        _log(f"warning: could not update cert-manager.sh: {e}")


def _apply_settings(new_domain: str) -> None:
    settings.BASE_DOMAIN = new_domain
    # CORSMiddleware holds this very list object, so an in-place insert takes effect at once.
    for origin in (f"https://{new_domain}", f"https://ui.{new_domain}"):
        if origin not in settings.CORS_ORIGINS:
            settings.CORS_ORIGINS.insert(0, origin)


# ── projects ──────────────────────────────────────────────────────────────────

def rebase_host(host: Optional[str], old: str, new: str) -> Optional[str]:
    """`x.{old}` → `x.{new}`, `{old}` → `{new}`; anything not under the old base → None."""
    if not host:
        return None
    if host == old:
        return new
    if host.endswith("." + old):
        return host[: -len(old)] + new
    return None


def _move_project(db, project: Project, old: str, new: str, reassign_custom: bool) -> None:
    from app.routers.projects import reapply_nginx   # lazy: projects imports services

    rows = [s for s in project.services if s.exposed] if project.deploy_mode == "compose" else [project]
    changes = []
    for row in rows:
        moved = rebase_host(row.subdomain, old, new)
        if moved:
            changes.append(f"{row.subdomain} → {moved}")
            row.subdomain = moved
        if reassign_custom and row.custom_domain:
            changes.append(f"custom {row.custom_domain} cleared")
            row.custom_domain = None
    db.commit()
    result = reapply_nginx(db, project)
    if result.get("skipped"):
        _log(f"{project.name}: no public endpoint — skipped")
        return
    detail = ", ".join(changes) or "unchanged hosts"
    if result.get("error"):
        _log(f"{project.name}: {detail} — nginx error: {result['error']}")
        return
    ssl = result.get("ssl", {})
    failed = [d for d, r in ssl.items() if not r.get("success")]
    state = "SSL ok" if not failed else f"HTTP only for {', '.join(failed)} (cert failed — retry SSL later)"
    _log(f"{project.name}: {detail} — {state}")


def _redeploy_webui(db, project: Project) -> None:
    from app.services import deploy_service

    plugin = plugin_service.get_plugin(project.name)
    if plugin is None or plugin["deploy_mode"] != "dockerfile" or not plugin.get("install"):
        _log(f"{project.name}: no matching plugin to re-stage — skipped")
        return
    project_dir = compose_service.project_dir(project.name)
    project.dockerfile_path = plugin_service.stage_dockerfile(plugin, project_dir)
    db.commit()
    _log(f"{project.name}: rebuilding against https://api.{settings.BASE_DOMAIN}…")
    key = deploy_service.bluegreen_deploy(project.id, install_script=plugin["install"],
                                          plugin_dir=plugin["dir"])
    deadline = time.monotonic() + WEBUI_DEPLOY_TIMEOUT
    while time.monotonic() < deadline:
        job = docker_service.get_job(key)
        if job is None or job.status != "running":
            break
        time.sleep(2)
    job = docker_service.get_job(key)
    if job is not None and job.status == "done":
        _log(f"{project.name}: rebuilt and live")
        return
    tail = "\n".join(docker_service.get_job_logs(key).splitlines()[-15:])
    raise RuntimeError(f"{project.name} rebuild did not finish ({job.status if job else 'no job'})\n{tail}")


# ── the job ───────────────────────────────────────────────────────────────────

def _run(old: str, new: str, reconfigure: bool, reassign_custom: bool) -> None:
    old_api, new_api = f"api.{old}", f"api.{new}"
    try:
        # 1. preflight — prove the new domain reaches this box before changing anything.
        _phase("preflight")
        previous = _read_api_conf()
        try:
            _apply_api_conf(_http_block(old_api) + "\n" + _http_block(new_api), previous)
        except OSError as e:
            return _finish("error", f"could not add {new_api} to nginx: {e} — nothing changed")
        _log(f"issuing a certificate for {new_api}…")
        ok, msg = nginx_service.issue_cert(new_api)
        if not ok:
            if previous is not None:
                try:
                    _apply_api_conf(previous, None)
                except OSError as e:
                    _log(f"warning: restoring the old API vhost failed: {e}")
            return _finish(
                "error",
                f"certificate for {new_api} failed — point DNS for {new_api} and *.{new} at this "
                f"server and retry. Nothing was changed.\n{msg[-1500:]}",
            )
        _log(f"certificate for {new_api} issued")

        # 2. switch — from here on the server is on the new domain.
        _phase("switch")
        _apply_api_conf(_ssl_blocks(new_api), previous)
        _log(f"API vhost now serves https://{new_api} only")
        _write_env_base_domain(new)
        _apply_settings(new)
        _update_cert_manager(new_api)
        _log(f"BASE_DOMAIN={new}")

        # 3. projects
        _phase("projects")
        db = SessionLocal()
        try:
            projects = db.query(Project).filter(Project.deploy_mode != "pending").order_by(Project.name).all()
            webui = []
            for p in projects:
                always = p.type == "system" or p.name in ALWAYS_MOVE
                if not (reconfigure or always):
                    continue
                try:
                    _move_project(db, p, old, new, reassign_custom)
                except Exception as e:   # one project never stops the rest
                    db.rollback()
                    _log(f"{p.name}: failed — {e}")
                if p.type == "system" and p.deploy_mode == "dockerfile":
                    webui.append(p)
            if not reconfigure:
                _log("other projects left on their current domains (reconfigure was off)")

            # 4. webui — rebuild every system UI so its bundle talks to the new API.
            _phase("webui")
            if not webui:
                _log("no web UI project installed")
            for p in webui:
                _redeploy_webui(db, p)
        finally:
            db.close()

        _finish("done", f"base domain is now {new}")
    except Exception as e:
        logger.exception("base domain change failed")
        _finish("error", f"failed: {e}")
