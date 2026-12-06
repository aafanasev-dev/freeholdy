package models

import (
	"database/sql"
	"errors"
)

// ComposeService is a row of `compose_services`: one service of a compose project.
// Exposed services publish a TCP port and get a loopback binding, subdomain and nginx
// endpoint; unexposed ones have NULL port/subdomain/container_port.
type ComposeService struct {
	ID            int64
	ProjectID     int64
	Name          string
	Exposed       bool
	Subdomain     *string
	CustomDomain  *string
	LocalPort     *int
	ContainerPort *int
	ContainerName string
	SSLEnabled    bool
	Websocket     bool
	Proxy         string // http | tcp
}

// EffectiveDomain is the custom domain when set, else the auto subdomain.
func (s *ComposeService) EffectiveDomain() string {
	if s.CustomDomain != nil && *s.CustomDomain != "" {
		return *s.CustomDomain
	}
	return Deref(s.Subdomain)
}

const serviceCols = `id, project_id, name, exposed, subdomain, custom_domain, local_port, container_port,
	container_name, ssl_enabled, websocket, proxy`

func scanService(row interface{ Scan(...any) error }) (*ComposeService, error) {
	var s ComposeService
	var ssl, ws sql.NullBool
	var proxy sql.NullString
	if err := row.Scan(&s.ID, &s.ProjectID, &s.Name, &s.Exposed, &s.Subdomain, &s.CustomDomain, &s.LocalPort,
		&s.ContainerPort, &s.ContainerName, &ssl, &ws, &proxy); err != nil {
		return nil, err
	}
	s.SSLEnabled, s.Websocket = ssl.Bool, ws.Bool
	s.Proxy = proxy.String
	if s.Proxy == "" {
		s.Proxy = "http"
	}
	return &s, nil
}

// ListServices returns a project's services in insertion order (the ORM relationship's
// order).
func ListServices(q Querier, projectID int64) ([]*ComposeService, error) {
	rows, err := q.Query(`SELECT `+serviceCols+` FROM compose_services WHERE project_id = ? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ComposeService
	for rows.Next() {
		s, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetService loads one service of a project by name, or nil.
func GetService(q Querier, projectID int64, name string) (*ComposeService, error) {
	s, err := scanService(q.QueryRow(`SELECT `+serviceCols+` FROM compose_services WHERE project_id = ? AND name = ?`,
		projectID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

func (s *ComposeService) values() []any {
	proxy := s.Proxy
	if proxy == "" {
		proxy = "http"
	}
	return []any{s.ProjectID, s.Name, s.Exposed, s.Subdomain, s.CustomDomain, s.LocalPort, s.ContainerPort,
		s.ContainerName, s.SSLEnabled, s.Websocket, proxy}
}

// Insert adds the row and sets s.ID.
func (s *ComposeService) Insert(q Querier) error {
	res, err := q.Exec(`INSERT INTO compose_services (project_id, name, exposed, subdomain, custom_domain,
		local_port, container_port, container_name, ssl_enabled, websocket, proxy)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, s.values()...)
	if err != nil {
		return err
	}
	s.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (s *ComposeService) Save(q Querier) error {
	_, err := q.Exec(`UPDATE compose_services SET project_id=?, name=?, exposed=?, subdomain=?, custom_domain=?,
		local_port=?, container_port=?, container_name=?, ssl_enabled=?, websocket=?, proxy=? WHERE id=?`,
		append(s.values(), s.ID)...)
	return err
}

// DeleteService removes one row.
func DeleteService(q Querier, id int64) error {
	_, err := q.Exec(`DELETE FROM compose_services WHERE id = ?`, id)
	return err
}

// UsedPorts returns every loopback port reserved anywhere: projects, compose services
// and version rows (projects.py::_next_port unions all three).
func UsedPorts(q Querier) (map[int]bool, error) {
	used := map[int]bool{}
	for _, query := range []string{
		`SELECT local_port FROM projects WHERE local_port IS NOT NULL`,
		`SELECT local_port FROM compose_services WHERE local_port IS NOT NULL`,
		`SELECT local_port FROM project_versions WHERE local_port IS NOT NULL`,
	} {
		rows, err := q.Query(query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p int
			rows.Scan(&p)
			used[p] = true
		}
		rows.Close()
	}
	return used, nil
}

// Restore re-inserts a previously deleted row under its original id (undoing a
// re-provision that failed half way, as a session rollback did in the Python server).
func (s *ComposeService) Restore(q Querier) error {
	_, err := q.Exec(`INSERT INTO compose_services (id, project_id, name, exposed, subdomain, custom_domain,
		local_port, container_port, container_name, ssl_enabled, websocket, proxy)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, append([]any{s.ID}, s.values()...)...)
	return err
}
