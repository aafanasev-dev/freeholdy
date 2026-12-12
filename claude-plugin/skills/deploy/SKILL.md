---
name: deploy
description: Deploy or redeploy an app to the freeholdy server with fhcli, from the current folder, a git repo or a docker image, then check that it is up and fix a failed build. Use when the user wants to deploy, ship, publish, host or "put online" the app they are working on, update the running version, or asks why a freeholdy deploy failed.
argument-hint: "[project-name] [path | git-url | --image REF]"
---

# Deploy with freeholdy

Every deploy auto-creates the project if it is new. If the project exists, the deploy builds a **new blue/green version** while the old one keeps serving, so redeploying is always safe. Load `freeholdy:freeholdy` if you do not know the concepts yet.

## 1. Pick the project name

- The user named it: use it (a DNS slug, lowercase, `a-z0-9-`).
- Otherwise derive it from the repo directory name, and check `fhcli projects --json` for an existing project of that name.
  - **First deploy:** confirm the name with the user. It becomes the URL `https://<name>.<domain>`.
  - **Existing project:** say that it will be redeployed. Check that it is this app, by its git URL or by asking.

## 2. Make the app deployable

Check, and propose fixes rather than deploying something that cannot work:
- **A manifest in the root of what you upload.** A `docker-compose.yml`/`compose.yaml` wins over a `Dockerfile`. With neither, the upload is only a file sync. If there is none, offer to write a Dockerfile.
- **Dockerfile mode:**
  - `EXPOSE <port>` is the port nginx proxies to.
  - No `EXPOSE` means **headless** (no URL), which is right only for bots and workers.
  - The process must listen on `0.0.0.0`, not `localhost`.
- **Compose mode:**
  - A service that should be public must publish a TCP port (`ports: ["8080:8080"]`). freeholdy remaps it to loopback, and the service gets `https://<service>.<name>.<domain>`.
  - Services without ports stay internal and reach each other by service name.
- **Persistent data** (uploads, SQLite, caches worth keeping) must be in a volume: `VOLUME /data` in the Dockerfile, or a volume in compose. Anything else is lost on the next deploy.
- **Secrets** go in env vars, not in the image (see step 4).

## 3. Choose the transport

**A local folder.** `fhcli deploy NAME PATH` zips **everything** under PATH, including `.git`, `node_modules`, build output and local `.env` files. It also only **adds and overwrites** files on the server: files deleted locally stay there. So upload a clean copy of a git work tree. This respects `.gitignore` and includes new files:

```bash
STAGE="$(mktemp -d)"
git ls-files -z --cached --others --exclude-standard | tar --null -T - -cf - | tar -xf - -C "$STAGE"
fhcli deploy NAME "$STAGE" [--env FILE] [--node NODE]
rm -rf "$STAGE"
```

If the app is not a git repo, copy only what the build needs. If a stale file left on the server causes trouble, deploying from git (below) starts from a fresh clone each time.

**A git repository:** `fhcli deploy NAME https://github.com/owner/repo.git [-b BRANCH]`.
- The server clones it, so push first; uncommitted work is not deployed.
- Later, `fhcli redeploy NAME` re-clones the same URL and branch. This is the only deploy a guest token may run.
- For private repos, use an SSH URL (`git@github.com:owner/repo.git`). On an auth error, `fhcli get-git-key` prints the server's public key: the user adds it as a deploy key on GitHub, then retry.

**A docker image** (built locally, or a `docker save` archive):
- `fhcli deploy NAME --image REF --port N` (or `--headless`), or `fhcli deploy NAME ./image.tar --port N`. Nothing is built on the server.
- `fhcli redeploy` does not work for image deploys.

**Options for any transport:**
- `--env FILE`: the variables are stored before the first container starts. Use it on the first deploy when the app needs config to boot. A redeploy with `--env` replaces the stored file.
- `--node NODE`: run the project on a node. Only possible at creation (`fhcli nodes` lists them).
- `--no-follow`: return at once and check with `fhcli status NAME` (`compose-status` for compose).

`deploy` streams the build log until the job ends, which can take minutes: give the Bash call a long timeout (up to 10 min).

## 4. Env vars

The app's runtime configuration lives on the server, not in the repo:
- **First deploy:** write a temporary dotenv file with the needed keys (ask the user for secret values, or generate random ones) and pass `--env FILE`. Delete the file afterwards unless it is gitignored.
- **Later changes:** `fhcli env-get NAME > /tmp/x.env`, edit, `fhcli env-set NAME /tmp/x.env`, then `fhcli restart NAME`. `env-set` replaces the whole file and only saves it; `restart` applies it without a rebuild.
- **Compose:** `-s SERVICE` targets one service's own file, which wins over the shared one.

## 5. Verify

- `fhcli projects --json`: find the project and read `container` (dockerfile) or `services[]` (compose): `subdomain`, `ssl_enabled` and the container status. Give the user the `https://` URL.
- `curl -sS -o /dev/null -w '%{http_code}\n' https://<subdomain>/` to check that it answers.
- `fhcli logs NAME -n 100`: what the app printed at start.
- `ssl_enabled: false` usually means DNS for the subdomain does not reach the server yet. `fhcli ssl NAME` retries the certificate.

## When it fails

- **Build failed:** the old version is still live. Read the end of the streamed log (or `fhcli status NAME`), fix the Dockerfile or code, and deploy again.
- **The build succeeded but the app crashes or answers 502:** run `fhcli logs NAME -n 200`.
  - Usual causes: a wrong `EXPOSE` port, listening on `127.0.0.1`, missing env vars, a missing database.
  - For the database, see `freeholdy:services`.
- **400 "manifest"/mode errors:** no manifest in the upload root, or the other mode on an existing project (that needs `fhcli remove` + deploy, which is destructive; ask first).
- **409:** another job (deploy, restart, backup) is running for this project. Wait with `fhcli status NAME --follow`, or `fhcli abort NAME` if the user agrees.
- **A bad release is live:** `fhcli versions NAME`, then `fhcli rollback NAME VERSION` after the user agrees (see `freeholdy:operate`).
