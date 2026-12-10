package api

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
	"github.com/aafanasev-dev/freeholdy/internal/ws"
)

// app/routers/container.py (dockerfile lifecycle) and app/routers/compose.py.

var (
	containerTag = []string{"container"}
	composeTag   = []string{"compose"}
	domainLabel  = `[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?`
	fqdnRE       = regexp.MustCompile(`^` + domainLabel + `(?:\.` + domainLabel + `)+$`)
)

// ValidateCustomDomain is schemas.validate_custom_domain: normalized, or an error message.
func ValidateCustomDomain(v string) (string, string) {
	v = strings.TrimRight(strings.ToLower(strings.TrimSpace(v)), ".")
	if len(v) > 253 || !fqdnRE.MatchString(v) {
		return "", "custom_domain must be a valid fully-qualified domain (e.g. app.acme.com)"
	}
	return v, ""
}

type setDomainBody struct {
	CustomDomain *string `json:"custom_domain"`
}

// normalize applies SetDomainRequest's validator: blank → nil.
func (b *setDomainBody) normalize() error {
	if b.CustomDomain == nil || strings.TrimSpace(*b.CustomDomain) == "" {
		b.CustomDomain = nil
		return nil
	}
	v, msg := ValidateCustomDomain(*b.CustomDomain)
	if msg != "" {
		return Field422("custom_domain", msg)
	}
	b.CustomDomain = &v
	return nil
}

func (s *Server) registerLifecycle() {
	reg(s, http.MethodPost, "/projects/{project_name}/stop", "stop_container_projects__project_name__stop_post",
		"Stop the project's container — poll /status", containerTag, s.stopContainer)
	reg(s, http.MethodGet, "/projects/{project_name}/status", "get_docker_status_projects__project_name__status_get",
		"Status + logs of the last docker operation for the project", containerTag, s.dockerStatus)
	reg(s, http.MethodPost, "/projects/{project_name}/abort", "abort_docker_job_projects__project_name__abort_post",
		"Abort the currently running docker operation for the project", containerTag, s.abortDockerJob)
	reg(s, http.MethodPost, "/projects/{project_name}/ssl", "issue_ssl_projects__project_name__ssl_post",
		"(Re)issue the Let's Encrypt SSL certificate for the project", containerTag, s.issueSSL)
	reg(s, http.MethodPost, "/projects/{project_name}/domain", "set_domain_projects__project_name__domain_post",
		"Set or clear the project's custom domain (re-runs nginx + certbot)", containerTag, s.setDomain)
	s.ws("/projects/{project_name}/exec", s.execSession)

	reg(s, http.MethodPost, "/projects/{project_name}/services/{service_name}/domain",
		"set_service_domain_projects__project_name__services__service_name__domain_post",
		"Set or clear a compose service's custom domain (re-runs nginx + certbot)", composeTag, s.setServiceDomain)
	s.ws("/projects/{project_name}/services/{service_name}/exec", s.serviceExecSession)
	reg(s, http.MethodPost, "/projects/{project_name}/compose/down", "compose_down_projects__project_name__compose_down_post",
		"docker compose down — returns immediately, poll /compose/status", composeTag, s.composeDown)
	reg(s, http.MethodGet, "/projects/{project_name}/compose/status", "compose_status_projects__project_name__compose_status_get",
		"Status + logs of the last docker compose operation", composeTag, s.composeStatus)
	reg(s, http.MethodPost, "/projects/{project_name}/compose/abort", "compose_abort_projects__project_name__compose_abort_post",
		"Abort the currently running docker compose operation", composeTag, s.composeAbort)
}

func (s *Server) dockerfileProject(name string) (*models.Project, error) {
	p, err := s.getProject(name)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "dockerfile" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Project '%s' is a compose project — use the /compose endpoints", name))
	}
	return p, nil
}

func (s *Server) composeProject(name string) (*models.Project, error) {
	p, err := s.getProject(name)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Project '%s' is not a compose project (deploy_mode=%s)", name, p.DeployMode))
	}
	return p, nil
}

// launchedJob is the routers' _job_response: "No job found" when nothing registered.
func launchedJob(key, message string) JobStatus {
	if jobs.Get(key) == nil {
		return JobStatus{Status: "no_job", Message: "No job found"}
	}
	return jobStatus(key, message)
}

func lastOpStatus(key, none string) JobStatus {
	job := jobs.Get(key)
	if job == nil {
		return JobStatus{Status: "no_job", Message: none}
	}
	return jobStatus(key, "Last operation: "+job.Operation)
}

func abortJob(key string) (JobStatus, error) {
	okAbort, msg := jobs.Abort(key)
	if !okAbort {
		return JobStatus{}, Err(http.StatusBadRequest, msg)
	}
	out := JobStatus{Status: "aborted", Message: msg, Logs: jobs.Logs(key)}
	if job := jobs.Get(key); job != nil {
		op := job.Operation
		out.Operation = &op
		out.ExitCode = job.ExitCode()
	}
	return out, nil
}

func (s *Server) stopContainer(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.dockerfileProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	key := core.DeployJobKey(p.Name)
	docker.StopContainer(core.HostFor(p), models.Deref(p.ContainerName), key)
	return ok(launchedJob(key, fmt.Sprintf("Stop issued for '%s' — poll /status", models.Deref(p.ContainerName))))
}

func (s *Server) dockerStatus(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.dockerfileProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	return ok(lastOpStatus(core.DeployJobKey(p.Name), "No docker operation has been run for this project yet"))
}

func (s *Server) abortDockerJob(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.dockerfileProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	out, err := abortJob(core.DeployJobKey(p.Name))
	if err != nil {
		return nil, err
	}
	return ok(out)
}

func rejectHeadless(p *models.Project) error {
	if p.LocalPort == nil {
		return Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' is headless (its Dockerfile EXPOSEs no port) — it has no public endpoint. Add an EXPOSE and redeploy to serve it.", p.Name))
	}
	return nil
}

type sslOut struct {
	Status     string `json:"status"`
	Message    string `json:"message"`
	SSLEnabled bool   `json:"ssl_enabled"`
}

func (s *Server) issueSSL(ctx context.Context, in *projectPath) (*body[sslOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.dockerfileProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if err := rejectHeadless(p); err != nil {
		return nil, err
	}
	success, msg := nginx.EnsureCert(p.EffectiveDomain())
	status := "error"
	if success {
		status = "ok"
		p.SSLEnabled = true
		if err := p.Save(s.DB); err != nil {
			return nil, err
		}
		nginx.WriteSSLConfig(p.Name, []nginx.Endpoint{{Upstream: core.HostFor(p).BindIP(), Subdomain: p.EffectiveDomain(), LocalPort: *p.LocalPort, Websocket: p.Websocket}})
	}
	return ok(sslOut{status, msg, p.SSLEnabled})
}

type setDomainIn struct {
	ProjectName string `path:"project_name"`
	Body        setDomainBody
}

func (s *Server) setDomain(ctx context.Context, in *setDomainIn) (*body[ProjectResponse], error) {
	if err := in.Body.normalize(); err != nil {
		return nil, err
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.dockerfileProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if err := rejectHeadless(p); err != nil {
		return nil, err
	}
	if models.Deref(p.Subdomain) == "" || p.LocalPort == nil || *p.LocalPort == 0 {
		return nil, Err(http.StatusBadRequest, "Project is not provisioned yet — upload a Dockerfile first")
	}
	if in.Body.CustomDomain != nil {
		if err := core.AssertDomainAvailable(*in.Body.CustomDomain, p.ID, 0); err != nil {
			return nil, err
		}
	}
	p.CustomDomain = in.Body.CustomDomain
	if err := p.Save(s.DB); err != nil {
		return nil, err
	}
	if _, _, err := core.ReapplyNginx(p); err != nil {
		return nil, err
	}
	p.Reload(s.DB)
	return ok(s.projectResponse(p))
}

func (s *Server) execSession(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	if !ws.Authenticate(c, s.DB, "") {
		return
	}
	p, _ := models.GetProject(s.DB, name)
	if p == nil || p.DeployMode != "dockerfile" {
		c.Reject(4404, fmt.Sprintf("no dockerfile project '%s'", name))
		return
	}
	ws.RunExecSession(c, core.HostFor(p), models.Deref(p.ContainerName), core.AbsProjectDir(name), "exec:"+name, r.URL.Query().Get("cmd"))
}

// ── compose ─────────────────────────────────────────────────────────────────────

type servicePath struct {
	ProjectName string `path:"project_name"`
	ServiceName string `path:"service_name"`
}

type setServiceDomainIn struct {
	ProjectName string `path:"project_name"`
	ServiceName string `path:"service_name"`
	Body        setDomainBody
}

func findService(p *models.Project, db models.Querier, name string) (*models.ComposeService, error) {
	services, err := models.ListServices(db, p.ID)
	if err != nil {
		return nil, err
	}
	for _, svc := range services {
		if svc.Name == name {
			return svc, nil
		}
	}
	return nil, nil
}

func (s *Server) setServiceDomain(ctx context.Context, in *setServiceDomainIn) (*body[ProjectResponse], error) {
	if err := in.Body.normalize(); err != nil {
		return nil, err
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.composeProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	target, err := findService(p, s.DB, in.ServiceName)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Service '%s' not found in project '%s'", in.ServiceName, in.ProjectName))
	}
	if !target.Exposed {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Service '%s' publishes no TCP port — it has no nginx endpoint to attach a domain to", in.ServiceName))
	}
	if in.Body.CustomDomain != nil {
		if err := core.AssertDomainAvailable(*in.Body.CustomDomain, 0, target.ID); err != nil {
			return nil, err
		}
	}
	target.CustomDomain = in.Body.CustomDomain
	if err := target.Save(s.DB); err != nil {
		return nil, err
	}
	if _, _, err := core.ReapplyNginx(p); err != nil {
		return nil, err
	}
	p.Reload(s.DB)
	return ok(s.projectResponse(p))
}

func (s *Server) serviceExecSession(w http.ResponseWriter, r *http.Request) {
	name, svc := chiParam(r, "project_name"), chiParam(r, "service_name")
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	if !ws.Authenticate(c, s.DB, "") {
		return
	}
	p, _ := models.GetProject(s.DB, name)
	if p == nil || p.DeployMode != "compose" {
		c.Reject(4404, fmt.Sprintf("no compose project '%s'", name))
		return
	}
	target, _ := findService(p, s.DB, svc)
	if target == nil {
		c.Reject(4404, fmt.Sprintf("service '%s' not found in '%s'", svc, name))
		return
	}
	ws.RunExecSession(c, core.HostOf(name), target.ContainerName, core.AbsProjectDir(name), fmt.Sprintf("exec:%s:%s", name, svc), r.URL.Query().Get("cmd"))
}

func (s *Server) composeDown(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.composeProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if !fileExistsAPI(compose.OverrideFilePath(p.Name)) {
		return nil, Err(http.StatusBadRequest, "No docker-compose.yml uploaded yet")
	}
	key := core.ComposeJobKey(p.Name)
	docker.ComposeDown(core.HostFor(p), p.Name, core.AbsProjectDir(p.Name), key, env.ProjectEnvFile(s.DB, p))
	return ok(launchedJob(key, "compose down started — poll /compose/status"))
}

func (s *Server) composeStatus(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	if _, err := s.composeProject(in.ProjectName); err != nil {
		return nil, err
	}
	return ok(lastOpStatus(core.ComposeJobKey(in.ProjectName), "No compose operation has been run yet"))
}

func (s *Server) composeAbort(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	if _, err := s.composeProject(in.ProjectName); err != nil {
		return nil, err
	}
	out, err := abortJob(core.ComposeJobKey(in.ProjectName))
	if err != nil {
		return nil, err
	}
	return ok(out)
}
