# freeholdy

Docker + Nginx orchestrator for pet projects on **your_domain.com**.

REST API to deploy, manage, and expose Docker containers via HTTPS subdomains — no manual nginx or certbot work needed after setup.

One **main server** holds the API, the web UI, the database, nginx and the certificates. Projects run
on it, or on **[nodes](#nodes-running-projects-on-other-machines)** — other machines (a second VPS, a
VM, a box at home behind NAT) that join it over WireGuard. Every node is also a **backup
destination**, so archives can live on a different machine than the one they protect.

---

## How it works

A **deploy** creates the project (no separate create step): you **deploy** a local file/folder or a
git repo, and the server auto-creates the project row if it's new, then scans the deployed root for a
`Dockerfile` or `docker-compose.yml`: that selects the deploy mode automatically (compose wins if both
are present), allocates the subdomain(s), writes the nginx config, and issues the Let's Encrypt cert.
The lifecycle endpoints then operate on that project. Re-deploying redeploys (blue/green).
The first deploy also fixes **where** the project runs: this server by default, or a node
(`--node NAME` in `fhcli`, **Run on** in the web UI, `node` in the API body) — the build, the
containers and the volumes then live on that machine, while nginx here proxies to it.

```
POST   /projects/{name}/upload/complete →  finish a chunked upload (a file/folder); auto-creates the
                                          project if new, auto-detects Dockerfile or docker-compose.yml
                                          in the root → provision ({name}.your_domain.com + nginx config
                                          + Let's Encrypt cert), then build + run it. Returns a ws_path.
POST   /git/add                         →  deploy from a git URL {name, git_url, branch?}: clone →
                                          same auto-create + autodetect + provision + build/run.
                                          Idempotent — an existing name re-clones + redeploys.
WS     /projects/{name}/deploy         →  stream the build + run log (read-only); re-deploy to redeploy
DELETE /projects/{name}                →  stop containers, remove images, delete nginx config, remove from DB

# dockerfile mode (detected from a Dockerfile) — one container per project:
# (build + run are launched automatically by the deploy above — no /build or /start)
POST   /projects/{name}/stop        →  docker stop   (async, poll /status)
WS     /projects/{name}/exec         →  interactive docker exec shell
GET    /projects/{name}/status      →  logs + status of last docker op
POST   /projects/{name}/abort       →  kill running docker subprocess
POST   /projects/{name}/ssl         →  (re)issue the Let's Encrypt cert
POST   /projects/{name}/domain      →  set/clear a custom domain (re-runs nginx + certbot)

# compose mode (detected from a docker-compose.yml) — multi-container stack:
# (build + up are launched automatically by the deploy above — no /compose/build or /compose/up)
POST   /projects/{name}/compose/down                  →  tear the stack down (async, poll /compose/status)
GET    /projects/{name}/compose/status                →  logs + status of last compose op
POST   /projects/{name}/compose/abort                 →  kill running compose subprocess
POST   /projects/{name}/services/{service}/domain     →  set/clear a service's custom domain
```

A Dockerfile must declare its listening port with `EXPOSE` — that becomes the container port nginx
proxies to (the upload is rejected if it's missing).

Pre-packaged stacks (the web UI, Nextcloud, examples) ship as **plugins** — see `POST /plugins/{name}/add`
and `fhcli plugin-add`.

---

## Prerequisites (VPS)

A fresh Ubuntu VPS with root access. The [installer](#installation) handles every package and
service below — install them manually only for a local/dev setup:

```bash
sudo apt update && sudo apt install -y python3 python3-venv python3-pip \
    nginx certbot python3-certbot-nginx docker.io git

sudo systemctl enable --now nginx docker
sudo usermod -aG docker $USER   # allow current user to use docker socket
```

The server is a Go binary, but **Go is not a prerequisite**: `build.sh` compiles it inside a
build container (it creates the image and the container on first use), so docker is all the
host needs. Python is only for the `fhcli` CLI and a few plugin install scripts.

---

## Installation

A single `install.sh` handles **both** a fresh dedicated VPS and a server that already runs other web apps. It auto-detects which situation it's in, prints what it's about to do, and asks you to confirm before making any change.

**On a fresh Ubuntu VPS, as root:**

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/install.sh)
```

**On a server already running other apps**, clone (or copy) the repo and run it from there:

```bash
cd freeholdy
sudo bash install.sh
```

### Two auto-detected modes

The script checks whether `docker` **and** `nginx` are already present (by binary, so an existing `docker-ce` or nginx.org build counts):

- **FRESH** — one or both are missing. The script installs the missing system packages and enables + starts **only the services it installs**. Intended for a dedicated / empty VPS.
- **COEXIST** — both are already present. They are treated as prerequisites: the script never installs, enables, starts, restarts, upgrades, or apt-touches docker or nginx, so other apps, containers, and vhosts are left untouched. In this mode it first runs `nginx -t` and **stops with the full error** if the existing config is already broken, so any later failure can only be its own doing.

After detecting the mode it shows the implications and waits for your confirmation. Pass `-y` to auto-confirm for non-interactive runs.

Regardless of mode, every change is additive and surgical — see [Coexistence safety](#coexistence-safety) below.

### What it does

1. Detects the mode, prints the implications, and asks to proceed
2. Prompts for the service user (default `freeholdy`, reused if it exists), base domain, and Let's Encrypt email
3. Installs supporting apt packages (git, certbot, python, …) — plus docker + nginx **only in FRESH mode**
4. Creates/reuses the service user with docker access, passwordless nginx/certbot sudo, and nginx-config write permission (`nginx-managers` group)
5. Uses the checkout you ran it from (or clones as a fallback) into `/home/<user>/freeholdy` and writes `.env`
6. Picks the API port — default **27182**, auto-bumped to the next free port (with confirmation) if it's taken — and binds the app to `127.0.0.1`
7. Runs `configure.sh` to build the venv of the `fhcli` CLI and links it into `/usr/local/bin`, then builds the server binary `bin/freeholdy` with `build.sh` (inside a build container — no Go toolchain on the host) and migrates an existing database
8. Adds an nginx vhost for `api.<domain>` (validating the whole config and reverting on failure), obtains the SSL certificate, and installs a nightly renewal cron
9. Installs + starts the `freeholdy` systemd service
10. Prints your first API token (shown once), the web UI's one-click login link, and a one-liner that installs `fhcli` and the freeholdy Claude Code plugin on your own computer (`client_install.sh`, see [cli/README.md](cli/README.md#client-only-install-your-own-computer))

Options: `-u USER` sets the service user; `-y` assumes yes to all confirmations; `-r` wipes `install.log` and redoes every step. Progress is tracked in `install.log`, so re-running is idempotent — it skips completed steps, pulls the latest code, and is also how you enable SSL once DNS has propagated.

### Coexistence safety

These hold in **both** modes, and are what make it safe to run beside other apps:

| Concern | Behaviour |
|---|---|
| docker & nginx | in COEXIST mode never installed/enabled/started/restarted/upgraded; in FRESH mode only the genuinely-missing one is provisioned, and only services it installed are started |
| apt packages | docker.io / nginx are queued **only** in FRESH mode; an existing `docker-ce` or custom nginx is detected by binary and never apt-touched |
| service user | reused if it already exists (password untouched); created only when absent |
| nginx sites dirs | group set on the **directories only**, `1775` with the **sticky bit** (non-recursive) — other apps' config files keep their owner/perms and can't be modified or deleted by freeholdy |
| nginx wiring | if this nginx includes only `conf.d` (e.g. nginx.org packages), an additive bridge is dropped in `conf.d` to load `sites-enabled`; `nginx.conf` is never edited |
| nginx reload | the whole config is validated first; if our change fails the test it is **reverted**, so a running nginx is never left broken |
| API port | default `27182`, auto-bumped to the next free port (with confirmation) if taken; app listens on `127.0.0.1` so public traffic only arrives via nginx |
| systemd / cron | only the `freeholdy` unit is (re)started; the renewal cron is scoped to `api.<domain>`, so other apps' units and cron lines are preserved |

---

## Updating

`install.sh` is a bootstrap, not an upgrader — its resume log marks `fetch_source` done, so
re-running it skips the pull. Use `update.sh` instead:

```bash
sudo bash /home/freeholdy/freeholdy/update.sh
```

It lists the revisions available on `origin` — the `main` branch plus every release tag, each
shown with the version it declares in `version.json` — asks which one you want, and then:

1. gets the chosen revision's server binary: it downloads the one GitHub CI built for that
   commit (release `builds`, checksum verified), and compiles it in the build container only when
   there is none — **if neither works it stops here with nothing changed**
2. removes the `webui` and `freeholdy-help` projects, **if they are installed**
3. stops the `freeholdy` service
4. hard-resets the checkout to the chosen revision and points the `bin/freeholdy` symlink at
   the new binary, `bin/freeholdy.<version>-<sha>` (older builds stay on disk for a quick rollback)
5. runs `configure.sh`, which refreshes the CLI's venv only when `requirements.txt` actually differs
6. backs up `data/freeholdy.db`, then migrates it (`bin/freeholdy migrate`)
7. starts the service and waits for `/health`
8. re-adds the plugins it removed, waiting for each container build to finish

**Upgrading from 2.x** (the Python server) works with the update.sh you already have: it checks
3.0 out, and three transition shims in 3.0 build the binary, migrate with it, and point the
systemd unit at it before the service starts again.

Steps 2 and 8 are the point of the whole exercise: `webui` and `freeholdy-help` copy their build
context **out of this repo** at install time (see `plugins/webui/install.sh`), so new code does
not reach them until the plugin is added again — and `POST /plugins/{name}/add` is a 409 while
the project exists. Your own projects are never touched.

```
Options:
  -u USER   service user (default: auto-detected from the systemd unit)
  -v REF    revision to update to: "main" or a tag name — skips the prompt
  -y        assume "yes" to all confirmations (implies -v main without -v)
  -l        list available versions and exit (changes nothing)
```

**What survives.** The update discards local edits to tracked files (`git reset --hard` +
`git clean -fd`), but never passes `clean -x`, so everything in `.gitignore` is kept: `.env`,
`data/` (the database), `projects/`, `dockerfiles/`, `compose/`, `nginx_configs/`, `cli/.env`,
`bin/` and `venv/`.
Existing API tokens keep working, so your web-UI login link is still valid — the script mints a
temporary token for its own API calls and revokes it on exit.

**If it fails.** Nothing is changed until you confirm, and any failure before the service is
stopped leaves the box untouched. After that point the script prints the DB backup path, the
previous revision, and the exact commands to roll both back.

---

## (Optional) SSH access as the `freeholdy` user

The installer creates the `freeholdy` service user but does not set up a way to log in as it. To
manage the service directly (pull code, restart, read logs) without becoming root each time, give
the user your SSH key.

**1. Generate a key pair (skip if you already have one)** — on your local machine:

```bash
ssh-keygen -t ed25519 -C "freeholdy@your-vps" -f ~/.ssh/freeholdy_ed25519
# leave the passphrase empty for unattended use, or set one and load it with ssh-agent
```

This writes the private key `~/.ssh/freeholdy_ed25519` and the public key `~/.ssh/freeholdy_ed25519.pub`.

**2. Authorize the public key for the `freeholdy` user.** From your local machine, if you can
already SSH in as another user:

```bash
ssh-copy-id -i ~/.ssh/freeholdy_ed25519.pub freeholdy@your-vps
```

Or do it manually as root on the VPS:

```bash
install -d -m 700 -o freeholdy -g freeholdy /home/freeholdy/.ssh
nano /home/freeholdy/.ssh/authorized_keys     # paste the contents of freeholdy_ed25519.pub
chmod 600 /home/freeholdy/.ssh/authorized_keys
chown freeholdy:freeholdy /home/freeholdy/.ssh/authorized_keys
```

**3. Add a host entry to `~/.ssh/config`** on your local machine so you can connect with a short
alias:

```ssh-config
Host freeholdy
    HostName your-vps               # IP or domain of the VPS
    User freeholdy
    IdentityFile ~/.ssh/freeholdy_ed25519
    IdentitiesOnly yes
```

**4. Log in directly and work from the repo:**

```bash
ssh freeholdy                       # uses the alias above
cd ~/freeholdy
git pull
sudo systemctl restart freeholdy
journalctl -u freeholdy -f
```

---

## Configuration

```bash
cp .env.example .env
nano .env          # adjust CERTBOT_EMAIL at minimum
```

Key settings:

| Variable | Default | Description |
|---|---|---|
| `BASE_DOMAIN` | `your_domain.com` | Root domain for all projects |
| `CERTBOT_EMAIL` | `admin@your_domain.com` | Let's Encrypt notifications |
| `CERTBOT_WEBROOT` | `/var/www/certbot` | ACME HTTP-01 webroot; project certs are issued with `certbot certonly --webroot` (see below) |
| `PORT_RANGE_START` | `8100` | First local port for containers |
| `PORT_RANGE_END` | `9000` | Last local port |
| `HOST` | `0.0.0.0` | freeholdy listen address (the installer sets `127.0.0.1`) |
| `PORT` | `8000` | freeholdy listen port (the installer defaults to `27182`) |
| `CORS_ORIGINS` | localhost dev ports | Browser origins allowed to call the API; `https://{BASE_DOMAIN}` and `https://ui.{BASE_DOMAIN}` are injected automatically |
| `DEFAULT_BACKUP_KEEP` | `5` | Backup archives kept on disk per project (and for the database) |
| `BACKUP_TARGET_*` | — | Optional remote backup destinations — see [Backups](#backups) |
| `WG_PORT` | `51820` | UDP port of the WireGuard hub that [nodes](#nodes-running-projects-on-other-machines) connect to |
| `WG_ENDPOINT` | `api.{BASE_DOMAIN}:{WG_PORT}` | Address nodes dial, if the API host name does not reach this box |
| `WG_DISABLED` | `false` | Never touch WireGuard (local testing; nodes then need `NODE_LISTEN`) |

---

## Nginx setup for freeholdy itself

freeholdy needs its own nginx reverse proxy so the API is reachable at `https://api.your_domain.com`.

**1. Issue SSL cert:**
```bash
sudo certbot certonly --nginx --non-interactive --agree-tos \
    --email admin@your_domain.com -d api.your_domain.com
```

**2. Create nginx config:**
```bash
sudo nano /etc/nginx/sites-available/freeholdy.conf
```

```nginx
server {
    listen 80;
    server_name api.your_domain.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl;
    server_name api.your_domain.com;

    ssl_certificate     /etc/letsencrypt/live/api.your_domain.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/api.your_domain.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;

    location / {
        proxy_pass         http://127.0.0.1:8000;
        proxy_set_header   Host              $host;
        proxy_set_header   X-Real-IP         $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
    }
}
```

```bash
sudo ln -s /etc/nginx/sites-available/freeholdy.conf /etc/nginx/sites-enabled/
sudo nginx -t && sudo nginx -s reload
```

---

## Generate your first API token

```bash
cd /home/<user>/freeholdy        # the binary reads .env from the working directory
sudo -u <user> bin/freeholdy token generate --name "my_laptop"
```

Save the printed token — it is shown only once.

```bash
# List tokens
sudo -u <user> bin/freeholdy token list

# Revoke a token
sudo -u <user> bin/freeholdy token revoke --id 2
```

### Token roles: `admin` and `guest`

Every token has a role. `admin` (the default) can do everything. **`guest` is scoped to a
set of projects** — for those it can redeploy, restart, read logs, manage the environment,
list versions, roll back, and list and download their backup archives. It can **back up and
restore** them only once an admin has enabled backups for the project
(`fhcli backup-config NAME --enable`, or the "backups enabled" switch in the web UI). Nothing
else: no other project is even visible to it, and it cannot create or delete projects, open a
shell, issue certs, install plugins, delete or import a backup archive, pick a backup
destination, read or change the automatic-backup settings, reach the freeholdy-database backup
scope, or manage tokens.

A third role, **`node`**, is only for joining a [node](#nodes-running-projects-on-other-machines):
`fhcli token-create box1 --role node` mints the token `node/install.sh --token` registers with,
and it is refused on every other route.

Crucially, a guest **redeploys rather than deploys**: `POST /projects/{name}/redeploy`
re-clones the git URL and branch the server recorded for that project. Uploading files and
`POST /git/add` (which name a source) stay admin-only, so a guest can rebuild a project from
its own repo but cannot repoint it at another one or push it arbitrary files.

That is what you hand to a third party — a GitLab/GitHub CI runner, a contractor — so they
can ship their project without holding the keys to the whole server:

```bash
fhcli deploy myapp https://github.com/me/myapp.git       # you, as admin, first
fhcli token-create gitlab-ci --role guest --project myapp   # the token you give away
fhcli token-create ci --role guest -P frontend -P backend   # …or several projects
fhcli token-projects 4 -P frontend                       # re-scope it later, same secret
fhcli tokens                                             # list · fhcli token-revoke ID
fhcli whoami                                             # what am I allowed to do?
```

The runner then only ever needs:

```bash
fhcli redeploy myapp     # or: curl -X POST -H "Authorization: Bearer $TOKEN" \
                         #       https://api.<your-domain>/projects/myapp/redeploy
```

The same is available from the web UI's **Tokens** panel, from the API
(`POST /tokens`, admin only), and on the server:

```bash
sudo -u <user> bin/freeholdy token generate --name "gitlab-ci" --role guest --project myapp
```

Two things worth knowing: a guest token can read its projects' environment **values**, so
treat it as a secret of the same weight as those projects' credentials; and deleting a
project unbinds it from every token that covered it — the token itself keeps working for
whatever else it covers.

---

## Running freeholdy

**Development / foreground:**
```bash
bash build.sh                         # compile bin/freeholdy in the build container
bin/freeholdy serve --host 127.0.0.1 --port 8000
bash build.sh test                    # gofmt + go vet + go test, also in the container
```

**Production (systemd service):**

```bash
sudo nano /etc/systemd/system/freeholdy.service
```

```ini
[Unit]
Description=freeholdy API
After=network.target docker.service nginx.service

[Service]
Type=simple
User=YOUR_USER
WorkingDirectory=/home/YOUR_USER/freeholdy
ExecStart=/home/YOUR_USER/freeholdy/bin/freeholdy serve --host 127.0.0.1 --port 8000
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now freeholdy
sudo journalctl -u freeholdy -f   # watch logs
```

> **Note:** freeholdy must have write access to `/etc/nginx/sites-available` and `/etc/nginx/sites-enabled`, and must be able to run `certbot` and `nginx -s reload` without a password. See the two sections below for the exact setup.

---

## Nginx write permissions for freeholdy

By default, the freeholdy server cannot write nginx configs because `/etc/nginx/sites-available` and `/etc/nginx/sites-enabled` are owned by root.  
Fix this by creating a dedicated group, adding the service user to it, and granting group write access:

```bash
sudo groupadd nginx-managers
sudo usermod -aG nginx-managers freeholdy
sudo chown -R root:nginx-managers /etc/nginx/sites-available /etc/nginx/sites-enabled
sudo chmod -R 775 /etc/nginx/sites-available /etc/nginx/sites-enabled
```

> **Note:** Replace `freeholdy` with the actual system user running the service if it differs (i.e. the `User=` value in your systemd unit). The group membership takes effect on the next login / service restart.

---

## Passwordless sudo for nginx and certbot

freeholdy calls `sudo nginx -t`, `sudo nginx -s reload`, and `sudo certbot certonly` at runtime.  
Without a sudoers rule these commands block waiting for a password, which hangs the API.

Create a drop-in sudoers file that grants exactly those three commands — and nothing else:

```bash
sudo tee /etc/sudoers.d/freeholdy << 'EOF'
# Allow freeholdy to run nginx and certbot without a password prompt
freeholdy ALL=(root) NOPASSWD: /usr/sbin/nginx -t
freeholdy ALL=(root) NOPASSWD: /usr/sbin/nginx -s reload
freeholdy ALL=(root) NOPASSWD: /usr/bin/certbot certonly *
EOF

sudo chmod 0440 /etc/sudoers.d/freeholdy

# Validate — must print "parsed OK"
sudo visudo -c -f /etc/sudoers.d/freeholdy
```

Verify it works as the service user before restarting the service:

```bash
sudo -u freeholdy sudo nginx -t
```

> **Paths:** `/usr/sbin/nginx` and `/usr/bin/certbot` are standard on Debian/Ubuntu.  
> Confirm with `which nginx` and `which certbot` if the validation step fails.

---

## SSL certificate renewal (crontab)

The script in `scripts/cert-manager.sh` handles renewal for `api.your_domain.com` and any other fixed domains (it uses `certbot certonly --nginx`).

Certs for **project** subdomains are issued automatically by freeholdy when a project is created (and on the `/ssl` and `/domain` endpoints). For these, freeholdy deliberately uses `certbot certonly --webroot` rather than `--nginx`: it owns the per-project vhost files, so the `--nginx` plugin must not rewrite them. The ACME HTTP-01 challenge is served from `CERTBOT_WEBROOT` (default `/var/www/certbot`); the generated `nginx_http.conf.j2` / `nginx_ssl.conf.j2` vhosts expose `/.well-known/acme-challenge/` from there, and `install.sh` creates the directory. For a manual setup, create it yourself: `sudo mkdir -p /var/www/certbot/.well-known/acme-challenge`.

```bash
sudo crontab -e
```
```
0 3 * * * /home/YOUR_USER/freeholdy/scripts/cert-manager.sh
```

---

## API usage

All endpoints require `Authorization: Bearer <token>`.

### Interactive docs
```
https://api.your_domain.com/docs
```

### Example workflow (dockerfile mode)

```bash
TOKEN="your_token_here"
BASE="https://api.your_domain.com"

# 1. Deploy the project folder (must contain a Dockerfile that EXPOSEs a port). There is no
#    separate create step — the server auto-creates "myapp" on this first upload, detects the
#    Dockerfile, sets the container port from EXPOSE, provisions nginx + SSL for
#    myapp.your_domain.com, then builds + runs the container. The response carries a ws_path;
#    the build streams over WS /projects/myapp/deploy. (This multipart form is the simple path;
#    fhcli / the web UI use the chunked upload/chunk + upload/complete pair for large folders.)
curl -X POST "$BASE/projects/myapp/upload" \
  -H "Authorization: Bearer $TOKEN" \
  -F "files=@./Dockerfile;filename=Dockerfile" \
  -F "files=@./app.py;filename=app.py"

# 2. Watch the deploy (or just poll status)
curl    "$BASE/projects/myapp/status"     -H "Authorization: Bearer $TOKEN"

# 3. Stop
curl -X POST "$BASE/projects/myapp/stop" -H "Authorization: Bearer $TOKEN"

# Re-deploy (re-upload, or POST /git/add again) to redeploy after changing the code.
```

For a multi-container stack, deploy a folder whose root contains a `docker-compose.yml` (it wins over
a Dockerfile); the project becomes compose-mode and the deploy runs `docker compose up -d` for you
(tear it down with `.../compose/down`). The `fhcli` CLI wraps all of this in one command —
`fhcli deploy NAME PATH-OR-GIT-URL` auto-creates, provisions, and deploys in one step — see
`cli/README.md`.

---

## Backups

Versions (blue/green) protect you from a bad deploy. **Backups** protect you from a lost server: a
backup is one self-contained `.tar` you can take off the box and bring back later — even onto a
fresh machine.

```
myapp-v3-20260830-141922.fhbak.tar
├── manifest.json          project, mode, version, checksums
├── images/                docker save of the version's image(s) — one per service for compose
├── volumes/               a tar of every volume the project owns
├── env/                   the stored .env files
└── project/               the project tree (compose: that version's snapshot)
```

### Restoring is a rollback

Uploading an archive does **not** overwrite anything. It loads the archive's images under the
project's *next* version number and the version shows up in the versions list as **archived** —
so activating a backup is the same rollback you already use, and there is only ever one answer to
"which build is live".

```bash
fhcli backup myapp                       # archive it now (streams the log)
fhcli backups myapp                      # list archives
fhcli backup-download myapp 4 -o out.tar # fetch one
fhcli backup-upload myapp out.tar        # → imported as v7 (archived)

fhcli rollback myapp 7                   # activate it — code + images only
fhcli rollback myapp 7 --restore-data    # …and put its volume data + env back
```

`--restore-data` is opt-in on purpose: a plain rollback swaps code and images and leaves your data
alone. Note that **volumes are captured at backup time**, not at the version's deploy time — docker
keeps no per-version volume state, so backing up an older version pairs that version's image with
today's data.

### Automatic backups

Automatic backups are the operator's policy, so the whole config is **admin-only** — reading it as
well as writing it. Its `--enable` switch is also what lets a guest token back the project up and
restore it; a guest always sees the archive list for its own projects, but never the schedule, the
destination or the retention counts.

Two independent triggers, per project, set with `fhcli backup-config` or in the web UI through the
project card's **backup** button (the freeholdy database's through **backup database** on the main
machine card of the **Nodes** page):

```bash
fhcli backup-config myapp --enable --cron '0 3 * * *' --keep 7   # nightly, keep 7
fhcli backup-config myapp --enable --on-deploy                   # after every successful deploy
fhcli backup-config myapp                                        # show the current settings
```

A cron schedule is armed when you save it and fires at the next matching minute; a window missed
while the server was down is caught up once on the next boot.

### Shipping them off the server

Destinations are declared in freeholdy's own `.env` — **credentials never reach the database, the
API or the web UI**, which store and show only the destination's name.

```bash
# rsync over ssh
BACKUP_TARGET_offsite_TYPE=rsync
BACKUP_TARGET_offsite_HOST=backup.example.com
BACKUP_TARGET_offsite_USER=freeholdy
BACKUP_TARGET_offsite_SSH_KEY=/root/.ssh/backup_ed25519
BACKUP_TARGET_offsite_PATH=/srv/backups

# FTP (TYPE=ftps, or TLS=true, for an encrypted control channel)
BACKUP_TARGET_ftpbox_TYPE=ftp
BACKUP_TARGET_ftpbox_HOST=ftp.example.com
BACKUP_TARGET_ftpbox_USER=someone
BACKUP_TARGET_ftpbox_PASSWORD=secret
BACKUP_TARGET_ftpbox_PATH=/backups
```

Restart freeholdy after editing `.env`, then:

```bash
fhcli backup-targets                     # list what the server can see
fhcli backup-target-test offsite         # check reachability + credentials
fhcli backup-config myapp --target offsite --keep-remote 30
```

`rsync` targets need the `rsync` binary on the server (`apt install rsync`); FTP needs nothing extra.
A destination being down never fails the backup — the local archive is kept and the row reports
`remote: error` with the transport's own message.

**Every [node](#nodes-running-projects-on-other-machines) is a destination too**, named
`node:<name>`, with nothing to declare: the archive travels over the node's agent link into
`{DATA_DIR}/node-backups/` on the node, checked for free space before and by sha256 after.

```bash
fhcli backup myapp --target node:box1                          # one archive, to box1
fhcli backup-config myapp --enable --cron '0 3 * * *' \
      --target node:box1 --keep 3 --keep-remote 14             # 3 here, 14 on box1
```

An archive the node still holds **survives local retention**: once it is pruned here, `fhcli backups`
lists it as held only by `node:box1`, and a restore (`fhcli backup-restore`, or
`rollback --restore-data`) fetches it back and verifies it first. Downloading such an archive needs
it here, so that is refused until a restore brings it back. A node that a backup config still
points at cannot be removed.

### Backing up freeholdy itself

The freeholdy database (projects, versions, env, tokens) is a backup scope of its own, with the same
commands and the same schedule options. It holds every project, token and env value on the box, so
**every route in this scope is admin-only** — a guest token neither sees it in the web UI's scope
picker nor gets a reply from `/backups/database*`:

```bash
fhcli db-backup --upload
fhcli db-backups
fhcli db-backup-config --enable --cron '0 4 * * *' --target offsite --keep 14
fhcli db-backup-download 3 -o freeholdy-db.tar
```

The archive deliberately does **not** include `.env` — that holds your destination credentials.
Restoring is a script rather than an API call, because the server serving the request is the one
holding the database open:

```bash
sudo ./scripts/restore_db.sh freeholdy-db.tar   # stops the service, swaps the file, starts it
```

---

## Nodes: running projects on other machines

A **node** is another machine, such as a VM or an Ubuntu box behind NAT, that runs projects for this server. It runs the small `freeholdy-node` agent and joins this server over **WireGuard**. Each project then runs on the node, while this server keeps the API, the web UI, the database, nginx and the certificates. nginx proxies the project's subdomain through the tunnel to the node.

1. Open UDP **51820** (`WG_PORT`) on this server. `install.sh` / `update.sh` install `wireguard-tools` and open the port in an active `ufw`; a cloud firewall has to be opened by hand.
2. In the web UI, go to **Nodes → ＋ Add node**, which mints a `node` token. Run the command it shows on the new machine:
   ```bash
   curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/node/install.sh \
     | sudo bash -s -- --domain your_domain.com --token <node token>
   ```
3. The node appears as **connected**, with its CPU, RAM and disk. Choose it under **Run on** when you deploy or install a plugin, or pass `fhcli deploy … --node NAME` / `fhcli plugin-add … --node NAME`.

A project stays on the host of its first deploy. Everything else works the same on a node as on this server: redeploys, rollbacks, env, logs, exec, volumes and backups. A node project's archives are assembled here by default; send them to any destination, including a node (`node:<name>` — see [Shipping them off the server](#shipping-them-off-the-server)), so a box at home can hold the backups of a VPS project and the other way round.

What a node machine needs: Ubuntu/Debian with root, outbound UDP to this server's `WG_PORT`, and nothing inbound — `node/install.sh` installs docker and WireGuard itself. Nodes update their agent automatically to match this server's version. See [`node/README.md`](node/README.md) for updating a node by hand, how it reconnects when its IP changes, and the limits.

---

## Subdomains & ports

- **dockerfile mode:** the project is served at `{name}.your_domain.com` (one container, one subdomain).
- **compose mode:** each service that publishes a port gets `{service}.{name}.your_domain.com`.
- Plugins may override the subdomain label via `domain_prefix` (e.g. web UI → `ui.`).
- **Custom domains:** point your own FQDN at a project — or at a single compose service — instead of the auto subdomain:
  ```bash
  curl -X POST "$BASE/projects/myapp/domain" \
    -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -d '{"custom_domain": "app.acme.com"}'        # send {"custom_domain": null} to revert
  # compose service variant: POST /projects/{name}/services/{service}/domain
  ```
  freeholdy rewrites the nginx config and issues a Let's Encrypt cert for the domain. Point its A record
  at this server **first**; if DNS hasn't propagated the component stays HTTP-only (`ssl_enabled: false`)
  and you can POST again later to retry.
- Local container ports are auto-assigned from the `PORT_RANGE_START–PORT_RANGE_END` range (one range for this server and every node) and bound to `127.0.0.1` only — on a node, to its WireGuard address instead; public traffic always goes through nginx on this server.

---

## Project layout

```
freeholdy/
├── cmd/freeholdy/            # the binary: serve · migrate · token
├── cmd/freeholdy-node/       # the node agent binary (runs on a node, see node/)
├── internal/
│   ├── api/                  # HTTP + WebSocket handlers (chi + huma; OpenAPI at /docs)
│   ├── core/                 # provisioning, blue/green deploys, rollback, volumes, backups,
│   │                         #   scheduler, base-domain change, teardown
│   ├── services/             # docker, compose, nginx (+ templates), env, scan, plugin, image,
│   │                         #   backup targets (incl. node:<name>), wg (WireGuard hub)
│   ├── host/                 # one host interface: this machine (Local) or a node (Remote)
│   ├── nodeagent/  nodeapi/  # the agent's server side · node registration/heartbeat
│   ├── db/  models/          # SQLite schema, migrations, row types
│   ├── jobs/  ws/  runner/   # background jobs, WebSocket sessions, exec wrapper (faked in tests)
│   └── testdata/             # parity fixtures captured from the 2.x Python server
├── build.sh                  # builds/tests inside the build container (build/Dockerfile)
├── bin/                      # freeholdy.<version>-<sha> builds; bin/freeholdy -> the running one
├── configure.sh              # Builds ./venv for the fhcli CLI; used by install.sh & update.sh
├── migrate_db.sh             # 2.x → 3.0 transition shim (builds the binary, then migrates)
├── plugins/                  # Built-in plugins (webui, freeholdy-help, nextcloud, postgresql, mongodb, redis, kafka, rabbitmq, …)
├── examples/                 # Deployable sample projects (fhcli deploy) + DEPLOY.md
├── cli/                      # Standalone `fhcli` CLI (Python; own .env; uses ./venv)
├── webui/                    # React control panel (source for the webui plugin)
├── node/                     # node install.sh / update.sh + README
├── scripts/
│   ├── generate_token.py     # 2.x → 3.0 transition shim (forwards to `freeholdy token`)
│   └── cert-manager.sh       # Cron-based cert renewal
├── data/                     # SQLite DB, version snapshots, env files (gitignored)
├── projects/                 # per-project files for both modes (gitignored)
├── nginx_configs/            # Local config backups (gitignored)
├── install.sh                # Installer — auto-detects fresh VPS vs side-by-side
├── .env.example
├── requirements.txt          # the CLI's Python packages
└── README.md
```
