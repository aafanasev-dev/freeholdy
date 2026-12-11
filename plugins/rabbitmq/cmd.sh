#!/bin/bash
# cmd.sh — freeholdy command interface for the rabbitmq plugin (contract: plugins/CMD_SH.md).
# One user + one virtual host per app on this RabbitMQ broker.
#
# Installed into the container as /cmd.sh by the compose entrypoint; the service carries the
# label freeholdy.cmd, so the web UI's "manage" window, `fhcli cmd` and
# POST /projects/{name}/commands/{command} run it. By hand:
#     docker exec freeholdy_<project>_amqp /cmd.sh users.add --name myapp
#
#   users.list                         app users (everyone but the admin) and their vhost
#   users.add --name NAME              vhost NAME + user NAME with full rights on it only
#                                      (tag "management": it can log in to the UI and see
#                                      its own vhost); credentials go to
#                                      /home/projects/NAME.json (mode 600)
#   users.credentials --name NAME      the stored credentials
#   users.remove --name NAME [--delete_vhost]
#                                      delete the user and the JSON; with --delete_vhost also
#                                      the vhost NAME with every queue and message in it
#   vhosts.list                        every virtual host with its queue and message counts
#
# rabbitmqctl talks to the local node through the Erlang cookie in $HOME
# (/var/lib/rabbitmq), so it needs no password. FH_RABBITMQ_HOST / FH_RABBITMQ_PORT /
# FH_RABBITMQ_UI_HOST say how clients reach this broker from outside.

set -euo pipefail

PROJECTS_DIR=/home/projects
ADMIN="${FH_RABBITMQ_ADMIN_USER:-admin}"
NAME_RE='^[a-z][a-z0-9_-]{0,48}$'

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
{"protocol": 1, "title": "RabbitMQ", "commands": [
  {"name": "users.list", "group": "users", "title": "Users",
   "description": "App users (besides the admin), their virtual host and whether credentials are stored.",
   "params": [], "output": "table", "auto": true,
   "row_actions": [
     {"command": "users.credentials", "label": "credentials", "params": {"name": "user"}},
     {"command": "users.remove", "label": "remove", "params": {"name": "user"}}]},
  {"name": "users.add", "group": "users", "title": "Add user",
   "description": "A virtual host NAME plus a user NAME with full rights on it and nothing else. It can also log in to the management UI.",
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
   "description": "Delete the user and its stored credentials. Its virtual host (queues, messages) is kept unless asked.",
   "params": [{"name": "name", "label": "Name", "type": "string", "required": true,
               "pattern": "^[a-z][a-z0-9_-]{0,48}$"},
              {"name": "delete_vhost", "label": "Also delete the virtual host 'NAME' with its queues and messages", "type": "bool"}],
   "confirm": "Remove user '{name}'?",
   "output": "message"},
  {"name": "vhosts.list", "group": "vhosts", "title": "Virtual hosts",
   "description": "Every virtual host with its number of queues and messages.",
   "params": [], "output": "table", "auto": true}
]}
JSON
}

help() {
    cat <<USAGE
usage: $(basename "$0") COMMAND [--param VALUE …]     (prints JSON — see plugins/CMD_SH.md)

  users.list
  users.add --name NAME          vhost NAME + user NAME with full rights on it only;
                                 credentials saved to ${PROJECTS_DIR}/NAME.json
  users.credentials --name NAME
  users.remove --name NAME [--delete_vhost]
                                 delete user NAME and its JSON (and its vhost)
  vhosts.list
  capabilities                   the machine-readable form of this list

NAME: lowercase letters, digits, '-' and '_', starting with a letter (max 49).
USAGE
}

# ── rabbitmq helpers ──────────────────────────────────────────────────────────────

# rctl ARGS… — rabbitmqctl without banners (list_* calls add --no-table-headers); prints the error and fails on a problem.
rctl() {
    local out
    out="$(rabbitmqctl -q "$@" 2>&1)" || { printf '%s' "$out"; return 1; }
    printf '%s' "$out"
}

# Validate --name (sets NAME).
parse_name() {
    NAME="${ARG[name]:-}"
    [[ -n "$NAME" ]] || fail "--name is required"
    [[ "$NAME" =~ $NAME_RE ]] \
        || fail "'$NAME' is not a valid name — lowercase letters, digits, '-' and '_', starting with a letter (max 49)"
    [[ "$NAME" == "$ADMIN" ]] && fail "'$NAME' is this broker's admin user"
    return 0
}

# "name" per line, admin left out (on a failure: the error, exit 1).
app_users() {
    local out
    out="$(rctl list_users --no-table-headers)" || { printf 'could not list users: %s' "$out"; return 1; }
    cut -f1 <<< "$out" | grep -vxF "$ADMIN" || true
}
user_exists() { local u; u="$(app_users)" || fail "$u"; grep -qxF "$1" <<< "$u"; }
vhost_exists() {
    local v
    v="$(rctl list_vhosts --no-table-headers name)" || fail "could not list vhosts: $v"
    grep -qxF "$1" <<< "$v"
}

gen_pass() { od -An -tx1 -N16 /dev/urandom | tr -d ' \n'; }

SECRETS='["password","url"]'

# ── commands ──────────────────────────────────────────────────────────────────────

cmd_add() {
    parse_name
    user_exists "$NAME" && fail "user '$NAME' already exists"

    local pass created out
    pass="$(gen_pass)"
    created="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    if ! vhost_exists "$NAME"; then
        out="$(rctl add_vhost "$NAME")" || fail "could not create vhost '$NAME': $out"
    fi
    out="$(rctl add_user "$NAME" "$pass")" || fail "could not create user '$NAME': $out"
    if ! out="$(rctl set_permissions -p "$NAME" "$NAME" '.*' '.*' '.*' && rctl set_user_tags "$NAME" management)"; then
        rctl delete_user "$NAME" >/dev/null 2>&1 || true
        fail "could not grant '$NAME' its vhost: $out"
    fi

    local host="${FH_RABBITMQ_HOST:-}" port="${FH_RABBITMQ_PORT:-}" ui="${FH_RABBITMQ_UI_HOST:-}" url="null"
    [[ -n "$host" && -n "$port" ]] && url="\"amqps://${NAME}:${pass}@${host}:${port}/${NAME}\""

    mkdir -p "$PROJECTS_DIR"
    local file="${PROJECTS_DIR}/${NAME}.json" tmp
    tmp="$(mktemp "${PROJECTS_DIR}/.${NAME}.XXXXXX")"
    chmod 600 "$tmp"
    {
        printf '{\n'
        printf '  "user": "%s",\n' "$NAME"
        printf '  "password": "%s",\n' "$pass"
        printf '  "vhost": "%s",\n' "$NAME"
        printf '  "host": %s,\n' "$([[ -n "$host" ]] && printf '"%s"' "$host" || printf null)"
        printf '  "port": %s,\n' "${port:-null}"
        printf '  "tls": true,\n'
        printf '  "url": %s,\n' "$url"
        printf '  "management_ui": %s,\n' "$([[ -n "$ui" ]] && printf '"https://%s/"' "$ui" || printf null)"
        printf '  "created_at": "%s"\n' "$created"
        printf '}\n'
    } > "$tmp"
    mv "$tmp" "$file"

    reply "Created user '$NAME' with its own vhost '$NAME'. Credentials: $file" "$(cat "$file")" "$SECRETS"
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
        out="$(rctl delete_user "$NAME")" || fail "could not delete user '$NAME': $out"
        msg+="Deleted user '$NAME'."$'\n'; did=1
    fi
    if [[ -f "$file" ]]; then
        rm -f "$file"
        msg+="Removed $file."$'\n'; did=1
    fi
    if vhost_exists "$NAME"; then
        if [[ "${ARG[delete_vhost]:-0}" == 1 ]]; then
            out="$(rctl delete_vhost "$NAME")" || fail "${msg}could not delete vhost '$NAME': $out"
            msg+="Deleted vhost '$NAME' with its queues and messages."$'\n'
        else
            msg+="Kept vhost '$NAME' (remove with delete_vhost to delete it and its messages)."$'\n'
        fi
        did=1
    fi
    [[ $did -eq 1 ]] || fail "nothing named '$NAME' found"
    reply "${msg%$'\n'}"
}

cmd_list() {
    local users out="" u creds vhost
    users="$(app_users)" || fail "$users"
    while IFS= read -r u; do
        [[ -n "$u" ]] || continue
        creds="-"
        [[ -f "${PROJECTS_DIR}/${u}.json" ]] && creds="${u}.json"
        vhost="$(rctl list_user_permissions --no-table-headers "$u" 2>/dev/null | cut -f1 | paste -sd, - || true)"
        out+="${out:+,}[$(json_str "$u"),$(json_str "${vhost:--}"),$(json_str "$creds")]"
    done <<< "$users"
    local msg=""
    [[ -n "$out" ]] || msg="No users yet (besides the admin '$ADMIN')."
    reply "$msg" "{\"columns\":[\"user\",\"vhost\",\"credentials\"],\"rows\":[${out}]}"
}

cmd_vhosts() {
    local vhosts out="" v queues messages qs
    vhosts="$(rctl list_vhosts --no-table-headers name)" || fail "could not list vhosts: $vhosts"
    while IFS= read -r v; do
        [[ -n "$v" ]] || continue
        qs="$(rctl list_queues --no-table-headers -p "$v" messages 2>/dev/null || true)"
        queues=0; messages=0
        if [[ -n "$qs" ]]; then
            queues="$(wc -l <<< "$qs")"
            messages="$(awk '{ s += $1 } END { print s + 0 }' <<< "$qs")"
        fi
        out+="${out:+,}[$(json_str "$v"),${queues},${messages}]"
    done <<< "$vhosts"
    reply "" "{\"columns\":[\"vhost\",\"queues\",\"messages\"],\"rows\":[${out}]}"
}

cmd="${1:-help}"; shift || true
case "$cmd" in
    capabilities)      capabilities ;;
    users.list)        parse_args "" "$@"; cmd_list ;;
    users.add)         parse_args "" "$@"; cmd_add ;;
    users.credentials) parse_args "" "$@"; cmd_credentials ;;
    users.remove)      parse_args "delete_vhost" "$@"; cmd_remove ;;
    vhosts.list)       parse_args "" "$@"; cmd_vhosts ;;
    help|-h|--help)    help ;;
    *)                 fail "unknown command '$cmd' (see: $(basename "$0") help)" ;;
esac
