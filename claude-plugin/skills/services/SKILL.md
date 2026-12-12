---
name: services
description: Give an app a backing service on the freeholdy server, such as PostgreSQL, Redis, MongoDB, Kafka, RabbitMQ, ClickHouse or Cassandra, or install another freeholdy plugin (Nextcloud, mail, VPN, sftp, Jitsi, Outline…). Covers plugin-add without a terminal, creating databases and users with plugin commands, and putting the connection string into the app's env. Use when the app needs a database, cache or message broker, the user asks for credentials or a connection string, or wants to install something from the freeholdy plugin catalog.
argument-hint: "[plugin] [project-name]"
---

# Backing services from freeholdy plugins

A **plugin** is a ready-made project. Database plugins run **one server per project**. Install one per app or share one between apps, as the user prefers. Then give each app its own database and user through the plugin's **commands**. Plugin install and commands need an **admin** token.

## 1. Find or reuse a server

- `fhcli projects --json`: is there already an instance of the plugin (the project's `type: "plugin"`, often named `pg`, `redis`, …)? Reusing it is usually better than installing another.
- `fhcli plugins` shows the catalog by group (Databases, Message Brokers, Storage, Communication, Others).

## 2. Install the plugin (no terminal)

Most plugins are **wizard** plugins: they ask questions before installing. `fhcli plugin-add` normally asks them in a terminal, so here use the two-step form:

```bash
fhcli plugin-add postgresql pg --questions > /tmp/q.json   # stages project "pg", prints the questions as JSON
```

Each field has `name`, `label`, `type` (`string|password|text|int|bool|select`), `required`, `default`, `options`, `pattern`, `help` and `show_if` (`{other_field: [allowed values]}`).
- Decide the answers. Ask the user about real choices (connection mode, public port, keep or wipe old data) and accept defaults for the rest.
- Leave `password` fields empty where the help says "blank = auto-generate". The plugin then generates one and you never handle it.

```bash
echo '{"database":"app","user":"app","mode":"sni"}' | fhcli plugin-add postgresql pg --answers -
```

- Absent fields take their defaults.
- On a 422, the refused fields are printed; fix them and run the same command again, because the staged project is kept.
- The install log streams until the containers run, which takes minutes. Use a long timeout.
- Plugins without questions install directly with `fhcli plugin-add PLUGIN NAME`.
- To abandon a staged install, run `fhcli remove NAME -y`. That is safe for an install that never ran, but confirm anyway.
- `--node NODE` installs the plugin on a node.

## 3. Create the app's database or user

```bash
fhcli commands pg                                  # what this server offers (title, params)
fhcli cmd pg databases.create name=shop --json      # a database + a login user, random password
fhcli cmd pg databases.credentials name=shop --json # host, ports, user, password, ready URLs
```

The standard verbs are `databases.list|create|remove|credentials` and `users.list|add|remove|credentials|token`. The plugin's `fhcli commands` output is authoritative. `remove` drops data for good: always ask first.

The output contains a password. Do not echo it into the chat. Pipe it straight into the env file (step 4) unless the user asks to see it.

## 4. Wire it into the app

Use the URL fields from `credentials` (`sni_url` / `port_url` for PostgreSQL, a `rediss://…` URL for Redis, and so on):
- **The deployed app:** add `DATABASE_URL=…` (or whatever the app reads) to its server-side env: `fhcli env-get APP > /tmp/app.env`, append, `fhcli env-set APP /tmp/app.env`, `fhcli restart APP`, then delete the temp file. On a first deploy, pass it with `fhcli deploy … --env FILE` instead.
- **Local development:** write it to the app's local, **gitignored** `.env` (check `.gitignore` first), never to a committed file.

## How clients reach these servers

Databases are not HTTP. nginx routes them as raw TCP, so the connection details differ from a normal host:port.
- **SNI mode (the default):** every service shares port **5432** on `<project>.<domain>`. nginx picks the target from the TLS hostname (SNI), with a Let's Encrypt certificate. So the client **must use TLS and the hostname**, never an IP:
  - Redis: `rediss://`.
  - MongoDB: `tls=true&directConnection=true`.
  - Kafka: `SASL_SSL` with `bootstrap.servers=<project>.<domain>:5432`.
  - PostgreSQL: only **libpq 17+** with `sslnegotiation=direct`.
- **PostgreSQL port mode:** a dedicated public port with postgres's own TLS (`sslmode=require`). It works with every driver. Choose `mode=port` or `both` at install when the app's driver or ORM is older than libpq 17, which is common: psycopg2 on old libpq, JDBC, many ORMs.
- **The same URL works from the deployed app and from the developer's laptop.** Projects do not share a docker network, so an app reaches the database through its public hostname too.
- **Firewall and DNS:** the server must allow TCP 5432 (and the public port, if any), and `<project>.<domain>` must resolve to it. If connections time out, mention this to the user.

## Updating a plugin

Each plugin has a version. `fhcli projects` marks a plugin project whose catalog has a newer one (`update → vX`), and `fhcli plugins` lists the catalog's versions.
- `fhcli plugin-update NAME` stages the plugin's files again and runs a blue/green deploy. `.env`, generated secrets, credentials and volumes are kept, and the old version serves until the new one runs.
- Ask first: it changes what runs. Then pass `-y`.
- Upstream images are pulled during the update, so mention a possible major-version jump of the service if the plugin's About says so.
- A refusal from the plugin's `update.sh` changes nothing; show its message to the user.

Plugin specifics, such as kept data on re-install or admin credentials, are in the plugin's About text in the web UI.
