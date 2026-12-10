#!/bin/bash
# cmd.sh — freeholdy command interface for the postgresql plugin (contract: plugins/CMD_SH.md).
# One database + one login user per app on this server.
#
# Installed into the container as /cmd.sh by the compose entrypoint; the service carries the
# label freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_db /cmd.sh databases.create --name myapp
#
#   databases.list                     databases with their owner and credentials file
#   databases.create --name NAME       database NAME + login user NAME that can connect to
#                                      NAME only; credentials go to /home/projects/NAME.json
#   databases.remove --name NAME       drop that database (open sessions are terminated),
#                                      the user and the JSON
#   databases.credentials --name NAME  the stored credentials
#   users.list                         login users with the databases they own
#
# /home/projects is a host folder ({DATA_DIR}/postgresql-projects/<project>), so the JSON
# files survive container restarts and redeploys. NAME may contain '-', which becomes '_'
# in the database/user name (SQL identifiers); the JSON keeps NAME as given.
#
# Talks to the server as the superuser the cluster was created with ($POSTGRES_USER) over
# the local socket. FH_PG_HOST / FH_PG_SNI_PORT / FH_PG_PUBLIC_PORT (set by the plugin's
# compose file) say how clients reach this server from outside.

set -euo pipefail

PROJECTS_DIR=/home/projects
SU="${POSTGRES_USER:-postgres}"
MAIN_DB="${POSTGRES_DB:-$SU}"
export PGPASSWORD="${POSTGRES_PASSWORD:-}"   # local auth is trust; this is a fallback
NAME_RE='^[a-z_][a-z0-9_-]{0,62}$'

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
{"protocol": 1, "title": "PostgreSQL", "commands": [
  {"name": "databases.list", "group": "databases", "title": "Databases",
   "description": "App databases on this server, their owner and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "databases.credentials", "label": "credentials", "params": {"name": "database"}},
     {"command": "databases.remove", "label": "remove", "params": {"name": "database"}}]},
  {"name": "databases.create", "group": "databases", "title": "Create database",
   "description": "A database plus a login user of the same name that can connect to it only. Credentials are stored on the server.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z_][a-z0-9_-]{0,62}$",
               "help": "lowercase letters, digits, '-' and '_', starting with a letter or '_'; '-' becomes '_' in SQL"}],
   "output": "object"},
  {"name": "databases.credentials", "group": "databases", "title": "Get credentials",
   "description": "Connection details stored when the database was created.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z_][a-z0-9_-]{0,62}$"}],
   "output": "object"},
  {"name": "databases.remove", "group": "databases", "title": "Remove database",
   "description": "Drop the database (open sessions are terminated), its user and the stored credentials.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z_][a-z0-9_-]{0,62}$"}],
   "confirm": "Drop database '{name}' and its user? All its data is lost.",
   "output": "message"},
  {"name": "users.list", "group": "users", "title": "Users",
   "description": "Login users (besides the server's own superuser) and the databases they own. A user is created together with its database.",
   "params": [], "output": "table", "auto": true}
]}
JSON
}

help() {
    cat <<EOF
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  databases.list
  databases.create --name NAME       database + user NAME (access to that database only),
                                     credentials saved to ${PROJECTS_DIR}/NAME.json
  databases.credentials --name NAME
  databases.remove --name NAME       drop database NAME, user NAME and its JSON
  users.list
  capabilities                       the machine-readable form of this list

NAME: lowercase letters, digits, '-' and '_', starting with a letter or '_'.
EOF
}

# ── postgres helpers ──────────────────────────────────────────────────────────────

# Run SQL against database $1 (default: the main one), unaligned + tuples only.
sql() {
    local db="$MAIN_DB"
    if [[ $# -gt 1 ]]; then db="$1"; shift; fi
    psql -X -q -v ON_ERROR_STOP=1 -h /var/run/postgresql -U "$SU" -d "$db" -tA -c "$1"
}

# Validate --name and derive the SQL identifier (sets NAME and IDENT).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter or '_' (max 63)"
    IDENT="${NAME//-/_}"
    if [[ "$IDENT" == "$MAIN_DB" || "$IDENT" == "$SU" || "$IDENT" == postgres || "$IDENT" == template0 || "$IDENT" == template1 ]]; then
        fail "'$IDENT' is reserved on this server (its own database/user)"
    fi
}

role_exists() { [[ "$(sql "SELECT 1 FROM pg_roles WHERE rolname = '$1'")" == 1 ]]; }
db_exists()   { [[ "$(sql "SELECT 1 FROM pg_database WHERE datname = '$1'")" == 1 ]]; }

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

# The credentials file of NAME/IDENT: the name as given, or its '_' form with '-'.
creds_file() {
    local f
    for f in "${PROJECTS_DIR}/$1.json" "${PROJECTS_DIR}/${1//-/_}.json" "${PROJECTS_DIR}/${1//_/-}.json"; do
        [[ -f "$f" ]] && { echo "$f"; return 0; }
    done
    return 1
}

SECRETS='["password","sni_url","port_url","internal_url"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_create() {
    parse_name
    role_exists "$IDENT" && fail "user '$IDENT' already exists"
    db_exists "$IDENT"   && fail "database '$IDENT' already exists"

    local pass created
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

    sql "CREATE ROLE \"$IDENT\" LOGIN PASSWORD '$pass'" >/dev/null || fail "could not create user '$IDENT'"
    sql "COMMENT ON ROLE \"$IDENT\" IS 'managed by cmd.sh'" >/dev/null
    if ! sql "CREATE DATABASE \"$IDENT\" OWNER \"$IDENT\"" >/dev/null; then
        sql "DROP ROLE IF EXISTS \"$IDENT\"" >/dev/null || true
        fail "could not create database '$IDENT'"
    fi

    # Every database grants CONNECT to PUBLIC by default, so a new user could log into the
    # others. Take that away everywhere (the superuser and owners are unaffected), then
    # grant the new user its own database. Run on each create: it also covers databases
    # created since the last one.
    local d
    while IFS= read -r d; do
        [[ -n "$d" ]] && sql "REVOKE CONNECT ON DATABASE \"$d\" FROM PUBLIC" >/dev/null
    done < <(sql "SELECT datname FROM pg_database WHERE datallowconn")
    sql "GRANT CONNECT ON DATABASE \"$IDENT\" TO \"$IDENT\"" >/dev/null
    sql "$IDENT" "REVOKE ALL ON SCHEMA public FROM PUBLIC; GRANT ALL ON SCHEMA public TO \"$IDENT\"" >/dev/null

    local host="${FH_PG_HOST:-}" sni_port="${FH_PG_SNI_PORT:-}" pub_port="${FH_PG_PUBLIC_PORT:-}"
    local sni_url="" port_url=""
    if [[ -n "$host" && -n "$sni_port" ]]; then
        sni_url="postgresql://${IDENT}:${pass}@${host}:${sni_port}/${IDENT}?sslmode=verify-full&sslnegotiation=direct&sslrootcert=system"
    fi
    if [[ -n "$host" && -n "$pub_port" ]]; then
        port_url="postgresql://${IDENT}:${pass}@${host}:${pub_port}/${IDENT}?sslmode=require"
    fi

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "project": "%s",\n' "$NAME"
        printf '  "database": "%s",\n' "$IDENT"
        printf '  "user": "%s",\n' "$IDENT"
        printf '  "password": "%s",\n' "$pass"
        printf '  "host": "%s",\n' "$host"
        printf '  "sni_port": %s,\n' "${sni_port:-null}"
        printf '  "public_port": %s,\n' "${pub_port:-null}"
        printf '  "sni_url": %s,\n' "$([[ -n "$sni_url" ]] && printf '"%s"' "$sni_url" || printf null)"
        printf '  "port_url": %s,\n' "$([[ -n "$port_url" ]] && printf '"%s"' "$port_url" || printf null)"
        printf '  "internal_url": "postgresql://%s:%s@localhost:5432/%s",\n' "$IDENT" "$pass" "$IDENT"
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created database '$IDENT' and user '$IDENT' (access to '$IDENT' only). Credentials: $file" \
        "$(cat "$file")" "$SECRETS"
}

cmd_credentials() {
    parse_name
    local file
    file="$(creds_file "$NAME")" || fail "no stored credentials for '$NAME'"
    reply "" "$(cat "$file")" "$SECRETS"
}

cmd_remove() {
    parse_name
    local msg="" did=0 f
    if db_exists "$IDENT"; then
        sql "DROP DATABASE \"$IDENT\" WITH (FORCE)" >/dev/null || fail "could not drop database '$IDENT'"
        msg+="Dropped database '$IDENT'."$'\n'; did=1
    fi
    if role_exists "$IDENT"; then
        # Objects the user owns in other databases would block DROP ROLE; it can only
        # connect to its own database, which is gone now, so this is normally a no-op.
        sql "DROP ROLE \"$IDENT\"" >/dev/null \
            || fail "${msg}user '$IDENT' still owns objects elsewhere — reassign or drop them first"
        msg+="Dropped user '$IDENT'."$'\n'; did=1
    fi
    while f="$(creds_file "$NAME")"; do
        rm -f "$f"
        msg+="Removed $f."$'\n'; did=1
    done
    [[ $did -eq 1 ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_databases_list() {
    local rows out="" db owner creds f
    rows="$(sql "
        SELECT d.datname, r.rolname
        FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba
        WHERE d.datallowconn AND NOT d.datistemplate AND d.datname <> '$MAIN_DB' AND d.datname <> 'postgres'
        ORDER BY d.datname")"
    while IFS='|' read -r db owner; do
        [[ -n "$db" ]] || continue
        creds="-"
        f="$(creds_file "$db")" && creds="$(basename "$f")"
        out+="${out:+,}[$(json_str "$db"),$(json_str "$owner"),$(json_str "$creds")]"
    done <<< "$rows"
    local msg=""
    [[ -n "$out" ]] || msg="No app databases yet. Create one with databases.create."
    reply "$msg" "{\"columns\":[\"database\",\"owner\",\"credentials\"],\"rows\":[${out}]}"
}

cmd_users_list() {
    local rows out="" user dbs note
    rows="$(sql "
        SELECT r.rolname,
               COALESCE((SELECT string_agg(d.datname, ', ' ORDER BY d.datname)
                         FROM pg_database d WHERE d.datdba = r.oid), ''),
               COALESCE(shobj_description(r.oid, 'pg_authid'), '')
        FROM pg_roles r
        WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname NOT LIKE 'pg\\_%'
        ORDER BY r.rolname")"
    while IFS='|' read -r user dbs note; do
        [[ -n "$user" ]] || continue
        out+="${out:+,}[$(json_str "$user"),$(json_str "${dbs:--}"),$(json_str "$note")]"
    done <<< "$rows"
    local msg=""
    [[ -n "$out" ]] || msg="No users yet (besides the server's own '$SU')."
    reply "$msg" "{\"columns\":[\"user\",\"databases\",\"note\"],\"rows\":[${out}]}"
}

cmd="${1:-help}"; shift || true
case "$cmd" in
    capabilities)          capabilities ;;
    databases.list)        parse_args "" "$@"; cmd_databases_list ;;
    databases.create)      parse_args "" "$@"; cmd_create ;;
    databases.credentials) parse_args "" "$@"; cmd_credentials ;;
    databases.remove)      parse_args "" "$@"; cmd_remove ;;
    users.list)            parse_args "" "$@"; cmd_users_list ;;
    help|-h|--help)        help ;;
    *)                     fail "unknown command '$cmd' (see: $(basename "$0") help)" ;;
esac
