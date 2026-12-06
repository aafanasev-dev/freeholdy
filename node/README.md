# FreeholdyNode

A FreeholdyNode is another machine that runs projects for a freeholdy server. It can be a VM or a real Ubuntu box, behind NAT or not. The main server keeps everything a user sees: the API, the web UI, the database, nginx and the Let's Encrypt certificates. The node runs only the project's containers and volumes. nginx on the main server proxies each subdomain over a WireGuard tunnel to the port the container listens on at the node.

```
 browser ──https──▶ main: nginx ──http over WireGuard (10.88.0.x)──▶ node: container
                    main: freeholdy ──agent API over WireGuard──▶ node: freeholdy-node
 node ──https──▶ main: /nodes/register, /nodes/{id}/heartbeat  (works even with the tunnel down)
```

## Adding a node

1. On the main server, open the web UI's **Nodes** tab and click **＋ Add node**. That mints a `node` token, which can do nothing but register a node, and shows the install command. Run the same command on the new machine as root:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/aafanasev-dev/freeholdy/main/node/install.sh \
     | sudo bash -s -- --domain your_domain.com --token <node token>
   ```

   Leave out `--domain` / `--token` and the script asks for them. `--name` sets the node's name; the default is the hostname. From the CLI the token is `fhcli token-create box1 --role node` (or `bin/freeholdy token generate --name box1 --role node` on the server).
2. The main server needs **UDP 51820** (`WG_PORT`) reachable. `install.sh` / `update.sh` open it in `ufw` when ufw is active, but a cloud firewall has to be opened by hand. The node needs no inbound port, because it dials out and keeps the tunnel alive (`PersistentKeepalive = 25`).
3. The node shows up as **connected**, with its CPU, RAM and disk. Pick it under **Run on** when you deploy, or pass `fhcli deploy NAME SRC --node box1` / `fhcli plugin-add PLUGIN NAME --node box1`.

`node/install.sh`:
- installs docker (with the compose and buildx plugins) and `wireguard-tools`;
- creates the `freeholdy-node` user (docker group, sudo for WireGuard);
- checks freeholdy out into `/opt/freeholdy-node/src`;
- gets `bin/freeholdy-node.<version>`, downloading CI's build from the `builds` release or else building it locally in the build container, behind the `bin/freeholdy-node` symlink;
- writes `/opt/freeholdy-node/.env`, registers, brings up `wg-freeholdy`, and starts the `freeholdy-node` systemd unit.

Re-running it is safe.

## Updating

```bash
sudo bash /opt/freeholdy-node/src/node/update.sh [--ref TAG-OR-BRANCH]
```

The script gets the new binary first; if that fails, nothing changes. It then switches the symlink and restarts the agent. If the new build does not stay up, it points the symlink back. Containers keep running throughout.

## What the node does

`freeholdy-node serve`:

- **Agent API.** Serves the agent API on its WireGuard address, port 7070 (`AGENT_PORT`). Every call needs the node secret issued at registration. The API is the main server's `host.Host` operations, executed locally: run a command, stream a process or a pty, sync and read files. File operations are confined to the **mirrored roots**.
- **Mirrored roots.** A node keeps a project's files at the same absolute paths as the main server: the projects dir, the data dir and the plugins dir. The main server pushes only changed files before each job, so generated compose files, env files, version snapshots and plugin scripts work unchanged.
- **Heartbeat.** Sends one every 30 s over public HTTPS, carrying CPU, RAM and disk figures. It **registers again** when its public IP changes, when the main server reports the tunnel down, or when the WireGuard handshake is more than 3 minutes old. Re-registration keeps the node's WireGuard address and updates the main server's peer.

`freeholdy-node status` prints the configuration and the tunnel state. `freeholdy-node register` re-registers by hand. If the node was removed on the main server, put a fresh node token in `.env` as `NODE_TOKEN` first.

## Limits worth knowing

- **Placement is fixed.** A project stays on the host of its first deploy. To move it, remove it and deploy again (a backup can carry the data across).
- **Jobs do not survive a lost connection.** If the tunnel drops mid-deploy, the agent kills that build and the deploy fails like any other failed build: the previous version keeps serving. Redeploy once the node is connected again.
- **An offline node returns errors, not hangs.** While a node is offline, its projects' calls return `503 node unreachable` within a moment. Containers keep running, because docker restarts them (`unless-stopped`); only the main server's control over them pauses.
- **Ports a plugin publishes itself** are opened on the node's own interfaces: mail, jitsi's UDP 10000, a VPN. Behind NAT you must forward them on the node's router. HTTP and TCP-stream endpoints (postgresql, kafka) go through the main server and need nothing.
- **`type: system` plugins (`webui`, `sftpgo`) always stay on the main server.**

## Local testing without WireGuard

Set `WG_DISABLED=true` in the main server's `.env`. On the node, set `FREEHOLDY_API=http://127.0.0.1:PORT` and `NODE_LISTEN=127.0.0.2:17070` in its `.env`. The agent then listens on that address with no tunnel, and the node's containers publish on 127.0.0.2.
