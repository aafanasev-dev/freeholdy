---
name: operate
description: Run and troubleshoot an app already deployed on freeholdy with fhcli. Covers container logs, job status, env vars and restart, running a command inside the container, blue/green versions and rollback, volumes (sizes, download, upload), custom domains and SSL, stop and remove. Use when the user asks why the deployed app misbehaves, wants to see server logs, change a config value or secret, run a migration or management command on the server, go back to a previous release, or delete a project.
argument-hint: "[project-name]"
---

# Operate a freeholdy project

`fhcli projects` lists every project with its URL, status and data warnings, and `--json` gives the raw objects. In dockerfile mode the container is under `container`, in compose mode under `services[]`. Commands below take the project name. For compose, most of them also take `-s SERVICE`.

## Look

| Need | Command |
|---|---|
| What the app printed | `fhcli logs NAME -n 200` (compose: the whole stack interleaved, or `-s SERVICE`). A snapshot; pipe it to `grep` freely |
| The last build/run/restart job and its log | `fhcli status NAME`, or `fhcli compose-status NAME` for compose. Add `--follow` to wait for a running job |
| Is it up, and where | `fhcli projects --json`: read `container_status`, `subdomain`, `custom_domain`, `ssl_enabled` |
| Data at risk | the `warnings` field. `writable_layer` = data in the container that is lost on the next deploy. `not_backed_up` = host paths or external volumes |

`logs` is the app's own output. `status` is freeholdy's job log (docker build, run, nginx switch). A 502 on the URL with a running container usually means a wrong port or an app listening on `127.0.0.1`.

## Env vars and restart

- `fhcli env-get NAME [-s SERVICE]` prints the stored dotenv file. It holds secrets: read it into a temp file, and do not paste values into the chat or into the repo.
- `fhcli env-set NAME FILE [-s SERVICE]` (`-` = stdin) **replaces the whole file** and only stores it.
- `fhcli restart NAME` recreates the container(s) from the current images, with no rebuild. That is what applies env changes. In compose mode only services whose env changed are recreated.
- To change one key: `env-get` → edit the temp file → `env-set` → `restart`. Tell the user that the restart causes a few seconds of downtime.
- `fhcli env-clear NAME` deletes the file. This is destructive: ask first.

## Run something inside

`fhcli exec NAME "COMMAND"` (compose: `-s SERVICE`) runs one command in the running container, for example a migration (`python manage.py migrate`, `npx prisma migrate deploy`) or a quick check (`env | cut -d= -f1`, `ls /data`).
- Always pass a COMMAND. Without one, `exec` opens an interactive shell, which cannot work here.
- Prefer commands that exit on their own.

## Versions and rollback

- `fhcli versions NAME` lists the versions:
  - **active**: serving now;
  - **inactive**: the previous version, kept ready (dockerfile only);
  - **archived**: the image is kept and the container is removed.
- `fhcli rollback NAME VERSION` makes that version active again. It is destructive (it swaps the live release), so **ask first**. Volume data is **not** rolled back, and the current env is used. `--restore-data` also restores volumes and env from that version's newest backup: that overwrites current data, so confirm explicitly.
- `fhcli set-backup-limit NAME N` sets how many archived versions to keep (default 5).
- **Plugin projects** also have a plugin version. `fhcli plugin-update NAME` moves them to the catalog's newer one, keeping volumes and env. See `freeholdy:services`.

## Volumes

- `fhcli volumes NAME` lists volumes, measured sizes and which services mount them.
- `fhcli volume-download NAME VOLUME -o file.tar` tars a volume out. Use it to inspect production data locally.
- `fhcli volume-upload NAME VOLUME file.tar` **replaces** the volume's contents and stops and starts the containers. It is destructive: ask, then pass `--yes`.

## Domains and SSL

- `fhcli domain NAME app.example.com [-s SERVICE]` serves the app on a custom domain. The user must first point the domain's A record at the server. `fhcli domain NAME --clear` goes back to the subdomain.
- `fhcli ssl NAME` re-issues the Let's Encrypt certificate (after DNS starts pointing at the server).
- Headless projects (no `EXPOSE`) have no URL, so `domain` and `ssl` refuse them.

## Stop, abort, remove

- `fhcli stop NAME` (dockerfile) or `fhcli compose-down NAME` (compose) stops the app. A deploy or `restart` brings it back.
- `fhcli abort NAME` cancels a running job (build, restart, restore).
- `fhcli remove NAME` deletes everything: containers, images, versions, nginx config **and its volumes** (data!). Archives stay as a backup set.
  - It needs explicit user confirmation that names the project.
  - Ask whether to keep the data (`--keep-volumes`) and whether to delete the backups (`--delete-backups` / `--keep-backups`). Then run it with `-y`.
