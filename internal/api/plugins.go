package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/plugin"
	"github.com/aafanasev-dev/freeholdy/internal/services/scan"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
	"github.com/aafanasev-dev/freeholdy/internal/ws"
)

// app/routers/plugins.py

var pluginsTag = []string{"plugins"}

func (s *Server) registerPlugins() {
	reg(s, http.MethodGet, "/plugins/", "list_plugins_plugins__get", "List Plugins", pluginsTag, s.listPlugins)
	reg(s, http.MethodPost, "/plugins/{plugin_name}/add", "add_plugin_plugins__plugin_name__add_post",
		"Create a project from a plugin, then build + run its container (async)", pluginsTag, s.addPlugin)
	s.ws("/plugins/{plugin_name}/install/{project_name}", s.installSession)
}

type pluginOut struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	About         string `json:"about"`
	DeployMode    string `json:"deploy_mode"`
	ContainerPort *int   `json:"container_port"`
	HasInstall    bool   `json:"has_install"`
	Interactive   bool   `json:"interactive"`
	Type          string `json:"type"`
}

func (s *Server) listPlugins(ctx context.Context, _ *struct{}) (*body[[]pluginOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	out := []pluginOut{}
	for _, p := range plugin.List() {
		out = append(out, pluginOut{p.Name, p.Description, p.About, p.DeployMode, p.ContainerPort, p.HasInstall, p.Interactive, p.Type})
	}
	return ok(out)
}

func pluginSlug(p *plugin.Plugin) string { return filepath.Base(p.Dir) }

func installWSPath(p *plugin.Plugin, project string) string {
	return fmt.Sprintf("/plugins/%s/install/%s", pluginSlug(p), project)
}

type addPluginIn struct {
	PluginName string `path:"plugin_name"`
	Body       struct {
		ProjectName string `json:"project_name" required:"true"`
		Node        string `json:"node" doc:"Install on this node instead of the main machine."`
	}
}

func (s *Server) addPlugin(ctx context.Context, in *addPluginIn) (*created[PluginAddResponse], error) {
	if err := validate.Slug(in.Body.ProjectName); err != nil {
		return nil, Field422("project_name", err.Error())
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	pl := plugin.Get(in.PluginName)
	if pl == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Plugin '%s' not found", in.PluginName))
	}
	nodeID, err := core.ResolveNode(in.Body.Node)
	if err != nil {
		return nil, err
	}
	if nodeID != nil && pl.Type == "system" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Plugin '%s' is part of freeholdy itself and runs on the main machine", pl.Name))
	}
	var out PluginAddResponse
	if pl.DeployMode == "compose" {
		out, err = s.addComposePlugin(pl, in.Body.ProjectName, nodeID)
	} else {
		out, err = s.addDockerfilePlugin(pl, in.Body.ProjectName, nodeID)
	}
	if err != nil {
		return nil, err
	}
	return &created[PluginAddResponse]{Status: http.StatusCreated, Body: out}, nil
}

func (s *Server) waitingInteractive(pl *plugin.Plugin, p *models.Project) PluginAddResponse {
	wsPath := installWSPath(pl, p.Name)
	op := "install"
	return PluginAddResponse{Status: "ok",
		Message: fmt.Sprintf("Project '%s' created from plugin '%s' — interactive install pending", p.Name, pl.Name),
		Project: s.projectResponse(p),
		Job: JobStatus{Status: "waiting_interactive", Operation: &op,
			Message: fmt.Sprintf("install.sh is interactive — connect WebSocket %s to run it", wsPath)},
		WSPath: &wsPath}
}

func (s *Server) assertNewProject(name string) error {
	p, err := models.GetProject(s.DB, name)
	if err != nil {
		return err
	}
	if p != nil {
		return Err(http.StatusConflict, fmt.Sprintf("Project '%s' already exists", name))
	}
	return nil
}

func resolvePrefix(pl *plugin.Plugin, project string) *string { return pl.ResolveDomainPrefix(project) }

func (s *Server) createDockerfileProject(pl *plugin.Plugin, name string, nodeID *int64) (*models.Project, error) {
	if err := s.assertNewProject(name); err != nil {
		return nil, err
	}
	p := models.NewProject(name)
	p.NodeID = nodeID
	p.Type = pl.Type
	p.DisplayOrder = core.NextDisplayOrder()
	p.Source = ptr("plugin")
	if err := p.Insert(s.DB); err != nil {
		return nil, err
	}
	undo := func() { models.DeleteProject(s.DB, p.ID) }
	if err := core.ProvisionDockerfile(p, pl.ContainerPort, resolvePrefix(pl, name)); err != nil {
		undo()
		return nil, err
	}
	path, err := plugin.StageDockerfile(pl, compose.ProjectDir(name))
	if err != nil {
		return nil, err
	}
	p.DockerfilePath = &path
	if data, err := os.ReadFile(path); err == nil && scan.UsesWebsocket(string(data)) {
		core.ApplyWebsocket(p, true)
	}
	return p, p.Save(s.DB)
}

func (s *Server) addDockerfilePlugin(pl *plugin.Plugin, name string, nodeID *int64) (PluginAddResponse, error) {
	p, err := s.createDockerfileProject(pl, name, nodeID)
	if err != nil {
		return PluginAddResponse{}, err
	}
	if pl.Interactive {
		return s.waitingInteractive(pl, p), nil
	}
	key, err := core.BluegreenDeploy(p.ID, pl.Install, pl.Dir, "")
	if err != nil {
		return PluginAddResponse{}, err
	}
	wsPath := installWSPath(pl, name)
	return PluginAddResponse{Status: "ok",
		Message: fmt.Sprintf("Project '%s' created from plugin '%s'", name, pl.Name),
		Project: s.projectResponse(p),
		Job:     jobStatus(key, fmt.Sprintf("Provisioning '%s' from plugin '%s' — poll /projects/%s/status", name, pl.Name, name)),
		WSPath:  &wsPath}, nil
}

func absPath(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

// installEnv is the environment of a compose plugin's install.sh (both phases).
func installEnv(pl *plugin.Plugin, project, projectDir string) []string {
	return append(os.Environ(),
		"PLUGIN_DIR="+pl.Dir,
		"PROJECT_DIR="+projectDir,
		"PROJECT_NAME="+project,
		"PROJECTS_DIR="+absPath(config.S.ProjectsDir),
		"DOCKERFILES_DIR="+absPath(config.S.DockerfilesDir),
		"BASE_DOMAIN="+config.S.BaseDomain(),
		"FREEHOLDY_PORT="+strconv.Itoa(config.S.Port),
		"DATA_DIR="+absPath(config.S.DataDir),
		"PORT_RANGE_START="+strconv.Itoa(config.S.PortRangeStart),
		"PORT_RANGE_END="+strconv.Itoa(config.S.PortRangeEnd),
		"NGINX_STREAMS_DIR="+config.S.NginxStreamsDir,
		"STREAM_SNI_PORT="+strconv.Itoa(config.S.StreamSNIPort),
	)
}

func (s *Server) stageComposePlugin(pl *plugin.Plugin, name string, nodeID *int64) (*models.Project, string, error) {
	if err := s.assertNewProject(name); err != nil {
		return nil, "", err
	}
	p := models.NewProject(name)
	p.NodeID = nodeID
	p.Type = pl.Type
	p.DeployMode = "compose"
	p.DisplayOrder = core.NextDisplayOrder()
	p.Source = ptr("plugin")
	if err := p.Insert(s.DB); err != nil {
		return nil, "", err
	}
	dir := core.AbsProjectDir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	seed := fmt.Sprintf("PROJECTS_DIR=%s\nDOCKERFILES_DIR=%s\n", absPath(config.S.ProjectsDir), absPath(config.S.DockerfilesDir))
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(seed), 0o644); err != nil {
		return nil, "", err
	}
	if _, err := plugin.StageCompose(pl, dir); err != nil {
		return nil, "", err
	}
	return p, dir, nil
}

// runInstallPhase runs a plugin install.sh phase on the project's host, synchronously.
// On a node the project's files are mirrored there first and what install.sh generated
// (.env, secrets) is brought back afterwards, so the main server's copy stays the truth.
func runInstallPhase(name, script, dir string, env []string, phase string) {
	h := core.SyncedHost(name)
	proc, err := h.Start(host.StartCmd{Argv: []string{"bash", script, phase}, Dir: dir, Env: env, Stdout: os.Stdout, Stderr: os.Stderr})
	if err == nil {
		proc.Wait()
	}
	core.PullProject(name)
}

// finishComposePlugin: provision nginx/SSL per exposed service, deploy, and run the post
// phase in the background. Returns the job key.
func (s *Server) finishComposePlugin(pl *plugin.Plugin, p *models.Project, dir string, env []string, script string) (string, error) {
	text, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		return "", err
	}
	services, err := core.ProvisionCompose(p, string(text), resolvePrefix(pl, p.Name))
	if err != nil {
		return "", err
	}
	p.Reload(s.DB)
	for _, svc := range services {
		if svc.Exposed && svc.LocalPort != nil {
			env = append(env, fmt.Sprintf("SERVICE_%s_LOCAL_PORT=%d", strings.ToUpper(svc.Name), *svc.LocalPort))
		}
	}
	key, err := core.LaunchDeploy(p, "")
	if err != nil {
		return "", err
	}
	if script != "" && fileExistsAPI(script) {
		go runInstallPhase(p.Name, script, dir, env, "post")
	}
	return key, nil
}

func (s *Server) addComposePlugin(pl *plugin.Plugin, name string, nodeID *int64) (PluginAddResponse, error) {
	p, dir, err := s.stageComposePlugin(pl, name, nodeID)
	if err != nil {
		return PluginAddResponse{}, err
	}
	if pl.Interactive {
		return s.waitingInteractive(pl, p), nil
	}
	env := installEnv(pl, name, dir)
	script := ""
	if pl.HasInstall {
		script = filepath.Join(dir, "install.sh")
		if fileExistsAPI(script) {
			runInstallPhase(p.Name, script, dir, env, "pre")
		}
	}
	key, err := s.finishComposePlugin(pl, p, dir, env, script)
	if err != nil {
		return PluginAddResponse{}, err
	}
	wsPath := installWSPath(pl, name)
	return PluginAddResponse{Status: "ok",
		Message: fmt.Sprintf("Project '%s' created from plugin '%s'", name, pl.Name),
		Project: s.projectResponse(p),
		Job:     jobStatus(key, fmt.Sprintf("Provisioning '%s' from plugin '%s' — poll /projects/%s/compose/status", name, pl.Name, name)),
		WSPath:  &wsPath}, nil
}

// installSession: WS /plugins/{plugin}/install/{project} — tails a non-interactive install,
// or drives an interactive install.sh on a pty and then streams the build it launches.
func (s *Server) installSession(w http.ResponseWriter, r *http.Request) {
	pluginName, name := chiParam(r, "plugin_name"), chiParam(r, "project_name")
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	if !ws.Authenticate(c, s.DB, "") {
		return
	}
	pl := plugin.Get(pluginName)
	if pl == nil {
		c.Reject(4404, fmt.Sprintf("plugin '%s' not found", pluginName))
		return
	}
	p, _ := models.GetProject(s.DB, name)
	if p == nil {
		c.Reject(4404, fmt.Sprintf("project '%s' not found — POST /plugins/%s/add first", name, pluginName))
		return
	}
	dir := core.AbsProjectDir(name)
	isCompose := pl.DeployMode == "compose"
	key := core.DeployJobKey(name)
	if isCompose {
		key = core.ComposeJobKey(name)
	}
	existing := jobs.Get(key)
	if existing != nil && existing.Status() == jobs.Running {
		streamToExit(c, key)
		return
	}
	if !pl.Interactive {
		if existing == nil {
			c.Reject(4404, fmt.Sprintf("no install job for '%s' — POST /plugins/%s/add first", name, pluginName))
			return
		}
		streamToExit(c, key)
		return
	}
	var argv, env []string
	if isCompose {
		script := filepath.Join(dir, "install.sh")
		if !fileExistsAPI(script) {
			c.Reject(4404, fmt.Sprintf("no staged install.sh — POST /plugins/%s/add first", pluginName))
			return
		}
		services, _ := models.ListServices(s.DB, p.ID)
		if len(services) > 0 {
			c.Reject(4409, "project is already provisioned")
			return
		}
		argv, env = []string{"bash", script, "pre"}, installEnv(pl, name, dir)
	} else {
		argv = []string{"bash", pl.Install}
		env = append(os.Environ(), "PLUGIN_DIR="+pl.Dir, "PROJECT_DIR="+dir)
	}
	if !ws.TryAcquire(key) {
		c.Reject(4409, "an install session is already in progress")
		return
	}
	defer ws.Release(key)
	c.Send("ready")
	code, err := ws.RunSession(c, core.SyncedHost(name), argv, dir, env, key, "install", false)
	core.PullProject(name)
	if err != nil {
		c.Reject(1011, err.Error())
		return
	}
	if code == nil {
		return
	}
	if *code != 0 {
		c.Send("exit", "code", *code)
		c.Close(1000, "")
		return
	}
	if isCompose {
		c.Send("stdout", "data", "\n── install.sh done — provisioning nginx/SSL and starting compose ──\n")
		p, _ = models.GetProject(s.DB, name)
		if _, err := s.finishComposePlugin(pl, p, dir, installEnv(pl, name, dir), filepath.Join(dir, "install.sh")); err != nil {
			c.Send("stdout", "data", "\nprovisioning failed: "+apierr.Detail(err)+"\n")
			c.Send("exit", "code", 1)
			c.Close(1000, "")
			return
		}
	} else if _, err := core.BluegreenDeploy(p.ID, "", pl.Dir, ""); err != nil {
		c.Send("stdout", "data", "\nprovisioning failed: "+err.Error()+"\n")
		c.Send("exit", "code", 1)
		c.Close(1000, "")
		return
	}
	code = ws.StreamJob(c, key)
	if code == nil {
		return
	}
	c.Send("exit", "code", *code)
	c.Close(1000, "")
}

func fileExistsAPI(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isDirAPI(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
