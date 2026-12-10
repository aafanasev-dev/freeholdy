#!/bin/bash
# install.sh — Kafka plugin setup.
#
# Interactive compose plugin (plugin.json "interactive": true): the pre phase runs on a
# pty attached to the install WebSocket, so it can prompt.
#
#   Phase "pre"  (interactive, before docker compose up):
#     Asks for the admin user, its password and the JVM heap. Creates the data folder
#     {DATA_DIR}/kafka/{project} (or keeps/wipes one left by an earlier install), renders
#     ${PROJECT_DIR}/server.properties, writes ${PROJECT_DIR}/.env (compose interpolation)
#     and ${PROJECT_DIR}/nginx-stream.json (SNI only; read by freeholdy for nginx).
#
#   Phase "post" (background thread, after docker compose up):
#     Waits for the broker, (re)sets the admin SCRAM credential over the in-container
#     PLAINTEXT listener and saves ready-to-paste client settings to
#     ${PROJECT_DIR}/kafka-credentials (mode 600).
#
# Environment variables provided by freeholdy:
#   PLUGIN_DIR, PROJECT_DIR, PROJECT_NAME, PROJECTS_DIR, BASE_DOMAIN, DATA_DIR,
#   FREEHOLDY_PORT, PORT_RANGE_START, PORT_RANGE_END, NGINX_STREAMS_DIR, STREAM_SNI_PORT

set -euo pipefail

PHASE="${1:-post}"
HOST="${PROJECT_NAME}.${BASE_DOMAIN}"
SNI_PORT="${STREAM_SNI_PORT:-5432}"
STREAMS_DIR="${NGINX_STREAMS_DIR:-/etc/nginx/freeholdy-streams}"
ENV_FILE="${PROJECT_DIR}/.env"
STREAM_JSON="${PROJECT_DIR}/nginx-stream.json"
PROPS_FILE="${PROJECT_DIR}/server.properties"
CREDS_FILE="${PROJECT_DIR}/kafka-credentials"
KAFKA_UID=1000          # appuser in apache/kafka
HELPER_IMAGE=alpine

# 32 hex chars. (openssl, not a `tr </dev/urandom | head` pipe — under pipefail that
# dies with SIGPIPE and `set -e` silently kills the whole install.)
_gen_pass() {
    openssl rand -hex 16
}

# Idempotent KEY=VALUE write to the project .env (drop any previous line first).
_env_set() {
    local key="$1" value="$2"
    touch "$ENV_FILE"
    grep -v "^${key}=" "$ENV_FILE" > "${ENV_FILE}.tmp" || true
    mv "${ENV_FILE}.tmp" "$ENV_FILE"
    printf "%s='%s'\n" "$key" "$value" >> "$ENV_FILE"
}

# Current value of KEY in the project .env ("" when absent).
_env_get() {
    local key="$1" line
    line="$(grep -m1 "^${key}=" "$ENV_FILE" 2>/dev/null || true)"
    line="${line#*=}"
    line="${line#\'}"
    printf '%s' "${line%\'}"
}

# Is TCP port $1 listening on this host?
_port_listening() {
    local addrs
    addrs="$(ss -ltnH 2>/dev/null | awk '{print $4}')"
    grep -qE "[:.]$1\$" <<< "$addrs"
}

# Run a shell snippet as root against host folder $1 (mounted at /d). The folders belong
# to the container's uid, which the service user may not be able to read.
_in_dir() {
    local dir="$1"; shift
    docker run --rm -v "${dir}:/d" "$HELPER_IMAGE" sh -c "$*"
}

# ── Pre phase ──────────────────────────────────────────────────────────────────
if [[ "$PHASE" == "pre" ]]; then
    echo "Kafka setup — broker at ${HOST}:${SNI_PORT}"
    echo ""

    if [[ ! -d "$STREAMS_DIR" ]]; then
        echo "nginx stream support is not installed on this server, so a broker cannot"
        echo "be exposed through nginx yet. As root, run:"
        echo "    sudo bash <freeholdy dir>/scripts/setup_nginx_stream.sh"
        echo "then add the plugin again."
        exit 1
    fi
    # Clients reach the broker only through the shared SNI listener, so a foreign program
    # on that port (no freeholdy map exists, yet something listens) is fatal.
    if _port_listening "$SNI_PORT" && ! compgen -G "${STREAMS_DIR}/sni/*.map" >/dev/null; then
        echo "Port ${SNI_PORT} (freeholdy's shared TLS port) is already used by another program"
        echo "on this host. Free it, then add the plugin again."
        exit 1
    fi
    touch "$ENV_FILE"

    # ── Data folder: detect a cluster left by an earlier install with this name ──
    KAFKA_DATA_DIR="${DATA_DIR}/kafka/${PROJECT_NAME}"
    # cmd.sh's credential JSONs (/home/projects in the container). A sibling tree rather
    # than kafka/{project}-projects, which a project named "{project}-projects" owns.
    KAFKA_PROJECTS_DIR="${DATA_DIR}/kafka-projects/${PROJECT_NAME}"
    mkdir -p "$KAFKA_DATA_DIR" "$KAFKA_PROJECTS_DIR"

    CLUSTER_ID=""
    if _in_dir "$KAFKA_DATA_DIR" 'test -f /d/meta.properties'; then
        echo "An existing Kafka data folder was found at:"
        echo "    ${KAFKA_DATA_DIR}"
        echo "(left by an earlier '${PROJECT_NAME}' install — deleting a project keeps it)."
        while :; do
            read -r -p "[k]eep it and its topics, [w]ipe it, or [a]bort? [k]: " CHOICE
            case "${CHOICE:-k}" in
                k|K)
                    CLUSTER_ID="$(_in_dir "$KAFKA_DATA_DIR" \
                        "sed -n 's/^cluster\.id=//p' /d/meta.properties" | tr -d '[:space:]')"
                    if [[ -z "$CLUSTER_ID" ]]; then
                        echo "Could not read cluster.id from meta.properties — wipe it or abort."
                        continue
                    fi
                    break ;;
                w|W)
                    read -r -p "Type the project name '${PROJECT_NAME}' to confirm wiping it: " CONFIRM
                    if [[ "$CONFIRM" == "$PROJECT_NAME" ]]; then
                        _in_dir "$KAFKA_DATA_DIR" 'find /d -mindepth 1 -delete'
                        # cmd.sh's credential files belong to the wiped cluster too.
                        _in_dir "$KAFKA_PROJECTS_DIR" 'find /d -mindepth 1 -delete'
                        echo "Wiped."
                        break
                    fi
                    echo "Not confirmed." ;;
                a|A) echo "Aborted."; exit 1 ;;
                *) echo "Please answer k, w or a." ;;
            esac
        done
        echo ""
    fi
    if [[ -z "$CLUSTER_ID" ]]; then
        # 16 random bytes, base64url without padding — the format kafka-storage expects.
        CLUSTER_ID="$(openssl rand 16 | base64 | tr '+/' '-_' | tr -d '=\n')"
    fi
    # The broker runs as uid 1000; credentials stay private to it.
    _in_dir "$KAFKA_DATA_DIR" "chown ${KAFKA_UID}:${KAFKA_UID} /d"
    _in_dir "$KAFKA_PROJECTS_DIR" "chown ${KAFKA_UID}:${KAFKA_UID} /d && chmod 700 /d"

    # ── Admin user / password / heap ──
    while :; do
        CUR="$(_env_get KAFKA_ADMIN_USER)"; CUR="${CUR:-admin}"
        read -r -p "Admin user [${CUR}]: " ADMIN_USER
        ADMIN_USER="${ADMIN_USER:-$CUR}"
        [[ "$ADMIN_USER" =~ ^[a-z][a-z0-9_-]{0,48}$ && "$ADMIN_USER" != anonymous ]] && break
        echo "'${ADMIN_USER}' is not valid — lowercase letters, digits, '-' and '_', starting with a letter."
    done
    while :; do
        CUR="$(_env_get KAFKA_ADMIN_PASSWORD)"
        if [[ -n "$CUR" ]]; then
            read -r -p "Admin password [blank = keep the current one]: " ADMIN_PASSWORD
            ADMIN_PASSWORD="${ADMIN_PASSWORD:-$CUR}"
        else
            read -r -p "Admin password [blank = auto-generate]: " ADMIN_PASSWORD
            ADMIN_PASSWORD="${ADMIN_PASSWORD:-$(_gen_pass)}"
        fi
        # Restricted so it is safe in SCRAM's `[password=…]` syntax, the JAAS line, .env
        # interpolation and shell quoting alike.
        if [[ ${#ADMIN_PASSWORD} -ge 12 && "$ADMIN_PASSWORD" =~ ^[A-Za-z0-9._-]+$ ]]; then
            break
        fi
        echo "Use at least 12 characters: letters, digits, '.', '_' and '-' only."
    done
    while :; do
        CUR="$(_env_get KAFKA_HEAP)"; CUR="${CUR:-512m}"
        read -r -p "JVM heap size [${CUR}]: " HEAP
        HEAP="${HEAP:-$CUR}"
        [[ "$HEAP" =~ ^[1-9][0-9]*[mMgG]$ ]] && break
        echo "Give a size like 512m or 2g."
    done
    echo ""

    # ── server.properties ──
    cat > "$PROPS_FILE" <<EOF
# Generated by the freeholdy kafka plugin (install.sh). Re-adding the plugin rewrites it.
process.roles=broker,controller
node.id=1
controller.quorum.voters=1@localhost:9093
controller.listener.names=CONTROLLER

listeners=INTERNAL://localhost:9092,CONTROLLER://localhost:9093,EXTERNAL://0.0.0.0:9094
advertised.listeners=INTERNAL://localhost:9092,EXTERNAL://${HOST}:${SNI_PORT}
listener.security.protocol.map=INTERNAL:PLAINTEXT,CONTROLLER:PLAINTEXT,EXTERNAL:SASL_PLAINTEXT
inter.broker.listener.name=INTERNAL

# EXTERNAL is reached through nginx, which terminates TLS — clients use SASL_SSL.
sasl.enabled.mechanisms=SCRAM-SHA-512
listener.name.external.sasl.enabled.mechanisms=SCRAM-SHA-512
listener.name.external.scram-sha-512.sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required;

# Deny by default. ANONYMOUS is the in-container PLAINTEXT listeners' principal.
authorizer.class.name=org.apache.kafka.metadata.authorizer.StandardAuthorizer
allow.everyone.if.no.acl.found=false
super.users=User:ANONYMOUS;User:${ADMIN_USER}

log.dirs=/var/lib/kafka/data
num.partitions=1
default.replication.factor=1
min.insync.replicas=1
offsets.topic.replication.factor=1
transaction.state.log.replication.factor=1
transaction.state.log.min.isr=1
share.coordinator.state.topic.replication.factor=1
share.coordinator.state.topic.min.isr=1
group.initial.rebalance.delay.ms=0
EOF
    chmod 644 "$PROPS_FILE"
    chmod 755 "${PROJECT_DIR}/cmd.sh"

    _env_set BASE_DOMAIN "$BASE_DOMAIN"
    _env_set KAFKA_CLUSTER_ID "$CLUSTER_ID"
    _env_set KAFKA_HEAP "$HEAP"
    _env_set KAFKA_HEAP_OPTS "-Xmx${HEAP} -Xms${HEAP}"
    _env_set KAFKA_DATA_DIR "$KAFKA_DATA_DIR"
    _env_set KAFKA_PROJECTS_DIR "$KAFKA_PROJECTS_DIR"
    _env_set KAFKA_HOST "$HOST"
    _env_set KAFKA_PORT "$SNI_PORT"
    _env_set KAFKA_ADMIN_USER "$ADMIN_USER"
    _env_set KAFKA_ADMIN_PASSWORD "$ADMIN_PASSWORD"
    chmod 600 "$ENV_FILE"

    printf '{"sni": true, "public_port": null, "alpn": null}\n' > "$STREAM_JSON"

    echo "Configured: admin user '${ADMIN_USER}', heap ${HEAP}."
    echo "  Bootstrap: ${HOST}:${SNI_PORT} (SASL_SSL, SCRAM-SHA-512)"
    echo "Data folder: ${KAFKA_DATA_DIR}"
    echo "App users: web UI → manage, or fhcli cmd ${PROJECT_NAME} users.add name=myapp"
    echo "Client settings will be saved to ${CREDS_FILE}."
    exit 0
fi

# ── Post phase ─────────────────────────────────────────────────────────────────

ADMIN_USER="$(_env_get KAFKA_ADMIN_USER)"
ADMIN_PASSWORD="$(_env_get KAFKA_ADMIN_PASSWORD)"
KAFKA_DATA_DIR="$(_env_get KAFKA_DATA_DIR)"
PORT="$(_env_get KAFKA_PORT)"; PORT="${PORT:-$SNI_PORT}"
BROKER="freeholdy_${PROJECT_NAME}_broker"
BIN=/opt/kafka/bin
# Admin tools are JVMs too — keep them small instead of inheriting the broker's heap.
_kexec() { docker exec -e KAFKA_HEAP_OPTS=-Xmx128m "$BROKER" "$@"; }

# compose up is still running when this thread starts — early failures are normal.
echo "kafka: waiting for the broker to accept connections…"
MAX_WAIT=180
WAITED=0
until _kexec "$BIN/kafka-broker-api-versions.sh" --bootstrap-server localhost:9092 >/dev/null 2>&1; do
    if [[ $WAITED -ge $MAX_WAIT ]]; then
        echo "kafka: not ready after ${MAX_WAIT}s. Check: docker logs ${BROKER}" >&2
        exit 1
    fi
    sleep 3
    WAITED=$(( WAITED + 3 ))
done
echo "kafka: ready after ${WAITED}s"

# Upsert: creates the admin on a fresh cluster, resets its password on a kept one.
_kexec "$BIN/kafka-configs.sh" --bootstrap-server localhost:9092 --alter \
    --entity-type users --entity-name "$ADMIN_USER" \
    --add-config "SCRAM-SHA-512=[password=${ADMIN_PASSWORD}]" >/dev/null
echo "kafka: admin user '${ADMIN_USER}' set"

{
    echo "# Kafka connection details — generated by the kafka plugin install.sh"
    echo "# Keep this file secret (mode 600)."
    echo ""
    echo "BOOTSTRAP=${HOST}:${PORT}"
    echo "USER=${ADMIN_USER}"
    echo "PASSWORD=${ADMIN_PASSWORD}"
    echo "DATA_DIR=${KAFKA_DATA_DIR}"
    echo ""
    echo "# Java client (client.properties). TLS uses the Let's Encrypt certificate, so it"
    echo "# works once DNS for ${HOST} points at this server — no truststore needed."
    echo "#   bootstrap.servers=${HOST}:${PORT}"
    echo "#   security.protocol=SASL_SSL"
    echo "#   sasl.mechanism=SCRAM-SHA-512"
    echo "#   sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required username=\"${ADMIN_USER}\" password=\"${ADMIN_PASSWORD}\";"
    echo ""
    echo "# librdkafka / kcat:"
    echo "#   kcat -b ${HOST}:${PORT} -X security.protocol=SASL_SSL -X sasl.mechanisms=SCRAM-SHA-512 -X sasl.username=${ADMIN_USER} -X sasl.password=${ADMIN_PASSWORD} -L"
    echo ""
    echo "# Admin tools inside the container (no auth on the in-container listener):"
    echo "#   docker exec -it ${BROKER} /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list"
} > "$CREDS_FILE"
chmod 600 "$CREDS_FILE"
echo "kafka: connection details saved to ${CREDS_FILE}"

echo ""
echo "━━━  Kafka plugin setup complete  ━━━"
echo "kcat -b ${HOST}:${PORT} -X security.protocol=SASL_SSL -X sasl.mechanisms=SCRAM-SHA-512 -X sasl.username=${ADMIN_USER} -X sasl.password=… -L"
echo ""
echo "Open TCP port ${PORT} in your firewall (cloud firewall and ufw, if any)."
echo "Data lives in ${KAFKA_DATA_DIR} and is KEPT when the project is deleted."
echo ""
echo "One user per app, limited to topics/groups prefixed '<name>.' (credentials land in"
echo "/home/projects/<name>.json):"
echo "  the web UI's ⚙ manage on this project, or:"
echo "  fhcli cmd ${PROJECT_NAME} users.add name=myapp      # also: users.list, users.remove"
echo "  docker exec ${BROKER} /cmd.sh help"
exit 0
