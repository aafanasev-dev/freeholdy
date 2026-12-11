#!/bin/bash
# start.sh — the redis plugin's container entrypoint (runs as root, then hands off to the
# stock docker-entrypoint.sh, which drops to the redis user).
#
#   * installs /cmd.sh with its exec bit, whatever mode staging left the source with;
#   * makes /data/users.acl hold the `default` (admin) user with the current password —
#     every other line (the app users cmd.sh made) is kept as it is;
#   * starts redis-server with that ACL file, the memory limit and the persistence mode.
set -euo pipefail

install -m 755 /cmd-src/cmd.sh /cmd.sh
chmod 700 /home/projects

ACL=/data/users.acl
[[ -n "${REDISCLI_AUTH:-}" ]] || { echo "start.sh: REDIS_PASSWORD is not set" >&2; exit 1; }
hash="$(printf '%s' "$REDISCLI_AUTH" | sha256sum | cut -d' ' -f1)"
touch "$ACL"
grep -v '^user default ' "$ACL" > "${ACL}.tmp" || true
{ echo "user default on #${hash} ~* &* +@all"; cat "${ACL}.tmp"; } > "$ACL"
rm -f "${ACL}.tmp"
chmod 600 "$ACL"
# redis-server runs as the redis user and rewrites the file on ACL SAVE.
chown redis:redis /data "$ACL"

case "${FH_REDIS_PERSISTENCE:-aof}" in
    rdb) persist=(--appendonly no --save "3600 1 300 100 60 10000") ;;
    *)   persist=(--appendonly yes --appendfsync everysec) ;;
esac

cd /data
exec docker-entrypoint.sh redis-server \
    --aclfile "$ACL" \
    --maxmemory "${FH_REDIS_MAXMEMORY:-256mb}" --maxmemory-policy noeviction \
    "${persist[@]}"
