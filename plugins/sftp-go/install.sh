#!/bin/bash
# install.sh — sftp-go plugin setup (user plugin, interactive).
#
# Two-phase compose contract:
#
#   Phase "pre"  (before docker compose up; install wizard, see plugins/INSTALL_SH.md):
#     Takes an admin username, admin password, a storage folder, and the public SFTP
#     port (declared in fh_fields, answered in the web UI form / fhcli prompts), then
#     persists them to ${PROJECT_DIR}/.env for docker compose substitution. The folder
#     lands in .env as DATA_DIR (the compose file's name for it), which is why the shell
#     variable here is STORAGE_DIR: freeholdy's own DATA_DIR is in the environment too.
#
#   Phase "post" (background thread, after docker compose up — NOT interactive):
#     Waits for the REST API, creates a matching SFTPGo file user (home /srv/data), and
#     writes credentials to ${PROJECT_DIR}/CREDENTIALS.txt (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR                 — this plugin's source directory
#   PROJECT_DIR                — compose project directory (contains .env, compose files)
#   PROJECT_NAME               — project name
#   PROJECTS_DIR               — absolute path to freeholdy's unified projects/ directory
#   BASE_DOMAIN                — e.g. "your_domain.com"
#   SERVICE_SFTPGO_LOCAL_PORT  — loopback port allocated for nginx → WebClient (post phase)

set -euo pipefail

PHASE="${1:-pre}"

# 24 hex chars. (Not a `tr </dev/urandom | head` pipe: under pipefail that dies with
# SIGPIPE and `set -e` kills the install.)
_gen_pass() {
    openssl rand -hex 12
}

# Idempotently set KEY=VALUE in ${PROJECT_DIR}/.env (drop any prior line first).
_set_env() {
    local key="$1" value="$2" env_file="${PROJECT_DIR}/.env"
    touch "$env_file"
    grep -v "^${key}=" "$env_file" > "${env_file}.tmp" || true
    mv "${env_file}.tmp" "$env_file"
    printf '%s=%s\n' "$key" "$value" >> "$env_file"
}

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

fh_fields() {
    fh_field admin_user string "Admin username" default=admin required \
        pattern='^[A-Za-z0-9._-]+$' help="letters, digits and . _ -"
    fh_field admin_password password "Admin password" help="blank = auto-generate"
    fh_field storage_dir string "Folder to store files" required pattern='^/' \
        help="an absolute path on the server; created if missing"
    fh_field sftp_port int "Public SFTP port" default=2022 required help="1024-65535, not in use"
}
fh_check() {
    local dir port msg
    dir="$(fh_get storage_dir)"
    mkdir -p "$dir" 2>/dev/null || fh_err storage_dir "could not create '${dir}' — pick another path"
    port="$(fh_get sftp_port)"
    if ! msg="$(fh_port_number_problem "$port")"; then
        fh_err sftp_port "$msg"
    elif fh_tcp_listening "$port"; then
        fh_err sftp_port "port ${port} is already in use — pick another"
    fi
}
fh_wizard "$PHASE" "sftp-go" "An SFTP server with a web client at **https://sftpgo.${PROJECT_NAME}.${BASE_DOMAIN}**,
storing files in a folder on the server. The SFTP port must be open in the firewall."

# ── Pre phase ────────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    ADMIN_USER="$(fh_get admin_user)"
    ADMIN_PASS="$(fh_get admin_password)"
    if [[ -z "$ADMIN_PASS" ]]; then
        ADMIN_PASS="$(_gen_pass)"
        echo "Generated an admin password (saved to CREDENTIALS.txt after the install)."
    fi
    STORAGE_DIR="$(fh_get storage_dir)"
    SFTP_PORT="$(fh_get sftp_port)"

    _set_env SFTPGO_ADMIN_USER "$ADMIN_USER"
    _set_env SFTPGO_ADMIN_PASS "$ADMIN_PASS"
    _set_env DATA_DIR "$STORAGE_DIR"
    _set_env SFTP_PORT "$SFTP_PORT"

    echo ""
    echo "sftp-go configured:"
    echo "  Admin user: ${ADMIN_USER}"
    echo "  Password:   ********"
    echo "  Folder:     ${STORAGE_DIR}"
    echo "  SFTP port:  ${SFTP_PORT}"
    exit 0
fi

# ── Post phase (background, non-interactive) ─────────────────────────────────────

# Load the values the pre phase wrote.
# shellcheck source=/dev/null
set -a; source "${PROJECT_DIR}/.env"; set +a

LOCAL_PORT="${SERVICE_SFTPGO_LOCAL_PORT}"
API="http://127.0.0.1:${LOCAL_PORT}/api/v2"
SFTP_USER="${SFTPGO_ADMIN_USER}"
CREDS_FILE="${PROJECT_DIR}/CREDENTIALS.txt"

# Wait for REST API (up to 120 s — image pull + container start can be slow).
echo "sftp-go: waiting for REST API on port ${LOCAL_PORT}…"
MAX_WAIT=120
WAITED=0
until curl -sf "${API}/version" >/dev/null 2>&1; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        echo "sftp-go: API did not become ready after ${MAX_WAIT}s. Check: docker logs freeholdy_${PROJECT_NAME}_sftpgo" >&2
        exit 1
    fi
    sleep 2
    WAITED=$(( WAITED + 2 ))
done
echo "sftp-go: REST API ready after ${WAITED}s"

# Obtain JWT with the admin credentials.
TOKEN_RESPONSE=$(curl -sf -X GET "${API}/token" \
    -u "${SFTPGO_ADMIN_USER}:${SFTPGO_ADMIN_PASS}" \
    -H "Content-Type: application/json")
JWT=$(echo "$TOKEN_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin)['access_token'])")
if [[ -z "$JWT" ]]; then
    echo "sftp-go: failed to obtain JWT — check admin credentials in ${PROJECT_DIR}/.env" >&2
    exit 1
fi

AUTH="Authorization: Bearer ${JWT}"

# Create the file user (same creds as admin, home /srv/data) — skip if it already exists.
HTTP_STATUS=$(curl -s -o /dev/null -w "%{http_code}" \
    -H "$AUTH" "${API}/users/${SFTP_USER}")

if [[ "$HTTP_STATUS" == "200" ]]; then
    echo "sftp-go: user '${SFTP_USER}' already exists — skipping creation"
else
    USER_PAYLOAD=$(SFTP_USER="$SFTP_USER" SFTPGO_ADMIN_PASS="$SFTPGO_ADMIN_PASS" python3 -c "
import json, os
print(json.dumps({
    'username':    os.environ['SFTP_USER'],
    'password':    os.environ['SFTPGO_ADMIN_PASS'],
    'home_dir':    '/srv/data',
    'status':      1,
    'permissions': {'/': ['*']}
}))
")
    curl -sf -X POST "${API}/users" \
        -H "$AUTH" \
        -H "Content-Type: application/json" \
        -d "$USER_PAYLOAD" >/dev/null
    echo "sftp-go: user '${SFTP_USER}' created with home /srv/data"
fi

# Save credentials alongside the project (per-instance, not a global file).
cat > "$CREDS_FILE" << CREDS
# sftp-go credentials — generated by the sftp-go plugin install.sh
# Keep this file secret.

ADMIN_USER=${SFTPGO_ADMIN_USER}
ADMIN_PASS=${SFTPGO_ADMIN_PASS}

SFTP_HOST=${BASE_DOMAIN}
SFTP_PORT=${SFTP_PORT}
SFTP_USER=${SFTP_USER}
SFTP_PASS=${SFTPGO_ADMIN_PASS}
CREDS
chmod 600 "$CREDS_FILE"
echo "sftp-go: credentials saved to ${CREDS_FILE}"

echo ""
echo "━━━  sftp-go setup complete  ━━━"
echo "  Admin:     https://sftpgo.${PROJECT_NAME}.${BASE_DOMAIN}/web/admin   (user: ${SFTPGO_ADMIN_USER})"
echo "  WebClient: https://sftpgo.${PROJECT_NAME}.${BASE_DOMAIN}/web/client  (user: ${SFTP_USER})"
echo "  SFTP:      ${BASE_DOMAIN}:${SFTP_PORT}  (user: ${SFTP_USER})"
echo "  Files dir: ${DATA_DIR}  →  /srv/data"
echo "  Credentials: ${CREDS_FILE}"
