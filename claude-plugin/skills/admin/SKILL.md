---
name: admin
description: Administer the freeholdy server with fhcli. Covers API tokens (a guest token for CI/CD auto-redeploy or a teammate, revoking, re-scoping), nodes (other machines that run projects), the server's base domain, the server's version and updates. Use when the user wants CI to deploy on push, give someone limited access, add or remove a machine, move the server to a new domain, or check or upgrade the freeholdy version.
---

# Administer freeholdy

Everything here needs an **admin** token (`fhcli whoami`). A 403 means the configured token is a guest token.

## Tokens

```bash
fhcli whoami                                      # this token's role and projects
fhcli tokens                                      # every token (never the secrets)
fhcli token-create NAME [--role admin|guest] [-P PROJECT]…  # printed ONCE
fhcli token-projects ID -P a -P b                 # change a guest token's projects in place
fhcli token-revoke ID --yes                       # immediate; ask first; cannot revoke your own
```

- A **guest** token is the one to hand out. It works only on its projects, and lets the holder:
  - `redeploy` from the project's stored git origin;
  - `restart`, read `logs`/`status`, manage env, list `versions` and `rollback`;
  - back up and restore while backups are enabled for the project.

  It cannot upload code, change the repo URL, add plugins or see other projects.
- A new token is printed once. Hand it to the user to store, for example as a CI secret. Do not write it into the repo or repeat it in later messages.

### Deploy on push (CI/CD)

1. The project must be deployed **from git** once: `fhcli deploy NAME https://github.com/owner/repo.git -b main` (admin). For a private repo, see `fhcli get-git-key`.
2. Mint `fhcli token-create NAME-ci --role guest -P NAME`. The user stores it as a CI secret, e.g. `FH_TOKEN`.
3. After the tests pass, the pipeline calls the redeploy endpoint. A GitHub Actions step:

```yaml
- name: Redeploy on freeholdy
  run: |
    curl -fsS -X POST -H "Authorization: Bearer ${{ secrets.FH_TOKEN }}" \
      "https://api.${{ vars.FH_BASE_DOMAIN }}/projects/NAME/redeploy"
```

The server re-clones the URL and branch it recorded, so the token cannot point it at other code. The freeholdy repo also has a fuller script with options, `ci/redeploy.sh`.

## Nodes

- `fhcli nodes` lists every node: status, WireGuard IP, CPU, free RAM and disk, project count.
- **Add a node:**
  1. Run `fhcli token-create NODENAME --role node`.
  2. On the new machine, as root: `node/install.sh --domain <base-domain> --token <TOKEN>` from the freeholdy repo. The web UI's Nodes tab ("＋ Add node") shows the exact one-liner.
- **Place a project on a node:** pass `--node NAME` on its first `deploy` or `plugin-add`. Placement is fixed afterwards.
- `fhcli node-remove NAME --yes` is refused while projects or the only copy of a backup are on the node. Ask first.

## Base domain

- `fhcli base-domain` shows it.
- `fhcli base-domain NEW [--no-reconfigure] [--reassign-custom-domains] -y` moves the whole server to a new domain.
  - **Before:** DNS for `api.NEW` and `*.NEW` must already point at the server. The server proves this by issuing `api.NEW`'s certificate, and changes nothing if that fails.
  - **During:** every project's URL changes. Confirm with the user first.
  - **After:** fhcli's own config is updated.

## Version and updates

- `fhcli version` shows the server's release.
- Updating the server is done in the web UI (the update button, admin only) or on the server with `bash update.sh`. fhcli cannot do it.
- The client (fhcli + this plugin) is updated by re-running the install one-liner from the web UI (Access → AI Client). It keeps the existing config.
