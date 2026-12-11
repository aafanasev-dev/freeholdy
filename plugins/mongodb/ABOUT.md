# MongoDB

A MongoDB 8 server at `<project>.<domain>`. Each install is a separate server in its own project, so you can add the plugin as many times as you need (for example `mongo-shop` and `mongo-blog`). Each one gets its own hostname and its own data folder.

## Connecting

MongoDB is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module. Clients connect with **TLS** on the shared port **5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the project's Let's Encrypt certificate and forwards the connection to mongod. No CA file is needed.

```bash
mongosh "mongodb://admin:<password>@mongo-shop.example.com:5432/?tls=true&directConnection=true&authSource=admin"
```

Two parameters matter:

- `tls=true`: the port only speaks TLS.
- `directConnection=true`: this is a single server, not a replica set. Do not use a `mongodb+srv://` URL.

Every official driver sends the hostname in the TLS handshake, so any driver works.

The admin connection details are saved to `mongodb-credentials` (mode 600) in the project directory once the server is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** `<project>.<domain>` must resolve to this server. The certificate is issued over HTTP on port 80, as for any other project.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Install questions

- **Admin user / password**: The `root` user, created in the `admin` database on the first start. Leave the password blank to generate one.
- **Cache size (GB)**: WiredTiger's cache. MongoDB uses roughly this plus some overhead, so pick about half the RAM you want it to take. The minimum is 0.25.

## One database per app

Open **⚙ manage** on the project card, or use the CLI:

```bash
fhcli cmd mongo-shop databases.create name=shop
fhcli cmd mongo-shop databases.list
fhcli cmd mongo-shop databases.credentials name=shop
fhcli cmd mongo-shop databases.remove name=shop -y
```

`databases.create` makes a user `shop` with a random password and the roles `readWrite` and `dbAdmin` on the database `shop`, and nothing else. The user is defined in that database, so connect with `authSource=shop`. The credentials and a ready-to-use URL are saved to `/home/projects/shop.json`, kept on the host in `data/mongodb-projects/<project>`. The database itself appears once the app writes to it.

`databases.remove` drops the database, the user and the stored credentials. The **users** tab lists every user and its roles.

## Data

Everything lives in a host folder, `data/mongodb/<project>`. It is the project's `data` volume, so volume download/upload and backups work on it.

**Deleting the project keeps the folder.** Re-adding the plugin under the same name asks whether to keep it or wipe it. Kept data still has the admin user and password it was created with, so enter those in the install form: they are not changed.
