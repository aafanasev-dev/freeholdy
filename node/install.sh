#!/usr/bin/env bash
#
# node/install.sh — turn this machine (a VM or a real Ubuntu box, NAT is fine) into a
# FreeholdyNode: a machine the main freeholdy server deploys projects to.
#
#   curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/node/install.sh \
#     | sudo bash -s -- --domain your_domain.com --token <node token>
#
# The web UI's Nodes tab ("＋ Add node") mints the token and shows this exact command.
#
# What it does, each step skipped when already done (re-running is safe):
#   1. installs git, curl, docker (+ compose and buildx plugins) and wireguard-tools
#   2. creates the service user (default freeholdy-node, in the docker group, sudo for
#      `wg`/`wg-quick` and the WireGuard config, exactly like the main server's user)
#   3. checks out freeholdy into APP_DIR/src (the scripts, and the source for a local
#      build when CI has not published a binary)
#   4. gets bin/freeholdy-node.<version> — downloaded from the GitHub "builds" release,
#      else built locally in the build container — behind the bin/freeholdy-node symlink
#   5. writes APP_DIR/.env, registers with the main server and brings WireGuard up
#   6. creates the mirrored directories the main server asked for, owned by the user
#   7. installs and starts the freeholdy-node systemd unit
#
# Options:
#   --domain D     the main server's base domain (its API is https://api.D)  [asked]
#   --token T      a node token from the main server                          [asked]
#   --name N       this node's name (default: the hostname)
#   --dir DIR      install directory (default /opt/freeholdy-node)
#   --user U       service user (default freeholdy-node)
#   --repo URL     git repository (default https://github.com/aafanasev-dev/freeholdy.git)
#   --ref REF      branch, tag or commit to install (default main)
#   --api URL      the main server's API URL, overriding https://api.<domain>
#
# The main server needs UDP WG_PORT (default 51820) open; this machine needs no open
# port — it dials out and keeps the tunnel alive.

set -euo pipefail

APP_DIR="/opt/freeholdy-node"
SERVICE_USER="freeholdy-node"
REPO="https://github.com/aafanasev-dev/freeholdy.git"
REF="main"
DOMAIN="" TOKEN="" NAME="" API=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --domain) DOMAIN="${2:?}"; shift 2 ;;
        --token)  TOKEN="${2:?}"; shift 2 ;;
        --name)   NAME="${2:?}"; shift 2 ;;
        --dir)    APP_DIR="${2:?}"; shift 2 ;;
        --user)   SERVICE_USER="${2:?}"; shift 2 ;;
        --repo)   REPO="${2:?}"; shift 2 ;;
        --ref)    REF="${2:?}"; shift 2 ;;
        --api)    API="${2:?}"; shift 2 ;;
        -h|--help) sed -n '2,/^set -euo/p' "$0" | sed -e 's/^# \{0,1\}//' -e '$d'; exit 0 ;;
        *) echo "unknown option $1" >&2; exit 2 ;;
    esac
done

if [[ -t 1 ]]; then G=$'\e[32m' R=$'\e[31m' Y=$'\e[33m' B=$'\e[1m' N=$'\e[0m'; else G="" R="" Y="" B="" N=""; fi
info() { echo "${B}==>${N} $*"; }
ok()   { echo "  ${G}✓${N} $*"; }
warn() { echo "  ${Y}!${N} $*"; }
fail() { echo "  ${R}✗${N} $*" >&2; }

[[ $EUID -eq 0 ]] || { fail "run as root (sudo bash node/install.sh …)"; exit 1; }

# Prompts read the terminal even when the script itself arrives on stdin (curl | bash).
ask() {   # ask VAR "prompt"
    local __v
    if [[ -r /dev/tty ]]; then
        read -r -p "$2" __v </dev/tty
    else
        fail "$2: no terminal to ask on — pass it as an option"; exit 1
    fi
    printf -v "$1" '%s' "$__v"
}
[[ -n "$DOMAIN" || -n "$API" ]] || ask DOMAIN "Main freeholdy base domain (e.g. example.com): "
[[ -n "$TOKEN" ]] || ask TOKEN "Node token (Nodes tab → Add node): "
[[ -n "$DOMAIN" || -n "$API" ]] || { fail "a domain is required"; exit 1; }
[[ -n "$TOKEN" ]] || { fail "a token is required"; exit 1; }

# ── 1. packages ──────────────────────────────────────────────────────────────────
info "Packages"
export DEBIAN_FRONTEND=noninteractive
apt_retry() { local i; for i in 1 2 3; do apt-get -o DPkg::Lock::Timeout=120 "$@" && return 0; sleep 5; done; return 1; }
need=()
command -v git >/dev/null    || need+=(git)
command -v curl >/dev/null   || need+=(curl)
command -v docker >/dev/null || need+=(docker.io)
command -v wg >/dev/null     || need+=(wireguard-tools)
command -v wg-quick >/dev/null || need+=(wireguard-tools)
if [[ ${#need[@]} -gt 0 ]]; then
    apt_retry update -qq
    apt_retry install -y "${need[@]}"
fi
docker compose version &>/dev/null || apt_retry install -y docker-compose-v2 || warn "no 'docker compose' — compose projects will fail on this node"
docker buildx version &>/dev/null || apt_retry install -y docker-buildx || warn "no 'docker buildx' — image builds will fail on this node"
systemctl enable --now docker >/dev/null 2>&1 || true
ok "git, curl, docker, wireguard-tools"

# ── 2. service user ──────────────────────────────────────────────────────────────
info "Service user ${SERVICE_USER}"
if ! id "$SERVICE_USER" &>/dev/null; then
    useradd --system --home-dir "$APP_DIR" --shell /bin/bash "$SERVICE_USER"
fi
usermod -aG docker "$SERVICE_USER"
SUDOERS_FILE="/etc/sudoers.d/${SERVICE_USER}"
# Like the main server's user: WireGuard config and interface changes need root.
cat > "$SUDOERS_FILE.tmp" <<EOF
${SERVICE_USER} ALL=(ALL:ALL) NOPASSWD: ALL
EOF
visudo -cf "$SUDOERS_FILE.tmp" >/dev/null && mv -f "$SUDOERS_FILE.tmp" "$SUDOERS_FILE" && chmod 0440 "$SUDOERS_FILE"
mkdir -p "$APP_DIR"
chown "$SERVICE_USER:$SERVICE_USER" "$APP_DIR"
ok "user ${SERVICE_USER} (docker group, sudo)"

as_user() { sudo -u "$SERVICE_USER" -H "$@"; }

# ── 3. source checkout ───────────────────────────────────────────────────────────
info "freeholdy source (${REF})"
SRC="$APP_DIR/src"
if [[ ! -d "$SRC/.git" ]]; then
    as_user git clone --quiet --filter=blob:none "$REPO" "$SRC"
fi
as_user git -C "$SRC" fetch --quiet --tags origin
SHA="$(as_user git -C "$SRC" rev-parse --verify "origin/$REF^{commit}" 2>/dev/null || as_user git -C "$SRC" rev-parse --verify "$REF^{commit}")"
as_user git -C "$SRC" checkout --quiet --detach "$SHA"
ok "$(as_user git -C "$SRC" log -1 --format='%h %s')"

# ── 4. binary ────────────────────────────────────────────────────────────────────
info "freeholdy-node binary"
# shellcheck source=../scripts/binary_lib.sh
source "$SRC/scripts/binary_lib.sh"
# The sha is passed in: run as root, `git` would refuse the service user's checkout
# ("dubious ownership") and the build would be named <version>-unknown.
VNAME="$(version_name "$SRC" "$SHA")"
as_user mkdir -p "$APP_DIR/bin"
if ! BIN="$(as_user bash "$SRC/scripts/fetch_binary.sh" --binary freeholdy-node --sha "$SHA" \
        --version-name "$VNAME" --bin-dir "$APP_DIR/bin" --src "$SRC" | tail -n1)"; then
    fail "could not download or build freeholdy-node ${VNAME}"
    exit 1
fi
ok "$BIN"

# ── 5. .env + registration ───────────────────────────────────────────────────────
info "Registering with the main server"
ENV_FILE="$APP_DIR/.env"
if [[ ! -f "$ENV_FILE" ]]; then
    {
        echo "# FreeholdyNode agent — written by node/install.sh; register adds the rest."
        [[ -n "$DOMAIN" ]] && echo "FREEHOLDY_DOMAIN=$DOMAIN"
        [[ -n "$API" ]] && echo "FREEHOLDY_API=$API"
        echo "NODE_TOKEN=$TOKEN"
        [[ -n "$NAME" ]] && echo "NODE_NAME=$NAME"
        echo "AGENT_PORT=7070"
    } > "$ENV_FILE"
else
    # A re-run with a new token (the node was removed on the main server) starts over.
    sed -i "s|^NODE_TOKEN=.*|NODE_TOKEN=$TOKEN|" "$ENV_FILE"
fi
chown "$SERVICE_USER:$SERVICE_USER" "$ENV_FILE"
chmod 0600 "$ENV_FILE"
if ! (cd "$APP_DIR" && as_user "$APP_DIR/bin/freeholdy-node" register); then
    fail "registration failed (the reason is above). Fix it and re-run this same command — every"
    fail "step that is already done is skipped, and the node keeps its WireGuard key and address."
    exit 1
fi

# ── 6. mirrored directories ──────────────────────────────────────────────────────
info "Project directories"
ROOTS="$(sed -n 's/^MIRROR_ROOTS=//p' "$ENV_FILE" | tail -n1)"
IFS=':' read -r -a roots <<< "$ROOTS"
for r in "${roots[@]}"; do
    [[ -n "$r" ]] || continue
    mkdir -p "$r"
    chown "$SERVICE_USER:$SERVICE_USER" "$r"
    ok "$r"
done

# ── 7. systemd ───────────────────────────────────────────────────────────────────
info "systemd unit freeholdy-node"
cat > /etc/systemd/system/freeholdy-node.service <<EOF
[Unit]
Description=FreeholdyNode agent
After=network-online.target docker.service wg-quick@wg-freeholdy.service
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
WorkingDirectory=${APP_DIR}
ExecStart=${APP_DIR}/bin/freeholdy-node serve
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable freeholdy-node >/dev/null 2>&1
systemctl restart freeholdy-node
sleep 2
if systemctl is-active --quiet freeholdy-node; then
    ok "freeholdy-node is running"
else
    fail "freeholdy-node did not start — journalctl -u freeholdy-node"
    exit 1
fi

echo
echo "${G}${B}This machine is a FreeholdyNode.${N} It shows up in the web UI's Nodes tab;"
echo "pick it as the target when you deploy. Update it later with:"
echo "  sudo bash ${SRC}/node/update.sh"
