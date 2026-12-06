# binary_lib.sh — shared helpers for the versioned server binaries. Sourced (not run) by
# build.sh, scripts/fetch_binary.sh, install.sh and update.sh.
#
# Layout: every build is its own file, bin/freeholdy.<VERSION_NAME> (e.g.
# freeholdy.3.0.0-4504f15), and bin/freeholdy is a relative symlink to the one that runs —
# the systemd unit's ExecStart names the symlink. Switching versions is one atomic rename
# of a new symlink over the old one, and rolling back is pointing it back.

# version_name SRC [SHA] — "<version.json version>-<short sha>", "-dirty" for a checkout
# whose Go sources have uncommitted changes. SHA is used when SRC has no .git (a
# `git archive` export); without either the sha part is "unknown".
version_name() {
    local src="$1" sha="${2:-}" ver dirty=""
    ver="$(sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$src/version.json" 2>/dev/null | head -n1)"
    [[ -n "$ver" ]] || ver="0.0.0"
    if [[ -z "$sha" ]]; then
        sha="$(git -C "$src" rev-parse --short=7 HEAD 2>/dev/null || echo unknown)"
        if [[ "$sha" != unknown && -n "$(git -C "$src" status --porcelain -- go.mod go.sum cmd internal version.json 2>/dev/null)" ]]; then
            dirty="-dirty"
        fi
    fi
    echo "${ver}-${sha:0:7}${dirty}"
}

# The helpers take an optional binary NAME (default freeholdy): the FreeholdyNode agent
# uses the same layout as bin/freeholdy-node.<VERSION_NAME> behind bin/freeholdy-node.

# link_binary BIN_DIR FILE [NAME] — point BIN_DIR/NAME at FILE (a name inside BIN_DIR),
# atomically. A plain-file bin/NAME (an install from before the symlink layout) is kept
# as NAME.legacy so nothing is lost.
link_binary() {
    local dir="$1" file="$2" name="${3:-freeholdy}"
    [[ -x "$dir/$file" ]] || { echo "link_binary: $dir/$file is not an executable" >&2; return 1; }
    if [[ -f "$dir/$name" && ! -L "$dir/$name" ]]; then
        mv -f "$dir/$name" "$dir/$name.legacy"
    fi
    ln -sfn "$file" "$dir/.$name.tmp"
    mv -Tf "$dir/.$name.tmp" "$dir/$name"
}

# current_binary BIN_DIR [NAME] — the file name bin/NAME points at (empty if none).
current_binary() {
    local t
    t="$(readlink "$1/${2:-freeholdy}" 2>/dev/null || true)"
    echo "${t##*/}"
}

# prune_binaries BIN_DIR [KEEP] [NAME] — delete old NAME.* builds, keeping the one the
# symlink points at plus the KEEP (default 3) most recent others.
prune_binaries() {
    local dir="$1" keep="${2:-3}" name="${3:-freeholdy}" cur n=0 f
    cur="$(current_binary "$dir" "$name")"
    while IFS= read -r f; do
        [[ "$f" == "$cur" ]] && continue
        n=$((n + 1))
        [[ $n -le $keep ]] && continue
        rm -f "$dir/$f"
    done < <(cd "$dir" 2>/dev/null && ls -1t -- "$name".* 2>/dev/null | grep -vE '\.(tmp|new)$' || true)
}
