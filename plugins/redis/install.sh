#!/bin/bash
# install.sh — Redis plugin setup.
#
# Install wizard plugin (plugin.json "wizard": true, contract in plugins/INSTALL_SH.md):
# the questions are declared in fh_fields, freeholdy shows them as a form (web UI) or
# prompts (fhcli) and runs the pre phase with the answers.
#
#   Phase "pre"  (before docker compose up):
#     Takes the admin password, the memory limit and the persistence mode. Creates the data
#     folder {DATA_DIR}/redis/{project} (or keeps/wipes one left by an earlier install),
#     writes ${PROJECT_DIR}/.env (compose interpolation) and ${PROJECT_DIR}/nginx-stream.json
#     (SNI only; read by freeholdy for nginx).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for the server and saves ready-to-paste connection settings to
#     ${PROJECT_DIR}/redis-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
HOST="${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
ENV_FILE="${PROJECT_DIR}/.env"
CREDS_FILE="${PROJECT_DIR}/redis-credentials"
REDIS_UID=999           # redis in the redis image

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

REDIS_DATA_DIR="${DATA_DIR}/redis/${PROJECT_NAME}"
# cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
# than redis/{project}-projects, which a project named "{project}-projects" owns.
REDIS_PROJECTS_DIR="${DATA_DIR}/redis-projects/${PROJECT_NAME}"

fh_fields() {
    fh_require_sni "a Redis server"
    if fh_dir_has_data "$REDIS_DATA_DIR"; then
        fh_field existing_data select "Existing Redis data folder" options="keep|wipe" default=keep \
            section="Existing data" \
            help="${REDIS_DATA_DIR} was left by an earlier '${PROJECT_NAME}' install: keep its keys and app users, or wipe it"
        fh_field confirm_wipe string "Type the project name to confirm wiping it" required \
            show_if="existing_data=wipe" section="Existing data"
    fi
    local cur_pass cur_mem cur_persist blank="blank = auto-generate"
    cur_pass="$(fh_env_get REDIS_PASSWORD)"
    cur_mem="$(fh_env_get REDIS_MAXMEMORY)"
    cur_persist="$(fh_env_get REDIS_PERSISTENCE)"
    [[ -n "$cur_pass" ]] && blank="blank = keep the current one"
    # Restricted so it is safe in the ACL file, the URL, .env interpolation and shell quoting.
    fh_field admin_password password "Admin password" pattern='^[A-Za-z0-9._-]{12,}$' \
        help="the 'default' user's password; at least 12 characters: letters, digits, '.', '_' and '-' (${blank})"
    fh_field maxmemory string "Memory limit" default="${cur_mem:-256mb}" required \
        pattern='^[1-9][0-9]*(kb|mb|gb)$' \
        help="like 256mb or 2gb; writes are refused once the data reaches it (nothing is evicted)"
    fh_field persistence select "Persistence" options="aof|rdb" default="${cur_persist:-aof}" \
        help="aof: every write is logged, at most a second is lost on a crash; rdb: periodic snapshots, minutes can be lost but it is lighter"
}
fh_check() {
    if [[ "$(fh_get existing_data)" == wipe && "$(fh_get confirm_wipe)" != "$PROJECT_NAME" ]]; then
        fh_err confirm_wipe "type '${PROJECT_NAME}' to confirm"
    fi
}
fh_wizard "$PHASE" "Redis" "A Redis server at **${HOST}:${SNI_PORT}** (TLS through nginx, \`rediss://\`).
Further users, one per app, are managed afterwards from the project's **⚙ manage** window."

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    touch "$ENV_FILE"
    mkdir -p "$REDIS_DATA_DIR" "$REDIS_PROJECTS_DIR"

    case "$(fh_get existing_data)" in
        keep) echo "Keeping the existing Redis data folder ${REDIS_DATA_DIR}." ;;
        wipe)
            fh_in_dir "$REDIS_DATA_DIR" 'find /d -mindepth 1 -delete'
            # cmd.sh's credential files belong to the wiped users too.
            fh_in_dir "$REDIS_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
            echo "Wiped the existing Redis data folder ${REDIS_DATA_DIR}." ;;
    esac
    fh_in_dir "$REDIS_DATA_DIR" "chown ${REDIS_UID}:${REDIS_UID} /d"
    fh_in_dir "$REDIS_PROJECTS_DIR" "chown ${REDIS_UID}:${REDIS_UID} /d && chmod 700 /d"

    PASSWORD="$(fh_get admin_password)"
    if [[ -z "$PASSWORD" ]]; then
        PASSWORD="$(fh_env_get REDIS_PASSWORD)"
        PASSWORD="${PASSWORD:-$(fh_gen_pass)}"
    fi
    chmod 755 "${PROJECT_DIR}/cmd.sh" "${PROJECT_DIR}/start.sh"

    fh_env_set BASE_DOMAIN "$BASE_DOMAIN"
    fh_env_set REDIS_PASSWORD "$PASSWORD"
    fh_env_set REDIS_MAXMEMORY "$(fh_get maxmemory)"
    fh_env_set REDIS_PERSISTENCE "$(fh_get persistence)"
    fh_env_set REDIS_DATA_DIR "$REDIS_DATA_DIR"
    fh_env_set REDIS_PROJECTS_DIR "$REDIS_PROJECTS_DIR"
    fh_env_set REDIS_HOST "$HOST"
    fh_env_set REDIS_PORT "$SNI_PORT"
    chmod 600 "$ENV_FILE"

    fh_sni_stream

    echo "Configured: memory limit $(fh_get maxmemory), persistence $(fh_get persistence)."
    echo "  Address: rediss://default:…@${HOST}:${SNI_PORT}"
    echo "Data folder: ${REDIS_DATA_DIR}"
    echo "App users: web UI → manage, or fhcli cmd ${PROJECT_NAME} users.add name=myapp"
    echo "Connection settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

PASSWORD="$(fh_env_get REDIS_PASSWORD)"
PORT="$(fh_env_get REDIS_PORT)"; PORT="${PORT:-$SNI_PORT}"
CONTAINER="freeholdy_${PROJECT_NAME}_redis"

# compose up is still running when this thread starts — early failures are normal.
echo "redis: waiting for the server…"
MAX_WAIT=120
WAITED=0
until [[ "$(docker exec "$CONTAINER" redis-cli --no-auth-warning ping 2>/dev/null)" == PONG ]]; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        echo "redis: not ready after ${MAX_WAIT}s. Check: docker logs ${CONTAINER}" >&2
        exit 1
    fi
    sleep 2
    WAITED=$(( WAITED + 2 ))
done
echo "redis: ready after ${WAITED}s"

{
    echo "# Redis connection details — generated by the redis plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "HOST=${HOST}"
    echo "PORT=${PORT}"
    echo "USER=default"
    echo "PASSWORD=${PASSWORD}"
    echo "URL=rediss://default:${PASSWORD}@${HOST}:${PORT}"
    echo "DATA_DIR=${REDIS_DATA_DIR}"
    echo ""
    echo "# TLS uses the Let's Encrypt certificate (nginx terminates it), so it works once DNS"
    echo "# for ${HOST} points at this server — no CA file needed."
    echo "#   redis-cli --tls --sni ${HOST} -h ${HOST} -p ${PORT} --user default --pass '${PASSWORD}' ping"
    echo ""
    echo "# Inside the container (already authenticated):"
    echo "#   docker exec -it ${CONTAINER} redis-cli"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "redis: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  Redis plugin setup complete  ━━━"
echo "redis-cli --tls --sni ${HOST} -h ${HOST} -p ${PORT} --user default --pass … ping"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${REDIS_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One user per app, limited to keys and channels prefixed '<name>:' (credentials land in"
echo "/home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} users.add name=myapp      # also: users.list, users.remove"
exit 0
