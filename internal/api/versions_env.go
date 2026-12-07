package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// app/routers/versions.py and app/routers/env.py.

var (
	versionsTag = []string{"versions"}
	envTag      = []string{"env"}
)

const applyHint = "restart or redeploy the project to apply"

func (s *Server) registerVersionsEnv() {
	reg(s, http.MethodGet, "/projects/{project_name}/versions", "list_versions_projects__project_name__versions_get",
		"List the project's blue/green versions (active / inactive / archived)", versionsTag, s.listVersions)
	reg(s, http.MethodPut, "/projects/{project_name}/backup-limit", "set_backup_limit_projects__project_name__backup_limit_put",
		"Set how many archived versions to keep (oldest pruned immediately)", versionsTag, s.setBackupLimit)
	reg(s, http.MethodPost, "/projects/{project_name}/rollback", "rollback_projects__project_name__rollback_post",
		"Roll back to an inactive or archived version — stream WS /deploy", versionsTag, s.rollback)

	reg(s, http.MethodGet, "/projects/{project_name}/env", "get_env_projects__project_name__env_get",
		"Read the project's .env file (dockerfile: the container's environment; compose: the file shared by every service)",
		envTag, s.getEnv)
	reg(s, http.MethodPut, "/projects/{project_name}/env", "set_env_projects__project_name__env_put",
		"Replace the project's .env file — saved only, applied on next container start", envTag, s.setEnv)
	reg(s, http.MethodDelete, "/projects/{project_name}/env", "clear_env_projects__project_name__env_delete",
		"Clear the project's .env file — applied on next container start", envTag, s.clearEnv)
	reg(s, http.MethodGet, "/projects/{project_name}/services/{service_name}/env",
		"get_service_env_projects__project_name__services__service_name__env_get",
		"Read one compose service's own .env file", envTag, s.getServiceEnv)
	reg(s, http.MethodPut, "/projects/{project_name}/services/{service_name}/env",
		"set_service_env_projects__project_name__services__service_name__env_put",
		"Replace one compose service's .env file (wins over the project-level one)", envTag, s.setServiceEnv)
	reg(s, http.MethodDelete, "/projects/{project_name}/services/{service_name}/env",
		"clear_service_env_projects__project_name__services__service_name__env_delete",
		"Clear one compose service's .env file", envTag, s.clearServiceEnv)
}

// ── versions ────────────────────────────────────────────────────────────────────

type versionInfo struct {
	Version         int     `json:"version"`
	Status          string  `json:"status"`
	ImageName       *string `json:"image_name"`
	ContainerName   *string `json:"container_name"`
	LocalPort       *int    `json:"local_port"`
	ContainerStatus string  `json:"container_status"`
	CreatedAt       db.Time `json:"created_at"`
	BackupCount     int     `json:"backup_count"`
}

type versionsOut struct {
	Project        string         `json:"project"`
	BackupLimit    int            `json:"backup_limit"`
	VersionCounter int            `json:"version_counter"`
	Counts         map[string]int `json:"counts"`
	Versions       []versionInfo  `json:"versions"`
}

func (s *Server) versionedProject(name string) (*models.Project, error) {
	p, err := s.getProject(name)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "dockerfile" && p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' has no deploy yet (deploy_mode=%s) — versions exist after the first deploy", name, p.DeployMode))
	}
	return p, nil
}

func (s *Server) composeStackStatus(p *models.Project) string {
	services, _ := models.ListServices(s.DB, p.ID)
	if len(services) == 0 {
		return "not_found"
	}
	allRunning, anyExposed, allMissing, anyError := true, false, true, false
	for _, svc := range services {
		st := docker.ContainerStatus(core.HostFor(p), svc.ContainerName)
		if svc.Exposed {
			anyExposed = true
			if st != "running" {
				allRunning = false
			}
		}
		if st != "not_found" {
			allMissing = false
		}
		if st == "error" {
			anyError = true
		}
	}
	switch {
	case anyExposed && allRunning:
		return "running"
	case allMissing:
		return "not_found"
	case anyError:
		return "error"
	}
	return "exited"
}

func (s *Server) versionsResponse(p *models.Project) (versionsOut, error) {
	versions, err := models.ListVersions(s.DB, p.ID)
	if err != nil {
		return versionsOut{}, err
	}
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].Version > versions[j].Version })
	backups, err := models.BackupCountsByVersion(s.DB, p.ID)
	if err != nil {
		return versionsOut{}, err
	}
	out := versionsOut{Project: p.Name, BackupLimit: p.BackupLimit, VersionCounter: p.VersionCounter,
		Counts: map[string]int{"active": 0, "inactive": 0, "archived": 0}, Versions: []versionInfo{}}
	stack := ""
	for _, v := range versions {
		out.Counts[v.Status]++
		var st string
		if p.DeployMode == "compose" {
			st = "not_found"
			if v.Status == models.VersionActive {
				if stack == "" {
					stack = s.composeStackStatus(p)
				}
				st = stack
			}
		} else {
			st = docker.ContainerStatus(core.HostFor(p), models.Deref(v.ContainerName))
		}
		out.Versions = append(out.Versions, versionInfo{Version: v.Version, Status: v.Status, ImageName: v.ImageName,
			ContainerName: v.ContainerName, LocalPort: v.LocalPort, ContainerStatus: st, CreatedAt: v.CreatedAt,
			BackupCount: backups[v.Version]})
	}
	return out, nil
}

func (s *Server) listVersions(ctx context.Context, in *projectPath) (*body[versionsOut], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.versionedProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	out, err := s.versionsResponse(p)
	if err != nil {
		return nil, err
	}
	return ok(out)
}

type backupLimitIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		Limit int `json:"limit" required:"true"`
	}
}

func (s *Server) setBackupLimit(ctx context.Context, in *backupLimitIn) (*body[versionsOut], error) {
	if in.Body.Limit < 1 {
		return nil, Field422("limit", "limit must be >= 1")
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.versionedProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	p.BackupLimit = in.Body.Limit
	if err := p.Save(s.DB); err != nil {
		return nil, err
	}
	if err := core.EnforceBackupLimit(p.ID); err != nil {
		return nil, err
	}
	p.Reload(s.DB)
	out, err := s.versionsResponse(p)
	if err != nil {
		return nil, err
	}
	return ok(out)
}

type rollbackIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		Version     int    `json:"version" required:"true"`
		RestoreData bool   `json:"restore_data"`
		BackupID    *int64 `json:"backup_id"`
	}
}

type rollbackOut struct {
	Status  string    `json:"status"`
	Message string    `json:"message"`
	Job     JobStatus `json:"job"`
	WSPath  *string   `json:"ws_path"`
}

func (s *Server) rollback(ctx context.Context, in *rollbackIn) (*body[rollbackOut], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.versionedProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	n := in.Body.Version
	target, err := models.GetVersion(s.DB, p.ID, n)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Version %d not found for project '%s'", n, p.Name))
	}
	if target.Status == models.VersionActive {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Version %d is already the active version", n))
	}
	var dataBackupID *int64
	if in.Body.RestoreData {
		if err := s.guestBackupAllowed(ctx, p); err != nil {
			return nil, err
		}
		row, err := core.FindDataBackup(p, &n, in.Body.BackupID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, Err(http.StatusConflict, fmt.Sprintf(
				"No backup archive is available for v%d of '%s' — roll back without restore_data, or take a backup first (POST /projects/%s/backups)",
				n, p.Name, p.Name))
		}
		if msg := core.RestoreProblem(row); msg != "" {
			return nil, Err(http.StatusConflict, msg)
		}
		dataBackupID = &row.ID
	}
	var key string
	if p.DeployMode == "compose" {
		snap := core.ComposeSnapshotDir(p.Name, n)
		if !isDirAPI(snap) {
			return nil, Err(http.StatusConflict, fmt.Sprintf(
				"Version %d of '%s' has no file snapshot on disk (%s) — it cannot be restored", n, p.Name, snap))
		}
		key, err = core.ComposeRollbackToVersion(p.ID, n, dataBackupID)
	} else {
		key, err = core.RollbackToVersion(p.ID, n, dataBackupID)
	}
	if err != nil {
		return nil, err
	}
	wsPath := deployWSPath(p.Name)
	data := ""
	if dataBackupID != nil {
		data = " and restoring its data"
	}
	return ok(rollbackOut{Status: "ok",
		Message: fmt.Sprintf("Rolling back '%s' to v%d%s — stream %s", p.Name, n, data, wsPath),
		Job:     jobStatus(key, fmt.Sprintf("Rollback to v%d launched", n)), WSPath: &wsPath})
}

// ── env ─────────────────────────────────────────────────────────────────────────

type envOut struct {
	Project   string   `json:"project"`
	Service   *string  `json:"service"`
	Content   string   `json:"content"`
	Keys      []string `json:"keys"`
	UpdatedAt *db.Time `json:"updated_at"`
	Applied   bool     `json:"applied"`
	Status    string   `json:"status"`
	Message   string   `json:"message"`
}

func (s *Server) envResponse(p *models.Project, service, message string) (*body[envOut], error) {
	row, err := models.GetEnvFile(s.DB, p.ID, service)
	if err != nil {
		return nil, err
	}
	out := envOut{Project: p.Name, Service: optStr(service), Keys: []string{}, Status: "ok"}
	if row != nil {
		out.Content = row.Content
		t := row.UpdatedAt
		out.UpdatedAt = &t
	}
	if k := env.Keys(out.Content); k != nil {
		out.Keys = k
	}
	out.Applied = env.IsApplied(s.DB, p, service)
	if message == "" && !out.Applied {
		message = "Saved but not live yet — " + applyHint
	}
	out.Message = message
	return ok(out)
}

func (s *Server) envService(p *models.Project, name string) (*models.ComposeService, error) {
	if p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' is not a compose project (deploy_mode=%s) — use /projects/%s/env instead", p.Name, p.DeployMode, p.Name))
	}
	svc, err := findService(p, s.DB, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Service '%s' not found in project '%s'", name, p.Name))
	}
	return svc, nil
}

// envScope resolves the project (and service, when named) after the access check.
func (s *Server) envScope(ctx context.Context, project, service string, named bool) (*models.Project, string, error) {
	if _, err := s.requireProject(ctx, project); err != nil {
		return nil, "", err
	}
	p, err := s.getProject(project)
	if err != nil {
		return nil, "", err
	}
	if !named {
		return p, env.ProjectScope, nil
	}
	svc, err := s.envService(p, service)
	if err != nil {
		return nil, "", err
	}
	return p, svc.Name, nil
}

type setEnvBody struct {
	Content string `json:"content"`
}

func (s *Server) doGetEnv(ctx context.Context, project, service string, named bool) (*body[envOut], error) {
	p, scope, err := s.envScope(ctx, project, service, named)
	if err != nil {
		return nil, err
	}
	return s.envResponse(p, scope, "")
}

func (s *Server) doSetEnv(ctx context.Context, project, service string, named bool, b setEnvBody) (*body[envOut], error) {
	if err := validateEnvField("content", &b.Content); err != nil {
		return nil, err
	}
	p, scope, err := s.envScope(ctx, project, service, named)
	if err != nil {
		return nil, err
	}
	if err := models.UpsertEnvFile(s.DB, p.ID, scope, b.Content); err != nil {
		return nil, err
	}
	return s.envResponse(p, scope, fmt.Sprintf("Stored %d variable(s) — %s", len(env.Keys(b.Content)), applyHint))
}

func (s *Server) doClearEnv(ctx context.Context, project, service string, named bool) (*body[envOut], error) {
	p, scope, err := s.envScope(ctx, project, service, named)
	if err != nil {
		return nil, err
	}
	row, err := models.GetEnvFile(s.DB, p.ID, scope)
	if err != nil {
		return nil, err
	}
	msg := "No environment was set"
	if row != nil {
		if err := models.DeleteEnvFile(s.DB, p.ID, scope); err != nil {
			return nil, err
		}
		msg = "Environment cleared — " + applyHint
	}
	return s.envResponse(p, scope, msg)
}

type setEnvIn struct {
	ProjectName string `path:"project_name"`
	Body        setEnvBody
}

type setServiceEnvIn struct {
	ProjectName string `path:"project_name"`
	ServiceName string `path:"service_name"`
	Body        setEnvBody
}

func (s *Server) getEnv(ctx context.Context, in *projectPath) (*body[envOut], error) {
	return s.doGetEnv(ctx, in.ProjectName, "", false)
}

func (s *Server) setEnv(ctx context.Context, in *setEnvIn) (*body[envOut], error) {
	return s.doSetEnv(ctx, in.ProjectName, "", false, in.Body)
}

func (s *Server) clearEnv(ctx context.Context, in *projectPath) (*body[envOut], error) {
	return s.doClearEnv(ctx, in.ProjectName, "", false)
}

func (s *Server) getServiceEnv(ctx context.Context, in *servicePath) (*body[envOut], error) {
	return s.doGetEnv(ctx, in.ProjectName, in.ServiceName, true)
}

func (s *Server) setServiceEnv(ctx context.Context, in *setServiceEnvIn) (*body[envOut], error) {
	return s.doSetEnv(ctx, in.ProjectName, in.ServiceName, true, in.Body)
}

func (s *Server) clearServiceEnv(ctx context.Context, in *servicePath) (*body[envOut], error) {
	return s.doClearEnv(ctx, in.ProjectName, in.ServiceName, true)
}
