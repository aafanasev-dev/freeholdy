#!/usr/bin/env bash
#
# fetch_binary.sh — get the freeholdy server binary for one revision: download the build
# GitHub CI published for it, or build it locally when there is none.
#
# CI (.github/workflows/build.yml) uploads every commit on main to the rolling pre-release
# "builds" as freeholdy-<full sha>-linux-<amd64|arm64> plus a .sha256 file. Those download
# without a token. Anything else — a revision CI never built, a checkout with local
# changes, no network, a checksum mismatch — falls back to build.sh, which compiles in the
# build container. Either way the result is BIN_DIR/freeholdy.<VERSION_NAME>.
#
# Usage:
#   fetch_binary.sh --sha FULLSHA --version-name NAME --bin-dir DIR --src DIR [--no-link]
#
#   --sha           the commit to get the binary for (full 40-hex sha)
#   --version-name  NAME of the file, freeholdy.NAME (see scripts/binary_lib.sh::version_name)
#   --bin-dir       where the file goes (the install's bin/)
#   --src           source tree for a local build (a checkout or a `git archive` export).
#                   May be omitted when the caller only wants a download or an existing file.
#   --src-cmd CMD   instead of --src: a command that prints a source dir, run only if a
#                   local build turns out to be needed (update.sh extracts a git archive)
#   --no-link       leave the bin/freeholdy symlink alone (update.sh switches it later)
#   --dirty         the source has local changes: never download, always build
#   --binary NAME   freeholdy (default) or freeholdy-node (the FreeholdyNode agent):
#                   assets NAME-<sha>-linux-<arch>, file BIN_DIR/NAME.<VERSION_NAME>
#   --arch A        amd64 | arm64 (default: this machine's). A foreign architecture is
#                   downloaded or cross-built but cannot be run here, so its `version` is
#                   not checked (the checksum still covers a download). The main server
#                   uses it to fetch node agents for other machines.
#
# An existing, working BIN_DIR/freeholdy.NAME is reused as is. Prints the binary's path
# as the last stdout line; exits non-zero when neither download nor build worked.
# Environment: FREEHOLDY_RELEASE_REPO=owner/repo overrides the repository (default: the
# GitHub repo of `origin`); FREEHOLDY_RELEASE_BASE overrides the whole download base URL
# (tests); FREEHOLDY_NO_DOWNLOAD=1 skips the download.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=binary_lib.sh
source "$SCRIPT_DIR/binary_lib.sh"

SHA="" NAME="" BIN_DIR="" SRC="" SRC_CMD="" LINK=1 DIRTY=0 BINARY=freeholdy WANT_ARCH=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --sha)          SHA="${2:?}"; shift 2 ;;
        --version-name) NAME="${2:?}"; shift 2 ;;
        --bin-dir)      BIN_DIR="${2:?}"; shift 2 ;;
        --src)          SRC="${2:?}"; shift 2 ;;
        --src-cmd)      SRC_CMD="${2:?}"; shift 2 ;;
        --no-link)      LINK=0; shift ;;
        --dirty)        DIRTY=1; shift ;;
        --binary)       BINARY="${2:?}"; shift 2 ;;
        --arch)         WANT_ARCH="${2:?}"; shift 2 ;;
        *) echo "fetch_binary.sh: unknown option $1" >&2; exit 2 ;;
    esac
done
[[ -n "$SHA" && -n "$NAME" && -n "$BIN_DIR" ]] || { echo "fetch_binary.sh: --sha, --version-name and --bin-dir are required" >&2; exit 2; }

say() { echo "fetch_binary: $*" >&2; }
mkdir -p "$BIN_DIR"
TARGET="$BIN_DIR/$BINARY.$NAME"

finish() {
    [[ "$LINK" -eq 1 ]] && link_binary "$BIN_DIR" "$BINARY.$NAME" "$BINARY"
    echo "$TARGET"
    exit 0
}

case "$(uname -m)" in
    x86_64|amd64)  HOST_ARCH=amd64 ;;
    aarch64|arm64) HOST_ARCH=arm64 ;;
    *)             HOST_ARCH="" ;;
esac
ARCH="${WANT_ARCH:-$HOST_ARCH}"
case "$ARCH" in amd64|arm64|"") ;; *) echo "fetch_binary.sh: --arch must be amd64 or arm64" >&2; exit 2 ;; esac
FOREIGN=0
[[ -n "$WANT_ARCH" && "$WANT_ARCH" != "$HOST_ARCH" ]] && FOREIGN=1

# A binary that answers `version` with its own name is the right one. One built for
# another architecture cannot be asked; a non-empty executable has to do.
works() {
    [[ -x "$1" && -s "$1" ]] || return 1
    [[ "$FOREIGN" -eq 1 ]] && return 0
    [[ "$("$1" version 2>/dev/null || true)" == *"${SHA:0:7}"* ]]
}

if [[ "$DIRTY" -eq 0 ]] && works "$TARGET"; then
    say "using existing $TARGET"
    finish
fi

# ── 1. Download the CI build ──────────────────────────────────────────────────────
release_repo() {
    [[ -n "${FREEHOLDY_RELEASE_REPO:-}" ]] && { echo "$FREEHOLDY_RELEASE_REPO"; return; }
    local url
    url="$(git -C "${SRC:-$SCRIPT_DIR/..}" remote get-url origin 2>/dev/null || true)"
    if [[ "$url" =~ github\.com[:/]([^/]+)/([^/]+)$ ]]; then
        echo "${BASH_REMATCH[1]}/${BASH_REMATCH[2]%.git}"
    else
        echo "aafanasev-dev/freeholdy"
    fi
}

download() {
    [[ "${FREEHOLDY_NO_DOWNLOAD:-0}" == 1 ]] && { say "download disabled (FREEHOLDY_NO_DOWNLOAD=1)"; return 1; }
    [[ "$DIRTY" -eq 1 ]] && { say "source has local changes — no prebuilt binary can match, building"; return 1; }
    [[ -n "$ARCH" ]] || { say "no prebuilt binaries for $(uname -m)"; return 1; }
    command -v curl >/dev/null || { say "curl not installed"; return 1; }
    local base asset tmp
    base="${FREEHOLDY_RELEASE_BASE:-https://github.com/$(release_repo)/releases/download/builds}"
    asset="${BINARY}-${SHA}-linux-${ARCH}"
    tmp="$(mktemp -d "$BIN_DIR/.dl.XXXXXX")"
    say "looking for a prebuilt $asset…"
    if ! curl -fsSL --retry 2 --connect-timeout 10 -o "$tmp/$asset.sha256" "$base/$asset.sha256" 2>/dev/null; then
        say "no prebuilt binary for ${SHA:0:7} (CI has not published one) — building locally"
        rm -rf "$tmp"; return 1
    fi
    if ! curl -fsSL --retry 2 --connect-timeout 10 -o "$tmp/$asset" "$base/$asset"; then
        say "download failed — building locally"
        rm -rf "$tmp"; return 1
    fi
    if ! (cd "$tmp" && sha256sum -c --status "$asset.sha256" 2>/dev/null); then
        say "checksum mismatch on $asset — discarding it, building locally"
        rm -rf "$tmp"; return 1
    fi
    chmod 0755 "$tmp/$asset"
    if ! works "$tmp/$asset"; then
        say "downloaded $asset does not run or reports another version — building locally"
        rm -rf "$tmp"; return 1
    fi
    mv -f "$tmp/$asset" "$TARGET"
    rm -rf "$tmp"
    say "downloaded $asset → $TARGET"
}

if download; then finish; fi

# ── 2. Build locally ──────────────────────────────────────────────────────────────
if [[ -z "$SRC" && -n "$SRC_CMD" ]]; then
    SRC="$(eval "$SRC_CMD")" || { say "could not prepare the source for a local build"; exit 1; }
fi
[[ -n "$SRC" && -f "$SRC/build.sh" ]] || { say "no source tree to build from"; exit 1; }
# --rev (not --version-name): the target revision's own build.sh does the build, and
# every build.sh that exists understands --rev.
TARGET_FLAG=()
[[ "$BINARY" == freeholdy ]] || TARGET_FLAG=(--target "$BINARY")
[[ -n "$WANT_ARCH" ]] && TARGET_FLAG+=(--arch "$WANT_ARCH")
if ! bash "$SRC/build.sh" build --src "$SRC" --rev "$NAME" "${TARGET_FLAG[@]}" --out "$TARGET" >/dev/null; then
    say "local build of $NAME FAILED"
    rm -f "$TARGET.new"
    exit 1
fi
rm -f "$TARGET.prev"       # an older build.sh keeps one; versioned files make it pointless
works "$TARGET" || { say "built $TARGET but it does not report version $NAME"; exit 1; }
finish
