#!/bin/bash
# cmd.sh — freeholdy command interface for the mongodb plugin (contract: plugins/CMD_SH.md).
# One database + one user per app on this MongoDB server.
#
# Installed into the container as /cmd.sh by the compose entrypoint; the service carries the
# label freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_mongo /cmd.sh databases.create --name myapp
#
#   databases.list                     app databases, their size and credentials file
#   databases.create --name NAME       user NAME (defined in database NAME) with readWrite +
#                                      dbAdmin on NAME only; credentials go to
#                                      /home/projects/NAME.json (mode 600)
#   databases.remove --name NAME       drop that database, the user and the JSON
#   databases.credentials --name NAME  the stored credentials
#   users.list                         every user (the admin included) and its roles
#
# Talks to mongod over localhost as the admin ($MONGO_INITDB_ROOT_USERNAME/PASSWORD from the
# compose file). Values reach the JavaScript through the environment, never by pasting them
# into the script. FH_MONGO_HOST / FH_MONGO_PORT say how clients reach this server.

set -euo pipefail

PROJECTS_DIR=/home/projects
NAME_RE='^[a-z][a-z0-9_-]{0,48}$'
RESERVED=" admin config local "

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
{"protocol": 1, "title": "MongoDB", "commands": [
  {"name": "databases.list", "group": "databases", "title": "Databases",
   "description": "App databases on this server, their size and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "databases.credentials", "label": "credentials", "params": {"name": "database"}},
     {"command": "databases.remove", "label": "remove", "params": {"name": "database"}}]},
  {"name": "databases.create", "group": "databases", "title": "Create database",
   "description": "A database plus a user of the same name that can reach it only. Credentials are stored on the server.",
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
   "description": "Every user on the server, with the database it is defined in and its roles.",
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

# ── mongo helpers ─────────────────────────────────────────────────────────────────

# mjs JS — run JS as the admin; prints what it print()s, or the error (exit 1).
mjs() {
    local out
    if ! out="$(mongosh --quiet mongodb://localhost:27017/admin --eval \
        "db.auth(process.env.MONGO_INITDB_ROOT_USERNAME, process.env.MONGO_INITDB_ROOT_PASSWORD); $1" 2>&1)"; then
        tail -n 3 <<< "$out"
        return 1
    fi
    printf '%s' "$out"
}

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$RESERVED" == *" $NAME "* ]] && fail "'$NAME' is a MongoDB system database"
    return 0
}

# Does user NAME exist in database NAME?
user_exists() {
    local out
    out="$(N="$NAME" mjs 'print(db.getSiblingDB(process.env.N).getUser(process.env.N) ? "yes" : "no")')" \
        || fail "could not query MongoDB: $out"
    [[ "$out" == yes ]]
}

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

SECRETS='["password","url","internal_url"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_create() {
    parse_name
    user_exists && fail "database user '$NAME' already exists"

    local pass created out
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    out="$(N="$NAME" P="$pass" mjs 'db.getSiblingDB(process.env.N).createUser({user: process.env.N,
        pwd: process.env.P, roles: [{role: "readWrite", db: process.env.N}, {role: "dbAdmin", db: process.env.N}]})')" \
        || fail "could not create user '$NAME': $out"

    local host="${FH_MONGO_HOST:-}" port="${FH_MONGO_PORT:-}" url="null"
    [[ -n "$host" && -n "$port" ]] && \
        url="\"mongodb://${NAME}:${pass}@${host}:${port}/${NAME}?tls=true&directConnection=true&authSource=${NAME}\""

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "database": "%s",\n' "$NAME"
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "auth_source": "%s",\n' "$NAME"
        printf '  "host": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "port": %s,\n' "${port:-null}"
        printf '  "tls": true,\n'
        printf '  "url": %s,\n' "$url"
        printf '  "internal_url": "mongodb://%s:%s@localhost:27017/%s?authSource=%s",\n' "$NAME" "$pass" "$NAME" "$NAME"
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
    local file="${PROJECTS_DIR}/${NAME}.json" msg="" out found
    found="$(N="$NAME" mjs 'const d = db.getSiblingDB(process.env.N);
        const u = d.getUser(process.env.N) ? 1 : 0;
        const x = db.adminCommand({listDatabases: 1, nameOnly: true}).databases.some(e => e.name === process.env.N) ? 1 : 0;
        print(u + " " + x)')" || fail "could not query MongoDB: $found"
    if [[ "$found" == "1 "* ]]; then
        out="$(N="$NAME" mjs 'db.getSiblingDB(process.env.N).dropUser(process.env.N)')" \
            || fail "could not drop user '$NAME': $out"
        msg+="Dropped user '$NAME'."$'\n'
    fi
    if [[ "$found" == *" 1" ]]; then
        out="$(N="$NAME" mjs 'db.getSiblingDB(process.env.N).dropDatabase()')" \
            || fail "${msg}could not drop database '$NAME': $out"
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
    # One "name<TAB>bytes" per app database: a database that has a same-named user, or a
    # non-system database that exists (bytes "-" when it holds no data yet).
    lines="$(mjs 'const sizes = {};
        db.adminCommand({listDatabases: 1}).databases.forEach(d => { sizes[d.name] = d.sizeOnDisk; });
        const names = new Set(Object.keys(sizes).filter(n => !["admin", "config", "local"].includes(n)));
        db.getSiblingDB("admin").system.users.find({}, {user: 1, db: 1}).forEach(u => {
            if (u.db !== "admin" && u.user === u.db) names.add(u.db); });
        [...names].sort().forEach(n => print(n + "\t" + (n in sizes ? sizes[n] : "-")))')" \
        || fail "could not list databases: $lines"
    while IFS=$'\t' read -r name size; do
        [[ -n "$name" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${name}.json" ]] && creds="${name}.json"
        [[ "$size" =~ ^[0-9]+$ ]] && size="$(( size / 1024 )) KiB"
        out+="${out:+,}[$(json_str "$name"),$(json_str "$size"),$(json_str "$creds")]"
    done <<< "$lines"
    local msg=""
    [[ -n "$out" ]] || msg="No app databases yet."
    reply "$msg" "{\"columns\":[\"database\",\"size\",\"credentials\"],\"rows\":[${out}]}"
}

cmd_users() {
    local lines out="" user db roles
    lines="$(mjs 'db.getSiblingDB("admin").system.users.find({}, {user: 1, db: 1, roles: 1}).sort({db: 1, user: 1})
        .forEach(u => print(u.user + "\t" + u.db + "\t" + u.roles.map(r => r.role + "@" + r.db).join(", ")))')" \
        || fail "could not list users: $lines"
    while IFS=$'\t' read -r user db roles; do
        [[ -n "$user" ]] || continue
        out+="${out:+,}[$(json_str "$user"),$(json_str "$db"),$(json_str "$roles")]"
    done <<< "$lines"
    reply "" "{\"columns\":[\"user\",\"defined_in\",\"roles\"],\"rows\":[${out}]}"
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
