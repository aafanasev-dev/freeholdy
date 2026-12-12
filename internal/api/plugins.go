package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	reg(s, http.MethodGet, "/plugins/{plugin_name}/install/{project_name}/questions",
		"install_questions_plugins__plugin_name__install__project_name__questions_get",
		"Install wizard: the questions install.sh asks", pluginsTag, s.installQuestions)
	reg(s, http.MethodPost, "/plugins/{plugin_name}/install/{project_name}/answers",
		"install_answers_plugins__plugin_name__install__project_name__answers_post",
		"Install wizard: check and store the answers for the install run", pluginsTag, s.installAnswers)
	reg(s, http.MethodPost, "/projects/{project_name}/plugin-update",
		"plugin_update_projects__project_name__plugin_update_post",
		"Update a plugin project to the catalog's newer plugin version (re-stage + blue/green redeploy; volumes and env are kept)",
		pluginsTag, s.pluginUpdate)
}

// pluginUpdate: POST /projects/{n}/plugin-update — bring a plugin project to the catalog's
// version. The plugin's files are staged again over the project dir (its .env, secrets and
// everything install.sh generated stay), then the ordinary blue/green deploy runs: the old
// version serves until the new one is up, named volumes carry the data over. install.sh's
// pre/post phases never run again; an optional update.sh migrates what they generated.
func (s *Server) pluginUpdate(ctx context.Context, in *projectPath) (*body[PluginAddResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	st := core.PluginStateOf(p)
	if st == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Project '%s' was not installed from a plugin", p.Name))
	}
	pl := plugin.Get(st.Name)
	switch {
	case pl == nil:
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Plugin '%s' is no longer in the catalog", st.Name))
	case st.System:
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("'%s' is part of freeholdy itself — it is updated with freeholdy (update.sh)", p.Name))
	case p.DeployMode == "pending":
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Project '%s' has not been installed yet — finish its install first", p.Name))
	case pl.DeployMode != p.DeployMode:
		return nil, Err(http.StatusBadRequest, fmt.Sprintf("Plugin '%s' is now a %s plugin and '%s' runs in %s mode — reinstall it instead",
			pl.ID, pl.DeployMode, p.Name, p.DeployMode))
	case !st.UpdateAvailable:
		return nil, Err(http.StatusConflict, fmt.Sprintf("'%s' already runs plugin '%s' v%s, the latest version", p.Name, pl.ID, st.Version))
	case core.IsBusy(core.ProjectJobKey(p)):
		return nil, Err(http.StatusConflict, fmt.Sprintf("Another operation is running on '%s' — wait for it to finish", p.Name))
	}
	dir := core.AbsProjectDir(p.Name)

	// update.sh first: a refusal leaves everything as it was.
	if script := filepath.Join(pl.Dir, "update.sh"); fileExistsAPI(script) {
		env := append(installEnv(pl, p.Name, dir), "FROM_VERSION="+st.Version, "TO_VERSION="+pl.Version)
		if code, out := runPluginScript(p.Name, script, dir, env); code != 0 {
			return nil, Err(http.StatusBadRequest, fmt.Sprintf("update.sh refused the update (exit %d) — nothing was changed:\n%s",
				code, strings.TrimSpace(out)))
		}
	}

	if pl.DeployMode == "compose" {
		_, err = plugin.StageCompose(pl, dir)
	} else {
		var path string
		if path, err = plugin.StageDockerfile(pl, dir); err == nil {
			p.DockerfilePath = &path
		}
	}
	if err != nil {
		return nil, err
	}
	p.PluginStagedVersion = optStr(pl.Version)
	p.FreeholdyVersion = optStr(core.FreeholdyVersion())
	if err := p.Save(s.DB); err != nil {
		return nil, err
	}

	var key string
	if pl.DeployMode == "compose" {
		text, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
		if err != nil {
			return nil, err
		}
		// New or changed services get their ports, subdomains and certificates; custom
		// domains and earlier subdomains are kept.
		if _, err := core.ProvisionCompose(p, string(text), resolvePrefix(pl, p.Name)); err != nil {
			return nil, err
		}
		p.Reload(s.DB)
		key, err = core.LaunchDeploy(p, "")
		if err != nil {
			return nil, err
		}
	} else {
		if data, err := os.ReadFile(models.Deref(p.DockerfilePath)); err == nil && scan.UsesWebsocket(string(data)) {
			core.ApplyWebsocket(p, true)
			p.Save(s.DB)
		}
		key, err = core.BluegreenDeploy(p.ID, pl.Install, pl.Dir, "")
		if err != nil {
			return nil, err
		}
	}
	from := "an unknown version"
	if st.Version != "" {
		from = "v" + st.Version
	}
	wsPath := deployWSPath(p.Name)
	return ok(PluginAddResponse{
		Status:  "ok",
		Message: fmt.Sprintf("Updating '%s' from plugin '%s' %s to v%s", p.Name, pl.ID, from, pl.Version),
		Project: s.projectResponse(p),
		Job:     jobStatus(key, fmt.Sprintf("Updating '%s' — stream %s", p.Name, wsPath)),
		WSPath:  &wsPath,
	})
}

// runPluginScript runs a plugin script (update.sh) on the project's host, synchronously,
// and returns its exit code and combined output. On a node the project's files are synced
// there first and what the script changed is brought back, like an install phase.
func runPluginScript(name, script, dir string, env []string) (int, string) {
	h := core.SyncedHost(name)
	var out bytes.Buffer
	proc, err := h.Start(host.StartCmd{Argv: []string{"bash", script}, Dir: dir, Env: env,
		Stdout: io.MultiWriter(&out, os.Stdout), Stderr: io.MultiWriter(&out, os.Stderr)})
	if err != nil {
		return -1, err.Error()
	}
	code := proc.Wait()
	core.PullProject(name)
	return code, out.String()
}

type pluginOut struct {
	Name          string `json:"name"`
	Version       string `json:"version" doc:"The plugin's version (major.minor.patch); empty when it declares none."`
	Description   string `json:"description"`
	About         string `json:"about"`
	DeployMode    string `json:"deploy_mode"`
	ContainerPort *int   `json:"container_port"`
	HasInstall    bool   `json:"has_install"`
	Interactive   bool   `json:"interactive"`
	Wizard        bool   `json:"wizard"`
	Type          string `json:"type"`
	Category      string `json:"category"`
}

func (s *Server) listPlugins(ctx context.Context, _ *struct{}) (*body[[]pluginOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	out := []pluginOut{}
	for _, p := range plugin.List() {
		out = append(out, pluginOut{p.Name, p.Version, p.Description, p.About, p.DeployMode, p.ContainerPort, p.HasInstall, p.Interactive, p.Wizard, p.Type, p.Category})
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
		WSPath: &wsPath, Wizard: pl.Wizard}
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

// stampPlugin records which plugin, at which version, the project's files come from. The
// version reaches project_versions.plugin_version when the deploy promotes.
func stampPlugin(p *models.Project, pl *plugin.Plugin) {
	p.PluginName = ptr(pl.ID)
	p.PluginStagedVersion = optStr(pl.Version)
}

func (s *Server) createDockerfileProject(pl *plugin.Plugin, name string, nodeID *int64) (*models.Project, error) {
	if err := s.assertNewProject(name); err != nil {
		return nil, err
	}
	p := models.NewProject(name)
	p.NodeID = nodeID
	p.Type = pl.Type
	p.DisplayOrder = core.NextDisplayOrder()
	p.Source = ptr("plugin")
	p.FreeholdyVersion = optStr(core.FreeholdyVersion()) // stamped at install and at a plugin update
	stampPlugin(p, pl)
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
		"FH_INSTALL_LIB="+InstallLibPath(),
	)
}

// InstallLibPath is the shared helper library plugin install.sh scripts source.
func InstallLibPath() string {
	return filepath.Join(absPath(config.S.PluginsDir), "_lib", "install-lib.sh")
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
	p.FreeholdyVersion = optStr(core.FreeholdyVersion()) // stamped at install and at a plugin update
	stampPlugin(p, pl)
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
	wizard := false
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
		if answers, ok := core.PendingAnswers(name); ok && pl.Wizard {
			env = append(append(env, answers...), "FH_WIZARD=1")
			wizard = true
		}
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
	if wizard {
		core.DropPendingAnswers(name)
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

// ── install wizard ───────────────────────────────────────────────────────────────

type installPath struct {
	PluginName  string `path:"plugin_name"`
	ProjectName string `path:"project_name"`
}

// wizardTarget resolves a wizard plugin and its staged, not yet provisioned project.
func (s *Server) wizardTarget(ctx context.Context, pluginName, name string) (*plugin.Plugin, *models.Project, string, error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, nil, "", err
	}
	pl := plugin.Get(pluginName)
	if pl == nil {
		return nil, nil, "", Err(http.StatusNotFound, fmt.Sprintf("Plugin '%s' not found", pluginName))
	}
	if !pl.Wizard {
		return nil, nil, "", Err(http.StatusBadRequest, fmt.Sprintf("Plugin '%s' has no install wizard", pluginName))
	}
	p, err := models.GetProject(s.DB, name)
	if err != nil {
		return nil, nil, "", err
	}
	if p == nil {
		return nil, nil, "", Err(http.StatusNotFound, fmt.Sprintf("Project '%s' not found — POST /plugins/%s/add first", name, pluginName))
	}
	services, err := models.ListServices(s.DB, p.ID)
	if err != nil {
		return nil, nil, "", err
	}
	if len(services) > 0 || p.DeployMode != "compose" {
		return nil, nil, "", Err(http.StatusConflict, fmt.Sprintf("Project '%s' is already installed", name))
	}
	if k := core.ComposeJobKey(name); jobs.Get(k) != nil && jobs.Get(k).Status() == jobs.Running {
		return nil, nil, "", Err(http.StatusConflict, fmt.Sprintf("The install of '%s' is already running", name))
	}
	script := filepath.Join(core.AbsProjectDir(name), "install.sh")
	if !fileExistsAPI(script) {
		return nil, nil, "", Err(http.StatusNotFound, fmt.Sprintf("no staged install.sh — POST /plugins/%s/add first", pluginName))
	}
	return pl, p, script, nil
}

// wizardErr maps a script refusal to a 400 and an unreachable node to a 503.
func wizardErr(err error) error {
	var pe *core.CmdParamError
	if errors.As(err, &pe) {
		return Err(http.StatusBadRequest, pe.Msg)
	}
	return cmdErr(err)
}

func (s *Server) installQuestions(ctx context.Context, in *installPath) (*body[core.InstallQuestions], error) {
	pl, p, script, err := s.wizardTarget(ctx, in.PluginName, in.ProjectName)
	if err != nil {
		return nil, err
	}
	dir := core.AbsProjectDir(p.Name)
	q, err := core.RunInstallQuestions(core.SyncedHost(p.Name), script, dir, installEnv(pl, p.Name, dir))
	if err != nil {
		return nil, wizardErr(err)
	}
	return ok(*q)
}

type installAnswersIn struct {
	PluginName  string `path:"plugin_name"`
	ProjectName string `path:"project_name"`
	Body        struct {
		Answers map[string]any `json:"answers" required:"true" doc:"Field name → value."`
	}
}

// InstallAnswersResponse: the answers are stored; connect ws_path to run the install.
type InstallAnswersResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	WSPath  string `json:"ws_path"`
}

// installAnswers checks the answers (declaration first, then install.sh validate on the
// host) and keeps them for the install WebSocket. Errors are one 422 item per field, loc
// ["body", "answers", field]; a message for no field has loc ["body", "answers"].
func (s *Server) installAnswers(ctx context.Context, in *installAnswersIn) (*body[InstallAnswersResponse], error) {
	pl, p, script, err := s.wizardTarget(ctx, in.PluginName, in.ProjectName)
	if err != nil {
		return nil, err
	}
	dir := core.AbsProjectDir(p.Name)
	env := installEnv(pl, p.Name, dir)
	h := core.SyncedHost(p.Name)
	q, err := core.RunInstallQuestions(h, script, dir, env)
	if err != nil {
		return nil, wizardErr(err)
	}
	answerEnv, errs := core.CheckInstallAnswers(q.Fields, in.Body.Answers)
	if len(errs) == 0 {
		if errs, err = core.RunInstallValidate(h, script, dir, env, answerEnv); err != nil {
			return nil, wizardErr(err)
		}
	}
	if len(errs) > 0 {
		v := &ValidationError{}
		for _, f := range core.SortedErrorFields(errs) {
			loc := []any{"body", "answers"}
			if f != "" {
				loc = append(loc, f)
			}
			v.Detail = append(v.Detail, ValidationItem{Loc: loc, Msg: errs[f], Type: "value_error"})
		}
		return nil, v
	}
	core.SetPendingAnswers(p.Name, answerEnv)
	return ok(InstallAnswersResponse{Status: "ok",
		Message: "Answers accepted — connect ws_path to run the install",
		WSPath:  installWSPath(pl, p.Name)})
}
