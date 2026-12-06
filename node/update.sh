#!/usr/bin/env bash
#
# node/update.sh — update a FreeholdyNode agent in place.
#
#   sudo bash /opt/freeholdy-node/src/node/update.sh [--ref REF]
#
# Same shape as the main server's update.sh, minus everything a node does not have
# (nginx, a database, plugins):
#   1. fetch the target revision (default: origin/main)
#   2. get bin/freeholdy-node.<version> for it FIRST — download CI's build, else build
#      locally — while the running agent keeps serving. On failure nothing is changed.
#   3. stop the service, switch the bin/freeholdy-node symlink, start it again
#   4. if it does not come up, point the symlink back and start the previous build
#
# Projects keep running throughout: their containers belong to docker, not the agent.

set -euo pipefail

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
APP_DIR="$(dirname "$SRC")"
REF="main"
while [[ $# -gt 0 ]]; do
    case "$1" in
        --ref) REF="${2:?}"; shift 2 ;;
        -h|--help) sed -n '2,/^set -euo/p' "$0" | sed -e 's/^# \{0,1\}//' -e '$d'; exit 0 ;;
        *) echo "unknown option $1" >&2; exit 2 ;;
    esac
done

[[ $EUID -eq 0 ]] || { echo "run as root (sudo)" >&2; exit 1; }
SERVICE_USER="$(stat -c %U "$APP_DIR")"
as_user() { sudo -u "$SERVICE_USER" -H "$@"; }
# shellcheck source=../scripts/binary_lib.sh
source "$SRC/scripts/binary_lib.sh"

echo "==> fetching ${REF}"
as_user git -C "$SRC" fetch --quiet --tags origin
SHA="$(as_user git -C "$SRC" rev-parse --verify "origin/$REF^{commit}" 2>/dev/null || as_user git -C "$SRC" rev-parse --verify "$REF^{commit}")"
CUR="$(current_binary "$APP_DIR/bin" freeholdy-node)"
as_user git -C "$SRC" checkout --quiet --detach "$SHA"
# Re-source: the target revision's helpers are the ones that match its layout.
source "$SRC/scripts/binary_lib.sh"
NAME="$(version_name "$SRC" "$SHA")"   # sha passed: root may not run git on the user's checkout
if [[ "$CUR" == "freeholdy-node.$NAME" ]]; then
    echo "already at $NAME — nothing to do"
    exit 0
fi

echo "==> getting freeholdy-node ${NAME}"
if ! as_user bash "$SRC/scripts/fetch_binary.sh" --binary freeholdy-node --sha "$SHA" \
        --version-name "$NAME" --bin-dir "$APP_DIR/bin" --src "$SRC" --no-link >/dev/null; then
    echo "✗ could not download or build ${NAME} — nothing was changed; ${CUR:-the agent} keeps running" >&2
    exit 1
fi

echo "==> switching ${CUR:-(none)} → freeholdy-node.${NAME}"
systemctl stop freeholdy-node
link_binary "$APP_DIR/bin" "freeholdy-node.$NAME" freeholdy-node
chown -h "$SERVICE_USER:$SERVICE_USER" "$APP_DIR/bin/freeholdy-node"
systemctl start freeholdy-node
sleep 3
if systemctl is-active --quiet freeholdy-node; then
    prune_binaries "$APP_DIR/bin" 3 freeholdy-node
    echo "✓ freeholdy-node ${NAME} is running"
    exit 0
fi

echo "✗ the new agent did not stay up — rolling back to ${CUR}" >&2
if [[ -n "$CUR" ]]; then
    systemctl stop freeholdy-node || true
    link_binary "$APP_DIR/bin" "$CUR" freeholdy-node
    systemctl start freeholdy-node
fi
echo "  journalctl -u freeholdy-node shows why ${NAME} failed" >&2
exit 1
