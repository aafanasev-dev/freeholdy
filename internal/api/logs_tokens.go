package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
)

// app/routers/logs.py and app/routers/tokens.py.

var (
	logsTag   = []string{"logs"}
	tokensTag = []string{"tokens"}
)

func (s *Server) registerLogsTokens() {
	reg(s, http.MethodGet, "/projects/{project_name}/logs", "get_logs_projects__project_name__logs_get",
		"Last N lines the project's container printed (compose: the whole stack)", logsTag, s.getLogs)
	reg(s, http.MethodGet, "/projects/{project_name}/services/{service_name}/logs",
		"get_service_logs_projects__project_name__services__service_name__logs_get",
		"Last N lines one compose service's container printed", logsTag, s.getServiceLogs)

	reg(s, http.MethodPost, "/tokens", "create_token_tokens_post", "Mint an API token (admin only)", tokensTag, s.createToken)
	reg(s, http.MethodGet, "/tokens", "list_tokens_tokens_get", "List tokens (admin only)", tokensTag, s.listTokens)
	reg(s, http.MethodGet, "/tokens/me", "whoami_tokens_me_get", "The calling token's own role and scope", tokensTag, s.whoami)
	reg(s, http.MethodPut, "/tokens/{token_id}/projects", "set_token_projects_tokens__token_id__projects_put",
		"Replace a guest token's project scope (admin only)", tokensTag, s.setTokenProjects)
	reg(s, http.MethodDelete, "/tokens/{token_id}", "revoke_token_tokens__token_id__delete",
		"Revoke a token (admin only)", tokensTag, s.revokeToken)
}

// ── logs ────────────────────────────────────────────────────────────────────────

type logsOut struct {
	Project   string  `json:"project"`
	Service   *string `json:"service"`
	Container *string `json:"container"`
	Tail      int     `json:"tail"`
	Lines     int     `json:"lines"`
	Content   string  `json:"content"`
	Status    string  `json:"status"`
	Message   string  `json:"message"`
}

type logsIn struct {
	ProjectName string `path:"project_name"`
	Tail        int    `query:"tail" default:"200" minimum:"1" maximum:"10000" doc:"How many trailing lines to return."`
}

type serviceLogsIn struct {
	ProjectName string `path:"project_name"`
	ServiceName string `path:"service_name"`
	Tail        int    `query:"tail" default:"200" minimum:"1" maximum:"10000" doc:"How many trailing lines to return."`
}

func (s *Server) deployedProject(name string) (*models.Project, error) {
	p, err := s.getProject(name)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "dockerfile" && p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' is not deployed yet (deploy_mode=%s) — there is no container to read logs from", name, p.DeployMode))
	}
	return p, nil
}

func logsResponse(project string, service, container *string, tail int, success bool, output string) (*body[logsOut], error) {
	if !success {
		if output == "not_found" {
			return nil, Err(http.StatusNotFound, fmt.Sprintf("Container '%s' not found — the project may not be running", models.Deref(container)))
		}
		return nil, Err(http.StatusInternalServerError, "docker logs failed: "+output)
	}
	return ok(logsOut{Project: project, Service: service, Container: container, Tail: tail,
		Lines: len(pyfmt.Splitlines(output)), Content: output, Status: "ok"})
}

func (s *Server) getLogs(ctx context.Context, in *logsIn) (*body[logsOut], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.deployedProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if p.DeployMode == "compose" {
		success, out := docker.ComposeLogs(core.HostFor(p), p.Name, compose.ProjectDir(p.Name), in.Tail, env.ProjectEnvFile(s.DB, p))
		return logsResponse(p.Name, nil, nil, in.Tail, success, out)
	}
	success, out := docker.ContainerLogs(core.HostFor(p), models.Deref(p.ContainerName), in.Tail)
	return logsResponse(p.Name, nil, p.ContainerName, in.Tail, success, out)
}

func (s *Server) getServiceLogs(ctx context.Context, in *serviceLogsIn) (*body[logsOut], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.deployedProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' is not a compose project (deploy_mode=%s) — use /projects/%s/logs instead", p.Name, p.DeployMode, p.Name))
	}
	svc, err := findService(p, s.DB, in.ServiceName)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Service '%s' not found in project '%s'", in.ServiceName, p.Name))
	}
	success, out := docker.ContainerLogs(core.HostFor(p), svc.ContainerName, in.Tail)
	return logsResponse(p.Name, &svc.Name, &svc.ContainerName, in.Tail, success, out)
}

// ── tokens ──────────────────────────────────────────────────────────────────────

type tokenOut struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	Projects  []string `json:"projects"`
	Active    bool     `json:"active"`
	CreatedAt *db.Time `json:"created_at"`
}

type tokenCreateOut struct {
	tokenOut
	Token string `json:"token"`
}

func tokenResponse(t *models.Token) tokenOut {
	projects := append([]string{}, t.Projects...)
	sort.Strings(projects)
	out := tokenOut{ID: t.ID, Name: t.Name, Role: t.Role, Projects: projects, Active: t.Active}
	if t.CreatedAt.Valid() {
		c := t.CreatedAt
		out.CreatedAt = &c
	}
	return out
}

// validateProjectList is schemas.validate_project_list: slugs, de-duplicated in order.
func validateProjectList(names []string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range names {
		if err := validate.Slug(n); err != nil {
			return nil, Field422("projects", err.Error())
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *Server) resolveProjects(names []string) ([]int64, error) {
	var ids []int64
	for _, n := range names {
		id, err := models.ProjectIDByName(s.DB, n)
		if err != nil {
			return nil, err
		}
		if id == 0 {
			return nil, Err(http.StatusNotFound, fmt.Sprintf("Project '%s' not found — deploy it first, then scope a guest token to it", n))
		}
		ids = append(ids, id)
	}
	return ids, nil
}

type createTokenIn struct {
	Body struct {
		Name     string   `json:"name" required:"true"`
		Role     string   `json:"role" enum:"admin,guest,node" default:"admin"`
		Projects []string `json:"projects"`
	}
}

type created[T any] struct {
	Status int
	Body   T
}

func (s *Server) createToken(ctx context.Context, in *createTokenIn) (*created[tokenCreateOut], error) {
	b := &in.Body
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" {
		return nil, Field422("name", "name must not be empty")
	}
	if b.Role == "" {
		b.Role = models.RoleAdmin
	}
	projects, err := validateProjectList(b.Projects)
	if err != nil {
		return nil, err
	}
	if b.Role == models.RoleGuest && len(projects) == 0 {
		return nil, Body422("a guest token must name at least one project to scope it to")
	}
	if b.Role == models.RoleAdmin && len(projects) > 0 {
		return nil, Body422("an admin token cannot be scoped to projects")
	}
	if b.Role == models.RoleNode && len(projects) > 0 {
		return nil, Body422("a node token cannot be scoped to projects")
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	ids, err := s.resolveProjects(projects)
	if err != nil {
		return nil, err
	}
	plain, err := models.NewTokenSecret()
	if err != nil {
		return nil, err
	}
	var id int64
	if err := models.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		id, err = models.CreateToken(tx, b.Name, models.HashToken(plain), b.Role, ids)
		return err
	}); err != nil {
		return nil, err
	}
	t, err := models.GetToken(s.DB, id)
	if err != nil {
		return nil, err
	}
	return &created[tokenCreateOut]{Status: http.StatusCreated, Body: tokenCreateOut{tokenResponse(t), plain}}, nil
}

func (s *Server) listTokens(ctx context.Context, _ *struct{}) (*body[[]tokenOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	tokens, err := models.ListTokens(s.DB)
	if err != nil {
		return nil, err
	}
	out := []tokenOut{}
	for _, t := range tokens {
		out = append(out, tokenResponse(t))
	}
	return ok(out)
}

func (s *Server) whoami(ctx context.Context, _ *struct{}) (*body[tokenOut], error) {
	t, err := s.requireToken(ctx)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return ok(tokenOut{ID: 0, Name: "debug", Role: models.RoleAdmin, Projects: []string{}, Active: true})
	}
	return ok(tokenResponse(t))
}

type tokenIDPath struct {
	TokenID int64 `path:"token_id"`
}

type setTokenProjectsIn struct {
	TokenID int64 `path:"token_id"`
	Body    struct {
		Projects []string `json:"projects"`
	}
}

func (s *Server) loadToken(id int64) (*models.Token, error) {
	t, err := models.GetToken(s.DB, id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Token %d not found", id))
	}
	return t, nil
}

func (s *Server) setTokenProjects(ctx context.Context, in *setTokenProjectsIn) (*body[tokenOut], error) {
	projects, err := validateProjectList(in.Body.Projects)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	t, err := s.loadToken(in.TokenID)
	if err != nil {
		return nil, err
	}
	if t.Role != models.RoleGuest {
		return nil, Err(http.StatusBadRequest, "Only guest tokens carry a project scope — an admin token already reaches every project")
	}
	ids, err := s.resolveProjects(projects)
	if err != nil {
		return nil, err
	}
	if err := models.InTx(ctx, s.DB, func(tx *sql.Tx) error { return models.SetTokenProjects(tx, t.ID, ids) }); err != nil {
		return nil, err
	}
	if t, err = s.loadToken(in.TokenID); err != nil {
		return nil, err
	}
	return ok(tokenResponse(t))
}

func (s *Server) revokeToken(ctx context.Context, in *tokenIDPath) (*body[tokenOut], error) {
	caller, err := s.requireAdmin(ctx)
	if err != nil {
		return nil, err
	}
	t, err := s.loadToken(in.TokenID)
	if err != nil {
		return nil, err
	}
	if caller != nil && caller.ID == t.ID {
		return nil, Err(http.StatusBadRequest, "Cannot revoke the token you are authenticating with")
	}
	if err := models.RevokeToken(s.DB, t.ID); err != nil {
		return nil, err
	}
	if t, err = s.loadToken(in.TokenID); err != nil {
		return nil, err
	}
	return ok(tokenResponse(t))
}

var _ = core.DeployJobKey
