# `install.sh` and the install wizard

A plugin may ship an `install.sh`. freeholdy runs it in phases, in the project directory it
staged the plugin into, with these environment variables:

| Variable | Meaning |
|---|---|
| `PLUGIN_DIR` | the plugin's source directory |
| `PROJECT_DIR`, `PROJECT_NAME` | the project's directory and name |
| `PROJECTS_DIR`, `DATA_DIR` | freeholdy's projects and data directories (absolute) |
| `BASE_DOMAIN`, `FREEHOLDY_PORT` | the server's base domain and API port |
| `PORT_RANGE_START`, `PORT_RANGE_END` | the loopback port range freeholdy allocates from |
| `NGINX_STREAMS_DIR`, `STREAM_SNI_PORT` | nginx stream support (TCP plugins) |
| `FH_INSTALL_LIB` | the shared helper library, `plugins/_lib/install-lib.sh` |
| `SERVICE_<SVC>_LOCAL_PORT` | (`post` only) each exposed compose service's loopback port |

The phases:

- **`pre`** runs before `docker compose up`, synchronously. It writes `.env`, secrets and
  generated config.
- **`post`** runs in the background after the containers start. It configures the running
  app (an admin account through its API, say) and writes a credentials file. Its output is not
  shown to the user, so anything the user must see belongs in `pre`.

## Plugins that need answers: the install wizard

A plugin that needs input from the user declares its questions instead of prompting. In
`plugin.json`:

```json
{ "deploy_mode": "compose", "interactive": true, "wizard": true }
```

`wizard` requires a compose plugin with `interactive: true` and an `install.sh`; it is
ignored (and logged) otherwise. `interactive` stays: a client that does not know the wizard
still drives the install the old way, with the same questions asked on a terminal.

**Every new plugin that needs user input must be a wizard plugin: declare its questions with
`fh_field`, check them in `fh_check`, and never call `read` itself.**

### How an install runs

1. `POST /plugins/{plugin}/add` stages the project and answers `job.status:
   "waiting_interactive"` with `wizard: true` and `ws_path`.
2. `GET {ws_path}/questions` runs `install.sh questions` on the project's host and returns the
   questions.
3. The client shows them (the web UI as a form, `fhcli plugin-add` as prompts) and sends
   `POST {ws_path}/answers` with `{"answers": {"name": value, …}}`.
   - The server first checks the answers against the declaration (required, type, pattern,
     options; fields hidden by `show_if` are dropped), then runs `install.sh validate` on the
     host.
   - Any problem is a 422 with one `{loc: ["body", "answers", <field>], msg}` per field (a
     message for no particular field has `loc: ["body", "answers"]`).
   - Accepted answers are kept **in memory** (they carry passwords) for an hour.
4. The client connects `ws_path` as usual. The server runs `install.sh pre` with the answers
   and `FH_WIZARD=1`, streams its output, then provisions and builds as for any plugin.
5. Cancelling the wizard is `DELETE /projects/{name}?delete_volumes=false`: nothing has run.

### `install.sh questions`

Prints one JSON object:

```json
{"protocol": 1, "title": "PostgreSQL", "intro": "Markdown shown above the form",
 "fields": [
   {"name": "existing_data", "type": "select", "label": "Existing data folder",
    "options": ["keep", "wipe"], "default": "keep", "help": "…", "section": "Existing data"},
   {"name": "confirm_wipe", "type": "string", "label": "Type the project name to confirm",
    "required": true, "show_if": {"existing_data": ["wipe"]}},
   {"name": "public_port", "type": "int", "default": "15432", "required": true,
    "show_if": {"mode": ["port", "both"]}}
 ]}
```

Fields use the parameter vocabulary of `cmd.sh` (see `CMD_SH.md`):

- `name`: lowercase, `^[a-z][a-z0-9_]*$`.
- `type`: one of `string`, `password`, `text`, `int`, `bool` or `select`.
- `label`, `required`, `default`, `help` and `options` (for a select).
- `pattern`: a regular expression. It is checked by bash, Go, JavaScript and Python, so keep
  it to the common subset: no POSIX classes like `[[:space:]]` and no `\s`/`\d`.

Two additions:

- **`show_if`**: `{field: [values]}`. The field is shown, and its answer used, only while
  that field has one of the values; a bool is `"true"`/`"false"`.
- **`section`**: a heading the field is grouped under.

The questions are computed on the host **each time**, so they can depend on its state:
- A keep/wipe question appears only when a data folder exists.
- Defaults can come from an earlier `.env`, a detected public IP, or the next free port.
- A select can leave out an option that is unavailable here.

A missing prerequisite is a refusal: print why to stderr and exit non-zero (`fh_fail`). The
API returns that message as a 400, and the web UI shows it before any form appears.

### `install.sh validate`

Receives every answer as `ANSWER_<NAME>` (upper-case) with `FH_WIZARD=1`, and prints:

```json
{"ok": false, "errors": {"public_port": "port 15432 is already in use"}}
```

This is where checks that need the host go: `ss` for a port in use, another project's
claim on a port, `mkdir -p` of a folder, a confirmation that must equal the project name.

### `install.sh pre` with `FH_WIZARD=1`

It reads the answers from `ANSWER_*`, runs the checks again (the host may have changed since
the form was sent) and stops with the problems on stderr instead of prompting. Without
`FH_WIZARD` it prompts on the terminal: that is the fallback for older clients.

## The library: `plugins/_lib/install-lib.sh`

Source it first:

```bash
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"
```

`_lib` has no `plugin.json`, so it is not a plugin. The plugins directory is mirrored to
nodes, so the path works there too.

**Wizard functions**

| Function | Purpose |
|---|---|
| `fh_field NAME TYPE LABEL [opts]` | declare a question. Options: `default=V`, `required`, `pattern=RE`, `help=TEXT`, `options=a\|b\|c`, `show_if=FIELD=v1\|v2`, `section=TEXT`. |
| `fh_wizard PHASE TITLE INTRO` | handles `questions` and `validate` (both exit), and for `pre` collects the answers (or prompts). Any other phase returns at once. |
| `fh_get NAME` | an answer: `""` for a hidden field, `true`/`false` for a bool. |
| `fh_true NAME` | is a bool answer true? |
| `fh_set NAME VALUE` | override an answer. |
| `fh_err FIELD MSG` | in `fh_check`, refuse an answer (`FIELD` `""` = no particular field). |
| `fh_fail MSG` | stop with a message, in any phase. |

**Helpers**

| Function | Purpose |
|---|---|
| `fh_env_get KEY [FILE]` | a value from the project `.env` (undoes single quotes). |
| `fh_env_set KEY VALUE [FILE]` | write `KEY='VALUE'` to the project `.env`, replacing an earlier line. |
| `fh_in_dir DIR SCRIPT` | run an `sh` script as root in a helper container with host folder `DIR` at `/d` (data folders belong to a container's uid). |
| `fh_dir_has_data DIR` | does the host folder exist and hold anything (left by an earlier install)? |
| `fh_require_sni WHAT` | in `fh_fields`: fail unless nginx stream support is installed and the shared SNI port is free for nginx. |
| `fh_sni_stream` | write `nginx-stream.json` for an SNI-only TCP endpoint. |
| `fh_gen_pass [BYTES]` | a hex secret, without the `tr \| head` SIGPIPE trap. |
| `fh_public_ip` | the base domain's A record, else what ipify sees. |
| `fh_tcp_listening PORT` / `fh_udp_listening PORT` | is the port bound on this host? |
| `fh_port_number_problem PORT` | prints why a port is not a usable unprivileged port. |
| `fh_json STR` | a JSON string literal. |

`fh_fields` and `fh_check` must not print to stdout: in the `questions` and `validate` phases
stdout is the JSON.

## Skeleton

```bash
#!/bin/bash
set -euo pipefail
PHASE="${1:-post}"
source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"

fh_fields() {
    fh_field admin_user string "Admin username" default=admin required \
        pattern='^[a-z][a-z0-9_-]*$' help="lowercase letters, digits, _ and -"
    fh_field admin_password password "Admin password" help="blank = auto-generate"
    fh_field port int "Public port" default=2022 required
}
fh_check() {
    local msg
    if ! msg="$(fh_port_number_problem "$(fh_get port)")"; then
        fh_err port "$msg"
    elif fh_tcp_listening "$(fh_get port)"; then
        fh_err port "port $(fh_get port) is already in use"
    fi
}
fh_wizard "$PHASE" "My app" "My app at **https://myapp.${BASE_DOMAIN}**."

if [[ "$PHASE" == "pre" ]]; then
    PASS="$(fh_get admin_password)"
    PASS="${PASS:-$(fh_gen_pass)}"
    printf "ADMIN_USER='%s'\nADMIN_PASS='%s'\nPORT='%s'\n" \
        "$(fh_get admin_user)" "$PASS" "$(fh_get port)" >> "${PROJECT_DIR}/.env"
    exit 0
fi

# post phase …
```

Try a script by hand in a staged copy:

```bash
FH_WIZARD=1 bash install.sh questions | python3 -m json.tool
FH_WIZARD=1 ANSWER_PORT=22 bash install.sh validate
```

## Versions and updates: `update.sh`

Every plugin declares a version in `plugin.json` (`"version": "1.2.0"`, major.minor.patch; a
test fails without one). **Bump it whenever the plugin's files change**: an installed project
whose active version runs an older plugin version is offered an update. The web UI shows an
"update plugin → vX" button, `fhcli plugin-update PROJECT` runs it, and the route is
`POST /projects/{name}/plugin-update`.

An update does this, in order:

1. Runs **`update.sh`**, if the new plugin version ships one (see below). If it refuses, nothing
   is changed.
2. Stages the plugin's files again over the project directory, exactly as the install did.
   - **Kept:** the project's `.env`, `nginx-stream.json`, credentials files and anything else
     the install generated.
   - **Not removed:** a file the new version no longer ships stays in place.
3. Runs a normal blue/green deploy. Compose plugins are re-provisioned first, so new services
   get their ports and subdomains. Named volumes carry the data over, and the previous version
   stays available to roll back to.

`install.sh`'s `pre` and `post` phases **never run on an update**: they would ask the wizard's
questions again and generate new passwords.

**`update.sh`** is where a new version migrates what an install produced: add a variable the new
compose file needs to `.env`, rewrite `nginx-stream.json`, move a file. Rules:

- **No terminal.** It never prompts, and the install wizard is not available.
- **Idempotent.** It may run against a project that is already half migrated.
- **Version-aware.** `FROM_VERSION` (empty when the installed version is unknown) and
  `TO_VERSION` tell it what to do.
- **Exit codes.** Exit 0 to go ahead. Any other code stops the update, and its output is shown
  to the user.
- **Environment.** It gets the same variables as `install.sh` (`PROJECT_NAME`, `PROJECT_DIR`,
  `DATA_DIR`, `BASE_DOMAIN`, `FH_INSTALL_LIB`, …), with `PROJECT_DIR` as the working directory.
- **Nodes.** For a project on a node it runs there, against the synced project files.

```bash
#!/bin/bash
# update.sh — 1.1.0 added REDIS_TIMEOUT to the compose file.
set -euo pipefail
cd "$PROJECT_DIR"
grep -q '^REDIS_TIMEOUT=' .env || echo 'REDIS_TIMEOUT=0' >> .env
```
