#!/bin/bash
# ctl.sh — one user per app on this Kafka broker.
#
# Mounted into the container as /home/ctl.sh by the compose file. Run it there:
#     docker exec -it freeholdy_<project>_broker /home/ctl.sh add myapp
# (or from the web UI's exec on the `broker` service: /home/ctl.sh list).
#
#   add NAME                     create SCRAM user NAME, allowed everything on topics,
#                                consumer groups and transactional ids prefixed "NAME."
#                                (and nothing else); credentials go to
#                                /home/projects/NAME.json (mode 600)
#   remove NAME [--delete-topics]
#                                delete the user, its ACLs and the JSON; with
#                                --delete-topics also every topic named "NAME.*"
#   list                         users (other than the admin) and their credential files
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
# The tools are JVMs: don't let them inherit the broker's heap.
export KAFKA_HEAP_OPTS="-Xmx128m"

usage() {
    cat <<EOF
usage: $(basename "$0") add NAME | remove NAME [--delete-topics] | list

  add NAME       create user NAME with access to topics, groups and transactional
                 ids prefixed "NAME." only; save credentials to ${PROJECTS_DIR}/NAME.json
  remove NAME    delete user NAME, its ACLs and ${PROJECTS_DIR}/NAME.json
                 (--delete-topics: also delete every topic "NAME.*")
  list           show users and their credential files

NAME: lowercase letters, digits, '-' and '_', starting with a letter (max 49).
EOF
}

die() { echo "error: $*" >&2; exit 1; }

# Validate NAME (sets NAME).
parse_name() {
    [[ $# -ge 1 && -n "$1" ]] || { usage >&2; exit 2; }
    NAME="$1"
    [[ "$NAME" =~ ^[a-z][a-z0-9_-]{0,48}$ ]] \
        || die "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$NAME" == "$ADMIN" ]] && die "'$NAME' is this broker's admin user"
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

cmd_add() {
    parse_name "$@"
    user_exists "$NAME" && die "user '$NAME' already exists (see: $(basename "$0") list)"

    local pass created
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

    "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter \
        --entity-type users --entity-name "$NAME" \
        --add-config "${MECH}=[password=${pass}]" >/dev/null
    if ! acl --add; then
        "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter --entity-type users \
            --entity-name "$NAME" --delete-config "$MECH" >/dev/null 2>&1 || true
        die "could not create the ACLs for '$NAME'"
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

    echo "Created user '$NAME' (topics, groups and transactional ids prefixed '${NAME}.' only)."
    echo "Credentials: $file"
    [[ -n "$bootstrap" ]] && echo "  bootstrap: $bootstrap  (SASL_SSL, $MECH)"
    return 0
}

cmd_remove() {
    parse_name "${1:-}"
    local delete_topics=0
    [[ "${2:-}" == "--delete-topics" ]] && delete_topics=1
    [[ $# -le 2 && ( $# -lt 2 || $delete_topics -eq 1 ) ]] || { usage >&2; exit 2; }

    local file="${PROJECTS_DIR}/${NAME}.json" did=0
    if user_exists "$NAME"; then
        "$BIN/kafka-configs.sh" --bootstrap-server "$BS" --alter --entity-type users \
            --entity-name "$NAME" --delete-config "$MECH" >/dev/null
        echo "Deleted user '$NAME'."; did=1
    fi
    # Removing ACLs that do not exist is a no-op, so this is always safe.
    acl --remove --force
    if [[ -f "$file" ]]; then
        rm -f "$file"
        echo "Removed $file."; did=1
    fi

    local topics
    topics="$("$BIN/kafka-topics.sh" --bootstrap-server "$BS" --list 2>/dev/null | grep "^${NAME}\." || true)"
    if [[ -n "$topics" ]]; then
        if [[ $delete_topics -eq 1 ]]; then
            local t
            while IFS= read -r t; do
                "$BIN/kafka-topics.sh" --bootstrap-server "$BS" --delete --topic "$t" >/dev/null
                echo "Deleted topic '$t'."
            done <<< "$topics"
        else
            echo "Kept $(wc -l <<< "$topics") topic(s) prefixed '${NAME}.' (add --delete-topics to delete them)."
        fi
        did=1
    fi
    [[ $did -eq 1 ]] || die "nothing named '$NAME' found"
}

cmd_list() {
    local users
    users="$(scram_users | grep -vxF "$ADMIN" || true)"
    if [[ -z "$users" ]]; then
        echo "No users yet (besides the admin '$ADMIN'). Add one: $(basename "$0") add NAME"
        return 0
    fi
    printf '%-24s %-26s %s\n' USER PREFIX CREDENTIALS
    local u creds
    while IFS= read -r u; do
        creds="-"
        [[ -f "${PROJECTS_DIR}/${u}.json" ]] && creds="${u}.json"
        printf '%-24s %-26s %s\n' "$u" "${u}." "$creds"
    done <<< "$users"
}

case "${1:-}" in
    add)    shift; cmd_add "$@" ;;
    remove) shift; cmd_remove "$@" ;;
    list)   cmd_list ;;
    -h|--help|help) usage ;;
    *) usage >&2; exit 2 ;;
esac
