package models

import (
	"database/sql"
	"errors"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// Version statuses.
const (
	VersionActive   = "active"
	VersionInactive = "inactive"
	VersionArchived = "archived"
)

// ProjectVersion is a row of `project_versions`: one deployed version. Compose versions
// leave ImageName/ContainerName/LocalPort NULL.
type ProjectVersion struct {
	ID            int64
	ProjectID     int64
	Version       int
	ImageName     *string
	ContainerName *string
	LocalPort     *int
	Status        string
	CreatedAt     db.Time
	// PluginVersion is the plugin version this version was deployed from (nil for
	// non-plugin projects and for versions from before plugin versions existed).
	PluginVersion *string
}

const versionCols = `id, project_id, version, image_name, container_name, local_port, status, created_at, plugin_version`

func scanVersion(row interface{ Scan(...any) error }) (*ProjectVersion, error) {
	var v ProjectVersion
	if err := row.Scan(&v.ID, &v.ProjectID, &v.Version, &v.ImageName, &v.ContainerName, &v.LocalPort,
		&v.Status, &v.CreatedAt, &v.PluginVersion); err != nil {
		return nil, err
	}
	return &v, nil
}

// ListVersions returns a project's versions, newest first.
func ListVersions(q Querier, projectID int64) ([]*ProjectVersion, error) {
	return queryVersions(q, `SELECT `+versionCols+` FROM project_versions WHERE project_id = ? ORDER BY version DESC`, projectID)
}

// VersionsWhere runs a filtered query (newest first).
func VersionsWhere(q Querier, where string, args ...any) ([]*ProjectVersion, error) {
	return queryVersions(q, `SELECT `+versionCols+` FROM project_versions WHERE `+where+` ORDER BY version DESC`, args...)
}

func queryVersions(q Querier, query string, args ...any) ([]*ProjectVersion, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ProjectVersion
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion loads one version of a project, or nil.
func GetVersion(q Querier, projectID int64, version int) (*ProjectVersion, error) {
	v, err := scanVersion(q.QueryRow(`SELECT `+versionCols+` FROM project_versions WHERE project_id = ? AND version = ?`,
		projectID, version))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

// ActiveVersion returns the project's active version, or nil.
func ActiveVersion(q Querier, projectID int64) (*ProjectVersion, error) {
	vs, err := VersionsWhere(q, `project_id = ? AND status = 'active'`, projectID)
	if err != nil || len(vs) == 0 {
		return nil, err
	}
	return vs[0], nil
}

// Insert adds the row and sets v.ID.
func (v *ProjectVersion) Insert(q Querier) error {
	if !v.CreatedAt.Valid() {
		v.CreatedAt = db.Now()
	}
	res, err := q.Exec(`INSERT INTO project_versions (project_id, version, image_name, container_name, local_port,
		status, created_at, plugin_version) VALUES (?,?,?,?,?,?,?,?)`,
		v.ProjectID, v.Version, v.ImageName, v.ContainerName, v.LocalPort, v.Status, v.CreatedAt, v.PluginVersion)
	if err != nil {
		return err
	}
	v.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (v *ProjectVersion) Save(q Querier) error {
	_, err := q.Exec(`UPDATE project_versions SET project_id=?, version=?, image_name=?, container_name=?,
		local_port=?, status=?, created_at=?, plugin_version=? WHERE id=?`,
		v.ProjectID, v.Version, v.ImageName, v.ContainerName, v.LocalPort, v.Status, v.CreatedAt, v.PluginVersion, v.ID)
	return err
}

// DeleteVersion removes one row.
func DeleteVersion(q Querier, id int64) error {
	_, err := q.Exec(`DELETE FROM project_versions WHERE id = ?`, id)
	return err
}

// LastDeployedAt is the created_at of the project's newest version (zero when none).
func LastDeployedAt(q Querier, projectID int64) (db.Time, error) {
	var t db.Time
	err := q.QueryRow(`SELECT created_at FROM project_versions WHERE project_id = ? AND created_at IS NOT NULL
		ORDER BY created_at DESC LIMIT 1`, projectID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Time{}, nil
	}
	return t, err
}

// EnvFile is a row of `project_env_files`. ServiceName "" is the project-level file.
type EnvFile struct {
	ID          int64
	ProjectID   int64
	ServiceName string
	Content     string
	UpdatedAt   db.Time
}

// ListEnvFiles returns every env file of a project.
func ListEnvFiles(q Querier, projectID int64) ([]*EnvFile, error) {
	rows, err := q.Query(`SELECT id, project_id, service_name, content, updated_at FROM project_env_files
		WHERE project_id = ? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EnvFile
	for rows.Next() {
		var e EnvFile
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ServiceName, &e.Content, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// GetEnvFile loads one scope's file, or nil.
func GetEnvFile(q Querier, projectID int64, service string) (*EnvFile, error) {
	var e EnvFile
	err := q.QueryRow(`SELECT id, project_id, service_name, content, updated_at FROM project_env_files
		WHERE project_id = ? AND service_name = ?`, projectID, service).
		Scan(&e.ID, &e.ProjectID, &e.ServiceName, &e.Content, &e.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// UpsertEnvFile stores a scope's content (updated_at = now).
func UpsertEnvFile(q Querier, projectID int64, service, content string) error {
	now := db.Now()
	_, err := q.Exec(`INSERT INTO project_env_files (project_id, service_name, content, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(project_id, service_name) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at`,
		projectID, service, content, now)
	if err != nil {
		// A pre-migration table may lack the unique index ON CONFLICT needs.
		if e, gerr := GetEnvFile(q, projectID, service); gerr == nil && e != nil {
			_, err = q.Exec(`UPDATE project_env_files SET content = ?, updated_at = ? WHERE id = ?`, content, now, e.ID)
		} else if gerr == nil {
			_, err = q.Exec(`INSERT INTO project_env_files (project_id, service_name, content, updated_at)
				VALUES (?, ?, ?, ?)`, projectID, service, content, now)
		}
	}
	return err
}

// DeleteEnvFile removes one scope's file.
func DeleteEnvFile(q Querier, projectID int64, service string) error {
	_, err := q.Exec(`DELETE FROM project_env_files WHERE project_id = ? AND service_name = ?`, projectID, service)
	return err
}

// VersionsByID returns a project's versions in insertion order — the order the ORM
// relationship `project.versions` yielded, which the version bookkeeping iterates in.
func VersionsByID(q Querier, projectID int64) ([]*ProjectVersion, error) {
	return queryVersions(q, `SELECT `+versionCols+` FROM project_versions WHERE project_id = ? ORDER BY id`, projectID)
}
