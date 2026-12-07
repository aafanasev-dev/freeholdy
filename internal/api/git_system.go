package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
)

// app/routers/git.py and app/routers/system.py.

var (
	gitTag    = []string{"git"}
	systemTag = []string{"system"}

	gitHTTPS = regexp.MustCompile(`^https?://\S+$`)
	gitSSH   = regexp.MustCompile(`^ssh://\S+$`)
	gitSCP   = regexp.MustCompile(`^[^\s/@]+@[^\s/:]+:\S+$`)
)

func (s *Server) registerGitSystem() {
	reg(s, http.MethodPost, "/git/add", "add_git_project_git_add_post",
		"Create a project from a git repo: clone, auto-detect, build + run (async)", gitTag, s.addGitProject)
	reg(s, http.MethodGet, "/git/key", "get_git_key_git_key_get",
		"Get the server's GitHub SSH public key (creates one on first use)", gitTag, s.getGitKey)
	s.ws("/git/deploy/{project_name}", func(w http.ResponseWriter, r *http.Request) {
		s.deployStreamSession(w, r, chiParam(r, "project_name"))
	})

	reg(s, http.MethodGet, "/system/domain", "get_domain_system_domain_get",
		"Current base domain and the last base-domain change job", systemTag, s.getDomain)
	reg(s, http.MethodPost, "/system/domain", "change_domain_system_domain_post",
		"Move the server to a new base domain (background job)", systemTag, s.changeDomain)
	reg(s, http.MethodGet, "/system/domain/status", "domain_status_system_domain_status_get",
		"Progress of the running (or last) base-domain change", systemTag, s.domainStatus)

	reg(s, http.MethodGet, "/system/update", "get_update_system_update_get",
		"Newer versions in git, and the state of the running (or last) self-update (admin only)", systemTag, s.getUpdate)
	reg(s, http.MethodPost, "/system/update", "start_update_system_update_post",
		"Update this server to a newer version with update.sh (admin only)", systemTag, s.startUpdate)
}

// ── self-update ─────────────────────────────────────────────────────────────────

type getUpdateIn struct {
	Refresh bool `query:"refresh" doc:"Fetch from origin now (waits up to 20 s) instead of answering from the last fetch"`
}

func (s *Server) getUpdate(ctx context.Context, in *getUpdateIn) (*body[core.UpdateInfo], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return ok(core.GetUpdateInfo(in.Refresh))
}

type startUpdateIn struct {
	Body struct {
		Ref string `json:"ref" required:"true" doc:"main, or the tag GET /system/update offers"`
	}
}

func (s *Server) startUpdate(ctx context.Context, in *startUpdateIn) (*created[core.UpdateInfo], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	info, err := core.StartUpdate(in.Body.Ref)
	if err != nil {
		return nil, err
	}
	return &created[core.UpdateInfo]{Status: http.StatusAccepted, Body: info}, nil
}

// ── git ─────────────────────────────────────────────────────────────────────────

type gitAddIn struct {
	Body struct {
		Name   string  `json:"name" required:"true"`
		GitURL string  `json:"git_url" required:"true"`
		Branch *string `json:"branch"`
		Env    *string `json:"env"`
		Node   string  `json:"node" doc:"Deploy to this node instead of the main machine (a new project only; empty keeps it where it is)."`
	}
}

func (s *Server) addGitProject(ctx context.Context, in *gitAddIn) (*created[PluginAddResponse], error) {
	b := &in.Body
	if err := validate.Slug(b.Name); err != nil {
		return nil, Field422("name", err.Error())
	}
	b.GitURL = strings.TrimSpace(b.GitURL)
	if !(gitHTTPS.MatchString(b.GitURL) || gitSSH.MatchString(b.GitURL) || gitSCP.MatchString(b.GitURL)) {
		return nil, Field422("git_url", "git_url must be an http(s)://, ssh://, or git@host:path clone URL")
	}
	if err := validateEnvField("env", b.Env); err != nil {
		return nil, err
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	name := b.Name
	p, err := models.GetProject(s.DB, name)
	if err != nil {
		return nil, err
	}
	existing := p != nil
	var undo func()
	if existing {
		// A failed clone/provision rolls the env back to what it was (the Python session
		// rollback did the same).
		prev, _ := models.GetEnvFile(s.DB, p.ID, env.ProjectScope)
		undo = func() {
			if prev != nil {
				models.UpsertEnvFile(s.DB, p.ID, env.ProjectScope, prev.Content)
			} else {
				models.DeleteEnvFile(s.DB, p.ID, env.ProjectScope)
			}
		}
	} else {
		p = models.NewProject(name)
		p.DisplayOrder = core.NextDisplayOrder()
		if err := p.Insert(s.DB); err != nil {
			return nil, err
		}
		id := p.ID
		undo = func() { models.DeleteProject(s.DB, id) }
	}
	if err := core.PlaceProject(p, b.Node); err != nil {
		undo()
		return nil, err
	}
	if _, err := core.ApplyDeployEnv(p, b.Env); err != nil {
		undo()
		return nil, err
	}
	key, mode, err := core.DeployFromGit(p, b.GitURL, b.Branch, undo)
	if err != nil {
		return nil, err
	}
	verb, msg := "Cloned and provisioning", fmt.Sprintf("Project '%s' created from git repo", name)
	if existing {
		verb, msg = "Redeploying", fmt.Sprintf("Project '%s' redeployed from git repo", name)
	}
	wsPath := "/git/deploy/" + name
	return &created[PluginAddResponse]{Status: http.StatusCreated, Body: PluginAddResponse{
		Status: "ok", Message: msg, Project: s.projectResponse(p),
		Job:    jobStatus(key, fmt.Sprintf("%s '%s' (%s) — stream %s", verb, name, mode, wsPath)),
		WSPath: &wsPath,
	}}, nil
}

type gitKeyOut struct {
	PublicKey    string `json:"public_key"`
	Created      bool   `json:"created"`
	KeyPath      string `json:"key_path"`
	Instructions string `json:"instructions"`
}

func (s *Server) getGitKey(ctx context.Context, _ *struct{}) (*body[gitKeyOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	pub, createdKey, err := core.GetOrCreateGitHubKey()
	if err != nil {
		return nil, Err(http.StatusInternalServerError, "could not provision git key: "+err.Error())
	}
	return ok(gitKeyOut{pub, createdKey, core.GitHubKeyPath(), core.GitHubInstructions()})
}

// ── system/domain ───────────────────────────────────────────────────────────────

type domainInfoOut struct {
	BaseDomain string          `json:"base_domain"`
	APIDomain  string          `json:"api_domain"`
	UIDomain   string          `json:"ui_domain"`
	Job        *core.DomainJob `json:"job"`
}

func domainInfo() domainInfoOut {
	d := config.S.BaseDomain()
	return domainInfoOut{d, "api." + d, "ui." + d, core.CurrentDomainJob()}
}

func (s *Server) getDomain(ctx context.Context, _ *struct{}) (*body[domainInfoOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return ok(domainInfo())
}

type changeDomainIn struct {
	Body struct {
		Domain                string `json:"domain" required:"true"`
		ReconfigureProjects   *bool  `json:"reconfigure_projects"`
		ReassignCustomDomains bool   `json:"reassign_custom_domains"`
	}
}

func (s *Server) changeDomain(ctx context.Context, in *changeDomainIn) (*created[domainInfoOut], error) {
	domain, msg := ValidateCustomDomain(in.Body.Domain)
	if msg != "" {
		return nil, Field422("domain", msg)
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	reconfigure := true
	if in.Body.ReconfigureProjects != nil {
		reconfigure = *in.Body.ReconfigureProjects
	}
	if _, err := core.StartDomainChange(domain, reconfigure, in.Body.ReassignCustomDomains); err != nil {
		var ve *core.ValueError
		if errors.As(err, &ve) {
			return nil, Err(http.StatusBadRequest, ve.Msg)
		}
		if errors.Is(err, core.ErrDomainBusy) {
			return nil, Err(http.StatusConflict, err.Error())
		}
		return nil, err
	}
	return &created[domainInfoOut]{Status: http.StatusAccepted, Body: domainInfo()}, nil
}

func (s *Server) domainStatus(ctx context.Context, _ *struct{}) (*body[core.DomainJob], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	job := core.CurrentDomainJob()
	if job == nil {
		return nil, Err(http.StatusNotFound, "no base domain change has run since the server started")
	}
	return ok(*job)
}
