# Cassandra

A single-node Apache Cassandra 5 at `<project>.<domain>`. Each install is a separate node in its own project, so you can add the plugin as many times as you need (for example `cass-shop` and `cass-events`). Each one gets its own hostname and its own data folder.

Cassandra is a JVM and needs memory: with the default 1 GB heap, plan for about **2 GB of RAM** per install. The first start takes a minute or two.

## Connecting

CQL is not HTTP, so freeholdy routes it through nginx's **stream** (raw TCP) module. Clients connect with **TLS** on the shared port **5432**. nginx reads the hostname from the TLS handshake (SNI), terminates TLS with the project's Let's Encrypt certificate and forwards the connection to the node. No truststore is needed, but **the driver must send the hostname** as the TLS server name. Use a single contact point, and the local datacenter `datacenter1`.

Python (`cassandra-driver`):

```python
import ssl
from cassandra.cluster import Cluster
from cassandra.auth import PlainTextAuthProvider

ctx = ssl.create_default_context()
cluster = Cluster(
    ["cass-shop.example.com"], port=5432,
    ssl_context=ctx, ssl_options={"server_hostname": "cass-shop.example.com"},
    auth_provider=PlainTextAuthProvider("shop", "<password>"),
)
session = cluster.connect("shop")
```

Java driver 4 (`application.conf`):

```hocon
datastax-java-driver {
  basic.contact-points = ["cass-shop.example.com:5432"]
  basic.load-balancing-policy.local-datacenter = datacenter1
  advanced.auth-provider { class = PlainTextAuthProvider, username = shop, password = "<password>" }
  advanced.ssl-engine-factory { class = DefaultSslEngineFactory, hostname-validation = true }
}
```

With hostname validation on, the Java driver sends the hostname. A client that does not send it cannot be routed.

The admin connection details are saved to `cassandra-credentials` (mode 600) in the project directory once the node is up.

**Firewall:** open TCP 5432 in your cloud firewall and in ufw, if it is enabled. **DNS:** `<project>.<domain>` must resolve to this server. The certificate is issued over HTTP on port 80, as for any other project.

**Server prerequisite:** nginx's stream module must be wired in. `install.sh` and `update.sh` do this automatically. If it was skipped, run `sudo bash scripts/setup_nginx_stream.sh` from the freeholdy directory.

## Install questions

- **Admin role / password**: A superuser role. On a fresh node the install creates it and then disables Cassandra's built-in `cassandra` role, whose password is well known. Leave the password blank to generate one.
- **JVM heap size**: `MAX_HEAP_SIZE`, e.g. `1G` or `2G`. The node uses roughly twice this in RAM.

## One keyspace per app

Open **⚙ manage** on the project card, or use the CLI:

```bash
fhcli cmd cass-shop databases.create name=shop
fhcli cmd cass-shop databases.list
fhcli cmd cass-shop databases.credentials name=shop
fhcli cmd cass-shop databases.remove name=shop -y
```

`databases.create` makes a keyspace `shop` (SimpleStrategy, replication factor 1) and a login role `shop` with a random password and every permission on that keyspace, and nothing else. Names use lowercase letters, digits and `_`, because Cassandra allows no `-` in keyspace names. The credentials are saved to `/home/projects/shop.json`, kept on the host in `data/cassandra-projects/<project>`.

`databases.remove` drops the keyspace, the role and the stored credentials. The **users** tab lists every role, whether it is a superuser and whether it can log in.

## Data

Everything lives in a host folder, `data/cassandra/<project>`: the data, the commit log, hints and saved caches. It is the project's `data` volume, so volume download/upload and backups work on it.

**Deleting the project keeps the folder.** Re-adding the plugin under the same name asks whether to keep it or wipe it. Kept data still has the admin role and password it was created with, so enter those in the install form: they are not changed.
