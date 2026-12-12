#!/usr/bin/env bash
# SessionStart hook of the freeholdy Claude Code plugin: a short, offline reminder of what
# freeholdy is and which skill to load for what. It never reads or prints the token.

domain="${BASE_DOMAIN:-}"
fhcli="$(command -v fhcli 2>/dev/null || true)"
if [[ -n "$fhcli" && -z "$domain" ]]; then
    real="$(readlink -f "$fhcli" 2>/dev/null || echo "$fhcli")"
    env_file="$(dirname "$real")/.env"
    [[ -r "$env_file" ]] && domain="$(sed -n 's/^BASE_DOMAIN=//p' "$env_file" | tail -n1 | tr -d "\"' \r")"
fi

if [[ -z "$fhcli" ]]; then
    cat <<'TXT'
[freeholdy plugin] The freeholdy skills are installed, but the `fhcli` command is not on PATH, so they cannot reach a server. Install the client with the one-liner from the freeholdy web UI (Access → "AI Client"), or add ~/.local/bin to PATH.
TXT
    exit 0
fi

server="${domain:+ at https://api.${domain} (apps are served as https://<name>.${domain})}"
cat <<TXT
[freeholdy plugin] This machine is connected to a freeholdy server${server}: a self-hosted Docker PaaS. It turns a folder or git repo with a Dockerfile or docker-compose.yml into a running app with its own HTTPS subdomain, and hosts ready-made services (PostgreSQL, Redis, MongoDB, Kafka, RabbitMQ, ClickHouse, Cassandra, Nextcloud, mail, VPN…) as "plugins".
Drive it only through the \`fhcli\` command (\`fhcli --help\`; \`fhcli whoami\` shows what the token may do).
Capabilities: deploy (folder, git, docker image), blue/green versions + rollback, logs, env vars, exec, volumes, backups and restores, databases/users from plugins, custom domains, remote nodes.
Load the matching freeholdy skill before acting:
- freeholdy:freeholdy: concepts, and a map of everything below
- freeholdy:deploy: ship the current app, redeploy, fix a failed build
- freeholdy:operate: logs, status, env vars, restart, exec, versions/rollback, volumes, domains, remove
- freeholdy:services: add a database/cache/broker from a plugin and wire its credentials into the app
- freeholdy:backup: back up, restore, schedules, deploy a new project from a backup
- freeholdy:admin: tokens (CI/guest), nodes, base domain, server updates
Rules: never print or commit the API token or service passwords; ask the user before anything destructive (remove, rollback, volume-upload, backup-restore, backup-delete, env-clear).
TXT
