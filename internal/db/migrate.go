package db

import (
	"database/sql"
	"fmt"
	"io"
	"strings"
)

// Migrate upgrades a database written by an older freeholdy to the current schema. It
// is the Go port of migrate_db.sh, step for step: every migration feature-detects itself,
// so running it on an up-to-date (or empty) database changes nothing, and all missing
// steps run in one transaction so a failure leaves the database as it was.
//
// Migrate only alters what exists. Tables that do not exist at all are created by
// EnsureSchema, which callers run afterwards (as the Python server's create_all did at
// startup, after update.sh had run migrate_db.sh).
//
// Progress lines go to log (nil = silent). It returns whether anything was changed.
func Migrate(conn *sql.DB, log io.Writer) (bool, error) {
	say := func(format string, a ...any) {
		if log != nil {
			fmt.Fprintf(log, format+"\n", a...)
		}
	}
	tableExists := func(name string) (bool, error) {
		var n int
		err := conn.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
		return n > 0, err
	}
	columnExists := func(table, column string) (bool, error) {
		var n int
		err := conn.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, table, column).Scan(&n)
		return n > 0, err
	}

	var firstErr error
	t := func(name string) bool {
		ok, err := tableExists(name)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return ok
	}
	c := func(table, column string) bool {
		ok, err := columnExists(table, column)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return ok
	}

	// A pre-schema DB (no projects table yet) needs nothing — EnsureSchema creates it.
	if !t("projects") {
		say("No 'projects' table — nothing to migrate.")
		return false, firstErr
	}

	hasBackupLimit := c("projects", "backup_limit")
	hasVersionCounter := c("projects", "version_counter")
	hasVersions := t("project_versions")
	hasComposeServices := t("compose_services")
	hasExposed := hasComposeServices && c("compose_services", "exposed")
	bluegreenDone := hasBackupLimit && hasVersionCounter && hasVersions
	composeDone := !hasComposeServices || hasExposed
	hasEnvFiles := t("project_env_files")
	hasTokens := t("tokens")
	hasTokenRole := hasTokens && c("tokens", "role")
	hasTokenProjectCol := hasTokens && c("tokens", "project_id")
	hasTokenProjects := t("token_projects")
	rolesDone := !hasTokens || (hasTokenRole && hasTokenProjects)
	hasGitURL := c("projects", "git_url")
	hasGitBranch := c("projects", "git_branch")
	hasBackups := t("backups")
	hasBackupConfigs := t("backup_configs")
	hasDisplayOrder := c("projects", "display_order")
	hasSource := c("projects", "source")
	hasNodeID := c("projects", "node_id")
	// projects.freeholdy_version: the freeholdy release a plugin was installed with.
	hasFreeholdyVersion := c("projects", "freeholdy_version")
	hasBackupDisplayOrder := c("projects", "backup_display_order")
	// projects.plugin_name / plugin_staged_version and project_versions.plugin_version:
	// which plugin a row came from and the plugin version each deployed version ran.
	hasPluginName := c("projects", "plugin_name")
	hasPluginStaged := c("projects", "plugin_staged_version")
	// nodes is created whole by EnsureSchema; a table from 3.2.x lacks the agent
	// self-update columns.
	nodesDone := !t("nodes") || c("nodes", "self_update")
	// backups.local_present (archives kept only at a node target) came with node backups.
	// Only the old layout (target_name present) carries it; the sets step below drops it.
	backupsLocalDone := !hasBackups || !c("backups", "target_name") || c("backups", "local_present")
	// Backup sets + copies: an archive's target/remote columns become backup_copies rows,
	// and every backup joins its scope's set. A backups table created below (old layout)
	// is converted in the same run.
	convertBackups := !hasBackups || c("backups", "target_name")
	hasSets, hasCopies := t("backup_sets"), t("backup_copies")
	// backup_configs.target_name (one destination) became targets (a JSON list) + home
	// (where the archive is built). A table created below (old layout) converts too.
	convertConfigTargets := !hasBackupConfigs || c("backup_configs", "target_name")
	// When compose_services is rebuilt below the rebuilt table lacks proxy too, so its ADD
	// COLUMN runs after that rebuild.
	hasSvcProxy := hasComposeServices && c("compose_services", "proxy")
	proxyDone := !hasComposeServices || hasSvcProxy
	versionsNotNull := false
	if hasVersions {
		var n int
		if err := conn.QueryRow(`SELECT count(*) FROM pragma_table_info('project_versions')
			WHERE name='image_name' AND "notnull"=1`).Scan(&n); err != nil && firstErr == nil {
			firstErr = err
		}
		versionsNotNull = n > 0
	}
	// A project_versions table created or rebuilt below lacks plugin_version too, so its
	// ADD COLUMN runs after those steps.
	versionPluginDone := hasVersions && !versionsNotNull && c("project_versions", "plugin_version")
	if firstErr != nil {
		return false, firstErr
	}

	if bluegreenDone && composeDone && !versionsNotNull && hasEnvFiles && rolesDone &&
		hasGitURL && hasGitBranch && hasBackups && hasBackupConfigs && hasDisplayOrder &&
		proxyDone && hasSource && hasNodeID && nodesDone && backupsLocalDone && hasFreeholdyVersion && hasBackupDisplayOrder &&
		hasPluginName && hasPluginStaged && versionPluginDone && !convertBackups && !convertConfigTargets {
		say("Database is already up to date — nothing to migrate.")
		return false, nil
	}
	say("Migrating…")

	var stmts []string
	add := func(s string) { stmts = append(stmts, s) }

	if !hasBackupLimit {
		say("  + projects.backup_limit")
		add(`ALTER TABLE projects ADD COLUMN backup_limit INTEGER NOT NULL DEFAULT 5`)
	}
	if !hasVersionCounter {
		say("  + projects.version_counter")
		add(`ALTER TABLE projects ADD COLUMN version_counter INTEGER NOT NULL DEFAULT 0`)
	}
	if !hasVersions {
		say("  + project_versions table")
		add(`CREATE TABLE project_versions (
        id             INTEGER PRIMARY KEY,
        project_id     INTEGER NOT NULL REFERENCES projects(id),
        version        INTEGER NOT NULL,
        image_name     VARCHAR,
        container_name VARCHAR,
        local_port     INTEGER,
        status         VARCHAR NOT NULL,
        created_at     DATETIME
    )`)
	}
	if !bluegreenDone {
		// Every existing dockerfile project with a container becomes its active version 1.
		say("  + backfilling existing dockerfile projects as active v1")
		add(`INSERT INTO project_versions (project_id, version, image_name, container_name, local_port, status, created_at)
    SELECT id, 1, image_name, container_name, local_port, 'active', CURRENT_TIMESTAMP
      FROM projects
     WHERE deploy_mode = 'dockerfile'
       AND container_name IS NOT NULL
       AND image_name IS NOT NULL
       AND id NOT IN (SELECT project_id FROM project_versions)`)
		add(`UPDATE projects
       SET version_counter = 1
     WHERE deploy_mode = 'dockerfile'
       AND container_name IS NOT NULL
       AND version_counter = 0
       AND id IN (SELECT project_id FROM project_versions)`)
	}
	if !composeDone {
		// Drop the NOT NULL on subdomain/local_port/container_port and add `exposed`.
		// SQLite cannot ALTER these in place, so rebuild the table.
		say("  + rebuilding compose_services (nullable subdomain/port + exposed column)")
		add(`CREATE TABLE compose_services_new (
        id             INTEGER PRIMARY KEY,
        project_id     INTEGER NOT NULL REFERENCES projects(id),
        name           VARCHAR NOT NULL,
        exposed        BOOLEAN NOT NULL DEFAULT 1,
        subdomain      VARCHAR,
        custom_domain  VARCHAR,
        local_port     INTEGER UNIQUE,
        container_port INTEGER,
        container_name VARCHAR NOT NULL,
        ssl_enabled    BOOLEAN,
        websocket      BOOLEAN
    )`)
		add(`INSERT INTO compose_services_new
        (id, project_id, name, exposed, subdomain, custom_domain, local_port, container_port, container_name, ssl_enabled, websocket)
    SELECT id, project_id, name, 1, subdomain, custom_domain, local_port, container_port, container_name, ssl_enabled, websocket
      FROM compose_services`)
		add(`DROP TABLE compose_services`)
		add(`ALTER TABLE compose_services_new RENAME TO compose_services`)
	}
	if !proxyDone {
		say("  + compose_services.proxy")
		add(`ALTER TABLE compose_services ADD COLUMN proxy VARCHAR NOT NULL DEFAULT 'http'`)
	}
	if versionsNotNull {
		say("  + rebuilding project_versions (nullable image_name/container_name)")
		add(`CREATE TABLE project_versions_new (
        id             INTEGER PRIMARY KEY,
        project_id     INTEGER NOT NULL REFERENCES projects(id),
        version        INTEGER NOT NULL,
        image_name     VARCHAR,
        container_name VARCHAR,
        local_port     INTEGER,
        status         VARCHAR NOT NULL,
        created_at     DATETIME
    )`)
		add(`INSERT INTO project_versions_new
        (id, project_id, version, image_name, container_name, local_port, status, created_at)
    SELECT id, project_id, version, image_name, container_name, local_port, status, created_at
      FROM project_versions`)
		add(`DROP TABLE project_versions`)
		add(`ALTER TABLE project_versions_new RENAME TO project_versions`)
	}
	if !versionPluginDone {
		// NULL for every existing version: the plugin version it ran is not known.
		say("  + project_versions.plugin_version")
		add(`ALTER TABLE project_versions ADD COLUMN plugin_version VARCHAR`)
	}
	if !hasEnvFiles {
		say("  + project_env_files table")
		add(`CREATE TABLE project_env_files (
        id           INTEGER PRIMARY KEY,
        project_id   INTEGER NOT NULL REFERENCES projects(id),
        service_name VARCHAR NOT NULL DEFAULT '',
        content      TEXT NOT NULL DEFAULT '',
        updated_at   DATETIME
    )`)
		add(`CREATE UNIQUE INDEX ux_project_env_files ON project_env_files (project_id, service_name)`)
	}
	if hasTokens && !hasTokenRole {
		// The DEFAULT makes every existing token an admin — what it was before roles.
		say("  + tokens.role")
		add(`ALTER TABLE tokens ADD COLUMN role VARCHAR NOT NULL DEFAULT 'admin'`)
	}
	if !hasTokenProjects {
		say("  + token_projects table")
		add(`CREATE TABLE token_projects (
        token_id   INTEGER NOT NULL REFERENCES tokens(id),
        project_id INTEGER NOT NULL REFERENCES projects(id),
        PRIMARY KEY (token_id, project_id)
    )`)
		if hasTokenProjectCol {
			say("  + migrating tokens.project_id bindings into token_projects")
			add(`INSERT OR IGNORE INTO token_projects (token_id, project_id)
        SELECT id, project_id FROM tokens WHERE project_id IS NOT NULL`)
		}
	}
	if !hasGitURL {
		say("  + projects.git_url")
		add(`ALTER TABLE projects ADD COLUMN git_url VARCHAR`)
	}
	if !hasGitBranch {
		say("  + projects.git_branch")
		add(`ALTER TABLE projects ADD COLUMN git_branch VARCHAR`)
	}
	if !hasNodeID {
		say("  + projects.node_id")
		add(`ALTER TABLE projects ADD COLUMN node_id INTEGER`)
	}
	if !nodesDone {
		say("  + nodes.self_update, update_offered_at, update_error")
		add(`ALTER TABLE nodes ADD COLUMN self_update BOOLEAN NOT NULL DEFAULT 0`)
		add(`ALTER TABLE nodes ADD COLUMN update_offered_at DATETIME`)
		add(`ALTER TABLE nodes ADD COLUMN update_error VARCHAR`)
	}
	if !hasDisplayOrder {
		say("  + projects.display_order")
		add(`ALTER TABLE projects ADD COLUMN display_order INTEGER NOT NULL DEFAULT 0`)
	}
	if !hasSource {
		// After the git_url ADD COLUMN above, which the backfill reads.
		say("  + projects.source (backfilled)")
		add(`ALTER TABLE projects ADD COLUMN source VARCHAR`)
		add(`UPDATE projects SET source = CASE
        WHEN git_url IS NOT NULL THEN 'git'
        WHEN type = 'plugin' THEN 'plugin'
        WHEN deploy_mode = 'dockerfile' AND dockerfile_path IS NULL THEN 'image'
        WHEN deploy_mode IN ('dockerfile', 'compose') THEN 'folder'
        ELSE NULL END`)
	}
	if !hasFreeholdyVersion {
		// After node_id (fresh schemas list it last). Left NULL for existing rows: the
		// version an existing plugin was installed with is not known.
		say("  + projects.freeholdy_version")
		add(`ALTER TABLE projects ADD COLUMN freeholdy_version VARCHAR`)
	}
	if !hasBackupDisplayOrder {
		// NULL = the project's backups card sits right after the project (every existing row).
		say("  + projects.backup_display_order")
		add(`ALTER TABLE projects ADD COLUMN backup_display_order INTEGER`)
	}
	if !hasPluginName {
		// Filled for existing plugin rows by core.BackfillPluginNames at serve start, which
		// needs the plugin catalog and the project files.
		say("  + projects.plugin_name")
		add(`ALTER TABLE projects ADD COLUMN plugin_name VARCHAR`)
	}
	if !hasPluginStaged {
		say("  + projects.plugin_staged_version")
		add(`ALTER TABLE projects ADD COLUMN plugin_staged_version VARCHAR`)
	}
	if !hasBackups {
		say("  + backups table")
		add(`CREATE TABLE backups (
        id            INTEGER PRIMARY KEY,
        project_id    INTEGER REFERENCES projects(id),
        version       INTEGER,
        kind          VARCHAR NOT NULL DEFAULT 'manual',
        imported      BOOLEAN NOT NULL DEFAULT 0,
        filename      VARCHAR NOT NULL,
        size_bytes    INTEGER,
        sha256        VARCHAR,
        has_images    BOOLEAN NOT NULL DEFAULT 0,
        has_volumes   BOOLEAN NOT NULL DEFAULT 0,
        has_env       BOOLEAN NOT NULL DEFAULT 0,
        has_project   BOOLEAN NOT NULL DEFAULT 0,
        status        VARCHAR NOT NULL DEFAULT 'creating',
        message       TEXT NOT NULL DEFAULT '',
        target_name   VARCHAR,
        remote_status VARCHAR NOT NULL DEFAULT 'none',
        remote_path   VARCHAR,
        created_at    DATETIME,
        local_present BOOLEAN NOT NULL DEFAULT 1
    )`)
		add(`CREATE INDEX ix_backups_project ON backups (project_id)`)
	}
	if !backupsLocalDone {
		say("  + backups.local_present")
		add(`ALTER TABLE backups ADD COLUMN local_present BOOLEAN NOT NULL DEFAULT 1`)
	}
	if !hasBackupConfigs {
		say("  + backup_configs table")
		add(`CREATE TABLE backup_configs (
        id              INTEGER PRIMARY KEY,
        project_id      INTEGER REFERENCES projects(id),
        enabled         BOOLEAN NOT NULL DEFAULT 0,
        schedule_cron   VARCHAR,
        on_deploy       BOOLEAN NOT NULL DEFAULT 0,
        keep_local      INTEGER NOT NULL DEFAULT 5,
        keep_remote     INTEGER NOT NULL DEFAULT 0,
        target_name     VARCHAR,
        include_volumes BOOLEAN NOT NULL DEFAULT 1,
        last_run_at     DATETIME,
        last_status     VARCHAR,
        last_message    TEXT NOT NULL DEFAULT '',
        created_at      DATETIME,
        updated_at      DATETIME
    )`)
		add(`CREATE UNIQUE INDEX ux_backup_configs ON backup_configs (project_id)`)
	}
	if convertBackups {
		say("  + backup sets and copies (backups.target_name/remote_* → backup_copies)")
		if !hasSets {
			add(`CREATE TABLE backup_sets (
        id          INTEGER PRIMARY KEY,
        name        VARCHAR NOT NULL,
        kind        VARCHAR NOT NULL,
        deploy_mode VARCHAR,
        plugin      VARCHAR,
        node_id     INTEGER,
        project_id  INTEGER,
        orphaned_at DATETIME,
        created_at  DATETIME
    )`)
		}
		if !hasCopies {
			add(`CREATE TABLE backup_copies (
        id          INTEGER PRIMARY KEY,
        backup_id   INTEGER NOT NULL REFERENCES backups(id),
        location    VARCHAR NOT NULL,
        status      VARCHAR NOT NULL,
        path        VARCHAR,
        sha256      VARCHAR,
        message     TEXT NOT NULL DEFAULT '',
        attempts    INTEGER NOT NULL DEFAULT 0,
        next_try_at DATETIME,
        created_at  DATETIME
    )`)
		}
		add(`ALTER TABLE backups ADD COLUMN set_id INTEGER`)
		add(`INSERT INTO backup_sets (name, kind, deploy_mode, node_id, project_id, created_at)
        SELECT p.name, 'project', p.deploy_mode, p.node_id, p.id, p.created_at FROM projects p
        WHERE EXISTS (SELECT 1 FROM backups b WHERE b.project_id = p.id)
          AND NOT EXISTS (SELECT 1 FROM backup_sets s WHERE s.project_id = p.id)`)
		add(`INSERT INTO backup_sets (name, kind, created_at)
        SELECT '_system', 'database', (SELECT min(created_at) FROM backups WHERE project_id IS NULL)
        WHERE EXISTS (SELECT 1 FROM backups WHERE project_id IS NULL)
          AND NOT EXISTS (SELECT 1 FROM backup_sets WHERE kind = 'database')`)
		add(`UPDATE backups SET set_id = (SELECT s.id FROM backup_sets s WHERE
        (backups.project_id IS NULL AND s.kind = 'database') OR s.project_id = backups.project_id)`)
		add(`INSERT INTO backup_copies (backup_id, location, status, path, sha256, message, attempts, created_at)
        SELECT id, 'main', 'ok', NULL, sha256, '', 0, created_at FROM backups
        WHERE status = 'ok' AND local_present = 1`)
		add(`INSERT INTO backup_copies (backup_id, location, status, path, sha256, message, attempts, created_at)
        SELECT id, target_name, remote_status, remote_path, sha256,
               CASE WHEN remote_status = 'error' THEN message ELSE '' END, 0, created_at FROM backups
        WHERE target_name IS NOT NULL AND target_name != '' AND remote_status != 'none'`)
		for _, col := range []string{"target_name", "remote_status", "remote_path", "local_present"} {
			add(`ALTER TABLE backups DROP COLUMN ` + col)
		}
	}

	if convertConfigTargets {
		say("  + backup_configs.targets / home (target_name → targets)")
		add(`ALTER TABLE backup_configs ADD COLUMN targets TEXT NOT NULL DEFAULT '[]'`)
		add(`ALTER TABLE backup_configs ADD COLUMN home VARCHAR`)
		add(`UPDATE backup_configs SET targets = json_array(target_name)
        WHERE target_name IS NOT NULL AND target_name != ''`)
		add(`ALTER TABLE backup_configs DROP COLUMN target_name`)
	}

	tx, err := conn.Begin()
	if err != nil {
		return false, err
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			tx.Rollback()
			first := strings.SplitN(strings.TrimSpace(s), "\n", 2)[0]
			return false, fmt.Errorf("migration failed at %q: %w", first, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	var n int
	_ = conn.QueryRow(`SELECT count(*) FROM project_versions`).Scan(&n)
	say("Done. project_versions now holds %d version row(s).", n)
	return true, nil
}

// Prepare brings a database to the current schema: Migrate, then EnsureSchema. This is
// what `freeholdy migrate` and `freeholdy serve` both run.
func Prepare(conn *sql.DB, log io.Writer) error {
	if _, err := Migrate(conn, log); err != nil {
		return err
	}
	return EnsureSchema(conn)
}
