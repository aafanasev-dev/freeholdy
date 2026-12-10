#!/usr/bin/env bash
# =============================================================================
# client_install.sh — install the freeholdy CLI (fhcli) on your own computer.
#
# A lightweight alternative to cloning the whole repository: it downloads only
# cli/ and skills/ (plus requirements.txt and configure.sh, which build the CLI's
# venv) from GitHub, creates the venv, writes cli/.env with your server's base
# domain and an API token, links `fhcli` into ~/.local/bin and registers the
# Claude Code skills in ~/.claude/skills. No sudo, no git.
#
# The server's install.sh prints this command with the domain and a token filled in:
#
#   curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/client_install.sh \
#     | bash -s -- --domain example.com --token <TOKEN>
#
# Options:
#   --domain D     the server's base domain (the API is https://api.D)  [or FREEHOLDY_DOMAIN]
#   --token T      an API token (fhcli token-create / the web UI's Tokens tab) [or FREEHOLDY_TOKEN]
#   --ref R        branch, tag or commit to install from (default: main)
#   --dir DIR      install directory (default: ~/.freeholdy)
#   --no-skills    do not link the Claude Code skills into ~/.claude/skills
#   -h, --help     show this help
#
# Re-running updates the CLI in place. Without --domain/--token an existing
# cli/.env is kept. Uninstall: rm -rf ~/.freeholdy ~/.local/bin/fhcli
# ~/.claude/skills/fhdeploy
# =============================================================================

set -euo pipefail

REPO="aafanasev-dev/freeholdy"
DOMAIN="${FREEHOLDY_DOMAIN:-}"
TOKEN="${FREEHOLDY_TOKEN:-}"
REF="main"
DIR="${HOME}/.freeholdy"
SKILLS=1
# For tests: install from a local tarball (as GitHub's codeload serves it) instead.
TARBALL="${FH_CLIENT_TARBALL:-}"

RED='\033[0;31m'; YELLOW='\033[1;33m'; GREEN='\033[0;32m'; CYAN='\033[0;36m'; BOLD='\033[1m'; NC='\033[0m'
ok()   { echo -e "  ${GREEN}✓${NC}  $*"; }
warn() { echo -e "  ${YELLOW}⚠${NC}  $*"; }
info() { echo -e "  ${CYAN}→${NC}  $*"; }
die()  { echo -e "  ${RED}✗${NC}  $*" >&2; exit 1; }

usage() { sed -n '2,28p' "${BASH_SOURCE[0]}" 2>/dev/null | sed 's/^# \{0,1\}//' || true; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --domain) DOMAIN="${2:?--domain needs a value}"; shift 2 ;;
        --domain=*) DOMAIN="${1#*=}"; shift ;;
        --token) TOKEN="${2:?--token needs a value}"; shift 2 ;;
        --token=*) TOKEN="${1#*=}"; shift ;;
        --ref) REF="${2:?--ref needs a value}"; shift 2 ;;
        --ref=*) REF="${1#*=}"; shift ;;
        --dir) DIR="${2:?--dir needs a value}"; shift 2 ;;
        --dir=*) DIR="${1#*=}"; shift ;;
        --no-skills) SKILLS=0; shift ;;
        --tarball) TARBALL="${2:?--tarball needs a value}"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) die "Unknown option: $1 (see --help)" ;;
    esac
done

echo -e "\n${BOLD}━━━  freeholdy CLI — client install  ━━━${NC}"

# ── Prerequisites ───────────────────────────────────────────────────────────────
for bin in curl tar python3; do
    command -v "$bin" &>/dev/null || die "'$bin' is required but not installed."
done

DIR="${DIR/#\~/$HOME}"
mkdir -p "$DIR"
DIR="$(cd "$DIR" && pwd)"
ENV_FILE="${DIR}/cli/.env"

# A user may paste the API URL instead of the base domain.
DOMAIN="${DOMAIN#http://}"; DOMAIN="${DOMAIN#https://}"; DOMAIN="${DOMAIN%%/*}"; DOMAIN="${DOMAIN#api.}"

# Domain and token: required unless an existing .env already has them. When this
# runs from `curl | bash`, stdin is the script, so questions go to the terminal.
WRITE_ENV=1
if [[ -z "$DOMAIN" && -z "$TOKEN" && -s "$ENV_FILE" ]] \
        && grep -q '^TOKEN=.' "$ENV_FILE" && grep -q '^BASE_DOMAIN=.' "$ENV_FILE"; then
    WRITE_ENV=0
fi
if [[ "$WRITE_ENV" -eq 1 ]]; then
    if [[ -z "$DOMAIN" || -z "$TOKEN" ]] && [[ -r /dev/tty ]] && { : </dev/tty; } 2>/dev/null; then
        [[ -z "$DOMAIN" ]] && read -r -p "  Server base domain (the API is https://api.<domain>): " DOMAIN </dev/tty
        [[ -z "$TOKEN" ]] && read -r -s -p "  API token: " TOKEN </dev/tty && echo ""
        DOMAIN="${DOMAIN#https://}"; DOMAIN="${DOMAIN%%/*}"; DOMAIN="${DOMAIN#api.}"
    fi
    [[ -n "$DOMAIN" ]] || die "No base domain — pass --domain example.com"
    [[ -n "$TOKEN" ]] || die "No API token — pass --token <TOKEN>"
fi

# ── Download cli/ and skills/ ───────────────────────────────────────────────────
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if [[ -n "$TARBALL" ]]; then
    info "Using ${TARBALL}"
    cp "$TARBALL" "$TMP/src.tar.gz"
else
    info "Downloading ${REPO} @ ${REF}…"
    curl -fsSL "https://codeload.github.com/${REPO}/tar.gz/${REF}" -o "$TMP/src.tar.gz" \
        || die "Could not download ${REPO} @ ${REF} — check --ref and your connection."
fi
mkdir -p "$TMP/src"
# Only what the CLI needs. GNU tar matches member names with --wildcards; bsdtar (macOS)
# matches patterns by default. Either way, fall back to the whole archive.
MEMBERS=('*/cli/*' '*/skills/*' '*/requirements.txt' '*/configure.sh')
tar -xzf "$TMP/src.tar.gz" -C "$TMP/src" --strip-components=1 --wildcards "${MEMBERS[@]}" 2>/dev/null \
    || tar -xzf "$TMP/src.tar.gz" -C "$TMP/src" --strip-components=1 "${MEMBERS[@]}" 2>/dev/null \
    || tar -xzf "$TMP/src.tar.gz" -C "$TMP/src" --strip-components=1 \
    || die "Could not unpack the downloaded archive."
for need in cli/fhcli.py requirements.txt configure.sh; do
    [[ -f "$TMP/src/$need" ]] || die "The archive has no ${need} — is ${REF} a freeholdy 3.x revision?"
done

# ── Install into DIR ─────────────────────────────────────────────────────────────
SAVED_ENV=""
[[ -f "$ENV_FILE" ]] && SAVED_ENV="$(cat "$ENV_FILE")"
rm -rf "${DIR}/cli" "${DIR}/skills"
cp -R "$TMP/src/cli" "${DIR}/cli"
[[ -d "$TMP/src/skills" ]] && cp -R "$TMP/src/skills" "${DIR}/skills"
cp "$TMP/src/requirements.txt" "$TMP/src/configure.sh" "$DIR/"
rm -rf "${DIR}/cli/__pycache__"
chmod +x "${DIR}/cli/fhcli.py"
ok "CLI files in ${DIR}"

# ── venv (configure.sh owns it: interpreter choice, requirements stamp) ─────────
bash "${DIR}/configure.sh" -d "$DIR" || die "Could not build the Python environment (see above)."

# ── cli/.env ─────────────────────────────────────────────────────────────────────
if [[ "$WRITE_ENV" -eq 1 ]]; then
    ( umask 077; printf 'TOKEN=%s\nBASE_DOMAIN=%s\n' "$TOKEN" "$DOMAIN" > "$ENV_FILE" )
    chmod 600 "$ENV_FILE"
    ok "Wrote ${ENV_FILE} (API https://api.${DOMAIN})"
else
    ( umask 077; printf '%s\n' "$SAVED_ENV" > "$ENV_FILE" )
    chmod 600 "$ENV_FILE"
    ok "Kept the existing ${ENV_FILE}"
fi

# ── fhcli on the PATH ────────────────────────────────────────────────────────────
mkdir -p "${HOME}/.local/bin"
ln -sfn "${DIR}/cli/fhcli.py" "${HOME}/.local/bin/fhcli"
ok "Linked ${HOME}/.local/bin/fhcli"
case ":${PATH}:" in
    *":${HOME}/.local/bin:"*) ;;
    *) warn "${HOME}/.local/bin is not on your PATH. Add this to your shell profile:"
       echo -e "        ${CYAN}export PATH=\"\$HOME/.local/bin:\$PATH\"${NC}" ;;
esac

# ── Claude Code skills ───────────────────────────────────────────────────────────
LINKED=()
if [[ "$SKILLS" -eq 1 && -d "${DIR}/skills" ]]; then
    for src in "${DIR}"/skills/*/skill.md "${DIR}"/skills/*/SKILL.md; do
        [[ -f "$src" ]] || continue
        name="$(basename "$(dirname "$src")")"
        dest="${HOME}/.claude/skills/${name}"
        # Leave a skill of the same name alone unless it is one of ours.
        if [[ -e "${dest}/SKILL.md" && ! -L "${dest}/SKILL.md" ]] \
                || { [[ -L "${dest}/SKILL.md" ]] && [[ "$(readlink "${dest}/SKILL.md")" != "${DIR}/"* ]]; }; then
            warn "~/.claude/skills/${name} already exists and is not from freeholdy — left alone"
            continue
        fi
        mkdir -p "$dest"
        ln -sfn "$src" "${dest}/SKILL.md"   # Claude Code reads SKILL.md
        LINKED+=("$name")
    done
    [[ ${#LINKED[@]} -gt 0 ]] && ok "Claude Code skills: ${LINKED[*]}  (~/.claude/skills)"
fi

# ── Check the connection ─────────────────────────────────────────────────────────
echo ""
if "${DIR}/venv/bin/python" "${DIR}/cli/fhcli.py" whoami; then
    ok "Connected to the freeholdy API"
else
    warn "Could not reach the API with this token yet — the CLI is installed anyway."
    warn "Check the domain/token in ${ENV_FILE}, then run: fhcli whoami"
fi

echo -e "\n${BOLD}${GREEN}━━━  fhcli installed  ━━━${NC}"
echo -e "  Directory : ${CYAN}${DIR}${NC}"
echo -e "  Config    : ${CYAN}${ENV_FILE}${NC}  (keep it private — it holds the token)"
echo -e "  Try       : ${CYAN}fhcli health${NC}, ${CYAN}fhcli projects${NC}, ${CYAN}fhcli --help${NC}"
[[ ${#LINKED[@]} -gt 0 ]] && echo -e "  Skills    : ${CYAN}/${LINKED[*]}${NC} in Claude Code"
echo -e "  Update    : re-run this command (add --ref <tag|sha> for a specific version)"
echo ""
