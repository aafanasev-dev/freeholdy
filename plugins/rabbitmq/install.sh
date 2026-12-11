#!/bin/bash
# install.sh — RabbitMQ plugin setup.
#
# Install wizard plugin (plugin.json "wizard": true, contract in plugins/INSTALL_SH.md):
# the questions are declared in fh_fields, freeholdy shows them as a form (web UI) or
# prompts (fhcli) and runs the pre phase with the answers.
#
#   Phase "pre"  (before docker compose up):
#     Takes the admin user, its password and the memory limit. Creates the data folder
#     {DATA_DIR}/rabbitmq/{project} (or keeps/wipes one left by an earlier install), renders
#     ${PROJECT_DIR}/rabbitmq.conf, writes ${PROJECT_DIR}/.env (compose interpolation) and
#     ${PROJECT_DIR}/nginx-stream.json (SNI only; read by freeholdy for nginx).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for the broker, (re)sets the admin user — so a kept data folder gets the new
#     password too — and saves ready-to-paste connection settings to
#     ${PROJECT_DIR}/rabbitmq-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
# Two exposed services under domain_prefix "{project}": {service}.{project}.{domain}.
HOST="amqp.${PROJECT_NAME}.${BASE_DOMAIN}"
UI_HOST="ui.${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
ENV_FILE="${PROJECT_DIR}/.env"
CONF_FILE="${PROJECT_DIR}/rabbitmq.conf"
CREDS_FILE="${PROJECT_DIR}/rabbitmq-credentials"
RABBITMQ_UID=999        # rabbitmq in the rabbitmq image

# shellcheck source=../_lib/install-lib.sh
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

RABBITMQ_DATA_DIR="${DATA_DIR}/rabbitmq/${PROJECT_NAME}"
# cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
# than rabbitmq/{project}-projects, which a project named "{project}-projects" owns.
RABBITMQ_PROJECTS_DIR="${DATA_DIR}/rabbitmq-projects/${PROJECT_NAME}"

fh_fields() {
    fh_require_sni "a RabbitMQ broker"
    if fh_dir_has_data "$RABBITMQ_DATA_DIR"; then
        fh_field existing_data select "Existing RabbitMQ data folder" options="keep|wipe" default=keep \
            section="Existing data" \
            help="${RABBITMQ_DATA_DIR} was left by an earlier '${PROJECT_NAME}' install: keep its users, queues and messages, or wipe it"
        fh_field confirm_wipe string "Type the project name to confirm wiping it" required \
            show_if="existing_data=wipe" section="Existing data"
    fi
    local cur_user cur_pass cur_mem blank="blank = auto-generate"
    cur_user="$(fh_env_get RABBITMQ_ADMIN_USER)"
    cur_pass="$(fh_env_get RABBITMQ_ADMIN_PASSWORD)"
    cur_mem="$(fh_env_get RABBITMQ_MEMORY)"
    [[ -n "$cur_pass" ]] && blank="blank = keep the current one"
    fh_field admin_user string "Admin user" default="${cur_user:-admin}" required \
        pattern='^[a-z][a-z0-9_-]{0,48}$' help="lowercase letters, digits, '-' and '_', starting with a letter"
    # Restricted so it is safe in an AMQP URL, .env interpolation and shell quoting.
    fh_field admin_password password "Admin password" pattern='^[A-Za-z0-9._-]{12,}$' \
        help="at least 12 characters: letters, digits, '.', '_' and '-' (${blank})"
    fh_field memory string "Memory limit" default="${cur_mem:-512MiB}" required \
        pattern='^[1-9][0-9]*(MiB|GiB)$' \
        help="like 512MiB or 2GiB; above it the broker blocks publishers until consumers catch up"
}
fh_check() {
    [[ "$(fh_get admin_user)" != guest ]] || fh_err admin_user "'guest' is RabbitMQ's loopback-only default user"
    if [[ "$(fh_get existing_data)" == wipe && "$(fh_get confirm_wipe)" != "$PROJECT_NAME" ]]; then
        fh_err confirm_wipe "type '${PROJECT_NAME}' to confirm"
    fi
}
fh_wizard "$PHASE" "RabbitMQ" "A RabbitMQ broker: AMQPS at **${HOST}:${SNI_PORT}** (TLS through nginx) and the
management UI at **https://${UI_HOST}**. Users, one per app with a virtual host of its own,
are managed afterwards from the project's **⚙ manage** window."

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    touch "$ENV_FILE"
    mkdir -p "$RABBITMQ_DATA_DIR" "$RABBITMQ_PROJECTS_DIR"

    case "$(fh_get existing_data)" in
        keep) echo "Keeping the existing RabbitMQ data folder ${RABBITMQ_DATA_DIR}." ;;
        wipe)
            fh_in_dir "$RABBITMQ_DATA_DIR" 'find /d -mindepth 1 -delete'
            # cmd.sh's credential files belong to the wiped users too.
            fh_in_dir "$RABBITMQ_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
            echo "Wiped the existing RabbitMQ data folder ${RABBITMQ_DATA_DIR}." ;;
    esac
    # A cookie of its own. It also keeps the folder non-empty: docker would otherwise copy
    # the image's /var/lib/rabbitmq into it, with a root-owned cookie baked into the image
    # (the same for everyone) that the broker cannot read.
    fh_in_dir "$RABBITMQ_DATA_DIR" "[ -s /d/.erlang.cookie ] || { umask 077;
        head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \\n' > /d/.erlang.cookie; }
        chmod 400 /d/.erlang.cookie && chown ${RABBITMQ_UID}:${RABBITMQ_UID} /d /d/.erlang.cookie"
    fh_in_dir "$RABBITMQ_PROJECTS_DIR" "chown ${RABBITMQ_UID}:${RABBITMQ_UID} /d && chmod 700 /d"

    ADMIN_USER="$(fh_get admin_user)"
    ADMIN_PASSWORD="$(fh_get admin_password)"
    if [[ -z "$ADMIN_PASSWORD" ]]; then
        ADMIN_PASSWORD="$(fh_env_get RABBITMQ_ADMIN_PASSWORD)"
        ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(fh_gen_pass)}"
    fi
    MEMORY="$(fh_get memory)"

    cat > "$CONF_FILE" <<EOF
# Generated by the freeholdy rabbitmq plugin (install.sh). Re-adding the plugin rewrites it.
vm_memory_high_watermark.absolute = ${MEMORY}
# Publishers block when the disk holding the data folder has less than this free.
disk_free_limit.absolute = 1GB
EOF
    chmod 644 "$CONF_FILE"
    chmod 755 "${PROJECT_DIR}/cmd.sh"

    fh_env_set BASE_DOMAIN "$BASE_DOMAIN"
    fh_env_set RABBITMQ_ADMIN_USER "$ADMIN_USER"
    fh_env_set RABBITMQ_ADMIN_PASSWORD "$ADMIN_PASSWORD"
    fh_env_set RABBITMQ_MEMORY "$MEMORY"
    fh_env_set RABBITMQ_DATA_DIR "$RABBITMQ_DATA_DIR"
    fh_env_set RABBITMQ_PROJECTS_DIR "$RABBITMQ_PROJECTS_DIR"
    fh_env_set RABBITMQ_HOST "$HOST"
    fh_env_set RABBITMQ_UI_HOST "$UI_HOST"
    fh_env_set RABBITMQ_PORT "$SNI_PORT"
    chmod 600 "$ENV_FILE"

    fh_sni_stream

    echo "Configured: admin user '${ADMIN_USER}', memory limit ${MEMORY}."
    echo "  AMQPS: amqps://${ADMIN_USER}:…@${HOST}:${SNI_PORT}/"
    echo "  Management UI: https://${UI_HOST}/"
    echo "Data folder: ${RABBITMQ_DATA_DIR}"
    echo "App users: web UI → manage, or fhcli cmd ${PROJECT_NAME} users.add name=myapp"
    echo "Connection settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

ADMIN_USER="$(fh_env_get RABBITMQ_ADMIN_USER)"
ADMIN_PASSWORD="$(fh_env_get RABBITMQ_ADMIN_PASSWORD)"
PORT="$(fh_env_get RABBITMQ_PORT)"; PORT="${PORT:-$SNI_PORT}"
CONTAINER="freeholdy_${PROJECT_NAME}_amqp"
_rctl() { docker exec "$CONTAINER" rabbitmqctl -q "$@"; }

# compose up is still running when this thread starts — early failures are normal.
# await_startup also waits through the boot of a node that answers ping already.
echo "rabbitmq: waiting for the broker…"
MAX_WAIT=180
WAITED=0
until docker exec "$CONTAINER" rabbitmqctl -q await_startup --timeout 5 >/dev/null 2>&1; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        echo "rabbitmq: not ready after ${MAX_WAIT}s. Check: docker logs ${CONTAINER}" >&2
        exit 1
    fi
    sleep 3
    WAITED=$(( WAITED + 8 ))
done
echo "rabbitmq: ready after about ${WAITED}s"

# Upsert: a fresh broker made the admin from RABBITMQ_DEFAULT_*; a kept one gets the
# current password, tag and rights.
USERS="$(_rctl list_users --no-table-headers | cut -f1)"
if grep -qxF "$ADMIN_USER" <<< "$USERS"; then
    _rctl change_password "$ADMIN_USER" "$ADMIN_PASSWORD" >/dev/null
else
    _rctl add_user "$ADMIN_USER" "$ADMIN_PASSWORD" >/dev/null
fi
_rctl set_user_tags "$ADMIN_USER" administrator >/dev/null
_rctl set_permissions -p / "$ADMIN_USER" '.*' '.*' '.*' >/dev/null
echo "rabbitmq: admin user '${ADMIN_USER}' set"

{
    echo "# RabbitMQ connection details — generated by the rabbitmq plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "HOST=${HOST}"
    echo "PORT=${PORT}"
    echo "USER=${ADMIN_USER}"
    echo "PASSWORD=${ADMIN_PASSWORD}"
    echo "URL=amqps://${ADMIN_USER}:${ADMIN_PASSWORD}@${HOST}:${PORT}/"
    echo "MANAGEMENT_UI=https://${UI_HOST}/"
    echo "DATA_DIR=${RABBITMQ_DATA_DIR}"
    echo ""
    echo "# AMQPS uses the Let's Encrypt certificate (nginx terminates TLS), so it works once"
    echo "# DNS for ${HOST} points at this server — no CA file needed. The default vhost is '/'"
    echo "# (URL-encoded as %2F when given explicitly)."
    echo ""
    echo "# Inside the container:"
    echo "#   docker exec -it ${CONTAINER} rabbitmqctl list_queues -p /"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "rabbitmq: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  RabbitMQ plugin setup complete  ━━━"
echo "amqps://${ADMIN_USER}:…@${HOST}:${PORT}/      management UI: https://${UI_HOST}/"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${RABBITMQ_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One user + vhost per app (credentials land in /home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} users.add name=myapp      # also: users.list, users.remove"
exit 0
