#!/bin/bash
# install.sh — MongoDB plugin setup.
#
# Install wizard plugin (plugin.json "wizard": true, contract in plugins/INSTALL_SH.md):
# the questions are declared in fh_fields, freeholdy shows them as a form (web UI) or
# prompts (fhcli) and runs the pre phase with the answers.
#
#   Phase "pre"  (before docker compose up):
#     Takes the admin user, its password and the WiredTiger cache size. Creates the data
#     folder {DATA_DIR}/mongodb/{project} (or keeps/wipes one left by an earlier install),
#     writes ${PROJECT_DIR}/.env (compose interpolation) and ${PROJECT_DIR}/nginx-stream.json
#     (SNI only; read by freeholdy for nginx).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for mongod, checks that the admin can log in and saves ready-to-paste
#     connection settings to ${PROJECT_DIR}/mongodb-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
HOST="${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
ENV_FILE="${PROJECT_DIR}/.env"
CREDS_FILE="${PROJECT_DIR}/mongodb-credentials"
MONGO_UID=999           # mongodb in the mongo image

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

MONGO_DATA_DIR="${DATA_DIR}/mongodb/${PROJECT_NAME}"
# cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
# than mongodb/{project}-projects, which a project named "{project}-projects" owns.
MONGO_PROJECTS_DIR="${DATA_DIR}/mongodb-projects/${PROJECT_NAME}"

fh_fields() {
    fh_require_sni "a MongoDB server"
    if fh_dir_has_data "$MONGO_DATA_DIR"; then
        fh_field existing_data select "Existing MongoDB data folder" options="keep|wipe" default=keep \
            section="Existing data" \
            help="${MONGO_DATA_DIR} was left by an earlier '${PROJECT_NAME}' install. Kept data still has the admin user and password it was created with: enter those below (nothing is changed in it)"
        fh_field confirm_wipe string "Type the project name to confirm wiping it" required \
            show_if="existing_data=wipe" section="Existing data"
    fi
    local cur_user cur_pass cur_cache blank="blank = auto-generate"
    cur_user="$(fh_env_get MONGO_ADMIN_USER)"
    cur_pass="$(fh_env_get MONGO_ADMIN_PASSWORD)"
    cur_cache="$(fh_env_get MONGO_CACHE_GB)"
    [[ -n "$cur_pass" ]] && blank="blank = keep the current one"
    fh_field admin_user string "Admin user" default="${cur_user:-admin}" required \
        pattern='^[a-z][a-z0-9_-]{0,48}$' help="lowercase letters, digits, '-' and '_', starting with a letter"
    # Restricted so it is safe in a connection URL, .env interpolation and shell quoting.
    fh_field admin_password password "Admin password" pattern='^[A-Za-z0-9._-]{12,}$' \
        help="at least 12 characters: letters, digits, '.', '_' and '-' (${blank})"
    fh_field cache_gb string "Cache size (GB)" default="${cur_cache:-0.5}" required \
        pattern='^[0-9]+([.][0-9]+)?$' \
        help="WiredTiger's cache, like 0.5 or 2 — about half of the RAM you want MongoDB to use (minimum 0.25)"
}
fh_check() {
    local cache
    cache="$(fh_get cache_gb)"
    if [[ -n "$cache" ]] && ! awk -v c="$cache" 'BEGIN { exit !(c >= 0.25) }'; then
        fh_err cache_gb "use at least 0.25"
    fi
    if [[ "$(fh_get existing_data)" == keep && -z "$(fh_get admin_password)" && -z "$(fh_env_get MONGO_ADMIN_PASSWORD)" ]]; then
        fh_err admin_password "enter the admin password the kept data was created with"
    fi
    if [[ "$(fh_get existing_data)" == wipe && "$(fh_get confirm_wipe)" != "$PROJECT_NAME" ]]; then
        fh_err confirm_wipe "type '${PROJECT_NAME}' to confirm"
    fi
}
fh_wizard "$PHASE" "MongoDB" "A MongoDB server at **${HOST}:${SNI_PORT}** (TLS through nginx).
One database and user per app are managed afterwards from the project's **⚙ manage** window."

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    touch "$ENV_FILE"
    mkdir -p "$MONGO_DATA_DIR" "$MONGO_PROJECTS_DIR"

    case "$(fh_get existing_data)" in
        keep) echo "Keeping the existing MongoDB data folder ${MONGO_DATA_DIR} (and its admin user)." ;;
        wipe)
            fh_in_dir "$MONGO_DATA_DIR" 'find /d -mindepth 1 -delete'
            # cmd.sh's credential files belong to the wiped databases too.
            fh_in_dir "$MONGO_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
            echo "Wiped the existing MongoDB data folder ${MONGO_DATA_DIR}." ;;
    esac
    fh_in_dir "$MONGO_DATA_DIR" "chown ${MONGO_UID}:${MONGO_UID} /d"
    fh_in_dir "$MONGO_PROJECTS_DIR" "chown ${MONGO_UID}:${MONGO_UID} /d && chmod 700 /d"

    ADMIN_USER="$(fh_get admin_user)"
    ADMIN_PASSWORD="$(fh_get admin_password)"
    if [[ -z "$ADMIN_PASSWORD" ]]; then
        ADMIN_PASSWORD="$(fh_env_get MONGO_ADMIN_PASSWORD)"
        ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(fh_gen_pass)}"
    fi
    chmod 755 "${PROJECT_DIR}/cmd.sh"

    fh_env_set BASE_DOMAIN "$BASE_DOMAIN"
    fh_env_set MONGO_ADMIN_USER "$ADMIN_USER"
    fh_env_set MONGO_ADMIN_PASSWORD "$ADMIN_PASSWORD"
    fh_env_set MONGO_CACHE_GB "$(fh_get cache_gb)"
    fh_env_set MONGO_DATA_DIR "$MONGO_DATA_DIR"
    fh_env_set MONGO_PROJECTS_DIR "$MONGO_PROJECTS_DIR"
    fh_env_set MONGO_HOST "$HOST"
    fh_env_set MONGO_PORT "$SNI_PORT"
    chmod 600 "$ENV_FILE"

    fh_sni_stream

    echo "Configured: admin user '${ADMIN_USER}', cache $(fh_get cache_gb) GB."
    echo "  Address: mongodb://${ADMIN_USER}:…@${HOST}:${SNI_PORT}/?tls=true&directConnection=true&authSource=admin"
    echo "Data folder: ${MONGO_DATA_DIR}"
    echo "App databases: web UI → manage, or fhcli cmd ${PROJECT_NAME} databases.create name=myapp"
    echo "Connection settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

ADMIN_USER="$(fh_env_get MONGO_ADMIN_USER)"
ADMIN_PASSWORD="$(fh_env_get MONGO_ADMIN_PASSWORD)"
PORT="$(fh_env_get MONGO_PORT)"; PORT="${PORT:-$SNI_PORT}"
CONTAINER="freeholdy_${PROJECT_NAME}_mongo"

# compose up is still running when this thread starts — early failures are normal. On a
# fresh folder the image first runs a temporary mongod (no auth) to create the admin, so
# "ready" means the admin can log in, not just a ping.
_ping() { grep -q 1 <<< "$(docker exec "$CONTAINER" mongosh --quiet --eval 'db.runCommand({ping: 1}).ok' 2>/dev/null)"; }
_admin_ok() {
    docker exec "$CONTAINER" mongosh --quiet mongodb://localhost:27017/admin --eval \
        'db.auth(process.env.MONGO_INITDB_ROOT_USERNAME, process.env.MONGO_INITDB_ROOT_PASSWORD)' >/dev/null 2>&1
}
echo "mongodb: waiting for mongod…"
MAX_WAIT=180
WAITED=0
until _admin_ok; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        if _ping; then
            # A kept data folder has the admin it was created with.
            echo "mongodb: the admin '${ADMIN_USER}' cannot log in. The kept data folder was created with" >&2
            echo "other credentials: re-add the plugin with those, or wipe the folder." >&2
        else
            echo "mongodb: not ready after ${MAX_WAIT}s. Check: docker logs ${CONTAINER}" >&2
        fi
        exit 1
    fi
    sleep 3
    WAITED=$(( WAITED + 3 ))
done
echo "mongodb: ready after ${WAITED}s, admin '${ADMIN_USER}' can log in"

URL="mongodb://${ADMIN_USER}:${ADMIN_PASSWORD}@${HOST}:${PORT}/?tls=true&directConnection=true&authSource=admin"
{
    echo "# MongoDB connection details — generated by the mongodb plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "HOST=${HOST}"
    echo "PORT=${PORT}"
    echo "USER=${ADMIN_USER}"
    echo "PASSWORD=${ADMIN_PASSWORD}"
    echo "URL=${URL}"
    echo "DATA_DIR=${MONGO_DATA_DIR}"
    echo ""
    echo "# TLS uses the Let's Encrypt certificate (nginx terminates it), so it works once DNS"
    echo "# for ${HOST} points at this server — no CA file needed. directConnection=true is"
    echo "# required: this is a single server, not a replica set."
    echo "#   mongosh '${URL}'"
    echo ""
    echo "# Inside the container:"
    echo "#   docker exec -it ${CONTAINER} mongosh -u ${ADMIN_USER} -p --authenticationDatabase admin"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "mongodb: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  MongoDB plugin setup complete  ━━━"
echo "mongosh 'mongodb://${ADMIN_USER}:…@${HOST}:${PORT}/?tls=true&directConnection=true&authSource=admin'"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${MONGO_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One database + user per app (credentials land in /home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} databases.create name=myapp   # also: databases.list, databases.remove"
exit 0
