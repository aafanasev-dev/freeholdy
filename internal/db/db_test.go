package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func openTemp(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := Open(filepath.Join(t.TempDir(), "freeholdy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// A fresh database gets exactly the DDL SQLAlchemy's create_all produced
// (internal/testdata/schema.sql was captured from the Python server).
func TestEnsureSchemaMatchesPythonDDL(t *testing.T) {
	conn := openTemp(t)
	if err := Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../testdata/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range strings.Split(string(data), ";\n") {
		if s = strings.TrimSpace(s); s != "" {
			want = append(want, s)
		}
	}
	rows, err := conn.Query(`SELECT sql FROM sqlite_master WHERE sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		got = append(got, strings.TrimSpace(s))
	}
	rows.Close()
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, "\n;\n") != strings.Join(want, "\n;\n") {
		t.Fatalf("schema differs from the Python DDL\n--- got\n%s\n--- want\n%s",
			strings.Join(got, "\n;\n"), strings.Join(want, "\n;\n"))
	}
	// Running it again changes nothing.
	if changed, err := Migrate(conn, nil); err != nil || changed {
		t.Fatalf("second migrate: changed=%v err=%v", changed, err)
	}
}

func columns(t *testing.T, conn *sql.DB, table string) []string {
	t.Helper()
	rows, err := conn.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// The oldest schema migrate_db.sh supported is upgraded to the current one, with the
// backfills applied, and a second run is a no-op.
func TestMigrateOldestSchema(t *testing.T) {
	conn := openTemp(t)
	old := []string{
		`CREATE TABLE projects (id INTEGER NOT NULL, name VARCHAR NOT NULL, type VARCHAR NOT NULL,
			deploy_mode VARCHAR NOT NULL, created_at DATETIME, subdomain VARCHAR, custom_domain VARCHAR,
			local_port INTEGER, container_port INTEGER, dockerfile_path VARCHAR, image_name VARCHAR,
			container_name VARCHAR, ssl_enabled BOOLEAN, websocket BOOLEAN, compose_path VARCHAR,
			PRIMARY KEY (id), UNIQUE (local_port))`,
		`CREATE UNIQUE INDEX ix_projects_name ON projects (name)`,
		`CREATE TABLE compose_services (id INTEGER NOT NULL, project_id INTEGER NOT NULL, name VARCHAR NOT NULL,
			subdomain VARCHAR NOT NULL, custom_domain VARCHAR, local_port INTEGER NOT NULL,
			container_port INTEGER NOT NULL, container_name VARCHAR NOT NULL, ssl_enabled BOOLEAN,
			websocket BOOLEAN, PRIMARY KEY (id), UNIQUE (local_port))`,
		`CREATE TABLE tokens (id INTEGER NOT NULL, name VARCHAR NOT NULL, token_hash VARCHAR NOT NULL,
			created_at DATETIME, active BOOLEAN, project_id INTEGER, PRIMARY KEY (id), UNIQUE (token_hash))`,
		`INSERT INTO projects (id, name, type, deploy_mode, local_port, image_name, container_name, dockerfile_path)
			VALUES (1, 'web', 'user', 'dockerfile', 8100, 'freeholdy_web:latest', 'freeholdy_web', '/p/web/Dockerfile')`,
		`INSERT INTO projects (id, name, type, deploy_mode, local_port, image_name, container_name)
			VALUES (2, 'img', 'user', 'dockerfile', 8101, 'freeholdy_img:latest', 'freeholdy_img')`,
		`INSERT INTO projects (id, name, type, deploy_mode) VALUES (3, 'nc', 'plugin', 'compose')`,
		`INSERT INTO projects (id, name, type, deploy_mode) VALUES (4, 'empty', 'user', 'pending')`,
		`INSERT INTO compose_services (id, project_id, name, subdomain, local_port, container_port, container_name)
			VALUES (1, 3, 'app', 'app.nc.example.com', 8102, 80, 'freeholdy_nc_app')`,
		`INSERT INTO tokens (id, name, token_hash, active, project_id) VALUES (1, 'ci', 'h1', 1, 1)`,
	}
	for _, s := range old {
		if _, err := conn.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}

	fresh := openTemp(t)
	if err := Prepare(fresh, nil); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"projects", "compose_services", "project_versions", "project_env_files",
		"tokens", "token_projects", "backups", "backup_configs"} {
		got, want := columns(t, conn, table), columns(t, fresh, table)
		// The vestigial tokens.project_id stays (SQLite cannot drop it cheaply).
		if table == "tokens" {
			var filtered []string
			for _, c := range got {
				if c != "project_id" {
					filtered = append(filtered, c)
				}
			}
			got = filtered
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s columns = %v, want %v", table, got, want)
		}
	}

	var n int
	conn.QueryRow(`SELECT count(*) FROM project_versions WHERE status='active' AND version=1`).Scan(&n)
	if n != 2 {
		t.Errorf("backfilled versions = %d, want 2", n)
	}
	src := map[string]sql.NullString{}
	rows, _ := conn.Query(`SELECT name, source FROM projects`)
	for rows.Next() {
		var name string
		var s sql.NullString
		rows.Scan(&name, &s)
		src[name] = s
	}
	rows.Close()
	if src["web"].String != "folder" || src["img"].String != "image" || src["nc"].String != "plugin" || src["empty"].Valid {
		t.Errorf("source backfill = %v", src)
	}
	conn.QueryRow(`SELECT count(*) FROM token_projects WHERE token_id=1 AND project_id=1`).Scan(&n)
	if n != 1 {
		t.Error("tokens.project_id binding not carried into token_projects")
	}
	var role, proxy string
	var exposed bool
	conn.QueryRow(`SELECT role FROM tokens WHERE id=1`).Scan(&role)
	conn.QueryRow(`SELECT exposed, proxy FROM compose_services WHERE id=1`).Scan(&exposed, &proxy)
	if role != "admin" || !exposed || proxy != "http" {
		t.Errorf("defaults: role=%q exposed=%v proxy=%q", role, exposed, proxy)
	}
	if changed, err := Migrate(conn, nil); err != nil || changed {
		t.Fatalf("second migrate: changed=%v err=%v", changed, err)
	}
}

func TestTimeFormats(t *testing.T) {
	for _, tc := range []struct{ stored, iso string }{
		{"2026-12-06 10:00:00.123456", "2026-12-06T10:00:00.123456"},
		{"2026-12-06 10:00:00.000000", "2026-12-06T10:00:00"},
		{"2026-12-06 10:00:00", "2026-12-06T10:00:00"}, // CURRENT_TIMESTAMP rows
	} {
		var tm Time
		if err := tm.Scan(tc.stored); err != nil {
			t.Fatal(err)
		}
		if tm.ISO() != tc.iso {
			t.Errorf("%q → %q, want %q", tc.stored, tm.ISO(), tc.iso)
		}
		v, _ := tm.Value()
		back, _ := ParseTime(v.(string))
		if !back.Equal(tm.Time) {
			t.Errorf("round trip of %q lost precision: %v", tc.stored, v)
		}
	}
	b, _ := Time{}.MarshalJSON()
	if string(b) != "null" {
		t.Errorf("zero time JSON = %s", b)
	}
}

// A nodes table from 3.2.x (before agent self-update) gains the update columns.
func TestMigrateAddsNodeUpdateColumns(t *testing.T) {
	conn := openTemp(t)
	if err := Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE nodes`,
		`CREATE TABLE nodes (id INTEGER NOT NULL, name VARCHAR NOT NULL, wg_pubkey VARCHAR NOT NULL,
			wg_ip VARCHAR NOT NULL, agent_port INTEGER NOT NULL, agent_addr VARCHAR, secret VARCHAR NOT NULL,
			hardware TEXT NOT NULL, endpoint VARCHAR, public_ip VARCHAR, registered_at DATETIME,
			last_seen_at DATETIME, PRIMARY KEY (id), UNIQUE (name), UNIQUE (wg_ip))`,
		`INSERT INTO nodes (id, name, wg_pubkey, wg_ip, agent_port, secret, hardware) VALUES (1, 'box1', 'k', '10.88.0.2', 7070, 's', '{}')`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := Migrate(conn, nil); err != nil || !changed {
		t.Fatalf("migrate: changed=%v err=%v", changed, err)
	}
	cols := strings.Join(columns(t, conn, "nodes"), ",")
	for _, c := range []string{"self_update", "update_offered_at", "update_error"} {
		if !strings.Contains(cols, c) {
			t.Fatalf("nodes lacks %s: %s", c, cols)
		}
	}
	var self int
	if err := conn.QueryRow(`SELECT self_update FROM nodes WHERE id = 1`).Scan(&self); err != nil || self != 0 {
		t.Fatalf("existing row: self_update=%d err=%v", self, err)
	}
	if changed, err := Migrate(conn, nil); err != nil || changed {
		t.Fatalf("second migrate: changed=%v err=%v", changed, err)
	}
}

// A backups table from before node targets gains local_present, true for every row.
// An old-layout backups table (target/remote columns on the row, local_present) becomes
// backup sets + copies, and a second run is a no-op.
func TestMigrateBackupSetsAndCopies(t *testing.T) {
	conn := openTemp(t)
	if err := Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE backups`,
		`DROP TABLE backup_sets`,
		`DROP TABLE backup_copies`,
		`DROP TABLE backup_configs`,
		`CREATE TABLE backup_configs (id INTEGER PRIMARY KEY, project_id INTEGER, enabled BOOLEAN NOT NULL DEFAULT 0,
			schedule_cron VARCHAR, on_deploy BOOLEAN NOT NULL DEFAULT 0, keep_local INTEGER NOT NULL DEFAULT 5,
			keep_remote INTEGER NOT NULL DEFAULT 0, target_name VARCHAR, include_volumes BOOLEAN NOT NULL DEFAULT 1,
			last_run_at DATETIME, last_status VARCHAR, last_message TEXT NOT NULL DEFAULT '',
			created_at DATETIME, updated_at DATETIME)`,
		`INSERT INTO backup_configs (project_id, target_name) VALUES (7, 'node:n1')`,
		`INSERT INTO backup_configs (project_id, target_name) VALUES (NULL, NULL)`,
		`CREATE TABLE backups (id INTEGER PRIMARY KEY, project_id INTEGER, version INTEGER,
			kind VARCHAR NOT NULL DEFAULT 'manual', imported BOOLEAN NOT NULL DEFAULT 0, filename VARCHAR NOT NULL,
			size_bytes INTEGER, sha256 VARCHAR, has_images BOOLEAN NOT NULL DEFAULT 0,
			has_volumes BOOLEAN NOT NULL DEFAULT 0, has_env BOOLEAN NOT NULL DEFAULT 0,
			has_project BOOLEAN NOT NULL DEFAULT 0, status VARCHAR NOT NULL DEFAULT 'creating',
			message TEXT NOT NULL DEFAULT '', target_name VARCHAR, remote_status VARCHAR NOT NULL DEFAULT 'none',
			remote_path VARCHAR, created_at DATETIME)`,
		`INSERT INTO projects (id, name, type, deploy_mode, backup_limit, version_counter, display_order)
			VALUES (7, 'web', 'user', 'dockerfile', 5, 1, 0)`,
		// local only; local + node; node only (pruned here, so local_present = 0 after the
		// step below); a failed backup; a database backup.
		`INSERT INTO backups (id, project_id, filename, status, sha256) VALUES (1, 7, 'a.tar', 'ok', 's1')`,
		`INSERT INTO backups (id, project_id, filename, status, target_name, remote_status, remote_path)
			VALUES (2, 7, 'b.tar', 'ok', 'node:n1', 'ok', '/nb/b.tar')`,
		`INSERT INTO backups (id, project_id, filename, status, target_name, remote_status)
			VALUES (3, 7, 'c.tar', 'ok', 'node:n1', 'ok')`,
		`INSERT INTO backups (id, project_id, filename, status, message, target_name, remote_status)
			VALUES (4, 7, 'd.tar', 'ok', 'upload refused', 'ftp1', 'error')`,
		`INSERT INTO backups (id, project_id, filename, status) VALUES (5, 7, 'e.tar', 'error')`,
		`INSERT INTO backups (id, project_id, filename, status) VALUES (6, NULL, 'db.tar', 'ok')`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// The local_present step of the old layout runs first, in the same transaction.
	if _, err := conn.Exec(`ALTER TABLE backups ADD COLUMN local_present BOOLEAN NOT NULL DEFAULT 1`); err != nil {
		t.Fatal(err)
	}
	conn.Exec(`UPDATE backups SET local_present = 0 WHERE id = 3`)
	if changed, err := Migrate(conn, nil); err != nil || !changed {
		t.Fatalf("migrate: changed=%v err=%v", changed, err)
	}
	fresh := openTemp(t)
	Prepare(fresh, nil)
	for _, table := range []string{"backups", "backup_sets", "backup_copies"} {
		if got, want := columns(t, conn, table), columns(t, fresh, table); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s columns = %v, want %v", table, got, want)
		}
	}
	sets := map[string]int64{}
	rows, _ := conn.Query(`SELECT id, kind, COALESCE(project_id, 0) FROM backup_sets`)
	for rows.Next() {
		var id, pid int64
		var kind string
		rows.Scan(&id, &kind, &pid)
		sets[fmt.Sprintf("%s/%d", kind, pid)] = id
	}
	rows.Close()
	if len(sets) != 2 || sets["project/7"] == 0 || sets["database/0"] == 0 {
		t.Fatalf("sets = %v", sets)
	}
	var wrong int
	conn.QueryRow(`SELECT count(*) FROM backups WHERE (id < 6 AND set_id != ?) OR (id = 6 AND set_id != ?)`,
		sets["project/7"], sets["database/0"]).Scan(&wrong)
	if wrong != 0 {
		t.Fatalf("%d backups in the wrong set", wrong)
	}
	copies := map[string]string{}
	rows, _ = conn.Query(`SELECT backup_id, location, status, COALESCE(path, ''), message FROM backup_copies`)
	for rows.Next() {
		var id int64
		var loc, st, path, msg string
		rows.Scan(&id, &loc, &st, &path, &msg)
		copies[fmt.Sprintf("%d@%s", id, loc)] = st + "|" + path + "|" + msg
	}
	rows.Close()
	want := map[string]string{
		"1@main": "ok||", "2@main": "ok||", "2@node:n1": "ok|/nb/b.tar|", "3@node:n1": "ok||",
		"4@main": "ok||", "4@ftp1": "error||upload refused", "6@main": "ok||",
	}
	if fmt.Sprint(copies) != fmt.Sprint(want) {
		t.Fatalf("copies = %v\nwant     %v", copies, want)
	}
	cfgTargets := map[int64]string{}
	rows, _ = conn.Query(`SELECT COALESCE(project_id, 0), targets FROM backup_configs`)
	for rows.Next() {
		var id int64
		var tj string
		rows.Scan(&id, &tj)
		cfgTargets[id] = tj
	}
	rows.Close()
	if cfgTargets[7] != `["node:n1"]` || cfgTargets[0] != `[]` {
		t.Fatalf("config targets = %v", cfgTargets)
	}
	if changed, err := Migrate(conn, nil); err != nil || changed {
		t.Fatalf("second migrate: changed=%v err=%v", changed, err)
	}
}
