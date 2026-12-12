package models

import (
	"database/sql"
	"errors"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// Project is a row of `projects` (orm.py Project). Nullable columns are pointers.
type Project struct {
	ID             int64
	Name           string
	Type           string // user | plugin | system
	DeployMode     string // pending | dockerfile | compose
	CreatedAt      db.Time
	Subdomain      *string
	CustomDomain   *string
	LocalPort      *int
	ContainerPort  *int
	DockerfilePath *string
	ImageName      *string
	ContainerName  *string
	SSLEnabled     bool
	Websocket      bool
	ComposePath    *string
	GitURL         *string
	GitBranch      *string
	Source         *string // folder | git | image | plugin | backup
	BackupLimit    int
	VersionCounter int
	DisplayOrder   int
	NodeID         *int64 // nil = the main machine; else the node its containers run on
	// FreeholdyVersion is version.json's version when a plugin created the row (nil for
	// every other project, and for plugins installed before the column existed).
	FreeholdyVersion *string
	// BackupDisplayOrder places the project's backups tile in the manual order, on the same
	// scale as DisplayOrder; nil = right after the project.
	BackupDisplayOrder *int
	// PluginName is the plugin (its directory name) the row was created from; nil for every
	// other project and for plugin rows core.BackfillPluginNames could not attribute.
	PluginName *string
	// PluginStagedVersion is the plugin version whose files are in the project dir now (set
	// at install and at update). A promoted version copies it into its plugin_version.
	PluginStagedVersion *string
}

// EffectiveDomain is the hostname actually served: the custom domain when set, else the
// auto subdomain ("" when neither).
func (p *Project) EffectiveDomain() string {
	if p.CustomDomain != nil && *p.CustomDomain != "" {
		return *p.CustomDomain
	}
	if p.Subdomain != nil {
		return *p.Subdomain
	}
	return ""
}

// NewProject returns a row with the ORM's column defaults.
func NewProject(name string) *Project {
	port := 80
	return &Project{
		Name: name, Type: "user", DeployMode: "pending", CreatedAt: db.Now(),
		ContainerPort: &port, BackupLimit: 5,
	}
}

const projectCols = `id, name, type, deploy_mode, created_at, subdomain, custom_domain, local_port,
	container_port, dockerfile_path, image_name, container_name, ssl_enabled, websocket, compose_path,
	git_url, git_branch, source, backup_limit, version_counter, display_order, node_id, freeholdy_version, backup_display_order,
	plugin_name, plugin_staged_version`

func scanProject(row interface{ Scan(...any) error }) (*Project, error) {
	var p Project
	var ssl, ws sql.NullBool
	err := row.Scan(&p.ID, &p.Name, &p.Type, &p.DeployMode, &p.CreatedAt, &p.Subdomain, &p.CustomDomain,
		&p.LocalPort, &p.ContainerPort, &p.DockerfilePath, &p.ImageName, &p.ContainerName, &ssl, &ws,
		&p.ComposePath, &p.GitURL, &p.GitBranch, &p.Source, &p.BackupLimit, &p.VersionCounter, &p.DisplayOrder, &p.NodeID,
		&p.FreeholdyVersion, &p.BackupDisplayOrder, &p.PluginName, &p.PluginStagedVersion)
	if err != nil {
		return nil, err
	}
	p.SSLEnabled, p.Websocket = ssl.Bool, ws.Bool
	return &p, nil
}

// GetProject loads a project by name, or nil.
func GetProject(q Querier, name string) (*Project, error) {
	p, err := scanProject(q.QueryRow(`SELECT `+projectCols+` FROM projects WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// GetProjectByID loads a project by id, or nil.
func GetProjectByID(q Querier, id int64) (*Project, error) {
	p, err := scanProject(q.QueryRow(`SELECT `+projectCols+` FROM projects WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// ListProjects returns projects in display order (manual order, then name). names
// non-nil restricts the list to those names.
func ListProjects(q Querier, names []string) ([]*Project, error) {
	all, err := queryProjects(q, `SELECT `+projectCols+` FROM projects ORDER BY display_order, name`)
	if err != nil || names == nil {
		return all, err
	}
	keep := map[string]bool{}
	for _, n := range names {
		keep[n] = true
	}
	var out []*Project
	for _, p := range all {
		if keep[p.Name] {
			out = append(out, p)
		}
	}
	return out, nil
}

// ProjectsWhere runs a filtered query over projects.
func ProjectsWhere(q Querier, where string, args ...any) ([]*Project, error) {
	return queryProjects(q, `SELECT `+projectCols+` FROM projects WHERE `+where, args...)
}

func queryProjects(q Querier, query string, args ...any) ([]*Project, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (p *Project) values() []any {
	return []any{p.Name, p.Type, p.DeployMode, p.CreatedAt, p.Subdomain, p.CustomDomain, p.LocalPort,
		p.ContainerPort, p.DockerfilePath, p.ImageName, p.ContainerName, p.SSLEnabled, p.Websocket,
		p.ComposePath, p.GitURL, p.GitBranch, p.Source, p.BackupLimit, p.VersionCounter, p.DisplayOrder, p.NodeID,
		p.FreeholdyVersion, p.BackupDisplayOrder, p.PluginName, p.PluginStagedVersion}
}

// Insert adds the row and sets p.ID.
func (p *Project) Insert(q Querier) error {
	if !p.CreatedAt.Valid() {
		p.CreatedAt = db.Now()
	}
	res, err := q.Exec(`INSERT INTO projects (name, type, deploy_mode, created_at, subdomain, custom_domain,
		local_port, container_port, dockerfile_path, image_name, container_name, ssl_enabled, websocket,
		compose_path, git_url, git_branch, source, backup_limit, version_counter, display_order, node_id,
		freeholdy_version, backup_display_order, plugin_name, plugin_staged_version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.values()...)
	if err != nil {
		return err
	}
	p.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (p *Project) Save(q Querier) error {
	_, err := q.Exec(`UPDATE projects SET name=?, type=?, deploy_mode=?, created_at=?, subdomain=?,
		custom_domain=?, local_port=?, container_port=?, dockerfile_path=?, image_name=?, container_name=?,
		ssl_enabled=?, websocket=?, compose_path=?, git_url=?, git_branch=?, source=?, backup_limit=?,
		version_counter=?, display_order=?, node_id=?, freeholdy_version=?, backup_display_order=?,
		plugin_name=?, plugin_staged_version=? WHERE id=?`, append(p.values(), p.ID)...)
	return err
}

// Reload re-reads the row.
func (p *Project) Reload(q Querier) error {
	fresh, err := GetProjectByID(q, p.ID)
	if err != nil {
		return err
	}
	if fresh == nil {
		return sql.ErrNoRows
	}
	*p = *fresh
	return nil
}

// DeleteProject removes a project and everything that cascaded from it in the ORM
// (services, versions, env files, the backup config, token bindings). Its backups stay
// as an orphaned set; the caller deletes the set first when they should go too.
func DeleteProject(q Querier, id int64) error {
	if err := detachProjectSets(q, id); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM compose_services WHERE project_id = ?`,
		`DELETE FROM project_versions WHERE project_id = ?`,
		`DELETE FROM project_env_files WHERE project_id = ?`,
		`DELETE FROM backup_configs WHERE project_id = ?`,
		`DELETE FROM token_projects WHERE project_id = ?`,
		`DELETE FROM projects WHERE id = ?`,
	} {
		if _, err := q.Exec(stmt, id); err != nil {
			return err
		}
	}
	return nil
}

// ── helpers for nullable fields ──────────────────────────────────────────────────

// Str returns a pointer to s.
func Str(s string) *string { return &s }

// Int returns a pointer to n.
func Int(n int) *int { return &n }

// Deref returns *s or "".
func Deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
