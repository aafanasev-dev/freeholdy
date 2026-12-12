package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
)

// ── response schemas (app/models/schemas.py) ─────────────────────────────────────

// ContainerInfo is a dockerfile project's single container.
type ContainerInfo struct {
	Exposed         bool    `json:"exposed"`
	Subdomain       *string `json:"subdomain"`
	CustomDomain    *string `json:"custom_domain"`
	LocalPort       *int    `json:"local_port"`
	ContainerPort   *int    `json:"container_port"`
	ImageName       *string `json:"image_name"`
	ContainerName   *string `json:"container_name"`
	SSLEnabled      bool    `json:"ssl_enabled"`
	Websocket       bool    `json:"websocket"`
	ContainerStatus string  `json:"container_status"`
	EnvCount        int     `json:"env_count"`
	Commands        bool    `json:"commands" doc:"The running container offers /cmd.sh commands (label freeholdy.cmd)."`
}

// ServiceInfo is one compose service.
type ServiceInfo struct {
	Name            string  `json:"name"`
	Exposed         bool    `json:"exposed"`
	Subdomain       *string `json:"subdomain"`
	CustomDomain    *string `json:"custom_domain"`
	LocalPort       *int    `json:"local_port"`
	ContainerPort   *int    `json:"container_port"`
	ContainerName   string  `json:"container_name"`
	SSLEnabled      bool    `json:"ssl_enabled"`
	Websocket       bool    `json:"websocket"`
	ContainerStatus string  `json:"container_status"`
	EnvCount        int     `json:"env_count"`
	Commands        bool    `json:"commands" doc:"The running container offers /cmd.sh commands (label freeholdy.cmd)."`
	Proxy           string  `json:"proxy"`
	SNIPort         *int    `json:"sni_port"`
	PublicPort      *int    `json:"public_port"`
}

// PluginVersionInfo is a plugin project's version standing (core.PluginState).
type PluginVersionInfo struct {
	Name            string  `json:"name" doc:"The plugin (its catalog name) the project was installed from."`
	Version         *string `json:"version" doc:"The plugin version the active version runs; null = unknown (installed before plugin versions existed)."`
	Latest          *string `json:"latest" doc:"The catalog's version of the plugin; null when the plugin is gone."`
	UpdateAvailable bool    `json:"update_available" doc:"POST /projects/{name}/plugin-update would install a newer version."`
}

// ProjectResponse is the API view of a project.
type ProjectResponse struct {
	Name               string             `json:"name"`
	Type               string             `json:"type"`
	DeployMode         string             `json:"deploy_mode"`
	CreatedAt          db.Time            `json:"created_at"`
	GitURL             *string            `json:"git_url"`
	GitBranch          *string            `json:"git_branch"`
	DisplayOrder       int                `json:"display_order"`
	Source             *string            `json:"source"`
	Node               *string            `json:"node" doc:"The node the project runs on; null = the main machine."`
	FreeholdyVersion   *string            `json:"freeholdy_version" doc:"The freeholdy version a plugin was installed with; null for other projects and for plugins installed before it was recorded."`
	BackupDisplayOrder *int               `json:"backup_display_order" doc:"Where the project's backups card sits in the manual order, on display_order's scale; null = right after the project."`
	LastDeployedAt     *db.Time           `json:"last_deployed_at"`
	Plugin             *PluginVersionInfo `json:"plugin" doc:"The plugin the project was installed from and its version standing; null for other projects."`
	Container          *ContainerInfo     `json:"container"`
	Services           []ServiceInfo      `json:"services"`
	Volumes            []core.VolumeInfo  `json:"volumes"`
	Backup             *BackupSummary     `json:"backup" doc:"The project's backups at a glance; config is null for a guest token."`
	Warnings           []core.Warning     `json:"warnings" doc:"Where the project's data is at risk: writable_layer (no volume, lost on redeploy, not backed up), not_backed_up (external volumes and host paths)."`
}

// BackupSummary is what the web UI's project card and volume table show about backups,
// so they need no per-project request: the newest archives, and (admin only) the policy.
type BackupSummary struct {
	Count            int                  `json:"count" doc:"Archives with status ok."`
	LastAt           *db.Time             `json:"last_at"`
	LastStatus       *string              `json:"last_status"`
	LastTarget       *string              `json:"last_target"`
	LastLocalPresent *bool                `json:"last_local_present"`
	LastLocations    []string             `json:"last_locations" doc:"Where the newest archive's ok copies are: main, node:<name>, .env targets."`
	LastVolumesAt    *db.Time             `json:"last_volumes_at" doc:"The newest ok archive that holds the volumes."`
	Config           *BackupConfigSummary `json:"config"`
}

// BackupConfigSummary is the automatic-backup policy, admin only like GET backup-config.
type BackupConfigSummary struct {
	Enabled        bool     `json:"enabled"`
	ScheduleCron   *string  `json:"schedule_cron"`
	OnDeploy       bool     `json:"on_deploy"`
	IncludeVolumes bool     `json:"include_volumes"`
	TargetName     *string  `json:"target_name" doc:"The first of targets (the single destination of older clients)"`
	Targets        []string `json:"targets"`
	Home           string   `json:"home" doc:"Where archives are built and kept: main or node:<name>"`
	LastRunAt      *db.Time `json:"last_run_at"`
}

// JobStatus is DockerJobStatusResponse.
type JobStatus struct {
	Status    string  `json:"status"`
	Operation *string `json:"operation"`
	Message   string  `json:"message"`
	Logs      string  `json:"logs"`
	ExitCode  *int    `json:"exit_code"`
}

// StatusMessage is the plain {status, message} shape (ContainerResponse, ReorderResponse).
type StatusMessage struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// UploadResponse is what both upload endpoints return.
type UploadResponse struct {
	Status      string           `json:"status"`
	Message     string           `json:"message"`
	Count       int              `json:"count"`
	Files       []string         `json:"files"`
	DeployMode  string           `json:"deploy_mode"`
	Provisioned bool             `json:"provisioned"`
	Project     *ProjectResponse `json:"project"`
	WSPath      *string          `json:"ws_path"`
	Job         *JobStatus       `json:"job"`
}

// PluginAddResponse is returned by plugin installs, git deploys and redeploys.
type PluginAddResponse struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Project ProjectResponse `json:"project"`
	Job     JobStatus       `json:"job"`
	WSPath  *string         `json:"ws_path"`
	// Wizard: answer GET …/install/{project}/questions through POST …/answers before
	// connecting ws_path (the pty prompts stay available to clients that do not).
	Wizard bool `json:"wizard,omitempty"`
}

// ── converters ──────────────────────────────────────────────────────────────────

// containerStatus also reports whether the running container offers /cmd.sh commands,
// from the same docker inspect.
func containerStatus(h host.Host, container, image string) (string, bool) {
	if container == "" {
		return "not_found", false
	}
	st, cmd := docker.ContainerState(h, container)
	if st == "not_found" && image != "" && !docker.ImageExists(h, image) {
		st = "no_image"
	}
	return st, cmd && st == "running"
}

func envCount(files []*models.EnvFile, scope string) int {
	for _, f := range files {
		if f.ServiceName == scope {
			return len(env.Keys(f.Content))
		}
	}
	return 0
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// projectResponse leaves the backup policy out: only projectResponseFor, which knows the
// caller, adds it for an admin.
func (s *Server) projectResponse(p *models.Project) ProjectResponse {
	return s.projectResponseFor(p, false)
}

func (s *Server) projectResponseFor(p *models.Project, withConfig bool) ProjectResponse {
	envFiles, _ := models.ListEnvFiles(s.DB, p.ID)
	out := ProjectResponse{
		Name: p.Name, Type: p.Type, DeployMode: p.DeployMode, CreatedAt: p.CreatedAt,
		GitURL: core.PublicGitURL(p.GitURL), GitBranch: p.GitBranch, DisplayOrder: p.DisplayOrder,
		Source: p.Source, Node: optStr(core.NodeName(p)), FreeholdyVersion: p.FreeholdyVersion,
		BackupDisplayOrder: p.BackupDisplayOrder,
		Services:           []ServiceInfo{},
	}
	if t, err := models.LastDeployedAt(s.DB, p.ID); err == nil && t.Valid() {
		out.LastDeployedAt = &t
	}
	if st := core.PluginStateOf(p); st != nil {
		out.Plugin = &PluginVersionInfo{Name: st.Name, Version: optStr(st.Version), Latest: optStr(st.Latest),
			UpdateAvailable: st.UpdateAvailable}
	}
	switch p.DeployMode {
	case "dockerfile":
		st, cmd := containerStatus(core.HostFor(p), models.Deref(p.ContainerName), models.Deref(p.ImageName))
		out.Container = &ContainerInfo{
			Exposed: p.LocalPort != nil, Subdomain: optStr(p.EffectiveDomain()), CustomDomain: p.CustomDomain,
			LocalPort: p.LocalPort, ContainerPort: p.ContainerPort, ImageName: p.ImageName,
			ContainerName: p.ContainerName, SSLEnabled: p.SSLEnabled, Websocket: p.Websocket,
			ContainerStatus: st, Commands: cmd,
			EnvCount: envCount(envFiles, env.ProjectScope),
		}
	case "compose":
		services, _ := models.ListServices(s.DB, p.ID)
		var stream *nginx.StreamSettings
		for _, svc := range services {
			out.Services = append(out.Services, serviceInfo(p, svc, envFiles, &stream))
		}
	}
	out.Volumes = core.ListProjectVolumes(p, true, false)
	out.Backup = s.backupSummary(p, withConfig)
	out.Warnings = core.ProjectWarnings(p)
	return out
}

func (s *Server) backupSummary(p *models.Project, withConfig bool) *BackupSummary {
	out := &BackupSummary{}
	var rows []*models.Backup // newest first, fully read before the next query
	if set, _ := models.FindScopeSet(s.DB, &p.ID); set != nil {
		rows, _ = models.ListBackups(s.DB, set.ID)
	}
	if len(rows) > 0 {
		b := rows[0]
		at, st, lp := b.CreatedAt, b.Status, b.LocalPresent()
		out.LastAt, out.LastStatus, out.LastTarget, out.LastLocalPresent = &at, &st, b.TargetName(), &lp
		for _, c := range b.Copies {
			if c.Status == "ok" {
				out.LastLocations = append(out.LastLocations, c.Location)
			}
		}
	}
	for _, b := range rows {
		if b.Status != "ok" {
			continue
		}
		out.Count++
		if b.HasVolumes && out.LastVolumesAt == nil {
			at := b.CreatedAt
			out.LastVolumesAt = &at
		}
	}
	if withConfig {
		// FindBackupConfig, not core.GetBackupConfig: reading must not create a row.
		if c, _ := models.FindBackupConfig(s.DB, &p.ID); c != nil {
			cs := &BackupConfigSummary{Enabled: c.Enabled, ScheduleCron: c.ScheduleCron, OnDeploy: c.OnDeploy,
				IncludeVolumes: c.IncludeVolumes, TargetName: c.TargetName(), Targets: nonNilStrings(c.Targets),
				Home: core.HomeLocation(p, c)}
			if c.LastRunAt.Valid() {
				t := c.LastRunAt
				cs.LastRunAt = &t
			}
			out.Config = cs
		}
	}
	return out
}

func serviceInfo(p *models.Project, svc *models.ComposeService, envFiles []*models.EnvFile, stream **nginx.StreamSettings) ServiceInfo {
	proxy := svc.Proxy
	if proxy == "" {
		proxy = "http"
	}
	st, cmd := containerStatus(core.HostFor(p), svc.ContainerName, "")
	info := ServiceInfo{
		Name: svc.Name, Exposed: svc.Exposed, Subdomain: optStr(svc.EffectiveDomain()), CustomDomain: svc.CustomDomain,
		LocalPort: svc.LocalPort, ContainerPort: svc.ContainerPort, ContainerName: svc.ContainerName,
		SSLEnabled: svc.SSLEnabled, Websocket: svc.Websocket, ContainerStatus: st,
		EnvCount: envCount(envFiles, svc.Name), Commands: cmd, Proxy: proxy,
	}
	if proxy == "tcp" && svc.Exposed {
		if *stream == nil {
			st := nginx.LoadStreamSettings(p.Name)
			*stream = &st
		}
		if (*stream).SNI && svc.SSLEnabled {
			port := config.S.StreamSNIPort
			info.SNIPort = &port
		}
		info.PublicPort = (*stream).PublicPort
	}
	return info
}

func jobStatus(key, message string) JobStatus {
	out := JobStatus{Status: "no_job", Message: message, Logs: jobs.Logs(key)}
	if job := jobs.Get(key); job != nil {
		out.Status = job.Status()
		op := job.Operation
		out.Operation = &op
		out.ExitCode = job.ExitCode()
	}
	return out
}

func deployWSPath(name string) string { return "/projects/" + name + "/deploy" }

// ── lookups ─────────────────────────────────────────────────────────────────────

func (s *Server) getProject(name string) (*models.Project, error) {
	p, err := models.GetProject(s.DB, name)
	if err != nil {
		return nil, internal(err)
	}
	if p == nil {
		return nil, Err(http.StatusNotFound, "Project '"+name+"' not found")
	}
	return p, nil
}

// internal turns an unexpected error into a 500 (an *apierr.Error passes through).
func internal(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := apierr.As(err); ok {
		return err
	}
	var v *ValidationError
	if errors.As(err, &v) {
		return err
	}
	log.Printf("internal error: %v", err)
	return Err(http.StatusInternalServerError, err.Error())
}

// ── raw (non-huma) routes ───────────────────────────────────────────────────────

// writeErr sends err in FastAPI's error shape.
func writeErr(w http.ResponseWriter, err error) {
	err = internal(err)
	status := http.StatusInternalServerError
	var body any = map[string]string{"detail": err.Error()}
	if e, ok := apierr.As(err); ok {
		status = e.Status
		for k, v := range e.Headers {
			w.Header().Set(k, v)
		}
		body = e
	}
	var v *ValidationError
	if errors.As(err, &v) {
		status, body = http.StatusUnprocessableEntity, v
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(body)
}

// raw registers a plain chi handler and documents it in the OpenAPI spec, so routes huma
// cannot type (raw bodies, file downloads, multipart) still show up under /docs.
func (s *Server) raw(method, path, opID, summary string, tags []string, h http.HandlerFunc) {
	s.Router.MethodFunc(method, path, h)
	op := &huma.Operation{OperationID: opID, Method: method, Path: path, Summary: summary, Tags: tags,
		Responses: map[string]*huma.Response{"200": {Description: "Successful Response"}}}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, "{") {
			op.Parameters = append(op.Parameters, &huma.Param{Name: strings.Trim(part, "{}"), In: "path",
				Required: true, Schema: &huma.Schema{Type: "string"}})
		}
	}
	s.API.OpenAPI().AddOperation(op)
}

// reg registers a typed JSON route.
func reg[I, O any](s *Server, method, path, opID, summary string, tags []string, h func(context.Context, *I) (*O, error)) {
	huma.Register(s.API, huma.Operation{OperationID: opID, Method: method, Path: path, Summary: summary, Tags: tags,
		Security: []map[string][]string{{"HTTPBearer": {}}}}, func(ctx context.Context, in *I) (*O, error) {
		out, err := h(ctx, in)
		return out, internal(err)
	})
}

// body wraps a response body for huma.
type body[T any] struct{ Body T }

func ok[T any](v T) (*body[T], error) { return &body[T]{Body: v}, nil }

// wsUpgrade marks a WebSocket route (chi only; WebSockets are not in OpenAPI, as in FastAPI).
func (s *Server) ws(path string, h http.HandlerFunc) { s.Router.Get(path, h) }

func chiParam(r *http.Request, key string) string { return chi.URLParam(r, key) }

func jobsGet(key string) *jobs.Job { return jobs.Get(key) }

// projectPath is the path parameter most routes take.
type projectPath struct {
	ProjectName string `path:"project_name"`
}

func ptr[T any](v T) *T { return &v }

// requireProjectRaw is requireProject for raw handlers.
func (s *Server) authProjectRaw(r *http.Request, name string) error {
	_, err := s.requireProject(r.Context(), name)
	return err
}

// nonNilStrings makes a nil list encode as [].
func nonNilStrings(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}
