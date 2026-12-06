#!/usr/bin/env bash
#
# migrate_db.sh — TRANSITION SHIM for the 2.x → 3.0 (Python → Go) upgrade.
#
# The schema migrations now live in the server binary (`bin/freeholdy migrate`, which
# `serve` also runs at start). This file only exists because the 2.x update.sh — the one
# that performs the first upgrade to 3.0 — calls `migrate_db.sh DB` after checking the new
# revision out. At that moment no Go binary exists yet, so the shim downloads CI's build of
# this commit (or builds it in the build container, see build.sh) and then migrates with it.
#
# Remove in a release after 3.0, once no 2.x install can be upgraded straight to it.
#
# Usage: bash migrate_db.sh [path/to/freeholdy.db]

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="${ROOT}/bin/freeholdy"

# Download CI's build for this commit if there is one, else build it (scripts/fetch_binary.sh);
# either way bin/freeholdy ends up a symlink to bin/freeholdy.<version>-<sha>.
source "${ROOT}/scripts/binary_lib.sh"
NAME="$(version_name "$ROOT")"
DIRTY=(); [[ "$NAME" == *-dirty ]] && DIRTY=(--dirty)
echo "migrate_db.sh: getting the freeholdy server binary (bin/freeholdy.${NAME})…"
bash "${ROOT}/scripts/fetch_binary.sh" --sha "$(git -C "$ROOT" rev-parse HEAD)" --version-name "$NAME" \
    --bin-dir "${ROOT}/bin" --src "$ROOT" "${DIRTY[@]}" >/dev/null

cd "$ROOT"      # the binary reads .env and DATA_DIR relative to the install directory
exec "$BIN" migrate "$@"
