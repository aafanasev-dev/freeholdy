#!/usr/bin/env bash
#
# build.sh — build and test the freeholdy server (Go) inside a build container.
#
# The host never needs a Go toolchain: this script keeps one docker container made from
# build/Dockerfile and runs every `go` command in it. The container and its image are
# created on demand, and recreated when build/Dockerfile changes (the image tag is a hash
# of that file). Module and build caches live on the named volume freeholdy-gocache, so
# they survive the container being recreated.
#
# Source code goes into the container as a tar stream, never as a bind mount, so the
# container does not care where the repo lives and update.sh can build a revision that is
# not checked out yet (--src pointing at a `git archive` of it).
#
# Usage:
#   ./build.sh [build] [--src DIR] [--out PATH]   build bin/freeholdy.<VERSION> (default)
#   ./build.sh test [GO TEST ARGS…]                 go vet + go test (default ./...)
#   ./build.sh tidy                                 go mod tidy; copies go.mod/go.sum back
#   ./build.sh fmt                                  gofmt -w; copies the reformatted files back
#   ./build.sh shell                                a shell in the container, source copied in
#   ./build.sh clean                                remove the container, image and cache volume
#
# Options:
#   --src DIR              source tree to build (default: this script's directory)
#   --version-name NAME    the build's name, baked into the binary (`freeholdy version`)
#                          and used in the file name. Default: "<version.json>-<short sha>"
#                          of --src, plus "-dirty" for uncommitted Go changes. Required
#                          in effect for a `git archive` export, which has no .git.
#   --out PATH             write the binary exactly here instead (CI) — no symlink
#   --arch amd64|arm64     cross-compile for that architecture (default: the container's)
#   --no-link              build bin/freeholdy.<NAME> but leave the bin/freeholdy symlink
#   --target NAME          which binary: freeholdy (default) or freeholdy-node, the
#                          FreeholdyNode agent (./cmd/NAME → bin/NAME.<VERSION>)
#
# By default a build writes <src>/bin/freeholdy.<NAME> and then points the symlink
# <src>/bin/freeholdy at it (see scripts/binary_lib.sh). A failed build changes neither.
# The built file's path is printed on stdout.
#
# Runs as any user that can talk to docker (the freeholdy service user is in the docker
# group). Exit status is non-zero on any failure.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONTAINER="freeholdy-build"
VOLUME="freeholdy-gocache"
IMAGE_REPO="freeholdy-build"
LABEL="freeholdy.build.image"
# What the Go build needs from the source tree. Nothing else is shipped into the
# container (no data/, projects/, webui/node_modules …).
SOURCE_PATHS=(go.mod go.sum cmd internal)
# shellcheck source=scripts/binary_lib.sh
source "$SCRIPT_DIR/scripts/binary_lib.sh"

die()  { echo "build.sh: $*" >&2; exit 1; }
info() { echo "build.sh: $*" >&2; }

COMMAND="build"
if [[ $# -gt 0 && "$1" != -* ]]; then COMMAND="$1"; shift; fi

SRC="$SCRIPT_DIR"
OUT=""
REV=""
ARCH=""
LINK=1
TARGET="freeholdy"
EXTRA=()
while [[ $# -gt 0 ]]; do
    case "$1" in
        --src) SRC="$(cd "${2:?--src needs a directory}" && pwd)"; shift 2 ;;
        --out) OUT="${2:?--out needs a path}"; shift 2 ;;
        --version-name|--rev) REV="${2:?$1 needs a value}"; shift 2 ;;
        --arch) ARCH="${2:?--arch needs amd64 or arm64}"; shift 2 ;;
        --no-link) LINK=0; shift ;;
        --target) TARGET="${2:?--target needs freeholdy or freeholdy-node}"; shift 2 ;;
        -h|--help) sed -n '2,/^set -euo/p' "$0" | sed -e 's/^# \{0,1\}//' -e '$d'; exit 0 ;;
        *) EXTRA+=("$1"); shift ;;
    esac
done

command -v docker >/dev/null 2>&1 || die "docker is not installed"
docker info >/dev/null 2>&1 || die "cannot talk to the docker daemon (is this user in the docker group?)"

# ── Image: one per build/Dockerfile content ─────────────────────────────────────────
DOCKERFILE="$SCRIPT_DIR/build/Dockerfile"
[[ -f "$DOCKERFILE" ]] || die "missing $DOCKERFILE"
IMAGE="${IMAGE_REPO}:$(sha256sum "$DOCKERFILE" | cut -c1-12)"

ensure_image() {
    if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
        info "building the build image $IMAGE (first run, or build/Dockerfile changed)…"
        docker build -q -t "$IMAGE" -f "$DOCKERFILE" "$SCRIPT_DIR/build" >/dev/null
    fi
}

# ── Container: kept between runs, recreated when the image changes ──────────────────
ensure_container() {
    local have
    have="$(docker inspect -f "{{ index .Config.Labels \"$LABEL\" }}" "$CONTAINER" 2>/dev/null || true)"
    if [[ -n "$have" && "$have" != "$IMAGE" ]]; then
        info "build image changed ($have → $IMAGE) — recreating $CONTAINER"
        docker rm -f "$CONTAINER" >/dev/null
        have=""
    fi
    if [[ -z "$have" ]]; then
        if docker inspect "$CONTAINER" >/dev/null 2>&1; then
            docker rm -f "$CONTAINER" >/dev/null      # exists but not ours / unlabeled
        fi
        info "creating build container $CONTAINER"
        docker create --name "$CONTAINER" --label "$LABEL=$IMAGE" \
            -v "$VOLUME:/cache" "$IMAGE" sleep infinity >/dev/null
    fi
    if [[ "$(docker inspect -f '{{.State.Running}}' "$CONTAINER")" != "true" ]]; then
        docker start "$CONTAINER" >/dev/null
    fi
}

# Each run works in its own directory, so two builds at once (an update while a developer
# runs tests) cannot trample each other's source.
WORK="/work/$(date +%s)-$$-$RANDOM"
cleanup() {
    docker exec "$CONTAINER" rm -rf "$WORK" >/dev/null 2>&1 || true
    # Stop the container once no other run is using it; caches stay on the volume.
    if [[ -z "$(docker exec "$CONTAINER" sh -c 'ls -A /work 2>/dev/null' 2>/dev/null || true)" ]]; then
        docker stop -t 0 "$CONTAINER" >/dev/null 2>&1 || true
    fi
}

copy_source() {
    local paths=()
    for p in "${SOURCE_PATHS[@]}"; do [[ -e "$SRC/$p" ]] && paths+=("$p"); done
    [[ -f "$SRC/go.mod" ]] || die "$SRC has no go.mod — not a freeholdy source tree"
    docker exec "$CONTAINER" mkdir -p "$WORK"
    tar -C "$SRC" -cf - "${paths[@]}" | docker exec -i "$CONTAINER" tar -xf - -C "$WORK"
}

in_container() {   # in_container [docker exec flags…] -- cmd…
    local flags=()
    while [[ "$1" != "--" ]]; do flags+=("$1"); shift; done
    shift
    docker exec "${flags[@]}" -w "$WORK" "$CONTAINER" "$@"
}

case "$COMMAND" in
    build)
        ensure_image; ensure_container; trap cleanup EXIT; copy_source
        [[ -n "$REV" ]] || REV="$(version_name "$SRC")"
        [[ "$REV" =~ ^[A-Za-z0-9._+-]+$ ]] || die "bad version name '$REV'"
        [[ "$TARGET" == freeholdy || "$TARGET" == freeholdy-node ]] || die "unknown --target '$TARGET'"
        [[ -d "$SRC/cmd/$TARGET" ]] || die "$SRC has no cmd/$TARGET"
        LINK_DIR=""
        if [[ -z "$OUT" ]]; then
            OUT="$SRC/bin/$TARGET.$REV"
            [[ "$LINK" -eq 1 ]] && LINK_DIR="$SRC/bin"
        fi
        GOENV=()
        [[ -n "$ARCH" ]] && GOENV=(-e "GOOS=linux" -e "GOARCH=$ARCH")
        info "building $TARGET $REV${ARCH:+ for linux/$ARCH}…"
        in_container "${GOENV[@]}" -- go build -ldflags "-s -w -X main.commit=$REV" -o "$WORK/out/$TARGET" "./cmd/$TARGET"
        mkdir -p "$(dirname "$OUT")"
        docker cp "$CONTAINER:$WORK/out/$TARGET" "$OUT.new" >/dev/null
        chmod 0755 "$OUT.new"
        mv -f "$OUT.new" "$OUT"
        info "built $OUT"
        if [[ -n "$LINK_DIR" ]]; then
            link_binary "$LINK_DIR" "$TARGET.$REV" "$TARGET"
            info "bin/$TARGET -> $TARGET.$REV"
        fi
        echo "$OUT"
        ;;
    test)
        # Tests also read the shipped plugin manifests (TestShippedPluginsHaveVersions).
        SOURCE_PATHS+=(plugins)
        ensure_image; ensure_container; trap cleanup EXIT; copy_source
        [[ ${#EXTRA[@]} -gt 0 ]] || EXTRA=(./...)
        unformatted="$(in_container -- gofmt -l cmd internal)"
        [[ -z "$unformatted" ]] || die "not gofmt-formatted (run ./build.sh fmt):"$'\n'"$unformatted"
        in_container -- go vet ./...
        in_container -- go test "${EXTRA[@]}"
        ;;
    fmt)
        ensure_image; ensure_container; trap cleanup EXIT; copy_source
        mapfile -t changed < <(in_container -- gofmt -l cmd internal)
        if [[ ${#changed[@]} -gt 0 ]]; then
            in_container -- gofmt -w "${changed[@]}"
            in_container -- tar -cf - "${changed[@]}" | tar -xf - -C "$SRC"
            printf 'build.sh: reformatted %s\n' "${changed[@]}" >&2
        else
            info "already formatted"
        fi
        ;;
    tidy)
        ensure_image; ensure_container; trap cleanup EXIT; copy_source
        in_container -- go mod tidy
        docker cp "$CONTAINER:$WORK/go.mod" "$SRC/go.mod" >/dev/null
        docker cp "$CONTAINER:$WORK/go.sum" "$SRC/go.sum" >/dev/null
        info "updated $SRC/go.mod and go.sum"
        ;;
    shell)
        ensure_image; ensure_container; trap cleanup EXIT; copy_source
        in_container -it -- sh
        ;;
    clean)
        docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
        docker image ls --format '{{.Repository}}:{{.Tag}}' "$IMAGE_REPO" | xargs -r docker rmi -f >/dev/null 2>&1 || true
        docker volume rm "$VOLUME" >/dev/null 2>&1 || true
        info "removed the build container, its images and the cache volume"
        ;;
    *) die "unknown command '$COMMAND' (build | test | tidy | fmt | shell | clean)" ;;
esac
