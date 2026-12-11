# shellcheck shell=bash
# freeholdy plugin install library — sourced by plugins/*/install.sh:
#
#   source "${FH_INSTALL_LIB:-${PLUGIN_DIR}/../_lib/install-lib.sh}"
#
# It holds the install wizard (declare questions once; freeholdy renders them as a form in
# the web UI and as prompts in fhcli, and hands the answers back) and a few helpers every
# plugin needs. The contract is plugins/INSTALL_SH.md. Requires bash 4 (associative arrays).
#
# A wizard script defines two functions and calls fh_wizard:
#
#   fh_fields() {             # declare the questions; may inspect the host for defaults
#       fh_field admin_user string "Admin username" default=admin required pattern='^[a-z]+$'
#   }
#   fh_check() {              # host-side checks of the answers (optional)
#       [[ "$(fh_get admin_user)" != root ]] || fh_err admin_user "root is reserved"
#   }
#   fh_wizard "$PHASE" "Title" "Markdown intro"
#   # pre phase continues here with every answer available as $(fh_get NAME)
#
# Phases fh_wizard handles:
#   questions  print the questions as JSON, exit
#   validate   load ANSWER_<NAME> env vars, run the checks, print {"ok", "errors"}, exit
#   pre        FH_WIZARD=1: load answers, check them again (state may have changed), and
#              fail without prompting on a problem; otherwise prompt on the terminal (the
#              fallback for clients that drive the install over a pty)
#   anything else returns at once (post).

# ── field registry ─────────────────────────────────────────────────────────────────────
FH_FIELDS=()
declare -gA FH_TYPE=() FH_LABEL=() FH_DEFAULT=() FH_REQUIRED=() FH_PATTERN=() FH_HELP=() \
    FH_OPTIONS=() FH_SHOWIF=() FH_SECTION=() FH_A=() FH_ERRS=()
FH_ERR_ORDER=()

# fh_field NAME TYPE LABEL [default=V] [required] [pattern=RE] [help=TEXT]
#          [options=a|b|c] [show_if=FIELD=v1|v2] [section=TEXT]
# TYPE: string | password | text | int | bool | select. A bool's default is true|false.
fh_field() {
    local name="$1" type="$2" label="$3" opt
    shift 3
    FH_FIELDS+=("$name")
    FH_TYPE[$name]="$type"
    FH_LABEL[$name]="$label"
    for opt in "$@"; do
        case "$opt" in
            default=*) FH_DEFAULT[$name]="${opt#default=}" ;;
            required) FH_REQUIRED[$name]=1 ;;
            pattern=*) FH_PATTERN[$name]="${opt#pattern=}" ;;
            help=*) FH_HELP[$name]="${opt#help=}" ;;
            options=*) FH_OPTIONS[$name]="${opt#options=}" ;;
            show_if=*) FH_SHOWIF[$name]="${opt#show_if=}" ;;
            section=*) FH_SECTION[$name]="${opt#section=}" ;;
            *) echo "fh_field $name: unknown option '$opt'" >&2; return 1 ;;
        esac
    done
}

# fh_get NAME — the answer ("" for a field the form hid; "true"/"false" for a bool).
fh_get() { printf '%s' "${FH_A[$1]-}"; }

# fh_set NAME VALUE — override an answer (e.g. an auto-generated password).
fh_set() { FH_A[$1]="$2"; }

# fh_true NAME — is a bool answer true?
fh_true() { [[ "${FH_A[$1]-}" == "true" ]]; }

# fh_err FIELD MESSAGE — reject an answer (from fh_check). FIELD "" = no particular field.
fh_err() {
    if [[ -z "${FH_ERRS[$1]+x}" ]]; then
        FH_ERRS[$1]="$2"
        FH_ERR_ORDER+=("$1")
    fi
}

# fh_fail MESSAGE — stop the install (any phase) with a message for the user.
fh_fail() {
    echo "$1" >&2
    exit 1
}

# ── JSON ───────────────────────────────────────────────────────────────────────────────
fh_json() {
    local s="$1"
    s=${s//\\/\\\\}
    s=${s//\"/\\\"}
    s=${s//$'\n'/\\n}
    s=${s//$'\r'/\\r}
    s=${s//$'\t'/\\t}
    printf '"%s"' "$s"
}

_fh_json_list() {  # a|b|c → ["a","b","c"]
    local IFS='|' v out="" sep=""
    for v in $1; do
        out+="${sep}$(fh_json "$v")"
        sep=","
    done
    printf '[%s]' "$out"
}

_fh_field_json() {
    local n="$1" t="${FH_TYPE[$1]}" j
    j="{\"name\":$(fh_json "$n"),\"type\":$(fh_json "$t"),\"label\":$(fh_json "${FH_LABEL[$n]}")"
    if [[ -n "${FH_DEFAULT[$n]+x}" ]]; then
        if [[ "$t" == bool ]]; then
            [[ "${FH_DEFAULT[$n]}" == true ]] && j+=',"default":true' || j+=',"default":false'
        else
            j+=",\"default\":$(fh_json "${FH_DEFAULT[$n]}")"
        fi
    fi
    [[ -n "${FH_REQUIRED[$n]:-}" ]] && j+=',"required":true'
    [[ -n "${FH_PATTERN[$n]:-}" ]] && j+=",\"pattern\":$(fh_json "${FH_PATTERN[$n]}")"
    [[ -n "${FH_HELP[$n]:-}" ]] && j+=",\"help\":$(fh_json "${FH_HELP[$n]}")"
    [[ -n "${FH_OPTIONS[$n]:-}" ]] && j+=",\"options\":$(_fh_json_list "${FH_OPTIONS[$n]}")"
    if [[ -n "${FH_SHOWIF[$n]:-}" ]]; then
        local si="${FH_SHOWIF[$n]}"
        j+=",\"show_if\":{$(fh_json "${si%%=*}"):$(_fh_json_list "${si#*=}")}"
    fi
    [[ -n "${FH_SECTION[$n]:-}" ]] && j+=",\"section\":$(fh_json "${FH_SECTION[$n]}")"
    printf '%s}' "$j"
}

fh_questions() {  # fh_questions TITLE INTRO
    local n out="" sep=""
    for n in "${FH_FIELDS[@]}"; do
        out+="${sep}$(_fh_field_json "$n")"
        sep=","
    done
    printf '{"protocol":1,"title":%s,"intro":%s,"fields":[%s]}\n' "$(fh_json "$1")" "$(fh_json "$2")" "$out"
}

# ── answers ────────────────────────────────────────────────────────────────────────────
_fh_visible() {
    local n="$1" depth="${2:-0}" si="${FH_SHOWIF[$1]:-}"
    [[ -z "$si" ]] && return 0
    (( depth > ${#FH_FIELDS[@]} )) && return 1
    local dep="${si%%=*}" vals="${si#*=}" v
    _fh_visible "$dep" $(( depth + 1 )) || return 1
    local IFS='|'
    for v in $vals; do
        [[ "$v" == "${FH_A[$dep]-}" ]] && return 0
    done
    return 1
}

_fh_norm_bool() {
    case "${1,,}" in
        true|1|yes|y|on) echo true ;;
        *) echo false ;;
    esac
}

# Load ANSWER_<NAME> (what the server checked against the declaration), defaults for the
# rest, then blank the fields show_if hides.
_fh_load_answers() {
    local n var
    for n in "${FH_FIELDS[@]}"; do
        var="ANSWER_${n^^}"
        if [[ -n "${!var+x}" ]]; then
            FH_A[$n]="${!var}"
        else
            FH_A[$n]="${FH_DEFAULT[$n]-}"
        fi
        [[ "${FH_TYPE[$n]}" == bool ]] && FH_A[$n]="$(_fh_norm_bool "${FH_A[$n]}")"
    done
    for n in "${FH_FIELDS[@]}"; do
        _fh_visible "$n" || FH_A[$n]=""
    done
}

# _fh_value_problem NAME VALUE — the declaration's own checks (the server ran them too).
_fh_value_problem() {
    local n="$1" v="$2" t="${FH_TYPE[$1]}"
    [[ "$t" == bool ]] && return 0
    if [[ -z "$v" ]]; then
        [[ -n "${FH_REQUIRED[$n]:-}" ]] && { echo "is required"; return 1; }
        return 0
    fi
    if [[ "$t" != text && "$v" == *$'\n'* ]]; then echo "must be a single line"; return 1; fi
    if [[ "$t" == int && ! "$v" =~ ^-?[0-9]+$ ]]; then echo "must be an integer"; return 1; fi
    if [[ "$t" == select ]]; then
        local IFS='|' o
        for o in ${FH_OPTIONS[$n]}; do [[ "$o" == "$v" ]] && return 0; done
        echo "must be one of: ${FH_OPTIONS[$n]//|/, }"
        return 1
    fi
    local re="${FH_PATTERN[$n]:-}"
    if [[ -n "$re" && ! "$v" =~ $re ]]; then
        if [[ -n "${FH_HELP[$n]:-}" ]]; then echo "is not valid: ${FH_HELP[$n]}"; else echo "does not match $re"; fi
        return 1
    fi
    return 0
}

_fh_check_all() {
    FH_ERRS=()
    FH_ERR_ORDER=()
    local n msg
    for n in "${FH_FIELDS[@]}"; do
        _fh_visible "$n" || continue
        msg="$(_fh_value_problem "$n" "${FH_A[$n]-}")" || fh_err "$n" "$msg"
    done
    if (( ${#FH_ERR_ORDER[@]} == 0 )) && declare -F fh_check >/dev/null; then
        fh_check
    fi
}

_fh_print_validation() {
    local f out="" sep=""
    for f in "${FH_ERR_ORDER[@]}"; do
        out+="${sep}$(fh_json "$f"):$(fh_json "${FH_ERRS[$f]}")"
        sep=","
    done
    if (( ${#FH_ERR_ORDER[@]} == 0 )); then
        echo '{"ok":true,"errors":{}}'
    else
        printf '{"ok":false,"errors":{%s}}\n' "$out"
    fi
}

_fh_report_errors() {
    local f
    for f in "${FH_ERR_ORDER[@]}"; do
        if [[ -n "$f" ]]; then
            echo "  ✗ ${FH_LABEL[$f]:-$f}: ${FH_ERRS[$f]}" >&2
        else
            echo "  ✗ ${FH_ERRS[$f]}" >&2
        fi
    done
}

# ── terminal fallback ──────────────────────────────────────────────────────────────────
_fh_ask() {
    local n="$1" t="${FH_TYPE[$1]}" label="${FH_LABEL[$1]}" def="${FH_DEFAULT[$1]-}" v msg
    if ! _fh_visible "$n"; then
        FH_A[$n]=""
        return
    fi
    [[ -n "${FH_HELP[$n]:-}" ]] && echo "  (${FH_HELP[$n]})"
    while true; do
        case "$t" in
            bool)
                local hint="y/N"
                [[ "$def" == true ]] && hint="Y/n"
                read -r -p "${label}? [${hint}]: " v
                [[ -z "$v" ]] && v="$def"
                FH_A[$n]="$(_fh_norm_bool "$v")"
                return ;;
            password)
                read -r -s -p "${label}${def:+ [${def}]}: " v
                echo "" ;;
            select)
                read -r -p "${label} (${FH_OPTIONS[$n]//|/\/})${def:+ [${def}]}: " v ;;
            *)
                read -r -p "${label}${def:+ [${def}]}: " v ;;
        esac
        [[ -z "$v" ]] && v="$def"
        if msg="$(_fh_value_problem "$n" "$v")"; then
            FH_A[$n]="$v"
            return
        fi
        echo "  ✗ ${msg}"
    done
}

_fh_prompt_all() {
    local n f
    for n in "${FH_FIELDS[@]}"; do _fh_ask "$n"; done
    while true; do
        FH_ERRS=()
        FH_ERR_ORDER=()
        declare -F fh_check >/dev/null && fh_check
        (( ${#FH_ERR_ORDER[@]} == 0 )) && return 0
        _fh_report_errors
        for f in "${FH_ERR_ORDER[@]}"; do
            [[ -z "$f" ]] && exit 1
            _fh_ask "$f"
        done
    done
}

# fh_wizard PHASE TITLE INTRO — see the header.
fh_wizard() {
    local phase="$1"
    case "$phase" in
        questions)
            fh_fields
            fh_questions "$2" "$3"
            exit 0 ;;
        validate)
            fh_fields
            _fh_load_answers
            _fh_check_all
            _fh_print_validation
            exit 0 ;;
        pre)
            fh_fields
            if [[ "${FH_WIZARD:-}" == 1 ]]; then
                _fh_load_answers
                _fh_check_all
                if (( ${#FH_ERR_ORDER[@]} > 0 )); then
                    echo "The install answers are no longer valid:" >&2
                    _fh_report_errors
                    exit 1
                fi
            else
                printf '%s\n\n%s\n\n' "$2" "${3//\*\*/}"
                _fh_prompt_all
                echo ""
            fi ;;
    esac
}

# ── helpers ────────────────────────────────────────────────────────────────────────────
# A random hex secret ($1 bytes, default 16). No `tr | head` pipe: under pipefail that
# dies with SIGPIPE and set -e kills the install.
fh_gen_pass() { openssl rand -hex "${1:-16}"; }

# This machine's public IPv4: the base domain's A record, else what ipify sees.
fh_public_ip() {
    local ip=""
    ip="$(dig +short A "${BASE_DOMAIN:-}" 2>/dev/null | grep -E '^[0-9.]+$' | tail -1 || true)"
    [[ -z "$ip" ]] && ip="$(getent ahostsv4 "${BASE_DOMAIN:-}" 2>/dev/null | awk 'NR==1{print $1}' || true)"
    [[ -z "$ip" ]] && ip="$(curl -fsS -m 5 https://api.ipify.org 2>/dev/null || true)"
    printf '%s' "$ip"
}

# fh_env_get KEY [FILE] — a value from the project .env ("" when absent), undoing the
# single quotes (and '\'' escapes) plugin scripts write values with.
fh_env_get() {
    local key="$1" file="${2:-${PROJECT_DIR}/.env}" line
    line="$(grep -m1 "^${key}=" "$file" 2>/dev/null || true)"
    [[ -z "$line" ]] && return 0
    line="${line#*=}"
    if [[ "$line" == \'*\' && ${#line} -ge 2 ]]; then
        line="${line:1:${#line}-2}"
        line="${line//\'\\\'\'/\'}"
    fi
    printf '%s' "$line"
}

# Is TCP / UDP port $1 bound on this host?
# (The listing is captured first: `ss | grep -q` under pipefail fails when grep exits early.)
fh_tcp_listening() { grep -qE "[:.]$1\$" <<< "$(ss -Htln 2>/dev/null | awk '{print $4}')"; }
fh_udp_listening() { grep -qE "[:.]$1\$" <<< "$(ss -Huln 2>/dev/null | awk '{print $4}')"; }

# fh_port_number_problem PORT — prints why PORT is not a usable unprivileged port.
fh_port_number_problem() {
    [[ "$1" =~ ^[0-9]+$ ]] || { echo "must be a number"; return 1; }
    (( $1 >= 1024 && $1 <= 65535 )) || { echo "must be between 1024 and 65535"; return 1; }
    return 0
}

# fh_env_set KEY VALUE [FILE] — idempotent KEY='VALUE' line in the project .env (the
# counterpart of fh_env_get; single quotes in VALUE are escaped the way it undoes them).
fh_env_set() {
    local key="$1" value="$2" file="${3:-${PROJECT_DIR}/.env}"
    touch "$file"
    grep -v "^${key}=" "$file" > "${file}.tmp" || true
    mv "${file}.tmp" "$file"
    printf "%s='%s'\n" "$key" "${value//\'/\'\\\'\'}" >> "$file"
}

# fh_in_dir DIR SCRIPT — run an sh SCRIPT as root in a helper container with host folder
# DIR mounted at /d. Data folders belong to a container's uid, which the service user may
# not be able to read or remove.
fh_in_dir() {
    local dir="$1"; shift
    docker run --rm -v "${dir}:/d" "${FH_HELPER_IMAGE:-alpine}" sh -c "$*"
}

# fh_dir_has_data DIR — does host folder DIR exist and hold anything? (An earlier install
# under the same project name leaves its data folder behind.)
fh_dir_has_data() {
    [[ -d "$1" ]] && [[ -n "$(fh_in_dir "$1" 'ls -A /d' 2>/dev/null)" ]]
}

# fh_require_sni WHAT — for a plugin reached only through freeholdy's shared SNI port: fail
# (fh_fail) unless nginx stream support is installed and that port is free for nginx.
# Call it first in fh_fields. WHAT names the server in the messages ("a Redis server").
fh_require_sni() {
    local what="$1" streams="${NGINX_STREAMS_DIR:-/etc/nginx/freeholdy-streams}" port="${STREAM_SNI_PORT:-5432}"
    if [[ ! -d "$streams" ]]; then
        fh_fail "nginx stream support is not installed on this server, so ${what} cannot be
exposed through nginx yet. As root, run:
    sudo bash <freeholdy dir>/scripts/setup_nginx_stream.sh
then add the plugin again."
    fi
    # Without any freeholdy SNI map nginx does not listen there, so a listener is foreign.
    if fh_tcp_listening "$port" && ! compgen -G "${streams}/sni/*.map" >/dev/null; then
        fh_fail "Port ${port} (freeholdy's shared TLS port) is already used by another program
on this host. Free it, then add the plugin again."
    fi
}

# fh_sni_stream — write nginx-stream.json for an SNI-only TCP endpoint (read by freeholdy
# when it renders the project's nginx stream config).
fh_sni_stream() {
    printf '{"sni": true, "public_port": null, "alpn": null}\n' > "${PROJECT_DIR}/nginx-stream.json"
}
