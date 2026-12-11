# Redis

A Redis 8 server at `<project>.<domain>`. Each install is a separate server in its own project, so you can add the plugin as many times as you need (for example `cache-shop` and `queue-blog`). Each one gets its own hostname and its own data folder.

## Connecting

Redis is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module. Clients connect with **TLS** on the shared port **5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the project's Let's Encrypt certificate and forwards the connection to this server. No CA file is needed.

```bash
redis-cli --tls --sni cache-shop.example.com -h cache-shop.example.com -p 5432 --user default --pass '<password>' ping

# any client library
rediss://default:<password>@cache-shop.example.com:5432
```

Use the `rediss://` scheme (two s's), or turn TLS on in the client's options. Every TLS client sends the hostname, so any Redis client works.

The admin is Redis's `default` user, with the password you chose. Its connection details are saved to `redis-credentials` (mode 600) in the project directory once the server is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** `<project>.<domain>` must resolve to this server. The certificate is issued over HTTP on port 80, as for any other project.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Install questions

- **Admin password**: The `default` user's password. Leave it blank to generate one. It is applied on every container start, so re-adding the plugin with a new password changes it, even with kept data.
- **Memory limit**: `maxmemory`, e.g. `256mb` or `2gb`. Redis refuses writes once the data reaches it. Nothing is evicted, so nothing disappears silently.
- **Persistence**: `aof` logs every write (at most a second is lost on a crash). `rdb` takes periodic snapshots, which is lighter, but minutes of writes can be lost.

## One user per app

Open **⚙ manage** on the project card, or use the CLI:

```bash
fhcli cmd cache-shop users.add name=shop
fhcli cmd cache-shop users.list
fhcli cmd cache-shop users.credentials name=shop
fhcli cmd cache-shop users.remove name=shop delete_keys -y
```

`users.add` creates an ACL user `shop` with a random password. It can:

- read and write only keys that start with `shop:`;
- publish and subscribe only on channels that start with `shop:`;
- run every command except admin and dangerous ones (`FLUSHALL`, `FLUSHDB`, `KEYS`, `CONFIG`, `DEBUG`, `SORT` and so on).

It can still see other apps' key **names** through `SCAN`, but never their values.

The credentials and a ready-to-use `rediss://` URL are saved to `/home/projects/shop.json`, kept on the host in `data/redis-projects/<project>`. `users.remove` deletes the user and its file. It keeps the user's keys unless you tick **delete_keys**.

## Data

Everything lives in a host folder, `data/redis/<project>`: the AOF/RDB files and `users.acl`, which holds every user. It is the project's `data` volume, so volume download/upload and backups work on it.

**Deleting the project keeps the folder.** Re-adding the plugin under the same name asks whether to keep it (keys and users stay) or wipe it.
