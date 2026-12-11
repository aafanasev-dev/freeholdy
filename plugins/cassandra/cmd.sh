#!/bin/bash
# cmd.sh — freeholdy command interface for the cassandra plugin (contract: plugins/CMD_SH.md).
# One keyspace + one login role per app on this Cassandra node.
#
# Installed into the container as /cmd.sh by the compose entrypoint; the service carries the
# label freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_cassandra /cmd.sh databases.create --name myapp
#
#   databases.list                     app keyspaces and whether credentials are stored
#   databases.create --name NAME       keyspace NAME (SimpleStrategy, replication 1) + login
#                                      role NAME with ALL PERMISSIONS on it only;
#                                      credentials go to /home/projects/NAME.json (mode 600)
#   databases.remove --name NAME       drop that keyspace, the role and the JSON
#   databases.credentials --name NAME  the stored credentials
#   users.list                         every role: superuser? login?
#
# cqlsh logs in as the admin role (FH_CASSANDRA_ADMIN_USER/PASSWORD from the compose file).
# NAME is checked against a strict pattern before it is used as a quoted identifier, and
# passwords are hex. FH_CASSANDRA_HOST / FH_CASSANDRA_PORT say how clients reach the node.

set -euo pipefail

PROJECTS_DIR=/home/projects
ADMIN="${FH_CASSANDRA_ADMIN_USER:-admin}"
# Keyspace names: letters, digits and underscores, at most 48 characters.
NAME_RE='^[a-z][a-z0-9_]{0,47}$'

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
{"protocol": 1, "title": "Cassandra", "commands": [
  {"name": "databases.list", "group": "databases", "title": "Keyspaces",
   "description": "App keyspaces on this node and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "databases.credentials", "label": "credentials", "params": {"name": "keyspace"}},
     {"command": "databases.remove", "label": "remove", "params": {"name": "keyspace"}}]},
  {"name": "databases.create", "group": "databases", "title": "Create keyspace",
   "description": "A keyspace plus a login role of the same name with every permission on it and nothing else. Credentials are stored on the server.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_]{0,47}$",
               "help": "lowercase letters, digits and '_', starting with a letter (max 48)"}],
   "output": "object"},
  {"name": "databases.credentials", "group": "databases", "title": "Get credentials",
   "description": "Connection details stored when the keyspace was created.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_]{0,47}$"}],
   "output": "object"},
  {"name": "databases.remove", "group": "databases", "title": "Remove keyspace",
   "description": "Drop the keyspace, its role and the stored credentials.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_]{0,47}$"}],
   "confirm": "Drop keyspace '{name}' and its role? All its data is lost.",
   "output": "message"},
  {"name": "users.list", "group": "users", "title": "Roles",
   "description": "Every role on the node, whether it is a superuser and whether it can log in.",
   "params": [], "output": "table", "auto": true}
]}
JSON
}

help() {
    cat <<USAGE
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  databases.list
  databases.create --name NAME       keyspace NAME + a login role that can reach it only;
                                     credentials saved to ${PROJECTS_DIR}/NAME.json
  databases.credentials --name NAME
  databases.remove --name NAME       drop keyspace NAME, its role and its JSON
  users.list
  capabilities                       the machine-readable form of this list

NAME: lowercase letters, digits and '_', starting with a letter (max 48).
USAGE
}

# ── cassandra helpers ─────────────────────────────────────────────────────────────

# cq CQL — run as the admin; prints cqlsh's output, or its error (exit 1).
cq() {
    local out err rc=0
    err="$(mktemp)"
    out="$(cqlsh --no-color -u "$ADMIN" -p "${FH_CASSANDRA_ADMIN_PASSWORD:-}" -e "$1" 127.0.0.1 2>"$err")" || rc=$?
    if (( rc != 0 )) || grep -q 'Error' "$err"; then
        grep -v 'password on the command line' "$err" | tail -n 3
        rm -f "$err"
        return 1
    fi
    rm -f "$err"
    printf '%s' "$out"
}

# rows — cqlsh table output on stdin → one row per line, cells joined by tabs (trimmed).
rows() {
    awk -F'|' '
        /^-+(\+-+)*$/ { body = 1; next }
        body && /^[[:space:]]*$/ { body = 0; next }
        body {
            line = ""
            for (i = 1; i <= NF; i++) { c = $i; gsub(/^ +| +$/, "", c); line = line (i > 1 ? "\t" : "") c }
            print line
        }'
}

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits and '_', starting with a letter (max 48)"
    [[ "$NAME" == system* ]] && fail "'$NAME' is reserved for Cassandra's system keyspaces"
    [[ "$NAME" == "$ADMIN" || "$NAME" == cassandra ]] && fail "'$NAME' is this node's admin role"
    return 0
}

keyspace_exists() {
    local out
    out="$(cq "SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = '${1}'")" \
        || fail "could not query Cassandra: $out"
    [[ -n "$(rows <<< "$out")" ]]
}
role_exists() {
    local out
    out="$(cq "SELECT role FROM system_auth.roles WHERE role = '${1}'")" || fail "could not query Cassandra: $out"
    [[ -n "$(rows <<< "$out")" ]]
}

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

SECRETS='["password"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_create() {
    parse_name
    role_exists "$NAME" && fail "role '$NAME' already exists"

    local pass created out ks_made=0
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    if ! keyspace_exists "$NAME"; then
        out="$(cq "CREATE KEYSPACE \"${NAME}\" WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}")" \
            || fail "could not create keyspace '$NAME': $out"
        ks_made=1
    fi
    if ! out="$(cq "CREATE ROLE \"${NAME}\" WITH PASSWORD = '${pass}' AND LOGIN = true;
                    GRANT ALL PERMISSIONS ON KEYSPACE \"${NAME}\" TO \"${NAME}\";")"; then
        cq "DROP ROLE IF EXISTS \"${NAME}\"" >/dev/null 2>&1 || true
        [[ $ks_made -eq 1 ]] && { cq "DROP KEYSPACE IF EXISTS \"${NAME}\"" >/dev/null 2>&1 || true; }
        fail "could not create role '$NAME': $out"
    fi

    local host="${FH_CASSANDRA_HOST:-}" port="${FH_CASSANDRA_PORT:-}"
    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "keyspace": "%s",\n' "$NAME"
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "host": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "port": %s,\n' "${port:-null}"
        printf '  "tls": true,\n'
        printf '  "tls_server_name": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "local_datacenter": "datacenter1",\n'
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created keyspace '$NAME' and its role (it can reach '$NAME' only). Credentials: $file" \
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
    local file="${PROJECTS_DIR}/${NAME}.json" msg="" out
    if role_exists "$NAME"; then
        out="$(cq "DROP ROLE \"${NAME}\"")" || fail "could not drop role '$NAME': $out"
        msg+="Dropped role '$NAME'."$'\n'
    fi
    if keyspace_exists "$NAME"; then
        out="$(cq "DROP KEYSPACE \"${NAME}\"")" || fail "${msg}could not drop keyspace '$NAME': $out"
        msg+="Dropped keyspace '$NAME'."$'\n'
    fi
    if [[ -f "$file" ]]; then
        rm -f "$file"
        msg+="Removed $file."$'\n'
    fi
    [[ -n "$msg" ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_list() {
    local out lines rows_json="" name creds
    out="$(cq "SELECT keyspace_name FROM system_schema.keyspaces")" || fail "could not list keyspaces: $out"
    lines="$(rows <<< "$out" | grep -v '^system' | sort || true)"
    while IFS= read -r name; do
        [[ -n "$name" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${name}.json" ]] && creds="${name}.json"
        rows_json+="${rows_json:+,}[$(json_str "$name"),$(json_str "$creds")]"
    done <<< "$lines"
    local msg=""
    [[ -n "$rows_json" ]] || msg="No app keyspaces yet."
    reply "$msg" "{\"columns\":[\"keyspace\",\"credentials\"],\"rows\":[${rows_json}]}"
}

cmd_users() {
    local out lines rows_json="" role super login
    out="$(cq "SELECT role, is_superuser, can_login FROM system_auth.roles")" || fail "could not list roles: $out"
    lines="$(rows <<< "$out" | sort || true)"
    while IFS=$'\t' read -r role super login; do
        [[ -n "$role" ]] || continue
        rows_json+="${rows_json:+,}[$(json_str "$role"),$(json_str "$super"),$(json_str "$login")]"
    done <<< "$lines"
    reply "" "{\"columns\":[\"role\",\"superuser\",\"login\"],\"rows\":[${rows_json}]}"
}

cmd="${1:-help}"; shift || true
case "$cmd" in
    capabilities)          capabilities ;;
    databases.list)        parse_args "" "$@"; cmd_list ;;
    databases.create)      parse_args "" "$@"; cmd_create ;;
    databases.credentials) parse_args "" "$@"; cmd_credentials ;;
    databases.remove)      parse_args "" "$@"; cmd_remove ;;
    users.list)            parse_args "" "$@"; cmd_users ;;
    help|-h|--help)        help ;;
    *)                     fail "unknown command '$cmd' (see: $(basename "$0") help)" ;;
esac
