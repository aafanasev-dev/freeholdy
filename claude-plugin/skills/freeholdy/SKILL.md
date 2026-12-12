---
name: freeholdy
description: What the freeholdy server is and how its pieces fit together (projects, deploy modes, subdomains, versions, env, volumes, backups, plugins, nodes, tokens), plus which freeholdy skill handles which task. Load this first when the user mentions freeholdy, fhcli, their server or self-hosting, or asks to put an app "online", "on the server" or "in production".
---

# freeholdy: the mental model

freeholdy is a self-hosted Docker PaaS. One **main server** runs the API, nginx and Let's Encrypt. It turns uploaded code into containers, each served at `https://<name>.<base-domain>`. You drive it through **`fhcli`**, which is already configured on this machine. Never call the HTTP API yourself, and never read or print the token in `fhcli`'s `.env`.

Start with `fhcli whoami`:
- An **admin** token can do everything.
- A **guest** token is bound to a few projects. It can redeploy them from their stored git origin, restart them, read logs and status, manage env, list versions, roll back, and (when an admin enabled it) back up and restore. It cannot upload code, add plugins or see other projects.

A 403 means the token's role does not allow the action. Tell the user instead of looking for a workaround.

## Projects

- A **project** is one app with a DNS-safe name (`^[a-z0-9][a-z0-9-]*[a-z0-9]$`). There is no create step: the first deploy creates it, and later deploys redeploy it.
- **The deploy mode is detected from the project root:**
  - a `docker-compose.yml` (also `compose.yaml`/`compose.yml`) selects **compose** mode, and wins over a Dockerfile;
  - otherwise a `Dockerfile` selects **dockerfile** mode;
  - with neither, the upload is a plain file sync and nothing runs.

  Switching an existing project to the other mode is refused: remove it and deploy again.
- **Dockerfile mode:**
  - The port comes from `EXPOSE`, and the app gets `https://<name>.<domain>`.
  - **No `EXPOSE` = a headless project**, such as a bot or a worker: it gets no URL, and outbound internet works as usual.
- **Compose mode:** every service that publishes a TCP port gets `https://<service>.<name>.<domain>`. Services without a TCP port are internal.
- **Ports:** containers bind only to loopback, nginx is the only public entry, and SSL is issued automatically. WebSocket support is detected from the code and switched on in nginx.
- **Versions (blue/green):** every deploy builds a new version **while the old one keeps serving**, so a failed build never takes the site down. Earlier versions are kept for `rollback`. Compose switches over in a few seconds of `down`/`up`.
- **Env vars** are stored per project (and per compose service). `env-set` only saves them, so they apply on the next container start: run `fhcli restart`. `deploy --env FILE` stores them before the first start.
- **Data** lives in named volumes `<project>_<key>`, which every new version reuses. Data written only to a container's filesystem is lost on the next deploy. `fhcli projects` warns about this ("⚠ data").
- **Backups** are archives of images + volumes + env + files. They live on the server, can be copied to nodes or remote targets, and can be scheduled.
- **Plugins** are ready-made projects: databases (PostgreSQL, Redis, MongoDB, ClickHouse, Cassandra), brokers (Kafka, RabbitMQ), Nextcloud, mail, VPN, sftp, Jitsi and more. Many offer **commands** (`fhcli commands`/`fhcli cmd`) to create databases and users and to read their credentials.
- **Nodes** are other machines joined over WireGuard. A project is placed on a node at creation with `--node NAME`.

## Which skill for what

| Task | Skill |
|---|---|
| Ship the app in this repo, redeploy, deploy a git repo or docker image, fix a failed build | `freeholdy:deploy` |
| Logs, job status, env vars, restart, exec a command, versions and rollback, volumes, custom domain, SSL, stop or remove | `freeholdy:operate` |
| The app needs PostgreSQL, Redis, MongoDB, Kafka, …: install it and wire the credentials into the app | `freeholdy:services` |
| Back up, restore, automatic schedules, deploy a copy from a backup | `freeholdy:backup` |
| Tokens for CI or a teammate, nodes, the server's base domain, server updates | `freeholdy:admin` |

## Working rules

- Run `fhcli` commands without a terminal in mind. Pass `-y` only after the user agreed to a destructive action. Prefer `--json` output where it exists (`projects`, `cmd`).
- Long operations (`deploy`, `restart`, `rollback`, `backup`, `plugin-add`) stream their log until the job ends, and they can take minutes. Use a long Bash timeout, or `--no-follow` and then `fhcli status NAME` (`fhcli compose-status NAME` for compose).
- **Destructive** (always ask first and name the project): `remove` (deletes volumes by default), `rollback`, `volume-upload`, `backup-restore`, `backup-delete`, `env-clear`, `env-set` (replaces the whole file), `compose-down`, `stop` on something live.
- Never write tokens or service passwords into files that get committed. Never echo them back unless the user asks.
