# ClickHouse

A ClickHouse analytics database. Each install is a separate server in its own project, so you can add the plugin as many times as you need (for example `ch-shop` and `ch-logs`). Each one gets its own hostnames and its own data folder:

- `native.<project>.<domain>:5432`: the native protocol over TLS: `clickhouse-client --secure`, native drivers
- `https://http.<project>.<domain>`: the HTTP interface, and the Play UI at `/play`

## Connecting

The native protocol is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module. Clients connect with **TLS** on the shared port **5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the Let's Encrypt certificate for `native.<project>.<domain>` and forwards the connection to the server. No CA file is needed.

```bash
clickhouse-client --secure --host native.ch-shop.example.com --port 5432 --user admin --password '<password>'

# HTTP interface
curl -u 'admin:<password>' 'https://http.ch-shop.example.com/?query=SELECT+version()'
```

The HTTP side is an ordinary HTTPS site. Request bodies have no size limit there, so large `INSERT`s over HTTP work, and queries may run for up to an hour.

The admin connection details are saved to `clickhouse-credentials` (mode 600) in the project directory once the server is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** both `native.<project>.<domain>` and `http.<project>.<domain>` must resolve to this server. A wildcard record for `*.<domain>` covers them.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Install questions

- **Admin user / password**: A user with every right, including creating other users. The image writes it into the server config on every start, so re-adding the plugin with a new password changes it, even with kept data. ClickHouse's passwordless `default` user is removed.
- **Memory limit (GB)**: `max_server_memory_usage`: a query that would take the server above it fails instead of the machine running out of memory.

The server log goes to `docker logs` (level `warning`), and the system log tables (`query_log` and the like) keep 7 days.

## One database per app

Open **⚙ manage** on the project card, or use the CLI:

```bash
fhcli cmd ch-shop databases.create name=shop
fhcli cmd ch-shop databases.list
fhcli cmd ch-shop databases.credentials name=shop
fhcli cmd ch-shop databases.remove name=shop -y
```

`databases.create` makes a database `shop` and a user `shop` with a random password, `ALL` on `shop.*` and no other rights. The database is also the user's default. The credentials and ready-to-use native and HTTP URLs are saved to `/home/projects/shop.json`, kept on the host in `data/clickhouse-projects/<project>`.

`databases.remove` drops the database, the user and the stored credentials. The **users** tab lists the users made this way and the databases they have grants on.

## Data

Everything lives in a host folder, `data/clickhouse/<project>`: the tables, and the users and grants made with SQL. It is the project's `data` volume, so volume download/upload and backups work on it.

**Deleting the project keeps the folder.** Re-adding the plugin under the same name asks whether to keep it (databases and users stay) or wipe it.
