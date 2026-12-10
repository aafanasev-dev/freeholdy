# `cmd.sh` — the plugin command interface (protocol 1)

Every plugin ships a `cmd.sh`, the one way freeholdy (API, CLI, web UI) manages what lives
*inside* the plugin: users, databases, tokens, credentials. The web UI's **⚙ manage** window
is generated entirely from what the script declares, so a plugin needs no UI code.

## Wiring it into the plugin

1. The script is `/cmd.sh` in the container that can do the work (the database server, the
   broker…), and it must be executable. For a stock image, bind-mount it from the project
   dir (`./cmd.sh:/cmd.sh:ro`, with `chmod 755` in `install.sh`), or `install -m 755` it in
   an entrypoint. For your own image, `COPY` it.
2. That container carries the label **`freeholdy.cmd: "1"`**. In compose this is a
   `labels:` entry on the service; in a Dockerfile it is `LABEL freeholdy.cmd=1`. The label
   is the only thing freeholdy looks at: no label, no commands, whatever the image contains.
3. freeholdy runs `docker exec <container> /cmd.sh <args…>` as the image's default user,
   argv only (never through a shell), with a 120 s timeout. Output is capped at 1 MiB.
   Only admins can list or run commands.

The script must not need a TTY or stdin, and must not depend on `jq`/python: most stock
images do not have them. The skeleton below is plain bash. (Use `sh`-compatible code and a
`#!/bin/sh` shebang only if the image has no bash.)

## `/cmd.sh capabilities` — compulsory

Prints one JSON object describing every command:

```json
{
  "protocol": 1,
  "title": "PostgreSQL",
  "commands": [
    {
      "name": "databases.create",
      "group": "databases",
      "title": "Create database",
      "description": "A database plus a login user that can reach only it.",
      "params": [
        {"name": "name", "label": "Name", "type": "string", "required": true,
         "pattern": "^[a-z_][a-z0-9_-]{0,62}$", "help": "lowercase letters, digits, '-' and '_'"}
      ],
      "output": "object"
    },
    {
      "name": "databases.list", "group": "databases", "title": "Databases",
      "params": [], "output": "table", "auto": true,
      "row_actions": [
        {"command": "databases.credentials", "label": "credentials", "params": {"name": "database"}},
        {"command": "databases.remove", "label": "remove", "params": {"name": "database"}}
      ]
    }
  ]
}
```

| Command field | Meaning |
|---|---|
| `name` | `group.verb`, lowercase (`[a-z][a-z0-9_-]*` parts joined by `.`). `capabilities` and `help` are reserved. |
| `group` | Tab in the UI. Defaults to the part of `name` before the first dot. |
| `title`, `description` | Button label and the line under it. |
| `params` | Declared parameters (below). Only these ever reach the script. |
| `output` | `message` (default) · `table` · `object` — how the UI draws `data`. |
| `confirm` | Optional question asked before running; `{param}` is replaced by that value. Use it for anything destructive. |
| `auto` | `true` = run when the group opens and after every successful command in the group. Only for read-only commands without required params (lists). |
| `row_actions` | For a `table`: a button per row running `command`, with `params` mapping *param name → column name*. |

| Param field | Meaning |
|---|---|
| `name` | `[a-z][a-z0-9_]*` — becomes `--name` on the command line. |
| `type` | `string` (default) · `password` · `text` (multi-line) · `int` · `bool` · `select` |
| `required`, `default`, `help`, `label` | As they say. |
| `pattern` | A regular expression the value must match (checked by the server and the UI). The server uses Go's RE2: no back-references or look-arounds. |
| `options` | For `select`: the allowed values. |

## Running a command

```
/cmd.sh <command> --<param> <value> … [--<bool-param>]
```

Parameters come in declared order. Empty optional ones are left out. A `bool` is a bare
flag, present only when true. The server has already checked required/type/pattern/options
and refuses newlines (except `text`) and NUL bytes, but **the script must still quote
everything it uses and validate names it builds SQL or paths from**. The values come from
an admin, but they cross a trust boundary.

The script prints **one JSON object on stdout**:

```json
{"ok": true, "message": "Created database 'app'.", "data": {...}, "secret": ["password"]}
```

- `data` for `output: "table"`: `{"columns": ["database", "owner"], "rows": [["app", "app"], …]}`.
  Cells are strings (or numbers/null).
- `data` for `output: "object"`: a flat `{"key": value}` object.
- `secret`: keys (object) or column names (table) the UI masks behind *reveal*/*copy*.
- Failure: exit non-zero and print `{"ok": false, "error": "what went wrong"}`. If stdout is
  not JSON, freeholdy shows stdout (on success) or stderr (on failure) as the message.

Nothing else may go to stdout. Send chatter from tools to stderr or `/dev/null`.

`/cmd.sh help` prints a human-readable summary for people in an exec shell.

## Standard command names

When a plugin has the concept, it **must** use these names, so the CLI, the UI and scripts
look the same across plugins. Add anything else as your own `group.verb`.

| Name | Params | Output |
|---|---|---|
| `users.list` | — | table |
| `users.add` | `name` (+ plugin-specific) | object with the credentials |
| `users.remove` | `name` | message |
| `users.credentials` | `name` | object |
| `users.token` | `name` (or none) | object with a `token` key |
| `databases.list` | — | table |
| `databases.create` | `name` | object with the credentials |
| `databases.remove` | `name` | message |
| `databases.credentials` | `name` | object |

Mark passwords, tokens and URLs that embed them as `secret`.

## Skeleton

```bash
#!/bin/bash
# cmd.sh — freeholdy command interface for <plugin>. Contract: plugins/CMD_SH.md.
set -euo pipefail

json_str() {   # $1 → a JSON string literal
    local s=$1
    s=${s//\\/\\\\}; s=${s//\"/\\\"}; s=${s//$'\n'/\\n}; s=${s//$'\r'/\\r}; s=${s//$'\t'/\\t}
    printf '"%s"' "$s"
}
reply() {      # reply MESSAGE [DATA_JSON] [SECRET_JSON_ARRAY]
    printf '{"ok":true,"message":%s,"data":%s,"secret":%s}\n' "$(json_str "$1")" "${2:-null}" "${3:-[]}"
}
fail() { printf '{"ok":false,"error":%s}\n' "$(json_str "$*")"; exit 1; }

declare -A ARG=()
parse_args() { # parse_args "BOOL_PARAM …" "$@"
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
{"protocol": 1, "title": "Example", "commands": [
  {"name": "users.list", "title": "Users", "params": [], "output": "table", "auto": true},
  {"name": "users.add", "title": "Add user", "output": "object",
   "params": [{"name": "name", "required": true, "pattern": "^[a-z][a-z0-9_-]{0,31}$"}]}
]}
JSON
}

cmd_users_list() {
    reply "" '{"columns":["user"],"rows":[["alice"]]}'
}
cmd_users_add() {
    local name=${ARG[name]:-}; [[ -n $name ]] || fail "--name is required"
    # … create it …
    reply "Created user '$name'." "{\"user\":$(json_str "$name"),\"password\":$(json_str "$pass")}" '["password"]'
}

cmd=${1:-help}; shift || true
case "$cmd" in
    capabilities) capabilities ;;
    users.list)   parse_args "" "$@"; cmd_users_list ;;
    users.add)    parse_args "" "$@"; cmd_users_add ;;
    help|-h|--help) echo "usage: $0 capabilities | users.list | users.add --name N" ;;
    *) fail "unknown command '$cmd'" ;;
esac
```

Test it by hand before wiring it up:

```bash
docker exec <container> /cmd.sh capabilities | python3 -m json.tool
docker exec <container> /cmd.sh users.add --name alice
fhcli commands <project>                 # what freeholdy sees
fhcli cmd <project> users.add name=alice
```
