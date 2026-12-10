# Kafka

An Apache Kafka 4 broker at `<project>.<domain>`. It runs as a single node in KRaft mode, with the broker and controller in one container and no ZooKeeper. Each install is a separate broker in its own project, so you can add the plugin as many times as you need (for example `kafka-shop` and `kafka-logs`). Each one gets its own hostname and its own data folder.

## Connecting

Kafka is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module rather than a website. Clients connect to the **shared TLS port 5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the project's **Let's Encrypt** certificate, and forwards the connection to the broker. Every Kafka install on the server shares that one port.

| Setting | Value |
|---|---|
| `bootstrap.servers` | `<project>.<domain>:5432` |
| `security.protocol` | `SASL_SSL` |
| `sasl.mechanism` | `SCRAM-SHA-512` |
| Truststore | none needed (Let's Encrypt is trusted by default) |

```properties
# client.properties (Java clients, kafka-*.sh tools)
bootstrap.servers=kafka-shop.example.com:5432
security.protocol=SASL_SSL
sasl.mechanism=SCRAM-SHA-512
sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required username="shop" password="…";
```

```bash
# librdkafka-based clients (kcat, confluent-kafka-python, node-rdkafka, …)
kcat -b kafka-shop.example.com:5432 -X security.protocol=SASL_SSL \
     -X sasl.mechanisms=SCRAM-SHA-512 -X sasl.username=shop -X sasl.password=… -L
```

The broker advertises `<project>.<domain>:5432` to clients. Clients therefore reconnect through nginx after the bootstrap request, and the address must resolve to this server from wherever the clients run. Clients must send SNI. The Java client, librdkafka and the Go clients all do when you give them a hostname. A raw IP address in `bootstrap.servers` is not routed.

The admin credentials and ready-to-paste settings are saved to `kafka-credentials` (mode 600) in the project directory once the broker is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** `<project>.<domain>` must resolve to this server. The Let's Encrypt certificate is issued over HTTP on port 80, exactly as for any other project.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Users for your apps (**⚙ manage**)

One broker can serve many apps. Open **⚙ manage** on the project card in the web UI: the *users* tab lists, adds and removes them and shows their client settings, the *topics* tab lists every topic. The same commands work from the CLI and inside the container (`/cmd.sh`, freeholdy's plugin command interface):

```bash
fhcli cmd <project> users.add name=shop                    # new user "shop"
fhcli cmd <project> users.list                             # users
fhcli cmd <project> users.credentials name=shop
fhcli cmd <project> users.remove name=shop                 # drop the user, keep topics
fhcli cmd <project> users.remove name=shop delete_topics   # …and its topics
docker exec freeholdy_<project>_broker /cmd.sh help        # the same, by hand (prints JSON)
```

- **`users.add`** creates a SCRAM-SHA-512 user `NAME` with a random password. Access is denied by default on this broker. The new user is allowed everything on **topics, consumer groups and transactional ids whose names start with `NAME.`**, and nothing else. So `shop` may create and use `shop.orders` with the group `shop.billing`, but it cannot see `blog.posts`. The trailing dot keeps `shop` away from `shopping.*`.
- The credentials are saved to **`/home/projects/NAME.json`** (mode 600): `user`, `password`, `mechanism`, `bootstrap`, the prefixes, and a ready-to-use `java_properties` block. Read it with **`users.credentials`**.
- **`users.remove`** deletes the user, its ACLs and the JSON file. Its topics are **kept** unless you tick *delete_topics*, which deletes every `NAME.*` topic for good.
- **`users.list`** shows every user except the admin, and whether a credentials file exists.

The admin user chosen during the install is a super user: it can do everything, including creating topics with any name. Use it for administration, not in apps.

Inside the container, the Kafka tools in `/opt/kafka/bin` can reach `localhost:9092` without credentials. That listener is not reachable from outside the container:

```bash
docker exec -it freeholdy_<project>_broker /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list
```

`/home/projects` is a host folder, **`<freeholdy data dir>/kafka-projects/<project>`**, so the files survive restarts and redeploys. Like the data folder, it is kept when the project is deleted, and it is kept or wiped together with the data folder when you add the plugin again.

## Data

The logs live on the host in **`<freeholdy data dir>/kafka/<project>`** (owned by uid 1000, the image's user). The folder is mounted into the container as the docker volume `<project>_data`. The volume list, download/upload and backups in freeholdy all work on it.

- **Deleting the project keeps the folder.** Removing the docker volume does not delete the files behind a bind mount. To delete the data for good, run `sudo rm -rf <data dir>/kafka/<project>`.
- Adding the plugin again **under the same project name** finds the old folder and asks whether to keep it, with its topics and users, or wipe it. When you keep it, the cluster id is reused, and the admin password you enter replaces the old one.
- A volume download or backup copies the files of a **running** broker. That copy is not guaranteed to be consistent. Stop the project first for a clean copy.

## Notes

- This is a **single node**: the replication factor is 1, so there is no failover. That fits a small VPS, not workloads that need high availability.
- The JVM heap is chosen during the install (default 512m). Change it by adding the plugin again with the data kept.
- The advertised hostname is written into `server.properties` during the install. After `fhcli base-domain` moves the server, add the plugin again with the data kept, so that clients are told the new address.
- Kafka sees connections coming from nginx, not from the real client IP.
- If nginx crashes (rather than stopping cleanly), it can leave stale sockets in `/var/lib/freeholdy-nginx/`. Remove `*.sock` there if nginx refuses to start.
