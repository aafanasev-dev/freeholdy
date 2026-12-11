#!/bin/bash
# install.sh — Cassandra plugin setup.
#
# Install wizard plugin (plugin.json "wizard": true, contract in plugins/INSTALL_SH.md):
# the questions are declared in fh_fields, freeholdy shows them as a form (web UI) or
# prompts (fhcli) and runs the pre phase with the answers.
#
#   Phase "pre"  (before docker compose up):
#     Takes the admin role, its password and the JVM heap. Creates the data folder
#     {DATA_DIR}/cassandra/{project} (or keeps/wipes one left by an earlier install),
#     writes ${PROJECT_DIR}/.env (compose interpolation) and ${PROJECT_DIR}/nginx-stream.json
#     (SNI only; read by freeholdy for nginx).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for CQL. On a fresh node it logs in as the built-in cassandra/cassandra,
#     creates the admin role and disables `cassandra`; on a kept one it checks the admin can
#     log in. Saves ready-to-paste connection settings to
#     ${PROJECT_DIR}/cassandra-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
HOST="${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
ENV_FILE="${PROJECT_DIR}/.env"
CREDS_FILE="${PROJECT_DIR}/cassandra-credentials"
CASSANDRA_UID=999       # cassandra in the cassandra image

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

CASSANDRA_DATA_DIR="${DATA_DIR}/cassandra/${PROJECT_NAME}"
# cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
# than cassandra/{project}-projects, which a project named "{project}-projects" owns.
CASSANDRA_PROJECTS_DIR="${DATA_DIR}/cassandra-projects/${PROJECT_NAME}"

fh_fields() {
    fh_require_sni "a Cassandra node"
    if fh_dir_has_data "$CASSANDRA_DATA_DIR"; then
        fh_field existing_data select "Existing Cassandra data folder" options="keep|wipe" default=keep \
            section="Existing data" \
            help="${CASSANDRA_DATA_DIR} was left by an earlier '${PROJECT_NAME}' install. Kept data still has the admin role and password it was created with: enter those below (nothing is changed in it)"
        fh_field confirm_wipe string "Type the project name to confirm wiping it" required \
            show_if="existing_data=wipe" section="Existing data"
    fi
    local cur_user cur_pass cur_heap blank="blank = auto-generate"
    cur_user="$(fh_env_get CASSANDRA_ADMIN_USER)"
    cur_pass="$(fh_env_get CASSANDRA_ADMIN_PASSWORD)"
    cur_heap="$(fh_env_get CASSANDRA_HEAP)"
    [[ -n "$cur_pass" ]] && blank="blank = keep the current one"
    fh_field admin_user string "Admin role" default="${cur_user:-admin}" required \
        pattern='^[a-z][a-z0-9_]{0,47}$' help="lowercase letters, digits and '_', starting with a letter"
    # Restricted so it is safe in CQL string literals, .env interpolation and shell quoting.
    fh_field admin_password password "Admin password" pattern='^[A-Za-z0-9._-]{12,}$' \
        help="at least 12 characters: letters, digits, '.', '_' and '-' (${blank})"
    fh_field heap string "JVM heap size" default="${cur_heap:-1G}" required \
        pattern='^[1-9][0-9]*[MG]$' \
        help="like 1G or 2G; the node uses about twice this in RAM, so 1G needs a machine with 2 GB free"
}
fh_check() {
    [[ "$(fh_get admin_user)" != cassandra ]] || fh_err admin_user "'cassandra' is the built-in role this install disables"
    if [[ "$(fh_get existing_data)" == keep && -z "$(fh_get admin_password)" && -z "$(fh_env_get CASSANDRA_ADMIN_PASSWORD)" ]]; then
        fh_err admin_password "enter the admin password the kept data was created with"
    fi
    if [[ "$(fh_get existing_data)" == wipe && "$(fh_get confirm_wipe)" != "$PROJECT_NAME" ]]; then
        fh_err confirm_wipe "type '${PROJECT_NAME}' to confirm"
    fi
}
fh_wizard "$PHASE" "Cassandra" "A single Cassandra node at **${HOST}:${SNI_PORT}** (CQL over TLS through nginx).
One keyspace and role per app are managed afterwards from the project's **⚙ manage** window.
It needs about **2 GB of RAM** with the default heap."

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    touch "$ENV_FILE"
    mkdir -p "$CASSANDRA_DATA_DIR" "$CASSANDRA_PROJECTS_DIR"

    case "$(fh_get existing_data)" in
        keep) echo "Keeping the existing Cassandra data folder ${CASSANDRA_DATA_DIR} (and its admin role)." ;;
        wipe)
            fh_in_dir "$CASSANDRA_DATA_DIR" 'find /d -mindepth 1 -delete'
            # cmd.sh's credential files belong to the wiped keyspaces too.
            fh_in_dir "$CASSANDRA_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
            echo "Wiped the existing Cassandra data folder ${CASSANDRA_DATA_DIR}." ;;
    esac
    fh_in_dir "$CASSANDRA_DATA_DIR" "chown ${CASSANDRA_UID}:${CASSANDRA_UID} /d"
    fh_in_dir "$CASSANDRA_PROJECTS_DIR" "chown ${CASSANDRA_UID}:${CASSANDRA_UID} /d && chmod 700 /d"

    ADMIN_USER="$(fh_get admin_user)"
    ADMIN_PASSWORD="$(fh_get admin_password)"
    if [[ -z "$ADMIN_PASSWORD" ]]; then
        ADMIN_PASSWORD="$(fh_env_get CASSANDRA_ADMIN_PASSWORD)"
        ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(fh_gen_pass)}"
    fi
    HEAP="$(fh_get heap)"
    # Young generation: a fifth of the heap (cassandra-env.sh wants both or neither).
    case "$HEAP" in
        *G) HEAP_NEW="$(( ${HEAP%G} * 1024 / 5 ))M" ;;
        *M) HEAP_NEW="$(( ${HEAP%M} / 5 ))M" ;;
    esac
    chmod 755 "${PROJECT_DIR}/cmd.sh"

    fh_env_set BASE_DOMAIN "$BASE_DOMAIN"
    fh_env_set CASSANDRA_ADMIN_USER "$ADMIN_USER"
    fh_env_set CASSANDRA_ADMIN_PASSWORD "$ADMIN_PASSWORD"
    fh_env_set CASSANDRA_HEAP "$HEAP"
    fh_env_set CASSANDRA_HEAP_NEW "$HEAP_NEW"
    fh_env_set CASSANDRA_DATA_DIR "$CASSANDRA_DATA_DIR"
    fh_env_set CASSANDRA_PROJECTS_DIR "$CASSANDRA_PROJECTS_DIR"
    fh_env_set CASSANDRA_HOST "$HOST"
    fh_env_set CASSANDRA_PORT "$SNI_PORT"
    chmod 600 "$ENV_FILE"

    fh_sni_stream

    echo "Configured: admin role '${ADMIN_USER}', heap ${HEAP}."
    echo "  Address: ${HOST}:${SNI_PORT} (CQL over TLS, send the hostname as SNI)"
    echo "Data folder: ${CASSANDRA_DATA_DIR}"
    echo "The node takes a minute or two to start."
    echo "App keyspaces: web UI → manage, or fhcli cmd ${PROJECT_NAME} databases.create name=myapp"
    echo "Connection settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

ADMIN_USER="$(fh_env_get CASSANDRA_ADMIN_USER)"
ADMIN_PASSWORD="$(fh_env_get CASSANDRA_ADMIN_PASSWORD)"
PORT="$(fh_env_get CASSANDRA_PORT)"; PORT="${PORT:-$SNI_PORT}"
CONTAINER="freeholdy_${PROJECT_NAME}_cassandra"

# _cql USER PASSWORD CQL — cqlsh inside the container; quiet, exit status only matters.
_cql() {
    docker exec "$CONTAINER" cqlsh --no-color -u "$1" -p "$2" -e "$3" 127.0.0.1 2>/dev/null
}

# compose up is still running when this thread starts, and a fresh node takes a minute or
# two (it also creates the built-in role a few seconds after CQL opens).
echo "cassandra: waiting for CQL…"
MAX_WAIT=420
WAITED=0
STATE=""
until [[ -n "$STATE" ]]; do
    if _cql "$ADMIN_USER" "$ADMIN_PASSWORD" 'SELECT now() FROM system.local' >/dev/null; then
        STATE="admin"
    elif _cql cassandra cassandra 'SELECT now() FROM system.local' >/dev/null; then
        STATE="fresh"
    elif [[ $WAITED -ge $MAX_WAIT ]]; then
        if docker exec "$CONTAINER" bash -c '</dev/tcp/127.0.0.1/9042' 2>/dev/null; then
            # A kept data folder has the admin it was created with.
            echo "cassandra: the admin '${ADMIN_USER}' cannot log in. The kept data folder was created with" >&2
            echo "other credentials: re-add the plugin with those, or wipe the folder." >&2
        else
            echo "cassandra: not ready after ${MAX_WAIT}s. Check: docker logs ${CONTAINER}" >&2
        fi
        exit 1
    else
        sleep 5
        WAITED=$(( WAITED + 5 ))
    fi
done
echo "cassandra: CQL ready after about ${WAITED}s"

if [[ "$STATE" == fresh ]]; then
    # Right after CQL opens, auth changes can fail for a few seconds while the node settles.
    _retry() {  # _retry WHAT USER PASSWORD CQL
        local what="$1" err
        shift
        for _ in $(seq 12); do
            err="$(docker exec "$CONTAINER" cqlsh --no-color -u "$1" -p "$2" -e "$3" 127.0.0.1 2>&1 >/dev/null \
                | grep -v -e 'password on the command line' -e 'credentials file' -e '^$' || true)"
            [[ -z "$err" ]] && return 0
            sleep 5
        done
        echo "cassandra: could not ${what}: ${err}" >&2
        exit 1
    }
    _retry "create the admin role '${ADMIN_USER}'" cassandra cassandra \
        "CREATE ROLE IF NOT EXISTS ${ADMIN_USER} WITH PASSWORD = '${ADMIN_PASSWORD}' AND SUPERUSER = true AND LOGIN = true;
         ALTER ROLE ${ADMIN_USER} WITH PASSWORD = '${ADMIN_PASSWORD}' AND SUPERUSER = true AND LOGIN = true;"
    # The built-in superuser has a well-known password: lock it as the new admin.
    _retry "disable the built-in 'cassandra' role" "$ADMIN_USER" "$ADMIN_PASSWORD" \
        "ALTER ROLE cassandra WITH PASSWORD = '$(fh_gen_pass)' AND SUPERUSER = false AND LOGIN = false"
    echo "cassandra: admin role '${ADMIN_USER}' created, built-in 'cassandra' role disabled"
else
    echo "cassandra: admin role '${ADMIN_USER}' can log in"
fi

{
    echo "# Cassandra connection details — generated by the cassandra plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "HOST=${HOST}"
    echo "PORT=${PORT}"
    echo "USER=${ADMIN_USER}"
    echo "PASSWORD=${ADMIN_PASSWORD}"
    echo "LOCAL_DATACENTER=datacenter1"
    echo "DATA_DIR=${CASSANDRA_DATA_DIR}"
    echo ""
    echo "# CQL over TLS: nginx terminates it with the Let's Encrypt certificate, so it works once"
    echo "# DNS for ${HOST} points at this server — no truststore needed. The driver must send"
    echo "# ${HOST} as the TLS server name (SNI); see the plugin's ABOUT.md."
    echo ""
    echo "# Inside the container:"
    echo "#   docker exec -it ${CONTAINER} cqlsh -u ${ADMIN_USER} 127.0.0.1"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "cassandra: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  Cassandra plugin setup complete  ━━━"
echo "CQL over TLS at ${HOST}:${PORT} (SNI ${HOST}), admin role '${ADMIN_USER}'"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${CASSANDRA_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One keyspace + role per app (credentials land in /home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} databases.create name=myapp   # also: databases.list, databases.remove"
exit 0
