---
name: backup
description: Back up and restore freeholdy projects with fhcli. Covers on-demand archives, automatic schedules and backup-after-deploy, destinations (nodes, rsync/ftp targets), restoring data, rolling back with data, downloading archives, and creating a new project (a staging copy) from a backup. Use before risky changes such as migrations or big redeploys, when the user asks for backups, a restore, a copy of production data, or a clone of a project.
argument-hint: "[project-name]"
---

# Backups on freeholdy

A backup is **one archive** of a project's version: its image(s), **volumes**, env files and project files. It is built on the server (or on the project's node), kept there, and optionally copied to other locations.

## Back up now

```bash
fhcli backup NAME                 # the active version, volumes included per the config
fhcli backup NAME --no-volumes    # code/images/env only: no downtime
fhcli backups NAME                # list: id, version, size, status, where the copies are
```

- **The project's containers are stopped while the volumes are archived**, then started again. This is a few seconds to minutes of downtime, depending on data size. Tell the user before backing up a live app.
- Volumes are captured **as they are now**. `--version N` pairs an older image with today's data.
- `--target node:box1` (admin) sends this one archive to that location instead of the configured ones.
- A 409 means a deploy, restart or restore is running. A 507 means there is not enough disk space; the message gives the numbers.

**Before a risky change** (a database migration, a schema-changing deploy, `volume-upload`), offer to take a backup first.

## Restore

- **Data only** (volumes + env, keeping the current code): `fhcli backup-restore NAME ID [--no-env]`. It **replaces** the current volume contents. Always ask, naming the project and the archive date, then add `--yes`.
- **Code and data together:** `fhcli rollback NAME VERSION --restore-data [--backup ID]`.
- **Import an archive file as a new archived version** (admin): `fhcli backup-upload NAME file.fhbak.tar`, then activate it with `rollback`.
- **Download:** `fhcli backup-download NAME ID -o file.fhbak.tar`. A tar holding `manifest.json`, `images/`, `volumes/`, `env/` and `project/`. Useful for inspecting production data locally.

## A new project from a backup (staging copy, clone, recovery)

```bash
fhcli deploy NEWNAME --from-backup ID -y            # an archive id (any project's, or a deleted one's)
fhcli deploy NEWNAME --from-backup ./x.fhbak.tar -y # an archive file
```

- NEWNAME must be a new name.
- Volumes are renamed for the new project, and env values that mention the old name or domain are rewritten. Without `-y` the CLI asks for review. The rewritten lines are printed: show them to the user.
- Settings an app stored inside its own data (for example a site URL in a database) are **not** rewritten.
- `fhcli backup-sets [--orphaned]` lists archives, including those of deleted projects.

## Automatic backups (admin)

```bash
fhcli backup-config NAME                                        # show the policy
fhcli backup-config NAME --enable --cron '0 3 * * *' --keep 7  # daily 03:00, keep 7 at home
fhcli backup-config NAME --enable --on-deploy                    # also after every successful deploy
fhcli backup-config NAME --target node:box1 --keep-remote 14     # copy each archive to a node
fhcli backup-targets                                             # available destinations (no credentials shown)
fhcli backup-target-test NAME                                    # check one works
```

- A guest token can back up and restore its own project only while an admin has enabled backups for it.
- Deleting archives (`fhcli backup-delete NAME ID`) is admin-only and destructive.
- The freeholdy database itself has `fhcli db-backup`, `db-backups` and `db-backup-config`. It is restored on the server with `scripts/restore_db.sh`, not through fhcli.
