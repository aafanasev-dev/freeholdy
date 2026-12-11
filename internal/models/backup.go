package models

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// Backup is a row of `backups`: one archive, in one backup set. Where its bytes are is
// its copies (backup_copies): "main", "node:<name>" or a .env target. ProjectID is the
// live project (nil for the database scope and once the project is deleted); SetID is
// what scopes it.
type Backup struct {
	ID         int64
	ProjectID  *int64
	SetID      int64
	Version    *int
	Kind       string // manual | scheduled | deploy
	Imported   bool
	Filename   string
	SizeBytes  *int64
	SHA256     *string
	HasImages  bool
	HasVolumes bool
	HasEnv     bool
	HasProject bool
	Status     string // creating | ok | error
	Message    string
	CreatedAt  db.Time
	// Copies is filled by LoadCopies (ListBackups and GetBackup do it).
	Copies []*BackupCopy
}

const backupCols = `id, project_id, set_id, version, kind, imported, filename, size_bytes, sha256, has_images,
	has_volumes, has_env, has_project, status, message, created_at`

func scanBackup(row interface{ Scan(...any) error }) (*Backup, error) {
	var b Backup
	var msg sql.NullString
	var set sql.NullInt64
	if err := row.Scan(&b.ID, &b.ProjectID, &set, &b.Version, &b.Kind, &b.Imported, &b.Filename, &b.SizeBytes,
		&b.SHA256, &b.HasImages, &b.HasVolumes, &b.HasEnv, &b.HasProject, &b.Status, &msg, &b.CreatedAt); err != nil {
		return nil, err
	}
	b.Message = msg.String
	b.SetID = set.Int64
	return &b, nil
}

// Copy is the archive's copy at location, or nil.
func (b *Backup) Copy(location string) *BackupCopy {
	for _, c := range b.Copies {
		if c.Location == location {
			return c
		}
	}
	return nil
}

// LocalPresent reports whether this server's disk holds the archive.
func (b *Backup) LocalPresent() bool {
	c := b.Copy(CopyMain)
	return c != nil && c.Status == "ok"
}

// Remote is the first copy away from this server (a node or a .env target), or nil.
func (b *Backup) Remote() *BackupCopy {
	for _, c := range b.Copies {
		if c.Location != CopyMain {
			return c
		}
	}
	return nil
}

// TargetName is the remote copy's location, or nil.
func (b *Backup) TargetName() *string {
	if c := b.Remote(); c != nil {
		l := c.Location
		return &l
	}
	return nil
}

// RemoteStatus is the remote copy's status, or "none".
func (b *Backup) RemoteStatus() string {
	if c := b.Remote(); c != nil {
		return c.Status
	}
	return "none"
}

// ListBackups returns a set's backups with their copies, newest first.
func ListBackups(q Querier, setID int64) ([]*Backup, error) {
	rows, err := q.Query(`SELECT `+backupCols+` FROM backups WHERE set_id = ? ORDER BY created_at DESC, id DESC`, setID)
	if err != nil {
		return nil, err
	}
	var out []*Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, LoadCopies(q, out...)
}

// GetBackup loads one backup of a set, with its copies, or nil.
func GetBackup(q Querier, setID, id int64) (*Backup, error) {
	b, err := scanBackup(q.QueryRow(`SELECT `+backupCols+` FROM backups WHERE id = ? AND set_id = ?`, id, setID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b, LoadCopies(q, b)
}

// GetBackupByID loads a backup in any set, with its copies, or nil.
func GetBackupByID(q Querier, id int64) (*Backup, error) {
	b, err := scanBackup(q.QueryRow(`SELECT `+backupCols+` FROM backups WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b, LoadCopies(q, b)
}

func (b *Backup) values() []any {
	return []any{b.ProjectID, b.SetID, b.Version, b.Kind, b.Imported, b.Filename, b.SizeBytes, b.SHA256, b.HasImages,
		b.HasVolumes, b.HasEnv, b.HasProject, b.Status, b.Message, b.CreatedAt}
}

// Insert adds the row (defaults as the ORM had them) and sets b.ID. Copies are separate rows.
func (b *Backup) Insert(q Querier) error {
	if !b.CreatedAt.Valid() {
		b.CreatedAt = db.Now()
	}
	if b.Kind == "" {
		b.Kind = "manual"
	}
	if b.Status == "" {
		b.Status = "creating"
	}
	res, err := q.Exec(`INSERT INTO backups (project_id, set_id, version, kind, imported, filename, size_bytes, sha256,
		has_images, has_volumes, has_env, has_project, status, message, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, b.values()...)
	if err != nil {
		return err
	}
	b.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back (not the copies).
func (b *Backup) Save(q Querier) error {
	_, err := q.Exec(`UPDATE backups SET project_id=?, set_id=?, version=?, kind=?, imported=?, filename=?, size_bytes=?,
		sha256=?, has_images=?, has_volumes=?, has_env=?, has_project=?, status=?, message=?, created_at=?
		WHERE id=?`, append(b.values(), b.ID)...)
	return err
}

// DeleteBackup removes one row and its copies' rows.
func DeleteBackup(q Querier, id int64) error {
	if _, err := q.Exec(`DELETE FROM backup_copies WHERE backup_id = ?`, id); err != nil {
		return err
	}
	_, err := q.Exec(`DELETE FROM backups WHERE id = ?`, id)
	return err
}

// BackupCountsByVersion counts a project's `ok` backups per version.
func BackupCountsByVersion(q Querier, projectID int64) (map[int]int, error) {
	rows, err := q.Query(`SELECT b.version, count(*) FROM backups b JOIN backup_sets s ON s.id = b.set_id
		WHERE s.project_id = ? AND b.status = 'ok' AND b.version IS NOT NULL GROUP BY b.version`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]int{}
	for rows.Next() {
		var v, n int
		rows.Scan(&v, &n)
		out[v] = n
	}
	return out, rows.Err()
}

// BackupConfig is a row of `backup_configs`: one scope's automatic-backup settings.
type BackupConfig struct {
	ID           int64
	ProjectID    *int64
	Enabled      bool
	ScheduleCron *string
	OnDeploy     bool
	KeepLocal    int
	KeepRemote   int
	// Targets are the locations that get a copy besides the archive's home: `node:<name>`,
	// a .env target name, or "main" (this server) when the home is a node.
	Targets []string
	// Home is where the archive is built and kept to keep_local: "main", "node" (the
	// project's own node), or nil = the project's node when it runs on one, else main.
	Home           *string
	IncludeVolumes bool
	LastRunAt      db.Time
	LastStatus     *string
	LastMessage    string
	CreatedAt      db.Time
	UpdatedAt      db.Time
}

const configCols = `id, project_id, enabled, schedule_cron, on_deploy, keep_local, keep_remote, targets, home,
	include_volumes, last_run_at, last_status, last_message, created_at, updated_at`

// TargetName is the first extra location, the single destination of the API before
// targets became a list (nil when there is none).
func (c *BackupConfig) TargetName() *string {
	if len(c.Targets) == 0 {
		return nil
	}
	t := c.Targets[0]
	return &t
}

func scanConfig(row interface{ Scan(...any) error }) (*BackupConfig, error) {
	var c BackupConfig
	var msg, targets sql.NullString
	if err := row.Scan(&c.ID, &c.ProjectID, &c.Enabled, &c.ScheduleCron, &c.OnDeploy, &c.KeepLocal, &c.KeepRemote,
		&targets, &c.Home, &c.IncludeVolumes, &c.LastRunAt, &c.LastStatus, &msg, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	c.LastMessage = msg.String
	if targets.String != "" {
		json.Unmarshal([]byte(targets.String), &c.Targets)
	}
	return &c, nil
}

// FindBackupConfig loads a scope's config, or nil.
func FindBackupConfig(q Querier, projectID *int64) (*BackupConfig, error) {
	where, args := scopeWhere(projectID)
	c, err := scanConfig(q.QueryRow(`SELECT `+configCols+` FROM backup_configs WHERE `+where+` ORDER BY id LIMIT 1`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// GetBackupConfigByID loads a config by id, or nil.
func GetBackupConfigByID(q Querier, id int64) (*BackupConfig, error) {
	c, err := scanConfig(q.QueryRow(`SELECT `+configCols+` FROM backup_configs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// EnabledScheduledConfigs is every enabled config with a schedule.
func EnabledScheduledConfigs(q Querier) ([]*BackupConfig, error) {
	rows, err := q.Query(`SELECT ` + configCols + ` FROM backup_configs WHERE enabled = 1 AND schedule_cron IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BackupConfig
	for rows.Next() {
		c, err := scanConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (c *BackupConfig) values() []any {
	targets := c.Targets
	if targets == nil {
		targets = []string{}
	}
	tj, _ := json.Marshal(targets)
	return []any{c.ProjectID, c.Enabled, c.ScheduleCron, c.OnDeploy, c.KeepLocal, c.KeepRemote, string(tj), c.Home,
		c.IncludeVolumes, c.LastRunAt, c.LastStatus, c.LastMessage, c.CreatedAt, c.UpdatedAt}
}

// Insert adds the row and sets c.ID.
func (c *BackupConfig) Insert(q Querier) error {
	now := db.Now()
	c.CreatedAt, c.UpdatedAt = now, now
	res, err := q.Exec(`INSERT INTO backup_configs (project_id, enabled, schedule_cron, on_deploy, keep_local,
		keep_remote, targets, home, include_volumes, last_run_at, last_status, last_message, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.values()...)
	if err != nil {
		return err
	}
	c.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back (stamping updated_at, the ORM's onupdate).
func (c *BackupConfig) Save(q Querier) error {
	c.UpdatedAt = db.Now()
	_, err := q.Exec(`UPDATE backup_configs SET project_id=?, enabled=?, schedule_cron=?, on_deploy=?, keep_local=?,
		keep_remote=?, targets=?, home=?, include_volumes=?, last_run_at=?, last_status=?, last_message=?,
		created_at=?, updated_at=? WHERE id=?`, append(c.values(), c.ID)...)
	return err
}

// BackupConfigsTargeting names the scopes ("the database" or a project name) whose
// automatic backups ship to the given target.
func BackupConfigsTargeting(q Querier, target string) ([]string, error) {
	rows, err := q.Query(`SELECT COALESCE(p.name, ''), c.targets FROM backup_configs c
		LEFT JOIN projects p ON p.id = c.project_id ORDER BY p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, tj string
		if err := rows.Scan(&name, &tj); err != nil {
			return nil, err
		}
		var targets []string
		json.Unmarshal([]byte(tj), &targets)
		found := false
		for _, t := range targets {
			found = found || t == target
		}
		if !found {
			continue
		}
		if name == "" {
			name = "the freeholdy database"
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
