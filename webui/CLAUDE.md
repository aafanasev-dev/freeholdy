# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

The React control panel for freeholdy (`webui/`). It is a pure browser-side client of the
Go server documented in `../CLAUDE.md` — it ships no backend of its own and talks to the
live API over HTTPS. The web UI does file/folder upload over the API via the unified
`UploadModal` / `DeployForm`; the CLI's `fhcli deploy` deploys over the same API.

## Commands

```bash
npm install
npm run dev       # Vite dev server on http://localhost:5173
npm run build     # static bundle → dist/
npm run preview   # serve the built bundle locally
```

No tests, linter, or formatter are configured. Production deploy is a static copy of `dist/`
behind nginx (`ui.your_domain.com`); see `README.md`.

## Architecture

**The entire application is one file: `src/App.jsx` (~3250 lines).** `main.jsx` only mounts it.
There is no router, no component directory, and no CSS files. When adding UI, add it to `App.jsx`
following the existing `// ── Section ──` comment dividers and component conventions below — do not
introduce new files or a styling library unless asked.

Things that require reading the whole file to understand:

- **API base URL:** `const BASE = import.meta.env.VITE_API_URL || "https://api.your_domain.com"` at
  the top of `App.jsx`. `VITE_API_URL` is baked in at build time (the webui plugin's `install.sh`
  writes it into `.env`); fall back is the production API.
- **`mkApi(token)` is the single HTTP layer.** Every request goes through it; `get/post/del` send
  JSON with a `Bearer` header, `form` sends `FormData` (used only for file uploads, where the
  `Content-Type` header is deliberately omitted so the browser sets the multipart boundary).
  `unwrap` throws `Error(detail)` on non-2xx, so all callers just `try/catch` and surface
  `e.message`.
- **Auth is a token in `localStorage["freeholdy_token"]`.** `App` gates on its presence; `LoginScreen`
  validates by calling `/tokens/me` before storing (**not** `/health` — that endpoint needs no auth,
  so it would accept any string). Logout clears the key. There is no refresh/expiry handling — a
  rejected request just shows an error, it does not force re-login.
- **The token's role gates the UI, and it is prop-drilled.** `Dashboard` fetches `GET /tokens/me`
  once into `me` (`{role, projects[]}`), derives `const role = me?.role || "admin"` (an older
  server with no `/tokens/me` falls back to admin, i.e. the pre-roles UI), and passes `role` down
  to `ProjectCard` → `ContainerRow`/`ServiceRow`/`VersionsModal`. Each computes
  `const isAdmin = role !== "guest"` and simply omits the buttons a guest's API calls would 403
  on — Deploy/Plugins/Tokens/Git key in the rail, remove/compose-down/upload on the card,
  stop/exec/ssl/domain on the rows, the backup-limit control in `VersionsModal`. **Hiding is
  presentation, not enforcement**: the server is the authority (`internal/api/auth.go`), so a new
  admin-only control needs the same gate here *and* the right dependency there.
- **`redeploy` vs `deploy` on a project card.** The `redeploy` button shows whenever
  `project.git_url` is set — for *both* roles — and POSTs `/projects/{name}/redeploy`, handing
  the returned `ws_path` to `onStream` (`Dashboard.handleDeployStream` → `InstallPane`), exactly
  like a rollback. The upload/`deploy` button is admin-only, because choosing a source is. A
  card also shows its git origin next to the created date when there is one.
- **Project actions sit on the card header, container actions on the rows.** Each set is one
  ordered list of `{key, label, icon, v, busy, disabled, badge, title, onClick}`; gated-out
  entries are filtered out with the same role rules as before. Left to right:

  | | header (`ProjectCard.actions`) | row (`ContainerRow` / `ServiceRow`) |
  |---|---|---|
  | dockerfile | manage, redeploy, deploy, versions, backup, remove | exec, env, restart, logs, stop |
  | compose | manage, redeploy, deploy, versions, backup, env (shared), restart all, down all, remove | exec, env (that service's), logs |

  Some actions depend on the project or the token:
  - manage needs a running container labelled `freeholdy.cmd`;
  - redeploy needs `git_url`;
  - deploy, remove, down all, exec and stop are admin-only.

  There is no stack-wide logs button: each service row has its own. There is no per-service
  restart/stop either: the server only restarts or downs a whole stack.

  Two things moved out of the ACTIONS column:
  - **ssl and domain** are small outlined buttons (`CellBtn`) right after the domain name in
    the SUBDOMAIN cell (`Cells`' `subdomainExtra`). A dockerfile row gets ssl + domain; a
    compose row gets domain only (`/ssl` is dockerfile-only); unexposed rows get neither.
  - **The STATUS cell of a dockerfile row is a button** (`Cells`' `onStatus`) that opens
    `StatusModal` with the last job's status and log.

  A **plugin project** gets a `plugin` action from `ProjectResponse.plugin` (admin only):
  - **Up to date:** `plugin · v{version}` (`v?` when unknown), grey and disabled.
  - **Update available** (`update_available`): an amber `update plugin → v{latest}` that opens
    `PluginUpdateModal`. That modal POSTs `/projects/{n}/plugin-update` and hands the
    `ws_path` to `onStream`, like redeploy.

  The versions button is plain "versions". The freeholdy release a plugin was installed with
  (`freeholdy_version`) is in its tooltip.
- **Row buttons collapse like the header's** (`FitActions`, next to `fitButtons`,
  `renderAction`, `tintColor` and `overflowItems`). The ACTIONS `<td>` (`ACTIONS_TD`) is
  `width: 100%`, so it gets whatever the other columns leave. `FitActions`' box is
  `width: 0; min-width: 100%`, which adds nothing to the cell's intrinsic width, so its measured
  `clientWidth` really is the space left. A hidden max-content copy gives each button's width,
  and `fitButtons` picks how many fit beside a ⋮. The rest go into an `outlined` `ActionMenu`,
  rightmost first. The cell is `position: sticky; right: 0`: when the data columns alone are
  wider than the card and the table scrolls sideways, the ⋮ stays on screen.
- **The header collapses on resize, meta text first.** A hidden, `width: max-content` measuring
  copy of the meta text and of every button sits inside the header. A `useLayoutEffect` with a
  `ResizeObserver` on the header and the measuring copy (web fonts change widths) computes
  `fit = {metaHidden, visible}`:
  - everything when it all fits;
  - otherwise the meta text (type, created, deployed, git origin) is dropped;
  - otherwise only the first `visible` buttons stay. The rest, rightmost first, go into an
    `ActionMenu` with the `outlined` trigger.

  The essentials (⠿, source icon, name, node/compose/pending chips) never hide. While
  `metaHidden`, hovering the project name shows the meta text in a `position: fixed` popover
  (closed on scroll), fixed for the same clipping reason as `ActionMenu`'s panel.
- **`TokensPanel`** (admin only) mints, re-scopes and revokes tokens. A guest token's scope is a
  checkbox list (`ProjectPicker`, shared by the create form and the per-token edit modal) that
  PUTs `/tokens/{id}/projects`; a minted token's plaintext is shown once, in a `Modal`, because
  the server only stores its hash. Revoked tokens are hidden by default: a ghost
  **show/hide revoked (N)** button above the table (only while some exist) toggles
  `showRevoked`, and the table renders `visibleTokens`.
- **All styling is inline.** Colors come from the `C` object; the only class names are the
  handful the one global `<style>` block in `App` needs — the responsive nav-rail media query
  (`.fh-rail`, `.fh-main`, `.fh-burger`), the `.fh-nav` / `.fh-active` nav-item hover rule
  (`NavItem` can't express `:hover` inline), the matching `.fh-item` rule for `ActionMenu`'s
  rows, plus the font import/scrollbar/reset/focus-ring rules. Match this — pass `style` props, reuse `C`, do not write CSS beyond that block.
- **Dark blue-slate theme, with three separate accent roles.** `C` is a cool blue-slate palette:
  chrome `bg #0F1421` with panels `s1/s2/s3` (`#161C2B`/`#1C2334`/`#242D40`), light text
  (`C.txt #E9EDF5`), and translucent **tint tokens** (`C.moneyFill/moneyBd`, `blueFill/blueBd`,
  `greenFill/greenBd`, `amberFill/amberBd`, `redFill/redBd`, `purpleFill/purpleBd`) that variant
  buttons (`Btn`), chips, badges, and `Err`/`Ok` use so they read on dark. The accents do **not**
  overlap:
  - **`C.brand` coral `#FF6B4A` is identity only** — the nav-rail wordmark, the `LoginScreen`
    wordmark, and the favicon in `index.html`. Nothing else may use it. (`C.brandFill/brandBd`
    are kept in `C` for completeness but are currently unreferenced.)
  - **`C.money` `#4EB06B` is primary action + active state** — the solid-filled `Btn v="primary"`
    (dark `C.moneyInk` text: every deploy/install/submit button), the active `NavItem`, the
    selected source segment in the `DeployForm`/`UploadModal` `tab()` helpers, and the selected
    row in `PluginPanel`. Hover comes from the global `button:hover { filter: brightness(1.12) }`
    rule, so `C.moneyH/moneyA` exist for completeness and may be unreferenced.
  - **`C.blue` `#5B9EFF` is links, the focus ring, and informational chips** (`compose`, `custom`,
    plugin mode chips).
  - **`C.green` mint `#34D399` / `amber` / `red` stay reserved for status semantics** (`SC`/`SI`/
    `Tag`, `Ok`, danger buttons). Mint and money green are deliberately distinct — mint never
    fills a button, money never marks a status.
  - **The `ProjectCard` header actions are the one exception: each has its own color**, as
    outlined tints (`BTN_TINTS`, spread into `Btn`'s variants; tokens `C.dkgreen/magenta/yellow/
    orange/dkorange/ltgrey/dkred` + their `Fill`/`Bd`). Manage blue, redeploy green (money tint),
    deploy dark green, versions magenta, backup yellow, env orange, restart dark orange, logs light
    grey, down red, remove dark red. Use those variants nowhere else.

  The **type scale** is 11px (field labels, table headers, chips) / 12px (meta text, hints,
  subdomains) / 13px (body text, small buttons, menu rows) / 14px (default buttons, inputs) /
  15–16px (nav items, top-bar and card titles), with 19–24px wordmarks and Markdown headings.
  Keep new UI on those steps rather than reintroducing the 9–11px sizes this scale replaced.
  Titles, project names, and inline emphasis are plain `C.txt`. `C.ff` is Inter; `C.mono`
  (JetBrains Mono / Roboto Mono, both fetched by the `@import`) is **only** for log/code output
  (LogPane, ExecTerminal, status/SSL output, the login token command). Corner radii follow a
  scale: buttons/inputs/segments/nav items `10px`, cards/panels/modals/log panes `14px`,
  chips/badges/inline code `7px`, progress bars `999px`.
- **`Dashboard` layout is a fixed left nav rail + shifted main column.** A `<nav className="fh-rail">`
  (240px, `C.s2`) holds the `freeholdy` brand + version badge, the `NavItem` entries in three
  `NavGroup`s, and a bottom **Refresh**/**Logout** footer. The groups:
  - **Projects** + **Nodes** (no caption). Projects shows the project list.
  - **DEPLOY**: **From folder**, **From git**, **From image**, **From backup**, **Plugins**. Their icons are the
    `SOURCE` pictograms through `NavIcon`, so they match the install-way icon on the cards.
  - **ACCESS**: **Tokens**, **Git key**, which opens `GitKeyModal`, and **AI Client**, which
    opens `ClientInstallModal`: the same `client_install.sh` one-liner as install.sh's
    `client_link` step (fhcli + the freeholdy Claude Code plugin on a workstation). Its **generate** button
    mints a fresh admin token named `client-cli <date>` via `POST /tokens`. The token is minted on
    that click, not when the modal opens, and it is shown once. The command pins `main`, like the
    node invite, because the UI does not know the server's full sha.

  Everything except Projects is admin-only. Each item other than Git key and AI Client opens its own panel in
  place of the list, with a money-green active state. The four deploy items share one panel:
  `showDeploy` plus `deployMode` (`files | git | image | backup`); `backup` renders `BackupDeploy` instead of `DeployForm`. `DeployForm` takes `mode` as a prop (it
  has no tabs) and is keyed on it, so switching type starts a clean form. The content
  sits in `.fh-main` (`margin-left:240px`) under a slim sticky top bar (section title + `api ●`
  health dot + `DOMAIN`). Below 820px the rail becomes an off-canvas overlay toggled by `railOpen`
  (the `.fh-burger` hamburger + a backdrop); the media query lives in the global `<style>` block.
- **The rail panels are mutually exclusive, and one helper enforces it.** Each panel is a boolean
  of `Dashboard` state, and `showOnly(setter)` maps over the `PANELS` array (**Tokens**, **Deploy**,
  **Plugins**, **Nodes**) setting exactly one true; `showOnly()` with no setter is the Projects
  view. Adding a panel is therefore a `useState`, an entry in `PANELS`, a
  `<NavItem onClick={() => showOnly(setShowX)}>`, a `sectionTitle` arm and a render branch — **not**
  an edit inside every other nav item's `onClick`, which is how it used to work and how it drifted.
  `projectsView` (= no panel open) gates the project list, so the Deploy/Plugins tabs show only
  their form. A deploy or install that starts (`handleInstalled`) closes Deploy/Plugins, landing on
  Projects where the new card and its log are on screen.
- **Every project's log hangs off its own card, and several run at once.** `Dashboard` keeps
  `streams`, a `{ [project]: { wsPath, interactive } }` map — `handleInstalled` and
  `handleDeployStream` *add* a key instead of replacing a single pane, so two simultaneous
  redeploys show two live `InstallPane`s. `projectPane(name, attached)` picks what a project shows:
  its stream's `InstallPane`, else the `activeLog` `LogPane` when that op belongs to it, else
  nothing; `ProjectCard` renders the result through its `pane` prop as the **last child inside the
  card**, so the log reads as the card growing downward. Both panes take `attached` and share
  `paneShell(attached)`, which drops the radius/margin/shadow for that. Starting a deploy only
  drops *that* project's op log (`dropLogFor`), never another's. `activeLog` itself is still
  single — one shared status poll — it just renders in place now. **Orphans fall back to the old
  bottom position**: a stream whose card is not rendered (a rail panel is up, or a project this
  token can't see) draws a free-standing pane after the list.
- **Card order is manual, persisted, and admin-only.** The header's `⠿` handle (rendered only when
  `ProjectCard` gets an `onDragStart`) starts a plain HTML5 drag — no DnD library. `startDrag` sets
  `dragNameRef` (the source of truth; `dragName` state only drives the styling) and uses the card
  node as the drag image; each card's wrapper `div` handles `dragOverCard`, which reorders
  `projects` live using the pointer's position relative to the hovered card's midpoint (a plain
  swap oscillates when cards differ in height); `endDrag` (drop *and* dragend) PUTs
  `/projects/order` once, and only if the order actually changed. A failed PUT shows `<Err>` and
  re-fetches to snap back to the server's truth. `key={p.name}` on the wrapper is load-bearing:
  React moves the DOM node instead of remounting it, which is what keeps an attached
  `InstallPane`'s WebSocket alive across a reorder.
- **Self-update lives in the top bar** (admin only), left of the `api ●` dot. `Dashboard` polls
  `GET /system/update` at start and every 15 min, every 2 s while an update runs. During that
  window a failed poll means the service is restarting: the last state is kept with
  `unreachable: true`, and the dot reads "unreachable". The button reads:
  - **update** when there are `candidates`;
  - **updating…** while running;
  - **reload page** once `done` *and* `/health` answers;
  - **update failed** otherwise;
  - **check updates** when none of the above applies (no candidates). It sends
    `GET /system/update?refresh=1`, which makes the server fetch origin now. Candidates turn
    the slot into **update** by themselves; otherwise "up to date · vX" (green) or
    "check failed: …" (red) shows in its place for 6 s.

  `done` and `failed` only count when `finished_at` is newer than `PAGE_LOADED_AT` (an old
  result in the state files is not news). `UpdateModal` has two phases. Confirm picks between
  the candidates (main / newest tag), with their commit subjects. Progress shows the status and
  the auto-scrolling `log_tail`.
- **The sort bar is sticky** (`top: 54px`, the sticky top bar's height, `zIndex: 40`, on `C.bg`),
  so it stays at the upper edge while the list scrolls. Its right end holds the **view toggle**:
  two icon buttons, list and tiles. `viewMode` is remembered in `localStorage["freeholdy_view"]`.
- **The tile view** renders the same `entries` (so every sort, and the machine sort's headings)
  as a CSS grid of `TILE_SIZE` squares: 344px, exactly `TILE_BTNS` = 9 icon-only buttons wide
  (`9 × TILE_BTN + 8 × TILE_GAP + 2 × TILE_PAD + 2px border`; 9 is the most a card has, a
  compose plugin project's; raise `TILE_BTNS` when an action is added). The
  template is `repeat(auto-fill, minmax(min(100%, 344px), 344px))`, so the window width decides the column
  count and a phone gets one shrinking column. A machine heading is a grid item with
  `gridColumn: 1 / -1`.
  - **`ProjectCard view="tile"`** is the same component, with the same state, handlers and modals;
    only the layout changes:
    - the top row has ⠿, `SourceIcon`, the name (hover = the meta popover, always on in tiles) and
      the chips;
    - the body has one `TileContainerLine` per container: status dot, service name, domain with an
      ellipsis and a full-name tooltip, and a **⋮** holding every container action, plus
      ssl/domain/status after a divider;
    - under them, a VOLUMES block: one line per volume (label with an ellipsis, chips, size) with
      its own ⋮. `volumeItems(v)` builds that menu for both the tile and the list's volume table;
    - the bottom row shows every project action as an icon-only button, never collapsed.
  - **`BackupCard view="tile"`** shows the backups as a tile of their own. Its body is a grid with
    `gridAutoRows: max-content`: a flex column (or plain auto rows) squashes the `overflow:
    hidden` ellipsis lines, whose automatic minimum height is 0.
  - **Backup tiles have their own place in the manual order** (`project.backup_display_order`,
    on `display_order`'s scale, null = right after the project). The manual order is a sequence
    of keys, `project:{name}` / `backup:{name}`: `manualSeq` builds it from `projects`, and a
    drag edits a copy in `dragSeq` (`moveInSeq`; mirrored in `dragSeqRef` for `endDrag`). The
    tile view renders backups as entries of their own and gives them a ⠿. The list view
    filters them out and keeps the card inside its project, so there a project and the backups
    entry right after it move as one unit. `endDrag` writes the new indices into `projects` and
    PUTs `/projects/order` with `{names, items: [{kind, name}]}`. An older UI that sends only
    `names` resets every backups position on the server.
  - **Logs go under the grid.** In tile mode `visibleProjects` is empty, so every pane takes the
    free-standing orphan path (`id="fh-pane-{name}"`). A tile with a log shows a pulsing **● log**
    chip (`.fh-pulse`) that scrolls to it.
  - **Drag-and-drop** works in tiles too: `dragOverCard` compares `clientX` with the tile's
    horizontal midpoint instead of `clientY`. Keyed `Fragment`s keep tiles from remounting.
- **Action pictograms.** `ACTION_ICON` maps an action key to a 16×16 stroke path drawn by
  `ActIcon` in `currentColor`. An action's `icon` is such a key. `renderAction(a, measuring,
  iconOnly)` draws icon + text (list view, ⋮ rows via `overflowItems`, `CellBtn`) or a 30×28
  icon-only button whose tooltip carries the label (tiles). The view toggle uses the `list` /
  `tiles` icons from the same map. `ACTION_ICON` repeats `BACKUP_ICON`'s path because it is
  evaluated before that later `const`.
- **`useContainerActions`** holds one container's actions, busy state and modals. It is shared
  by the list rows (`ContainerActionsRow` → `ContainerRow` / `ServiceRow`) and `TileContainerLine`,
  so the two views cannot drift.
- **Sorts.** *manual* is the server's `display_order`; *A–Z*, *last deploy*, *install way* and
  *machine* re-sort a client-side copy (`displayed`) and are never saved. *machine* puts the main
  machine (`!p.node`) first, then node by node, and draws a slim group heading before each group.
  It groups by where things physically are, so it renders `entries` rather than `displayed`: a
  project under the machine that runs it, and its backups card as a **separate entry** under the
  machine that stores the archives (`backupMachine`: the first node among the newest archive's
  `last_locations`, or before the first one among `cfgLocations(config)` = home + targets;
  only `node:<name>` locations count as a node). Every
  other sort keeps the backups card inside its project's keyed wrapper.
- **There is no Backups tab: backups live with what they back up.** A project card's **backup**
  button, and the **open** button of its backups card, open `BackupModal` — `BackupsPanel` with
  `fixedScope={name}` (scope pinned, picker hidden) inside a `Modal` (`pad="0"`; `Modal` scrolls
  when taller than the viewport). The freeholdy database's panel is `fixedScope={null}`, opened by
  **backup database** on the main machine card of the Nodes page.
- **A project's backups are a card of their own (`BackupCard`)**, rendered right under its project
  card (inside the same keyed wrapper, so it follows the project in every sort) whenever
  `project.backup.last_at` is set or automatic backups are on. Its header carries the
  `BACKUP_ICON` pictogram (drawn by `Pictogram`, which `SourceIcon` also uses), the destination,
  the schedule and the last run; the body lists the 5 newest archives, fetched lazily and refetched
  when `backup.last_at`/`count` change. Each archive can be **saved** to the client machine:
  - The list view has a **save** `CellBtn` in a last, right-aligned column. It shows a percentage
    while the archive transfers.
  - The tile view gives each archive line a **⋮** `ActionMenu` with **save archive…**.

  Save is open to guests too, because downloading needs only project access. One save runs at a
  time, and an archive that is not `ok` cannot be saved. Every archive download (this card,
  `BackupsPanel`, `OrphanSetCard`) goes through `saveArchive`:
  - where `window.showSaveFilePicker` exists, it opens the native save dialog **before any await**
    (the click's user activation) and streams the pieces into the file (`fetchArchive`'s `onPiece`),
    so nothing large is held in memory;
  - elsewhere it falls back to Blob + `<a download>`;
  - a cancelled dialog is not an error.

  The card and the volume table's **BACKED UP TO** column
  (`VolumeBackupCell`) read `ProjectResponse.backup`: `last_*` for every token, `config` (the
  automatic-backup policy) **only for an admin** — a guest's is `null`, so neither component may
  fetch `/backup-config` itself. Volumes are backed up all together or not at all, so one summary
  answers for every volume row. The deploy responses leave `config` out, which is why
  `handleInstalled` keeps the card's previous `backup` for a project it already knows.
- **The Nodes page shows the main machine too.** `NodesPanel` fetches `GET /system/host` next to
  `/nodes` and draws `MainMachineCard` first: the same gauges and rows as a `NodeCard`, but no
  ping and no remove. Every machine card lists its projects (`MachineProjects`, from the
  Dashboard's `projects`, matched on `p.node`), followed by chips with the backups pictogram for the
  projects whose backups it stores (`hasBackupCard(p) && backupMachine(p.backup)` = this machine);
  a click calls `openProject(name, kind)` (`kind` = `"project"` or `"backup"`), which switches to
  the Projects view and sets `glow = {name, kind, key}`; the target is `#fh-{kind}-{name}`. The card's wrapper then renders a `.fh-glow`
  overlay (outside the card, whose `overflow: hidden` would clip the shadow; `key` restarts the
  5-second `@keyframes fh-glow` fade), and an effect scrolls that card into view and clears
  `glow` after 5s.
- **`BackupsPanel` covers projects and the database with one component.** Its `scope` state is a
  project name or `null` for the freeholdy database, and `backupPath`/`configPath` map that onto
  `/projects/{n}/backups*` or `/backups/database*` — the server serves both with the same shapes,
  so the panel needs no second implementation. Creating a backup streams over
  `WS /projects/{n}/backup` through the shared `InstallPane` (via `onStream`) *and* polls the list,
  because the database scope has no project to hang a socket on. Uploading an archive calls
  `chunkedBackupUpload` (the `chunkedVolumeUpload` shape) and then points the user at the versions
  panel: an import creates an **archived version**, and activating it is the ordinary rollback.
- **Nodes are backup destinations (`node:<name>`).** `GET /backups/targets` lists them with
  `type: "node"` and `online`; `TargetOptions` renders every target picker with nodes in their own
  `<optgroup>`. The admin-only **SEND TO** select next to "back up now" adds `target` to the create
  body for that one archive: one location instead of the configured copies (`""` = home only;
  `main` is offered when the home is a node). **Archives have a home and copies**
  (`backup-config` `home`, `targets`): the panel's automatic-backups block shows **BUILT AND KEPT
  ON** (its node or this server, only for a node project: `config.node`), a **COPIES TO**
  checkbox per other location (each tick PUTs `targets`), **KEEP ON NODE / KEEP HERE**
  (`keep_local`, at home) and **KEEP AT EACH COPY** (`keep_remote`). **test destinations** tests
  every target but `main`. The location column of every archive table is `CopiesCell`: one entry
  per copy, colored by status, a failed copy's message as its tooltip. An archive this server
  does not hold still downloads: the server reads the pieces from the node that has it. Restore
  fetches it back first.
- **`BackupsPanel` is role-gated, and a guest uses backups only once an admin enabled them.**
  `BackupModal` passes `role` in alongside `token`; the panel computes
  `const isAdmin = role !== "guest"` and `canBackup = isAdmin || data.enabled` (the list's
  `enabled`: the project's "backups enabled" switch). It hides the `freeholdy database` scope
  option, the `upload backup` button (importing is admin), every archive's **delete** (admin)
  and the whole automatic-backups block, replacing the last with a one-line note so the
  absence reads as intentional; **back up now**, the volumes checkbox and **restore data** need
  `canBackup`. `VersionsModal` likewise shows a guest the "also restore volume data" checkbox
  only when `GET …/backups` says `enabled`. `isDb` is `isAdmin && scope === null`, so the database scope is
  unreachable rather than merely unlisted. **The load-bearing part is not fetching what a guest
  may not read**: `load()` puts the archive list and `configPath(scope)` in one `Promise.all`, so
  the config GET (admin-only on the server) is swapped for `Promise.resolve(null)` for a guest —
  otherwise its 403 rejects the whole `Promise.all` and the archive table disappears. The
  `/backups/targets` effect returns early for the same reason. When adding a call here, check
  `internal/api/backups.go` for its access check first: list and download may be called by
  anyone the panel is shown to, create/restore by an admin or a guest while `enabled`; admin-only calls must be
  behind `isAdmin` **and** must not be fetched unconditionally.
- **Plugin commands live in `CommandsModal`** (admin only), opened by **⚙ manage** on the
  `ProjectCard` header. The button shows only when `container.commands` or some
  `services[].commands` is true: a running container labelled `freeholdy.cmd` ships a `/cmd.sh`.
  The whole window is generated from `GET /projects/{n}/commands` (contract in
  `../plugins/CMD_SH.md`):
  - a service selector appears only when several containers offer commands;
  - there is one tab per command `group`;
  - the group's `auto` commands (lists) run when it opens, and again after any successful
    command in it;
  - every other command is a button that opens a form built from `params` by `CmdField`;
  - `cmdFormError` checks the form client-side, mirroring the server.
  - Results render through `CmdResult`. A table gets one button per `row_actions` entry: it
    prefills the target command, and runs it when the row covers every parameter. An object
    renders as key/value rows, and `secret` keys or columns go through `SecretVal`
    (reveal + copy).
  - A command's `confirm` uses `ConfirmModal`, never `window.confirm`.
  - Runs are `POST /projects/{n}/commands/{command}` with `{service, params}`. A script failure
    comes back as 200 `ok: false` and renders as `<Err>`.
- **Plugin install wizard** (`InstallWizard`, inside `InstallPluginModal`; contract in
  `../plugins/INSTALL_SH.md`). When `POST /plugins/{p}/add` answers `wizard: true`, the modal
  fetches `{ws_path}/questions` and turns into a form:
  - it is built from the declared `fields` by the same `CmdField` that `CommandsModal` uses;
  - `wizardVisible` applies `show_if`, and a `section` change draws a small heading;
  - `cmdFormError` runs per field before submit.

  **install** POSTs `{ws_path}/answers` with the visible fields only.
  - A 422 maps each `detail[].loc[2]` onto its field. That works because `mkApi`'s `unwrap`
    now attaches `detail` and `status` to the thrown `Error`.
  - On success the modal calls `onInstalled` with `job.status: "running"`, so the card's
    `InstallPane` streams install.sh and the build read-only.

  **cancel** (or ✕) DELETEs the staged project (`?delete_volumes=false`). A backdrop click does
  nothing here, so a stray click cannot throw the answers away. `PluginPanel` shows an
  "install wizard" chip for these plugins.
- **Container/job status is a fixed vocabulary** rendered by the `SC` (color) and `SI` (glyph)
  maps and the `<Tag>` component: `running | done | exited | aborted | error | no_image |
  not_found | no_job`. These mirror the server's synthesized states — keep the maps in sync if the
  API adds a status.

## How it drives the server (endpoint contract)

The UI assumes these endpoints and is the place this contract is exercised from the client side:

- `GET /health`, `GET /projects`, `DELETE /projects/{name}` (there is **no** `POST /projects`
  create endpoint — a deploy auto-creates the row; see below)
- **Card order:** `GET /projects` already comes back in the stored order (`display_order`, name as
  the tie-break) and each item carries its `display_order`. `PUT /projects/order` (`{names: [...]}`,
  **admin only**) rewrites it — the named projects take 0..N-1 and anything unnamed (the `system`
  projects the UI filters out) sinks below them, so sending just what is rendered is correct. It
  returns `{status, message}`, not the project list, because rebuilding that inspects docker for
  every project's volumes.
- `GET /plugins` — each item carries `name`, `description`, `about` (Markdown from the plugin's
  `ABOUT.md`, empty when none), `deploy_mode`, `container_port`, `has_install`, `type`. `PluginPanel`
  is a master-detail view: a ~25% name list on the left (each catalog group in its own outlined
  box, its header showing the group's plugin count), a ~75% detail pane on the right that renders
  `about` (falling back to `description`) via the tiny inline `Markdown` component, with a solid
  money-green **install** button (`Btn v="primary"`) in the pane's top-right. `system`-type plugins
  are filtered out.
- Upload (chunked): `POST /projects/{name}/upload/chunk` then `.../upload/complete`. **Auto-creates
  the project row if it doesn't exist yet** (no separate create call), reassembles + unzips the tree
  under the project dir, auto-detects a `Dockerfile`/`docker-compose.yml` in the root and provisions
  (compose wins), then **auto-launches build + run and returns a `ws_path`** — the same unified deploy
  path git/plugins use. Returns `{ status, message, count, files, deploy_mode, provisioned, project,
  ws_path, job }`. The shared `chunkedDeploy(api, project, entries, onProgress, env)` helper implements the
  zip → chunk → complete round-trip; both `UploadModal` (per-card redeploy) and `DeployForm` (new
  project) call it. A provisioned response is handed to `handleInstalled` → `InstallPane` to stream the
  deploy log live (a no-manifest sync has no `ws_path` and just shows its result). Re-upload to redeploy.
- **Image archive deploy:** the "image archive" tab of both `DeployForm` and `UploadModal` renders
  `ImageDeploy`, which owns its own buttons (the parent hides its deploy button in that mode). Step 1
  streams the single file with `chunkedSend` (`file.slice()` pieces — never the whole image in
  memory, unlike `chunkedDeploy`) and calls `POST /projects/{name}/upload/inspect-image`; step 2 is a
  port picker (each exposed TCP port, "other port", "none" = headless) plus a WebSocket checkbox
  prefilled from the hint, then `upload/complete` with `{kind: "image", container_port | headless,
  websocket, env}` → `onDeployed` → `InstallPane`. An inspected-but-not-deployed archive is
  `DELETE`d on **discard** and on unmount. History records `srcKind: "image"`.
- Dockerfile (single-container) actions, all project-level:
  `POST /projects/{name}/{stop|ssl|abort}` and `GET /projects/{name}/status` (no `/build` or `/start`)
- **Blue/green versions** (both modes): `GET /projects/{name}/versions` (active/inactive/archived
  list + counts + backup limit; compose versions are active/archived only and carry null
  `image_name`/`container_name`/`local_port`), `PUT /projects/{name}/backup-limit` (`{limit}`), and
  `POST /projects/{name}/rollback` (`{version}`, returns `{job, ws_path}`). The **versions** button
  lives on the `ProjectCard` header for both modes and opens the shared `VersionsModal` (backup-limit control + versions table). A **rollback** streams
  over `WS /projects/{name}/deploy` — the modal hands the returned `ws_path` up via `onStream`
  (`Dashboard.handleDeployStream`) to the shared `InstallPane`, exactly like a deploy. `mkApi` now also
  has a `put`. `VersionInfo.backup_count` drives a 💾 marker per row, and the modal's
  "also restore volume data and env" checkbox — shown only when some version has an archive — adds
  `restore_data: true` to the rollback body.
- **Backups** (both modes): `GET|POST /projects/{name}/backups`, `GET .../backups/{id}/download`
  (raw `[offset,length)` pieces like a volume download, but with no staging step to discard),
  `DELETE .../backups/{id}?remote=`, `POST .../backups/{id}/restore` (`{restore_env}` → `ws_path` of
  the deploy socket; the row's **restore data** action, confirmed through `ConfirmModal` with its
  `confirmLabel` + an env checkbox in `extra`), the `upload/chunk` + `upload/complete` pair (admin only), and
  `GET|PUT /projects/{name}/backup-config` (**both admin only** — reading the schedule as well as
  writing it). System scope, all admin only: `GET /backups/targets`,
  `POST /backups/targets/{name}/test`, and `/backups/database*` mirroring the project routes.
  Creating a backup streams over its own `WS /projects/{name}/backup`. A backup stops the project's
  containers while it archives the volumes, holding the deploy key meanwhile, so it cannot overlap a deploy; an **import** streams over the project's
  ordinary `WS /projects/{name}/deploy`, because it takes the deploy job key.
- Compose lifecycle: `.../compose/{down|abort}`, `GET .../compose/status` (no `/build` or `/up`)
- **Environment variables** (both modes): `GET|PUT|DELETE /projects/{name}/env` for the project-level
  `.env` file (a dockerfile project's container env; a compose stack's shared file) and
  `GET|PUT|DELETE /projects/{name}/services/{service}/env` for one service's own file, whose values
  override the shared ones. `EnvResponse` carries `{ project, service, content, keys, updated_at,
  applied, status, message }`. Saving is **save-only** — the server never restarts anything, so
  `applied: false` means the running container still has the old values; `EnvModal` then shows an
  amber banner with a **restart now** button. `POST /projects/{name}/restart` recreates the
  container(s) from the images they already run (no rebuild) and reports like `stop`/`down`, so it
  flows through the normal `handleOperation` → `LogPane` polling (compose needs `kind: "compose"`).
  `ContainerInfo`/`ServiceInfo` gained `env_count`, rendered as the count on the `env` button.
  `EnvModal` uses the `TextArea` primitive (mono, `whiteSpace: "pre"`, resizable) added next to
  `TextIn`; the global `<style>` block's placeholder/focus rules cover `input, textarea`.
  A **PUT with malformed dotenv returns a FastAPI-shaped 422**, whose `detail` is a *list* of
  `{loc, msg}` objects rather than a string — `mkApi`'s `unwrap` flattens that to newline-joined
  `msg` text (and strips pydantic's `"Value error, "` prefix), so `e.message` never renders
  `[object Object]`; `Err` is `white-space: pre-wrap` to keep the per-line breakdown readable.
- **Volumes** (both modes): the `volumes` array on each `ProjectResponse` carries `{name, label,
  services[], exists, external, anonymous, size_bytes, size_status}` — sizes there come from a
  server-side cache, so `size_status: "pending"` means "being measured, refresh to see it" and
  `fmtSize` renders it as `…`. `GET /projects/{name}/volumes` returns measured sizes.
  Transfers are chunked in both directions: `POST …/volumes/{v}/download` stages a tar and
  returns `{download_id, filename, size}`, `GET …/download/{id}?offset=&length=` serves raw
  pieces (`mkApi.bytes`, added because every other method parses JSON), `DELETE …/download/{id}`
  drops the staged copy; `POST …/volumes/{v}/upload/chunk?upload_id=&offset=` +
  `.../upload/complete` push one back. The helpers are `fetchVolumeArchive` /
  `chunkedVolumeUpload`, defined together with `VolumeDownloadModal` / `VolumeUploadModal`.
  A **restore replaces** the volume's contents and runs as a job under the project's own key,
  so `complete`'s response flows through `handleOperation` → `LogPane` polling exactly like
  `restart` (`kind: "compose"` for stacks). `ProjectCard` renders volumes as **their own table
  below the containers** (VOLUME / DOCKER NAME / SIZE / MOUNTED BY / ACTIONS), each row with an
  `ActionMenu` offering **download** and (admin) **upload** — they are the project's data, not
  one of its endpoints, and they outlive every container above them.
- **Deleting a project deletes its volumes by default.** `DELETE /projects/{name}` takes
  `?delete_volumes=` and the card always sends it explicitly. `ConfirmModal` gained an `extra`
  slot, which the delete flow fills with a checkbox (ticked by default) naming every volume and
  its size, plus a line that switches between "the data in them is gone for good" and "kept on
  disk; a project deployed under this name again picks them back up". A second checkbox,
  shown when `project.backup.count > 0` and **unticked** by default, sends
  `delete_backups=true`; otherwise the archives stay as a backup set of the deleted project.
- **Backups of deleted projects** (admin only): `Dashboard` fetches `GET /backup-sets` (kept
  only `orphaned`) whenever `projects` changes and renders an `OrphanSetCard` per set after the
  project list, under a "BACKUPS OF DELETED PROJECTS" heading, in both views (a tile in the tile
  view). A card lists the archives with their copy locations, downloads one through
  `fetchArchive` (the generic form of `fetchBackupArchive`) from
  `/backup-sets/{id}/backups/{bid}/download`, and deletes one archive (`?remote=true`) or the
  whole set through `ConfirmModal`. These cards are not part of the manual order. Each
  archive with images also has **deploy**, which opens `BackupDeploy` in a `Modal`, preset to
  that archive and the set's name.
- **Deploy from backup** (`BackupDeploy`, admin only): pick an archive (backup set → archive,
  or upload a `.fhbak.tar` in pieces to `POST /projects/{name}/backups/upload/chunk`), a name
  not in use and a machine, then **review** POSTs `…/deploy-from-backup/prepare`. The plan shows
  the volume renames, the skipped data, the notes and one `TextArea` per env file (prefilled
  with the server's rewrite, each changed line shown as -/+), plus a checkbox to delete the
  archive's project on a dead node. **deploy** POSTs `…/deploy-from-backup`; the response has
  no project object, so it fetches `/projects/` and hands `{project, job, ws_path}` to
  `onDeployed` (= `handleInstalled`).
- **Container logs** (both modes): `GET /projects/{name}/logs?tail=N` returns the last `N` lines the
  **container** printed (compose: the whole stack, interleaved), and
  `GET /projects/{name}/services/{service}/logs?tail=N` does one service. `LogsResponse` carries
  `{ project, service, container, tail, lines, content, status, message }`. Distinct from
  `/status`, which is the last build/run **job**'s log. A **logs** button sits on `ContainerRow`
  and on every `ServiceRow` (there is no stack-wide logs button); both open the
  shared `LogsModal`, which has a line-count input + **fetch** button and pins its mono pane to the
  bottom after each fetch. It is a snapshot, not a follow — no socket, re-fetch to refresh. `tail`
  is bounded server-side (1…10000 → 422 outside), and a container that no longer exists is a 404.
- **Exec is a WebSocket, not REST:** `WS /projects/{name}/exec` (dockerfile) and
  `WS /projects/{name}/services/{service}/exec` (compose) bridge an interactive `docker exec -it`
  shell. `ExecTerminal` renders an xterm.js terminal (`@xterm/xterm` + `@xterm/addon-fit`): auth
  frame first, then `stdin`/`stdout`/`resize` frames; closing the modal closes the socket (which
  kills the exec server-side). An optional `?cmd=` query overrides the default shell (bash when the image has it). A custom key handler gives terminal-style Ctrl+Shift+C copy / Ctrl+Shift+V paste (the latter by letting the native paste event through); Tab, arrows and Ctrl+R reach the shell unchanged.
- **Install streams over a WebSocket:** `POST /plugins/{name}/add` returns a `ws_path`; the client
  connects to `WS /plugins/{plugin}/install/{project}` and `InstallPane` streams the build log live
  (interactive plugins also drive `install.sh` via an input row). The `exit` frame reports the build
  result — no `/status` polling during install.
- **Git deploy:** `POST /git/add` (body `{ name, git_url, branch?, env? }`) auto-creates-or-reuses the row
  (idempotent: new name creates, existing name redeploys), clones a repo, auto-detects a
  Dockerfile/compose, provisions nginx + SSL, then builds + runs it. Same response shape as
  `/plugins/{name}/add` (`{ project, job, ws_path }`); the build streams over
  `WS /git/deploy/{project}` (read-only — git deploys never prompt). `DeployForm`'s **git tab** posts
  this and hands the response to the same `handleInstalled` → `InstallPane` path as plugins (interactive
  is always false).
- **Base domain change:** the top bar's `DOMAIN` is a button for admins (plain text for guests)
  that opens `BaseDomainModal`. It reads `GET /system/domain` for the server's real base domain
  (the build-time `DOMAIN` is only derived from `VITE_API_URL`), POSTs `/system/domain`
  (`{domain, reconfigure_projects, reassign_custom_domains}`), then polls
  `/system/domain/status` — on `BASE` during preflight, on `https://api.{new}` first once the job
  has switched (the old api host disappears mid-job; the server keeps this origin in CORS). When
  done it waits for `api.{new}/health` and a `no-cors` probe of `ui.{new}` (the UI is rebuilt by
  the job), then navigates to `https://ui.{new}/token/{token}`: localStorage is per-origin, so the
  existing `/token/` deep link is what keeps the user logged in. Its `alive` ref is re-armed in the
  mount effect — a cleanup-only effect would leave it false under StrictMode and stop the polls.
- **Git SSH key:** `GET /git/key` returns the server's GitHub SSH public key (`{ public_key, created,
  key_path, instructions }`), creating an ed25519 keypair server-side on first use. The header's
  "git key" button opens `GitKeyModal`, which fetches it and shows the key (with a copy button) plus
  GitHub instructions — so a user can add the key to GitHub and clone private repos over
  `git@github.com:…`. A `POST /git/add` clone that fails SSH auth returns a 400 whose detail points
  the user here, surfaced in `DeployForm`'s `<Err>` (git tab).

`DeployForm` is the single new-project entry point (the rail's **Deploy** tab, `showDeploy`),
alongside the **Plugins** tab. It takes a project name plus a **files/folder ⇄ git URL** toggle,
and an **`EnvDisclosure`** (`showEnv`) — the shared collapsible env field defined next to `TextArea`,
whose header is a Field-style label row (caret + `ENVIRONMENT VARIABLES` + a `{n} stored` chip or
`optional`) rather than a ghost button. That text rides along in the deploy request (`env` in the
`/upload/complete` body or in `/git/add`), and the server stores it **before provisioning +
launching**, so the *first* container this deploy starts already has the variables — `PUT .../env` is
save-only and cannot reach a container that does not exist yet. Blank/omitted leaves any stored env
untouched (a redeploy never wipes it), and malformed dotenv comes back as the same line-numbered 422
`EnvModal` surfaces. Env is deliberately **never** written to
`localStorage["freeholdy_deploy_history"]` — those are secrets.
`UploadModal` renders the same `EnvDisclosure`, but **prefilled**: on open it fetches
`GET /projects/{name}/env` and loads the stored dotenv into the box, auto-expanding when the project
has variables, so a redeploy is a genuine *update* surface (an `envTouched` ref keeps the late
response from clobbering typing; a failed fetch just leaves it blank). Deploying **replaces** the
project-level file with the box's contents and the new container starts with them, so unlike the
card's save-only **env** button no restart is needed — but emptying the box does *not* delete the
stored file (that stays `DELETE .../env`, the modal's **clear**), which is what makes a redeploy that
ignores the field a no-op.
The files tab calls `chunkedDeploy`, the git tab posts `/git/add`; a provisioned response is handed to
`onDeployed` (= `handleInstalled`) to stream in the `InstallPane`, a manifest-less file sync calls
`onSynced` (= `fetchProjects`). It replaces the former `CreateForm` (which posted the now-removed
`POST /projects`) and `GitProjectForm`.

There are **no `/parts/{type}/...`, `/dockerfile`, `/compose`, `/context`, or `POST /projects`
endpoints** — a deploy auto-creates the row as `deploy_mode: "pending"` and the manifest it detects
makes it either one container (`deploy_mode: "dockerfile"`, fields under `project.container`) or a
compose stack (`project.services[]`).

`UploadModal` (opened from the **upload** button on every `ProjectCard` header, both modes and
pending) has the same **files/folder ⇄ git URL** tabs as `DeployForm`: the files tab chunk-uploads
to `/projects/{name}/upload/chunk` + `.../upload/complete`, the git tab posts `/git/add` (idempotent
redeploy of the same project name). It offers a file picker and a folder picker; the folder input is
a `<input webkitdirectory>` whose non-standard attributes are set via a ref on mount (React won't pass
them through). Each `File.webkitRelativePath` has its leading folder segment stripped (`stripRoot`)
and becomes its zip entry name. A provisioned response (carrying `ws_path`) is handed to `onDeploy`
(= `handleInstalled`) so the deploy streams in the `InstallPane`; the modal closes. The card's primary
button reads **deploy** for a provisioned project (re-uploading redeploys) and **upload** while pending.

**Deploy sources are remembered** in `localStorage["freeholdy_deploy_history"]` (helpers
`loadDeployHistory`/`getProjectDeploy`/`getRecentGitUrls`/`saveProjectDeploy` near the top of
`App.jsx`): `{ projects: { [name]: { srcKind, gitUrl, branch, label, ts } }, recentGitUrls: [...] }`.
A **git** source is fully reusable — `UploadModal` pre-selects the git tab and pre-fills the URL +
branch of a project's last deploy, and `DeployForm` offers recent git URLs as clickable "recent:"
chips. A **files/folder** source can only be remembered as a hint (browsers never expose a file path
and can't re-read files without a fresh user pick): the last selection's `label` (e.g.
`folder 'x' · 42 files`) is shown, but re-picking is still required. History is saved at the deploy
call sites in `UploadModal`/`DeployForm` (the source isn't in the deploy response), not in `Dashboard`.

Two row components render the project table; a `pending` project (created, not yet uploaded) renders
neither — `ProjectCard` shows an "awaiting upload" placeholder and a `pending` chip in the header:
- `ContainerRow` — dockerfile mode, one row, drives the container's control endpoints: **exec**,
  **env**, **restart**, **logs**, **stop** as buttons; **ssl** and **domain** in the SUBDOMAIN
  cell; the last job's **status** by clicking the STATUS cell. Build + run happen via the
  deploy/upload flow, and **versions** is on the header.
- `ServiceRow` — compose mode (name/subdomain/port/ssl/status) plus a per-service **exec**, **env**
  and **logs** (and **domain** in the SUBDOMAIN cell, exposed services only); the stack's **env**,
  **restart all** and **down all** live on the `ProjectCard` header (build + up happen via the
  deploy/upload flow). The exec action opens an `ExecTerminal` for that service's container.

**Row and header buttons collapse into a `⋮` when they don't fit** (`FitActions`; see above), and
volume rows keep a plain `⋮`. The menu is `ActionMenu`, defined next to `Btn`. It takes `items` — `{ key, label, icon, color, badge, disabled, busy, title, onClick }`,
where a `null` entry is a divider and a `false` one is gated out — and renders them in a dropdown.
The panel is **portaled to `document.body` (`createPortal`) and `position: fixed`**, measured from
the trigger's `getBoundingClientRect()` and flipped above the button when it would overrun the
viewport. Rendered inside the card, it would be clipped by the table wrapper's `overflowX: auto`
and the card's `overflow: hidden`. It would also be trapped by stacking contexts: the sticky
ACTIONS cell, a dragging card's opacity, the glow animation. That once drew it *under* the next
card. `FLOAT_Z` (1000) puts it over the sticky top bar (50) and the rail (60) but under `Modal`
(9999), so a modal opened *from* the menu still covers it. The project-name hover popover uses the
same portal and `FLOAT_Z`; any new floating panel should too. It closes on outside
mousedown, Escape and scroll, and **re-measures** (rather than closing) on resize. A gated-out
action is omitted entirely — same role rules as before — while a merely unavailable one (`exec` /
`stop` on a stopped container) stays visible and greyed, so the list doesn't reshuffle.

Both rows render their modals from inside the row, and that is fine because **`Modal` portals
itself to `document.body`**. Rendered in place, a dialog opened from a row sat inside the sticky
ACTIONS cell's stacking context, and the cards below painted over it despite `zIndex: 9999`. The
portal also ends the old `validateDOMNesting` warning about `<div>`s under `<tbody>`.

Operation flow (`Dashboard` + `ContainerRow`):
- Control buttons (`stop`, compose `down`) call the endpoint, then push an `activeLog`, which
  renders as a `LogPane` attached under that project's own card (`projectPane`).
- If the action returns `status === "running"`, `Dashboard` **polls status every `POLL_MS`
  (1000ms)** via a single shared `pollRef` interval (`/projects/{name}/status`, or
  `/projects/{name}/compose/status` when `log.kind === "compose"`), streaming logs until status
  leaves `running`, then refetches the project list. Only one operation is polled at a time.
  (Deploys/installs and exec bypass this — they stream over their own WebSockets: `InstallPane`
  and `ExecTerminal` respectively.)
- `abort` posts to the matching `.../abort` and stops the poll.

## Project = subdomain; mode + port auto-detected from the deploy

A project's name is its subdomain label — a dockerfile project is served at `{name}.your_domain.com`
(`DeployForm` previews this), compose services at `{service}.{name}.your_domain.com`. `DeployForm`
takes **only a name** (plus the files/git source) — there is no deploy-mode or port input. The deploy
mode is auto-detected server-side from the deployed source (a `docker-compose.yml` wins over a
`Dockerfile`), and a dockerfile project's container port is read from the Dockerfile's `EXPOSE`
instruction. A Dockerfile with **no** `EXPOSE` deploys as a headless worker (a bot, a queue
consumer): `ContainerInfo.exposed` is `false`, `subdomain`/`local_port` are null, the shared `Cells`
render the `unproxied` chip and `—` for SSL (the same path compose's unexposed services take), and
`ContainerRow` omits its `ssl` and `domain` actions.
