package models

import (
	"database/sql"
	"errors"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// Backup is a row of `backups`: one archive. ProjectID nil is the system scope (the
// freeholdy database itself).
type Backup struct {
	ID           int64
	ProjectID    *int64
	Version      *int
	Kind         string // manual | scheduled | deploy
	Imported     bool
	Filename     string
	SizeBytes    *int64
	SHA256       *string
	HasImages    bool
	HasVolumes   bool
	HasEnv       bool
	HasProject   bool
	Status       string // creating | ok | error
	Message      string
	TargetName   *string
	RemoteStatus string // none | pending | ok | error
	RemotePath   *string
	CreatedAt    db.Time
	// LocalPresent is false once local retention removed the file while a copy stays at
	// the target (a restore fetches it back first).
	LocalPresent bool
}

const backupCols = `id, project_id, version, kind, imported, filename, size_bytes, sha256, has_images,
	has_volumes, has_env, has_project, status, message, target_name, remote_status, remote_path, created_at, local_present`

func scanBackup(row interface{ Scan(...any) error }) (*Backup, error) {
	var b Backup
	var msg sql.NullString
	if err := row.Scan(&b.ID, &b.ProjectID, &b.Version, &b.Kind, &b.Imported, &b.Filename, &b.SizeBytes,
		&b.SHA256, &b.HasImages, &b.HasVolumes, &b.HasEnv, &b.HasProject, &b.Status, &msg, &b.TargetName,
		&b.RemoteStatus, &b.RemotePath, &b.CreatedAt, &b.LocalPresent); err != nil {
		return nil, err
	}
	b.Message = msg.String
	return &b, nil
}

func scopeWhere(projectID *int64) (string, []any) {
	if projectID == nil {
		return `project_id IS NULL`, nil
	}
	return `project_id = ?`, []any{*projectID}
}

// ListBackups returns a scope's backups, newest first.
func ListBackups(q Querier, projectID *int64) ([]*Backup, error) {
	where, args := scopeWhere(projectID)
	rows, err := q.Query(`SELECT `+backupCols+` FROM backups WHERE `+where+` ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Backup
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetBackup loads one backup within a scope, or nil.
func GetBackup(q Querier, projectID *int64, id int64) (*Backup, error) {
	where, args := scopeWhere(projectID)
	b, err := scanBackup(q.QueryRow(`SELECT `+backupCols+` FROM backups WHERE id = ? AND `+where, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

func (b *Backup) values() []any {
	return []any{b.ProjectID, b.Version, b.Kind, b.Imported, b.Filename, b.SizeBytes, b.SHA256, b.HasImages,
		b.HasVolumes, b.HasEnv, b.HasProject, b.Status, b.Message, b.TargetName, b.RemoteStatus, b.RemotePath,
		b.CreatedAt, b.LocalPresent}
}

// Insert adds the row (defaults as the ORM had them) and sets b.ID. A new archive is
// always on local disk, so LocalPresent is set here.
func (b *Backup) Insert(q Querier) error {
	b.LocalPresent = true
	if !b.CreatedAt.Valid() {
		b.CreatedAt = db.Now()
	}
	if b.Kind == "" {
		b.Kind = "manual"
	}
	if b.Status == "" {
		b.Status = "creating"
	}
	if b.RemoteStatus == "" {
		b.RemoteStatus = "none"
	}
	res, err := q.Exec(`INSERT INTO backups (project_id, version, kind, imported, filename, size_bytes, sha256,
		has_images, has_volumes, has_env, has_project, status, message, target_name, remote_status, remote_path,
		created_at, local_present) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, b.values()...)
	if err != nil {
		return err
	}
	b.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (b *Backup) Save(q Querier) error {
	_, err := q.Exec(`UPDATE backups SET project_id=?, version=?, kind=?, imported=?, filename=?, size_bytes=?,
		sha256=?, has_images=?, has_volumes=?, has_env=?, has_project=?, status=?, message=?, target_name=?,
		remote_status=?, remote_path=?, created_at=?, local_present=? WHERE id=?`, append(b.values(), b.ID)...)
	return err
}

// DeleteBackup removes one row.
func DeleteBackup(q Querier, id int64) error {
	_, err := q.Exec(`DELETE FROM backups WHERE id = ?`, id)
	return err
}

// BackupCountsByVersion counts a project's `ok` backups per version.
func BackupCountsByVersion(q Querier, projectID int64) (map[int]int, error) {
	rows, err := q.Query(`SELECT version, count(*) FROM backups WHERE project_id = ? AND status = 'ok'
		AND version IS NOT NULL GROUP BY version`, projectID)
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
	ID             int64
	ProjectID      *int64
	Enabled        bool
	ScheduleCron   *string
	OnDeploy       bool
	KeepLocal      int
	KeepRemote     int
	TargetName     *string
	IncludeVolumes bool
	LastRunAt      db.Time
	LastStatus     *string
	LastMessage    string
	CreatedAt      db.Time
	UpdatedAt      db.Time
}

const configCols = `id, project_id, enabled, schedule_cron, on_deploy, keep_local, keep_remote, target_name,
	include_volumes, last_run_at, last_status, last_message, created_at, updated_at`

func scanConfig(row interface{ Scan(...any) error }) (*BackupConfig, error) {
	var c BackupConfig
	var msg sql.NullString
	if err := row.Scan(&c.ID, &c.ProjectID, &c.Enabled, &c.ScheduleCron, &c.OnDeploy, &c.KeepLocal, &c.KeepRemote,
		&c.TargetName, &c.IncludeVolumes, &c.LastRunAt, &c.LastStatus, &msg, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	c.LastMessage = msg.String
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
	return []any{c.ProjectID, c.Enabled, c.ScheduleCron, c.OnDeploy, c.KeepLocal, c.KeepRemote, c.TargetName,
		c.IncludeVolumes, c.LastRunAt, c.LastStatus, c.LastMessage, c.CreatedAt, c.UpdatedAt}
}

// Insert adds the row and sets c.ID.
func (c *BackupConfig) Insert(q Querier) error {
	now := db.Now()
	c.CreatedAt, c.UpdatedAt = now, now
	res, err := q.Exec(`INSERT INTO backup_configs (project_id, enabled, schedule_cron, on_deploy, keep_local,
		keep_remote, target_name, include_volumes, last_run_at, last_status, last_message, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.values()...)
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
		keep_remote=?, target_name=?, include_volumes=?, last_run_at=?, last_status=?, last_message=?,
		created_at=?, updated_at=? WHERE id=?`, append(c.values(), c.ID)...)
	return err
}

// BackupConfigsTargeting names the scopes ("the database" or a project name) whose
// automatic backups ship to the given target.
func BackupConfigsTargeting(q Querier, target string) ([]string, error) {
	rows, err := q.Query(`SELECT COALESCE(p.name, '') FROM backup_configs c LEFT JOIN projects p ON p.id = c.project_id
		WHERE c.target_name = ? ORDER BY p.name`, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name == "" {
			name = "the freeholdy database"
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
