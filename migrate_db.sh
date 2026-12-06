#!/usr/bin/env bash
#
# migrate_db.sh — TRANSITION SHIM for the 2.x → 3.0 (Python → Go) upgrade.
#
# The schema migrations now live in the server binary (`bin/freeholdy migrate`, which
# `serve` also runs at start). This file only exists because the 2.x update.sh — the one
# that performs the first upgrade to 3.0 — calls `migrate_db.sh DB` after checking the new
# revision out. At that moment no Go binary exists yet, so the shim builds it (inside the
# build container, see build.sh) and then migrates with it.
#
# Remove in a release after 3.0, once no 2.x install can be upgraded straight to it.
#
# Usage: bash migrate_db.sh [path/to/freeholdy.db]

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="${ROOT}/bin/freeholdy"

echo "migrate_db.sh: building the freeholdy server binary (bin/freeholdy)…"
bash "${ROOT}/build.sh" build

cd "$ROOT"      # the binary reads .env and DATA_DIR relative to the install directory
exec "$BIN" migrate "$@"
