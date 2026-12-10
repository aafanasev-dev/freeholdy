#!/bin/bash
# cmd.sh — freeholdy command interface for the kafka plugin (contract: plugins/CMD_SH.md).
# One user per app on this Kafka broker.
#
# Mounted into the container as /cmd.sh by the compose file; the service carries the label
# freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_broker /cmd.sh users.add --name myapp
#
#   users.list                               users (other than the admin) and their credential files
#   users.add --name NAME                    create SCRAM user NAME, allowed everything on topics,
#                                            consumer groups and transactional ids prefixed
#                                            "NAME." (and nothing else); credentials go to
#                                            /home/projects/NAME.json (mode 600)
#   users.credentials --name NAME            the stored credentials
#   users.remove --name NAME [--delete_topics]
#                                            delete the user, its ACLs and the JSON; with
#                                            --delete_topics also every topic named "NAME.*"
#   topics.list                              every topic on the broker
#
# Talks to the broker over the in-container PLAINTEXT listener (localhost:9092), whose
# ANONYMOUS principal is a super user — it is not reachable from outside the container.
# FH_KAFKA_HOST / FH_KAFKA_PORT (set by the plugin's compose file) say how clients reach
# this broker from outside.

set -euo pipefail

PROJECTS_DIR=/home/projects
BIN=/opt/kafka/bin
BS=localhost:9092
MECH=SCRAM-SHA-512
ADMIN="${FH_KAFKA_ADMIN_USER:-admin}"
NAME_RE='^[a-z][a-z0-9_-]{0,48}$'
# The tools are JVMs: don't let them inherit the broker's heap.
export KAFKA_HEAP_OPTS="-Xmx128m"

# ── protocol helpers ──────────────────────────────────────────────────────────────

json_str() {
    local s=$1
    s=${s//\\/\\\\}; s=${s//\"/\\\"}; s=${s//$'\n'/\\n}; s=${s//$'\r'/\\r}; s=${s//$'\t'/\\t}
    printf '"%s"' "$s"
}
reply() { printf '{"ok":true,"message":%s,"data":%s,"secret":%s}\n' "$(json_str "$1")" "${2:-null}" "${3:-[]}"; }
fail() { printf '{"ok":false,"error":%s}\n' "$(json_str "$*")"; exit 1; }

declare -A ARG=()
parse_args() {
    local bools=" $1 " k; shift
    while (($#)); do
        [[ $1 == --?* ]] || fail "unexpected argument '$1'"
        k=${1#--}; shift
        if [[ $bools == *" $k "* ]]; then ARG[$k]=1; continue; fi
        (($#)) || fail "--$k needs a value"
        ARG[$k]=$1; shift
    done
}

capabilities() {
    cat <<'JSON'
{"protocol": 1, "title": "Kafka", "commands": [
  {"name": "users.list", "group": "users", "title": "Users",
   "description": "App users (besides the admin), their prefix and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "users.credentials", "label": "credentials", "params": {"name": "user"}},
     {"command": "users.remove", "label": "remove", "params": {"name": "user"}}]},
  {"name": "users.add", "group": "users", "title": "Add user",
   "description": "A SCRAM-SHA-512 user allowed everything on topics, consumer groups and transactional ids prefixed 'NAME.', and nothing else.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$",
               "help": "lowercase letters, digits, '-' and '_', starting with a letter (max 49)"}],
   "output": "object"},
  {"name": "users.credentials", "group": "users", "title": "Get credentials",
   "description": "Client settings stored when the user was created.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"}],
   "output": "object"},
  {"name": "users.remove", "group": "users", "title": "Remove user",
   "description": "Delete the user, its ACLs and the stored credentials. Its topics are kept unless asked.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"},
              {"name": "delete_topics", "label": "Also delete every topic 'NAME.*'", "type": "bool"}],
   "confirm": "Remove user '{name}'?",
   "output": "message"},
  {"name": "topics.list", "group": "topics", "title": "Topics",
   "description": "Every topic on the broker.",
   "params": [], "output": "table", "auto": true}
]}
JSON
}

help() {
    cat <<EOF
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  users.list
  users.add --name NAME          user NAME with access to topics, groups and transactional
                                 ids prefixed "NAME." only; credentials saved to
                                 ${PROJECTS_DIR}/NAME.json
  users.credentials --name NAME
  users.remove --name NAME [--delete_topics]
                                 delete user NAME, its ACLs and its JSON (and its topics)
  topics.list
  capabilities                   the machine-readable form of this list

NAME: lowercase letters, digits, '-' and '_', starting with a letter (max 49).
EOF
}

# ── kafka helpers ─────────────────────────────────────────────────────────────────

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$NAME" == "$ADMIN" ]] && fail "'$NAME' is this broker's admin user"
    return 0
}

# SCRAM users, one per line.
scram_users() {
    "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --describe --entity-type users 2>/dev/null \
        | sed -n "s/^SCRAM credential configs for user-principal '\([^']*\)'.*/\1/p"
}

# Captured first: `scram_users | grep -q` would let grep exit early and, under pipefail,
# turn the writer's SIGPIPE into a false "not found".
user_exists() { local u; u="$(scram_users)"; grep -qxF "$1" <<< "$u"; }

# The prefixed ACL set for NAME — shared by add and remove so they always match.
acl() {
    local verb="$1"; shift
    "$BIN/kafka-acls.sh" --bootstrap-server "$BS" "$verb" "$@" \
        --allow-principal "User:${NAME}" --operation All \
        --resource-pattern-type prefixed \
        --topic "${NAME}." --group "${NAME}." --transactional-id "${NAME}." >/dev/null
}

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

SECRETS='["password","java_properties"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_add() {
    parse_name
    user_exists "$NAME" && fail "user '$NAME' already exists"

    local pass created
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

    "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter \
        --entity-type users --entity-name "$NAME" \
        --add-config "${MECH}=[password=${pass}]" >/dev/null || fail "could not create user '$NAME'"
    if ! acl --add; then
        "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter --entity-type users \
            --entity-name "$NAME" --delete-config "$MECH" >/dev/null 2>&1 || true
        fail "could not create the ACLs for '$NAME'"
    fi

    local host="${FH_KAFKA_HOST:-}" port="${FH_KAFKA_PORT:-}" bootstrap=""
    [[ -n "$host" && -n "$port" ]] && bootstrap="${host}:${port}"
    local jaas="org.apache.kafka.common.security.scram.ScramLoginModule required username=\\\"${NAME}\\\" password=\\\"${pass}\\\";"

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "project": "%s",\n' "$NAME"
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "mechanism": "%s",\n' "$MECH"
        printf '  "security_protocol": "SASL_SSL",\n'
        printf '  "bootstrap": %s,\n' "$([[ -n "$bootstrap" ]] && printf '"%s"' "$bootstrap" || printf null)"
        printf '  "topic_prefix": "%s.",\n' "$NAME"
        printf '  "group_prefix": "%s.",\n' "$NAME"
        printf '  "transactional_id_prefix": "%s.",\n' "$NAME"
        printf '  "java_properties": "bootstrap.servers=%s\\nsecurity.protocol=SASL_SSL\\nsasl.mechanism=%s\\nsasl.jaas.config=%s\\n",\n' \
            "$bootstrap" "$MECH" "$jaas"
        printf '  "internal_bootstrap": "%s",\n' "$BS"
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created user '$NAME' (topics, groups and transactional ids prefixed '${NAME}.' only). Credentials: $file" \
        "$(cat "$file")" "$SECRETS"
}

cmd_credentials() {
    parse_name
    local file="${PROJECTS_DIR}/${NAME}.json"
    [[ -f "$file" ]] || fail "no stored credentials for '$NAME'"
    reply "" "$(cat "$file")" "$SECRETS"
}

cmd_remove() {
    parse_name
    local delete_topics="${ARG[delete_topics]:-0}"
    local file="${PROJECTS_DIR}/${NAME}.json" did=0 msg=""
    if user_exists "$NAME"; then
        "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter --entity-type users \
            --entity-name "$NAME" --delete-config "$MECH" >/dev/null || fail "could not delete user '$NAME'"
        msg+="Deleted user '$NAME'."$'\n'; did=1
    fi
    # Removing ACLs that do not exist is a no-op, so this is always safe.
    acl --remove --force || fail "${msg}could not remove the ACLs of '$NAME'"
    if [[ -f "$file" ]]; then
        rm -f "$file"
        msg+="Removed $file."$'\n'; did=1
    fi

    local topics
    topics="$("$BIN/kafka-topics.sh" --bootstrap-server "$BS" --list 2>/dev/null | grep "^${NAME}\." || true)"
    if [[ -n "$topics" ]]; then
        if [[ "$delete_topics" == 1 ]]; then
            local t
            while IFS= read -r t; do
                "$BIN/kafka-topics.sh" --bootstrap-server "$BS" --delete --topic "$t" >/dev/null \
                    || fail "${msg}could not delete topic '$t'"
                msg+="Deleted topic '$t'."$'\n'
            done <<< "$topics"
        else
            msg+="Kept $(wc -l <<< "$topics") topic(s) prefixed '${NAME}.' (remove with delete_topics to delete them)."$'\n'
        fi
        did=1
    fi
    [[ $did -eq 1 ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_list() {
    local users out="" u creds
    users="$(scram_users | grep -vxF "$ADMIN" || true)"
    while IFS= read -r u; do
        [[ -n "$u" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${u}.json" ]] && creds="${u}.json"
        out+="${out:+,}[$(json_str "$u"),$(json_str "${u}."),$(json_str "$creds")]"
    done <<< "$users"
    local msg=""
    [[ -n "$out" ]] || msg="No users yet (besides the admin '$ADMIN')."
    reply "$msg" "{\"columns\":[\"user\",\"prefix\",\"credentials\"],\"rows\":[${out}]}"
}

cmd_topics() {
    local topics out="" t
    topics="$("$BIN/kafka-topics.sh" --bootstrap-server "$BS" --list)" || fail "could not list topics"
    while IFS= read -r t; do
        [[ -n "$t" ]] || continue
        out+="${out:+,}[$(json_str "$t")]"
    done <<< "$topics"
    local msg=""
    [[ -n "$out" ]] || msg="No topics yet."
    reply "$msg" "{\"columns\":[\"topic\"],\"rows\":[${out}]}"
}

cmd="${1:-help}"; shift || true
case "$cmd" in
    capabilities)      capabilities ;;
    users.list)        parse_args "" "$@"; cmd_list ;;
    users.add)         parse_args "" "$@"; cmd_add ;;
    users.credentials) parse_args "" "$@"; cmd_credentials ;;
    users.remove)      parse_args "delete_topics" "$@"; cmd_remove ;;
    topics.list)       parse_args "" "$@"; cmd_topics ;;
    help|-h|--help)    help ;;
    *)                 fail "unknown command '$cmd' (see: $(basename "$0") help)" ;;
esac
