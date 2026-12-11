# RabbitMQ

A RabbitMQ 4 broker with its management UI. Each install is a separate broker in its own project, so you can add the plugin as many times as you need (for example `mq-shop` and `mq-blog`). Each one gets its own hostnames and its own data folder:

- `amqps://amqp.<project>.<domain>:5432`: AMQP 0-9-1 over TLS, for your apps
- `https://ui.<project>.<domain>`: the management UI and HTTP API

## Connecting

AMQP is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module. Clients connect with **TLS** on the shared port **5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the Let's Encrypt certificate for `amqp.<project>.<domain>` and forwards the connection to the broker. No CA file is needed.

```text
amqps://shop:<password>@amqp.mq-shop.example.com:5432/shop
```

Use the `amqps://` scheme, or turn TLS on in the client's options. Every TLS client sends the hostname, so any AMQP client works. The last part of the URL is the virtual host: `shop` for an app user (see below), or `%2F` for the default vhost `/`.

The management UI is an ordinary HTTPS site. Log in with the admin user, or with an app user, which sees only its own virtual host.

The admin connection details are saved to `rabbitmq-credentials` (mode 600) in the project directory once the broker is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** both `amqp.<project>.<domain>` and `ui.<project>.<domain>` must resolve to this server. A wildcard record for `*.<domain>` covers them.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Install questions

- **Admin user / password**: An `administrator` with full rights on the default vhost `/`. Leave the password blank to generate one. It is set after every install, so re-adding the plugin with a new password changes it, even with kept data.
- **Memory limit**: `vm_memory_high_watermark`, e.g. `512MiB` or `2GiB`. Above it the broker blocks publishers until consumers catch up. Publishers also block when the disk has less than 1 GB free.

## One user per app

Open **⚙ manage** on the project card, or use the CLI:

```bash
fhcli cmd mq-shop users.add name=shop
fhcli cmd mq-shop users.list
fhcli cmd mq-shop users.credentials name=shop
fhcli cmd mq-shop users.remove name=shop delete_vhost -y
```

`users.add` creates a virtual host `shop` and a user `shop` with a random password. The user has full rights on that vhost and none anywhere else. It has the `management` tag, so it can log in to the UI to look at its own queues. The credentials and a ready-to-use `amqps://` URL are saved to `/home/projects/shop.json`, kept on the host in `data/rabbitmq-projects/<project>`.

`users.remove` deletes the user and its file. It keeps the vhost, with its queues and messages, unless you tick **delete_vhost**. The **vhosts** tab lists every virtual host with its queue and message counts.

## Data

Everything lives in a host folder, `data/rabbitmq/<project>`: the message store, the definitions (users, vhosts, queues, exchanges) and the Erlang cookie. It is the project's `data` volume, so volume download/upload and backups work on it.

**Deleting the project keeps the folder.** Re-adding the plugin under the same name asks whether to keep it (users, queues and messages stay) or wipe it.
