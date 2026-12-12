#!/usr/bin/env bash
# =============================================================================
# client_install.sh — install the freeholdy CLI (fhcli) on your own computer.
#
# A lightweight alternative to cloning the whole repository: it downloads only
# cli/ and the Claude Code plugin (plus requirements.txt and configure.sh, which
# build the CLI's venv) from GitHub, creates the venv, writes cli/.env with your
# server's base domain and an API token, links `fhcli` into ~/.local/bin and, when
# the `claude` command is present, installs the freeholdy Claude Code plugin from
# that copy (a local marketplace, so it matches the CLI's version). No sudo, no git.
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
#   --no-claude    do not install the Claude Code plugin (--no-skills: the same)
#   -h, --help     show this help
#
# Re-running updates the CLI in place. Without --domain/--token an existing
# cli/.env is kept. Uninstall:
#   claude plugin uninstall freeholdy@freeholdy; claude plugin marketplace remove freeholdy
#   rm -rf ~/.freeholdy ~/.local/bin/fhcli
# =============================================================================

set -euo pipefail

REPO="aafanasev-dev/freeholdy"
DOMAIN="${FREEHOLDY_DOMAIN:-}"
TOKEN="${FREEHOLDY_TOKEN:-}"
REF="main"
DIR="${HOME}/.freeholdy"
CLAUDE_PLUGIN=1
# For tests: install from a local tarball (as GitHub's codeload serves it) instead.
TARBALL="${FH_CLIENT_TARBALL:-}"

RED='\033[0;31m'; YELLOW='\033[1;33m'; GREEN='\033[0;32m'; CYAN='\033[0;36m'; BOLD='\033[1m'; NC='\033[0m'
ok()   { echo -e "  ${GREEN}✓${NC}  $*"; }
warn() { echo -e "  ${YELLOW}⚠${NC}  $*"; }
info() { echo -e "  ${CYAN}→${NC}  $*"; }
die()  { echo -e "  ${RED}✗${NC}  $*" >&2; exit 1; }

usage() { sed -n '2,30p' "${BASH_SOURCE[0]}" 2>/dev/null | sed 's/^# \{0,1\}//' || true; }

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
        --no-claude|--no-skills) CLAUDE_PLUGIN=0; shift ;;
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

# ── Download cli/ and the Claude Code plugin ────────────────────────────────────────────────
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
MEMBERS=('*/cli/*' '*/claude-plugin/*' '*/.claude-plugin/*' '*/requirements.txt' '*/configure.sh')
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
# skills/ is what releases before the plugin shipped; it goes on a re-run.
rm -rf "${DIR}/cli" "${DIR}/skills" "${DIR}/claude-plugin" "${DIR}/.claude-plugin"
cp -R "$TMP/src/cli" "${DIR}/cli"
if [[ -d "$TMP/src/claude-plugin" && -f "$TMP/src/.claude-plugin/marketplace.json" ]]; then
    cp -R "$TMP/src/claude-plugin" "${DIR}/claude-plugin"
    cp -R "$TMP/src/.claude-plugin" "${DIR}/.claude-plugin"
fi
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

# ── Claude Code plugin ───────────────────────────────────────────────────────────
# Releases before the plugin linked ~/.claude/skills/fhdeploy/SKILL.md into DIR. Take
# that link away (only ours: a link into DIR), and the folder if nothing else is in it.
OLD_LINK="${HOME}/.claude/skills/fhdeploy/SKILL.md"
if [[ -L "$OLD_LINK" && "$(readlink "$OLD_LINK")" == "${DIR}/"* ]]; then
    rm -f "$OLD_LINK"
    rmdir "${HOME}/.claude/skills/fhdeploy" 2>/dev/null || true
    ok "Removed the old /fhdeploy skill link (replaced by the plugin)"
fi

PLUGIN_STATE=""   # installed | updated | manual | failed
if [[ "$CLAUDE_PLUGIN" -eq 1 && -f "${DIR}/.claude-plugin/marketplace.json" ]]; then
    # `claude plugin update` acts on a version change only, and plugin.json carries no
    # version in the repo (a GitHub marketplace then uses the commit), so stamp this
    # copy with a hash of the plugin's files: a changed skill is a new version.
    "${DIR}/venv/bin/python" - "${DIR}/claude-plugin" <<'PY' || warn "Could not stamp the plugin version"
import hashlib, json, pathlib, sys
root = pathlib.Path(sys.argv[1]); manifest = root / ".claude-plugin" / "plugin.json"
h = hashlib.sha256()
for f in sorted(p for p in root.rglob("*") if p.is_file() and p != manifest):
    h.update(str(f.relative_to(root)).encode() + b"\0" + f.read_bytes())
data = json.loads(manifest.read_text())
data["version"] = "0.0.0+" + h.hexdigest()[:12]
manifest.write_text(json.dumps(data, indent=2) + "\n")
PY
    if command -v claude &>/dev/null; then
        if claude plugin marketplace list --json 2>/dev/null | grep -q '"name": *"freeholdy"'; then
            claude plugin marketplace update freeholdy >/dev/null 2>&1 \
                || warn "Could not refresh the 'freeholdy' Claude Code marketplace"
        else
            claude plugin marketplace add "$DIR" >/dev/null 2>&1 \
                || warn "Could not add ${DIR} as a Claude Code marketplace"
        fi
        if claude plugin list --json 2>/dev/null | grep -q '"freeholdy@freeholdy"'; then
            if claude plugin update freeholdy@freeholdy >/dev/null 2>&1; then PLUGIN_STATE=updated
            else PLUGIN_STATE=failed; fi
        elif claude plugin install freeholdy@freeholdy >/dev/null 2>&1; then PLUGIN_STATE=installed
        else PLUGIN_STATE=failed; fi
    else
        PLUGIN_STATE=manual
    fi
    case "$PLUGIN_STATE" in
        installed) ok "Installed the freeholdy Claude Code plugin (restart Claude Code to load it)" ;;
        updated)   ok "Updated the freeholdy Claude Code plugin (restart Claude Code to load it)" ;;
        failed)    warn "Could not install the Claude Code plugin. Run it yourself:"
                   echo -e "        ${CYAN}claude plugin marketplace add ${DIR} && claude plugin install freeholdy@freeholdy${NC}" ;;
        manual)    info "Claude Code is not installed here. Once it is, add the plugin with:"
                   echo -e "        ${CYAN}claude plugin marketplace add ${DIR} && claude plugin install freeholdy@freeholdy${NC}" ;;
    esac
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
[[ "$PLUGIN_STATE" == installed || "$PLUGIN_STATE" == updated ]] \
    && echo -e "  Claude    : the ${CYAN}freeholdy${NC} plugin (ask Claude Code to deploy this app, add a database, …)"
echo -e "  Update    : re-run this command (add --ref <tag|sha> for a specific version)"
echo ""
