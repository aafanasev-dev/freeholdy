#!/bin/bash
# cmd.sh — freeholdy command interface for the redis plugin (contract: plugins/CMD_SH.md).
# One ACL user per app on this Redis server.
#
# Installed into the container as /cmd.sh by start.sh; the service carries the label
# freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_redis /cmd.sh users.add --name myapp
#
#   users.list                         app users (everyone but `default`, the admin)
#   users.add --name NAME              ACL user NAME limited to keys and pub/sub channels
#                                      prefixed "NAME:", without admin or dangerous commands;
#                                      credentials go to /home/projects/NAME.json (mode 600)
#   users.credentials --name NAME      the stored credentials
#   users.remove --name NAME [--delete_keys]
#                                      delete the user and the JSON; with --delete_keys also
#                                      every key "NAME:*"
#
# redis-cli is already authenticated as the admin through REDISCLI_AUTH (compose file).
# ACL changes are written to /data/users.acl with ACL SAVE, so they survive restarts.
# FH_REDIS_HOST / FH_REDIS_PORT say how clients reach this server from outside.

set -euo pipefail

PROJECTS_DIR=/home/projects
NAME_RE='^[a-z][a-z0-9_-]{0,48}$'
# What an app user may run: everything but admin and dangerous commands (FLUSHALL, KEYS,
# CONFIG, DEBUG, …), plus the harmless commands client libraries call on connect.
APP_RULES=(+@all -@admin -@dangerous +info "+client|setname" "+client|getname" "+client|id"
           "+client|info" "+client|setinfo")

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
{"protocol": 1, "title": "Redis", "commands": [
  {"name": "users.list", "group": "users", "title": "Users",
   "description": "App users (besides the admin), their key prefix and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "users.credentials", "label": "credentials", "params": {"name": "user"}},
     {"command": "users.remove", "label": "remove", "params": {"name": "user"}}]},
  {"name": "users.add", "group": "users", "title": "Add user",
   "description": "An ACL user limited to keys and pub/sub channels prefixed 'NAME:', without admin or dangerous commands.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$",
               "help": "lowercase letters, digits, '-' and '_', starting with a letter (max 49)"}],
   "output": "object"},
  {"name": "users.credentials", "group": "users", "title": "Get credentials",
   "description": "Connection details stored when the user was created.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"}],
   "output": "object"},
  {"name": "users.remove", "group": "users", "title": "Remove user",
   "description": "Delete the user and its stored credentials. Its keys are kept unless asked.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"},
              {"name": "delete_keys", "label": "Also delete every key 'NAME:*'", "type": "bool"}],
   "confirm": "Remove user '{name}'?",
   "output": "message"}
]}
JSON
}

help() {
    cat <<USAGE
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  users.list
  users.add --name NAME          user NAME limited to keys and channels prefixed "NAME:";
                                 credentials saved to ${PROJECTS_DIR}/NAME.json
  users.credentials --name NAME
  users.remove --name NAME [--delete_keys]
                                 delete user NAME and its JSON (and its keys)
  capabilities                   the machine-readable form of this list

NAME: lowercase letters, digits, '-' and '_', starting with a letter (max 49).
USAGE
}

# ── redis helpers ─────────────────────────────────────────────────────────────────

rcli() { redis-cli --no-auth-warning "$@"; }

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$NAME" == default ]] && fail "'default' is this server's admin user"
    return 0
}

# Captured first: `rcli | grep -q` would let grep exit early and, under pipefail, turn the
# writer's SIGPIPE into a false "not found".
app_users() { local u; u="$(rcli ACL USERS)"; grep -vxF default <<< "$u" || true; }
user_exists() { local u; u="$(app_users)"; grep -qxF "$1" <<< "$u"; }

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

# Run a redis command that must answer OK; prints the answer otherwise.
ok_cmd() { local out; out="$(rcli "$@" 2>&1)"; [[ "$out" == OK ]] || { echo "$out"; return 1; }; }

SECRETS='["password","url"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_add() {
    parse_name
    user_exists "$NAME" && fail "user '$NAME' already exists"

    local pass created out
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    out="$(ok_cmd ACL SETUSER "$NAME" reset on ">${pass}" "~${NAME}:*" "&${NAME}:*" "${APP_RULES[@]}")" \
        || fail "could not create user '$NAME': $out"
    if ! out="$(ok_cmd ACL SAVE)"; then
        rcli ACL DELUSER "$NAME" >/dev/null 2>&1 || true
        fail "could not save the ACL file: $out"
    fi

    local host="${FH_REDIS_HOST:-}" port="${FH_REDIS_PORT:-}" url="null"
    [[ -n "$host" && -n "$port" ]] && url="\"rediss://${NAME}:${pass}@${host}:${port}\""

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "host": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "port": %s,\n' "${port:-null}"
        printf '  "tls": true,\n'
        printf '  "url": %s,\n' "$url"
        printf '  "key_prefix": "%s:",\n' "$NAME"
        printf '  "channel_prefix": "%s:",\n' "$NAME"
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created user '$NAME' (keys and channels prefixed '${NAME}:' only). Credentials: $file" \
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
    local file="${PROJECTS_DIR}/${NAME}.json" did=0 msg="" out
    if user_exists "$NAME"; then
        rcli ACL DELUSER "$NAME" >/dev/null || fail "could not delete user '$NAME'"
        out="$(ok_cmd ACL SAVE)" || fail "deleted user '$NAME' but could not save the ACL file: $out"
        msg+="Deleted user '$NAME'."$'\n'; did=1
    fi
    if [[ -f "$file" ]]; then
        rm -f "$file"
        msg+="Removed $file."$'\n'; did=1
    fi

    local keys count=0
    keys="$(rcli --scan --pattern "${NAME}:*")"
    [[ -n "$keys" ]] && count="$(wc -l <<< "$keys")"
    if (( count > 0 )); then
        if [[ "${ARG[delete_keys]:-0}" == 1 ]]; then
            # Batches of 500 per UNLINK; key names travel as argv, never through a shell.
            xargs -d '\n' -n 500 redis-cli --no-auth-warning UNLINK <<< "$keys" >/dev/null \
                || fail "${msg}could not delete the keys '${NAME}:*'"
            msg+="Deleted ${count} key(s) prefixed '${NAME}:'."$'\n'
        else
            msg+="Kept ${count} key(s) prefixed '${NAME}:' (remove with delete_keys to delete them)."$'\n'
        fi
        did=1
    fi
    [[ $did -eq 1 ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_list() {
    local users out="" u creds
    users="$(app_users)"
    while IFS= read -r u; do
        [[ -n "$u" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${u}.json" ]] && creds="${u}.json"
        out+="${out:+,}[$(json_str "$u"),$(json_str "${u}:"),$(json_str "$creds")]"
    done <<< "$users"
    local msg=""
    [[ -n "$out" ]] || msg="No users yet (besides the admin)."
    reply "$msg" "{\"columns\":[\"user\",\"prefix\",\"credentials\"],\"rows\":[${out}]}"
}

cmd="${1:-help}"; shift || true
case "$cmd" in
    capabilities)      capabilities ;;
    users.list)        parse_args "" "$@"; cmd_list ;;
    users.add)         parse_args "" "$@"; cmd_add ;;
    users.credentials) parse_args "" "$@"; cmd_credentials ;;
    users.remove)      parse_args "delete_keys" "$@"; cmd_remove ;;
    help|-h|--help)    help ;;
    *)                 fail "unknown command '$cmd' (see: $(basename "$0") help)" ;;
esac
