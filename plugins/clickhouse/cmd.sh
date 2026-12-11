#!/bin/bash
# cmd.sh — freeholdy command interface for the clickhouse plugin (contract: plugins/CMD_SH.md).
# One database + one user per app on this ClickHouse server.
#
# Installed into the container as /cmd.sh by the compose entrypoint; the service carries the
# label freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_native /cmd.sh databases.create --name myapp
#
#   databases.list                     app databases, their size and credentials file
#   databases.create --name NAME       database NAME + user NAME (sha256 password, default
#                                      database NAME) with ALL on NAME.* only; credentials
#                                      go to /home/projects/NAME.json (mode 600)
#   databases.remove --name NAME       drop that database, the user and the JSON
#   databases.credentials --name NAME  the stored credentials
#   users.list                         every SQL user and the databases it has grants on
#
# clickhouse-client logs in as the admin through CLICKHOUSE_USER/CLICKHOUSE_PASSWORD (the
# compose file). NAME is checked against a strict pattern before it is used as a quoted
# identifier, and passwords are hex. FH_CLICKHOUSE_HOST / FH_CLICKHOUSE_PORT /
# FH_CLICKHOUSE_HTTP_HOST say how clients reach this server from outside.

set -euo pipefail

PROJECTS_DIR=/home/projects
ADMIN="${CLICKHOUSE_USER:-default}"
NAME_RE='^[a-z][a-z0-9_-]{0,48}$'
RESERVED=" system default information_schema "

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
{"protocol": 1, "title": "ClickHouse", "commands": [
  {"name": "databases.list", "group": "databases", "title": "Databases",
   "description": "App databases on this server, their size on disk and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "databases.credentials", "label": "credentials", "params": {"name": "database"}},
     {"command": "databases.remove", "label": "remove", "params": {"name": "database"}}]},
  {"name": "databases.create", "group": "databases", "title": "Create database",
   "description": "A database plus a user of the same name with every right on it and nothing else. Credentials are stored on the server.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$",
               "help": "lowercase letters, digits, '-' and '_', starting with a letter (max 49)"}],
   "output": "object"},
  {"name": "databases.credentials", "group": "databases", "title": "Get credentials",
   "description": "Connection details stored when the database was created.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"}],
   "output": "object"},
  {"name": "databases.remove", "group": "databases", "title": "Remove database",
   "description": "Drop the database, its user and the stored credentials.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"}],
   "confirm": "Drop database '{name}' and its user? All its data is lost.",
   "output": "message"},
  {"name": "users.list", "group": "users", "title": "Users",
   "description": "Users created with SQL and the databases they have grants on (the admin is defined in the server config).",
   "params": [], "output": "table", "auto": true}
]}
JSON
}

help() {
    cat <<USAGE
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  databases.list
  databases.create --name NAME       database NAME + a user that can reach it only;
                                     credentials saved to ${PROJECTS_DIR}/NAME.json
  databases.credentials --name NAME
  databases.remove --name NAME       drop database NAME, its user and its JSON
  users.list
  capabilities                       the machine-readable form of this list

NAME: lowercase letters, digits, '-' and '_', starting with a letter (max 49).
USAGE
}

# ── clickhouse helpers ────────────────────────────────────────────────────────────

# chq SQL — run as the admin, TSV out; prints the error and returns 1 on failure.
chq() {
    local out
    out="$(clickhouse-client --format TSV -q "$1" 2>&1)" || { tail -n 3 <<< "$out"; return 1; }
    printf '%s' "$out"
}

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$RESERVED" == *" $NAME "* ]] && fail "'$NAME' is a ClickHouse system database"
    [[ "$NAME" == "$ADMIN" ]] && fail "'$NAME' is this server's admin user"
    return 0
}

# exists users|databases NAME
exists() {
    local out
    out="$(chq "SELECT count() FROM system.$1 WHERE name = '${2}'")" || fail "could not query ClickHouse: $out"
    [[ "$out" != 0 ]]
}

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

SECRETS='["password","url","http_url"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_create() {
    parse_name
    exists users "$NAME" && fail "user '$NAME' already exists"

    local pass created out db_made=0
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    if ! exists databases "$NAME"; then
        out="$(chq "CREATE DATABASE \`${NAME}\`")" || fail "could not create database '$NAME': $out"
        db_made=1
    fi
    if ! out="$(chq "CREATE USER \`${NAME}\` IDENTIFIED WITH sha256_password BY '${pass}' DEFAULT DATABASE \`${NAME}\`")" \
        || ! out="$(chq "GRANT ALL ON \`${NAME}\`.* TO \`${NAME}\`")"; then
        chq "DROP USER IF EXISTS \`${NAME}\`" >/dev/null 2>&1 || true
        [[ $db_made -eq 1 ]] && { chq "DROP DATABASE IF EXISTS \`${NAME}\`" >/dev/null 2>&1 || true; }
        fail "could not create user '$NAME': $out"
    fi

    local host="${FH_CLICKHOUSE_HOST:-}" port="${FH_CLICKHOUSE_PORT:-}" http="${FH_CLICKHOUSE_HTTP_HOST:-}"
    local url="null" http_url="null"
    [[ -n "$host" && -n "$port" ]] && url="\"clickhouse://${NAME}:${pass}@${host}:${port}/${NAME}?secure=true\""
    [[ -n "$http" ]] && http_url="\"https://${NAME}:${pass}@${http}/?database=${NAME}\""

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "database": "%s",\n' "$NAME"
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "host": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "port": %s,\n' "${port:-null}"
        printf '  "secure": true,\n'
        printf '  "url": %s,\n' "$url"
        printf '  "http_url": %s,\n' "$http_url"
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created database '$NAME' and its user (it can reach '$NAME' only). Credentials: $file" \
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
    if exists users "$NAME"; then
        out="$(chq "DROP USER \`${NAME}\`")" || fail "could not drop user '$NAME': $out"
        msg+="Dropped user '$NAME'."$'\n'
    fi
    if exists databases "$NAME"; then
        out="$(chq "DROP DATABASE \`${NAME}\` SYNC")" || fail "${msg}could not drop database '$NAME': $out"
        msg+="Dropped database '$NAME'."$'\n'
    fi
    if [[ -f "$file" ]]; then
        rm -f "$file"
        msg+="Removed $file."$'\n'
    fi
    [[ -n "$msg" ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_list() {
    local lines out="" name size creds
    lines="$(chq "SELECT d.name, formatReadableSize(ifNull(p.bytes, 0))
        FROM system.databases AS d
        LEFT JOIN (SELECT database, sum(bytes_on_disk) AS bytes FROM system.parts WHERE active GROUP BY database) AS p
            ON p.database = d.name
        WHERE lower(d.name) NOT IN ('system', 'default', 'information_schema')
        ORDER BY d.name")" || fail "could not list databases: $lines"
    while IFS=$'\t' read -r name size; do
        [[ -n "$name" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${name}.json" ]] && creds="${name}.json"
        out+="${out:+,}[$(json_str "$name"),$(json_str "$size"),$(json_str "$creds")]"
    done <<< "$lines"
    local msg=""
    [[ -n "$out" ]] || msg="No app databases yet."
    reply "$msg" "{\"columns\":[\"database\",\"size\",\"credentials\"],\"rows\":[${out}]}"
}

cmd_users() {
    local lines out="" user dbs
    lines="$(chq "SELECT u.name, arrayStringConcat(arraySort(groupUniqArrayIf(g.database, g.database != '')), ', ')
        FROM system.users AS u
        LEFT JOIN system.grants AS g ON g.user_name = u.name
        WHERE u.storage != 'users_xml'
        GROUP BY u.name ORDER BY u.name")" || fail "could not list users: $lines"
    while IFS=$'\t' read -r user dbs; do
        [[ -n "$user" ]] || continue
        out+="${out:+,}[$(json_str "$user"),$(json_str "${dbs:--}")]"
    done <<< "$lines"
    local msg=""
    [[ -n "$out" ]] || msg="No users yet (besides the admin '$ADMIN')."
    reply "$msg" "{\"columns\":[\"user\",\"databases\"],\"rows\":[${out}]}"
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
