#!/bin/bash
# install.sh — ClickHouse plugin setup.
#
# Install wizard plugin (plugin.json "wizard": true, contract in plugins/INSTALL_SH.md):
# the questions are declared in fh_fields, freeholdy shows them as a form (web UI) or
# prompts (fhcli) and runs the pre phase with the answers.
#
#   Phase "pre"  (before docker compose up):
#     Takes the admin user, its password and the memory limit. Creates the data folder
#     {DATA_DIR}/clickhouse/{project} (or keeps/wipes one left by an earlier install),
#     renders ${PROJECT_DIR}/clickhouse.xml, writes ${PROJECT_DIR}/.env (compose
#     interpolation) and ${PROJECT_DIR}/nginx-stream.json (SNI only; read by freeholdy).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for the server and saves ready-to-paste connection settings to
#     ${PROJECT_DIR}/clickhouse-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
# Two exposed services under domain_prefix "{project}": {service}.{project}.{domain}.
HOST="native.${PROJECT_NAME}.${BASE_DOMAIN}"
HTTP_HOST="http.${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
ENV_FILE="${PROJECT_DIR}/.env"
CONF_FILE="${PROJECT_DIR}/clickhouse.xml"
CREDS_FILE="${PROJECT_DIR}/clickhouse-credentials"
CLICKHOUSE_UID=101      # clickhouse in the clickhouse-server image

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

CLICKHOUSE_DATA_DIR="${DATA_DIR}/clickhouse/${PROJECT_NAME}"
# cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
# than clickhouse/{project}-projects, which a project named "{project}-projects" owns.
CLICKHOUSE_PROJECTS_DIR="${DATA_DIR}/clickhouse-projects/${PROJECT_NAME}"

fh_fields() {
    fh_require_sni "a ClickHouse server"
    if fh_dir_has_data "$CLICKHOUSE_DATA_DIR"; then
        fh_field existing_data select "Existing ClickHouse data folder" options="keep|wipe" default=keep \
            section="Existing data" \
            help="${CLICKHOUSE_DATA_DIR} was left by an earlier '${PROJECT_NAME}' install: keep its databases and users, or wipe it"
        fh_field confirm_wipe string "Type the project name to confirm wiping it" required \
            show_if="existing_data=wipe" section="Existing data"
    fi
    local cur_user cur_pass cur_mem blank="blank = auto-generate"
    cur_user="$(fh_env_get CLICKHOUSE_ADMIN_USER)"
    cur_pass="$(fh_env_get CLICKHOUSE_ADMIN_PASSWORD)"
    cur_mem="$(fh_env_get CLICKHOUSE_MEMORY_GB)"
    [[ -n "$cur_pass" ]] && blank="blank = keep the current one"
    fh_field admin_user string "Admin user" default="${cur_user:-admin}" required \
        pattern='^[a-z][a-z0-9_-]{0,48}$' help="lowercase letters, digits, '-' and '_', starting with a letter"
    # Restricted so it is safe in a URL, the users.d XML, .env interpolation and shell quoting.
    fh_field admin_password password "Admin password" pattern='^[A-Za-z0-9._-]{12,}$' \
        help="at least 12 characters: letters, digits, '.', '_' and '-' (${blank})"
    fh_field memory_gb int "Memory limit (GB)" default="${cur_mem:-2}" required \
        pattern='^[1-9][0-9]*$' \
        help="the server refuses queries that would take it above this many gigabytes"
}
fh_check() {
    [[ "$(fh_get admin_user)" != default ]] || fh_err admin_user "'default' is removed by the image; pick another name"
    if [[ "$(fh_get existing_data)" == wipe && "$(fh_get confirm_wipe)" != "$PROJECT_NAME" ]]; then
        fh_err confirm_wipe "type '${PROJECT_NAME}' to confirm"
    fi
}
fh_wizard "$PHASE" "ClickHouse" "A ClickHouse server: the native protocol at **${HOST}:${SNI_PORT}** (TLS through
nginx) and the HTTP interface at **https://${HTTP_HOST}**. One database and user per app are
managed afterwards from the project's **⚙ manage** window."

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    touch "$ENV_FILE"
    mkdir -p "$CLICKHOUSE_DATA_DIR" "$CLICKHOUSE_PROJECTS_DIR"

    case "$(fh_get existing_data)" in
        keep) echo "Keeping the existing ClickHouse data folder ${CLICKHOUSE_DATA_DIR}." ;;
        wipe)
            fh_in_dir "$CLICKHOUSE_DATA_DIR" 'find /d -mindepth 1 -delete'
            # cmd.sh's credential files belong to the wiped databases too.
            fh_in_dir "$CLICKHOUSE_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
            echo "Wiped the existing ClickHouse data folder ${CLICKHOUSE_DATA_DIR}." ;;
    esac
    fh_in_dir "$CLICKHOUSE_DATA_DIR" "chown ${CLICKHOUSE_UID}:${CLICKHOUSE_UID} /d"
    fh_in_dir "$CLICKHOUSE_PROJECTS_DIR" "chown ${CLICKHOUSE_UID}:${CLICKHOUSE_UID} /d && chmod 700 /d"

    ADMIN_USER="$(fh_get admin_user)"
    ADMIN_PASSWORD="$(fh_get admin_password)"
    if [[ -z "$ADMIN_PASSWORD" ]]; then
        ADMIN_PASSWORD="$(fh_env_get CLICKHOUSE_ADMIN_PASSWORD)"
        ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(fh_gen_pass)}"
    fi
    MEMORY_GB="$(fh_get memory_gb)"

    {
        cat <<EOF
<!-- Generated by the freeholdy clickhouse plugin (install.sh). Re-adding the plugin rewrites it. -->
<clickhouse>
    <max_server_memory_usage>$(( MEMORY_GB * 1024 * 1024 * 1024 ))</max_server_memory_usage>
    <!-- The server log goes to docker logs; the image's log files (in the container's
         writable layer) are capped at 2 x 10 MB each instead of 10 x 1 GB. -->
    <logger>
        <level>warning</level>
        <console>1</console>
        <size>10M</size>
        <count>2</count>
    </logger>
EOF
        # The system log tables live in the data folder: keep a week of each.
        local_tables="query_log query_thread_log query_views_log part_log trace_log metric_log
                      asynchronous_metric_log text_log processors_profile_log error_log latency_log"
        for t in $local_tables; do
            printf '    <%s>\n        <ttl>event_date + INTERVAL 7 DAY DELETE</ttl>\n    </%s>\n' "$t" "$t"
        done
        echo "</clickhouse>"
    } > "$CONF_FILE"
    chmod 644 "$CONF_FILE"
    chmod 755 "${PROJECT_DIR}/cmd.sh"

    fh_env_set BASE_DOMAIN "$BASE_DOMAIN"
    fh_env_set CLICKHOUSE_ADMIN_USER "$ADMIN_USER"
    fh_env_set CLICKHOUSE_ADMIN_PASSWORD "$ADMIN_PASSWORD"
    fh_env_set CLICKHOUSE_MEMORY_GB "$MEMORY_GB"
    fh_env_set CLICKHOUSE_DATA_DIR "$CLICKHOUSE_DATA_DIR"
    fh_env_set CLICKHOUSE_PROJECTS_DIR "$CLICKHOUSE_PROJECTS_DIR"
    fh_env_set CLICKHOUSE_HOST "$HOST"
    fh_env_set CLICKHOUSE_HTTP_HOST "$HTTP_HOST"
    fh_env_set CLICKHOUSE_PORT "$SNI_PORT"
    chmod 600 "$ENV_FILE"

    fh_sni_stream

    echo "Configured: admin user '${ADMIN_USER}', memory limit ${MEMORY_GB} GB."
    echo "  Native: clickhouse-client --secure --host ${HOST} --port ${SNI_PORT} --user ${ADMIN_USER}"
    echo "  HTTP:   https://${HTTP_HOST}/play"
    echo "Data folder: ${CLICKHOUSE_DATA_DIR}"
    echo "App databases: web UI → manage, or fhcli cmd ${PROJECT_NAME} databases.create name=myapp"
    echo "Connection settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

ADMIN_USER="$(fh_env_get CLICKHOUSE_ADMIN_USER)"
ADMIN_PASSWORD="$(fh_env_get CLICKHOUSE_ADMIN_PASSWORD)"
PORT="$(fh_env_get CLICKHOUSE_PORT)"; PORT="${PORT:-$SNI_PORT}"
CONTAINER="freeholdy_${PROJECT_NAME}_native"

# compose up is still running when this thread starts — early failures are normal.
echo "clickhouse: waiting for the server…"
MAX_WAIT=180
WAITED=0
until [[ "$(docker exec "$CONTAINER" clickhouse-client -q 'SELECT 1' 2>/dev/null)" == 1 ]]; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        echo "clickhouse: not ready after ${MAX_WAIT}s. Check: docker logs ${CONTAINER}" >&2
        exit 1
    fi
    sleep 3
    WAITED=$(( WAITED + 3 ))
done
echo "clickhouse: ready after ${WAITED}s"

{
    echo "# ClickHouse connection details — generated by the clickhouse plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "HOST=${HOST}"
    echo "PORT=${PORT}"
    echo "HTTP=https://${HTTP_HOST}/"
    echo "USER=${ADMIN_USER}"
    echo "PASSWORD=${ADMIN_PASSWORD}"
    echo "DATA_DIR=${CLICKHOUSE_DATA_DIR}"
    echo ""
    echo "# TLS uses the Let's Encrypt certificate (nginx terminates it), so it works once DNS"
    echo "# for both hosts points at this server — no CA file needed."
    echo "#   clickhouse-client --secure --host ${HOST} --port ${PORT} --user ${ADMIN_USER} --password '${ADMIN_PASSWORD}'"
    echo "#   curl -u '${ADMIN_USER}:${ADMIN_PASSWORD}' 'https://${HTTP_HOST}/?query=SELECT+version()'"
    echo "#   browser: https://${HTTP_HOST}/play"
    echo ""
    echo "# Inside the container (already logged in as the admin):"
    echo "#   docker exec -it ${CONTAINER} clickhouse-client"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "clickhouse: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  ClickHouse plugin setup complete  ━━━"
echo "clickhouse-client --secure --host ${HOST} --port ${PORT} --user ${ADMIN_USER} --password …"
echo "https://${HTTP_HOST}/play"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${CLICKHOUSE_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One database + user per app (credentials land in /home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} databases.create name=myapp   # also: databases.list, databases.remove"
exit 0
