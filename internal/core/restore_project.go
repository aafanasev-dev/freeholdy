package core

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// Deploy from backup: a project archive becomes a brand-new project, under any name not
// in use. It is two steps so the operator can review what the archive carries that was
// baked for the old name and domain:
//
//	PrepareFromBackup  stages the archive under a restore id (1 h) and proposes the env
//	                   files with the old project name / hosts rewritten (the changes listed)
//	DeployFromBackup   creates + provisions the project with the reviewed env, then runs one
//	                   job under its deploy key: load the images as v1, create every volume
//	                   under the new name and fill it from the archive, start, v1 active.
//
// Volumes are renamed {old}_{key} → {new}_{key}; an archive from before named volumes
// recorded anonymous volumes by mount path, which is matched against the new project's
// volume plan. An archived volume that finds no home fails the job rather than losing data
// silently. App state stored inside volumes (a URL an app saved in its database) is not
// rewritten.

const restoreTTL = time.Hour

// EnvChange is one line a rewrite changed.
type EnvChange struct {
	Scope  string `json:"scope" doc:"'' = the project-level env, a service name, or '.env' for the plugin interpolation file"`
	Line   int    `json:"line"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// EnvReview is one env file to review: the archive's text and the proposal.
type EnvReview struct {
	Scope    string      `json:"scope"`
	Original string      `json:"original"`
	Content  string      `json:"content" doc:"The proposal: the original with the old name and hosts replaced"`
	Changes  []EnvChange `json:"changes"`
}

// PlannedVolume is one archived volume and the volume it will fill.
type PlannedVolume struct {
	From      string `json:"from"`
	To        string `json:"to" doc:"The new volume; empty when it is matched by mount path at deploy time"`
	Label     string `json:"label"`
	Anonymous bool   `json:"anonymous"`
	Bytes     int64  `json:"bytes"`
}

// DeadProject is the archive's own project when it still exists on a node that is not
// connected: the operator may delete it (backups kept) to free its name.
type DeadProject struct {
	Name   string `json:"name"`
	Node   string `json:"node"`
	Status string `json:"status"`
}

// RestorePlan is what PrepareFromBackup answers.
type RestorePlan struct {
	RestoreID        string          `json:"restore_id"`
	Project          string          `json:"project"`
	Node             *string         `json:"node"`
	SourceProject    string          `json:"source_project"`
	SourceVersion    *int            `json:"source_version"`
	SourceCreatedAt  string          `json:"source_created_at"`
	FreeholdyVersion string          `json:"freeholdy_version"`
	BackupID         *int64          `json:"backup_id"`
	DeployMode       string          `json:"deploy_mode"`
	Headless         bool            `json:"headless"`
	ArchiveBytes     int64           `json:"archive_bytes"`
	Volumes          []PlannedVolume `json:"volumes"`
	Skipped          []any           `json:"skipped" doc:"What the archive says it did not back up (external volumes, host paths, writable layers)"`
	Env              []EnvReview     `json:"env"`
	PluginEnv        *EnvReview      `json:"plugin_env" doc:"The project's .env interpolation file (plugins keep their settings there)"`
	Notes            []string        `json:"notes"`
	DeadNodeProject  *DeadProject    `json:"dead_node_project"`
}

type stagedRestore struct {
	plan     RestorePlan
	path     string // the archive
	temp     bool   // an upload: deleted once used or expired
	manifest map[string]any
	created  time.Time
}

var (
	restoresMu sync.Mutex
	restores   = map[string]*stagedRestore{}
)

func sweepRestores() {
	restoresMu.Lock()
	defer restoresMu.Unlock()
	for id, st := range restores {
		if time.Since(st.created) > restoreTTL {
			if st.temp {
				os.Remove(st.path)
			}
			delete(restores, id)
		}
	}
}

func takeRestore(id string) *stagedRestore {
	sweepRestores()
	restoresMu.Lock()
	defer restoresMu.Unlock()
	st := restores[id]
	delete(restores, id)
	return st
}

// RestoreSource names the archive: a backup row (any set) or a staged upload's path.
type RestoreSource struct {
	BackupID   *int64
	UploadPath string
}

func badRequest(msg string) error { return apierr.New(http.StatusBadRequest, msg) }

// hostForNode is the machine a new project placed on node would run on.
func hostForNode(node string) (host.Host, error) {
	if node == "" {
		return host.LocalHost(), nil
	}
	id, err := ResolveNode(node)
	if err != nil {
		return nil, err
	}
	return nodeHost(*id), nil
}

// nameFree refuses a name that is taken, unless it is the dead project the caller may delete.
func nameFree(name string, dead *DeadProject) error {
	if err := ValidateProjectName(name); err != nil {
		return err
	}
	p, err := models.GetProject(DB, name)
	if err != nil {
		return err
	}
	if p == nil || (dead != nil && dead.Name == name) {
		return nil
	}
	return apierr.New(http.StatusConflict, fmt.Sprintf(
		"A project named '%s' already exists — pick another name for the restored project", name))
}

// PrepareFromBackup stages an archive for DeployFromBackup under the name newName.
func PrepareFromBackup(newName string, src RestoreSource, node string) (*RestorePlan, error) {
	sweepRestores()
	var path string
	var row *models.Backup
	if src.BackupID != nil {
		var err error
		if row, err = models.GetBackupByID(DB, *src.BackupID); err != nil {
			return nil, err
		}
		if row == nil {
			return nil, apierr.New(http.StatusNotFound, fmt.Sprintf("Backup %d not found", *src.BackupID))
		}
		if msg := RestoreProblem(row); msg != "" {
			return nil, badRequest(msg)
		}
		if !row.HasImages {
			return nil, badRequest(fmt.Sprintf("Backup %d holds no images — a project cannot be deployed from it", row.ID))
		}
		if path, err = ensureLocal(row, func(string) {}); err != nil {
			return nil, badRequest(err.Error())
		}
	} else {
		path = src.UploadPath
	}
	if !IsTarfile(path) {
		return nil, badRequest("Uploaded data is not a tar archive")
	}
	manifest, err := ReadManifest(path)
	if err != nil {
		return nil, badRequest(err.Error())
	}
	if mstr(manifest, "scope") != "project" {
		return nil, badRequest("This is a freeholdy database backup, not a project backup — restore it with scripts/restore_db.sh")
	}
	if len(mlist(manifest, "images")) == 0 {
		return nil, badRequest("The archive holds no images — a project cannot be deployed from it")
	}
	oldName := mstr(manifest, "project")
	dead := deadNodeProject(row, oldName)
	if err := nameFree(newName, dead); err != nil {
		return nil, err
	}
	h, err := hostForNode(node)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if err := EnsureFree(host.LocalHost(), BackupsRoot(), 2*st.Size()); err != nil {
		return nil, err
	}
	if err := EnsureFree(h, DockerRoot(h), 2*st.Size()); err != nil {
		return nil, err
	}

	plan := RestorePlan{RestoreID: randHex(12), Project: newName, SourceProject: oldName,
		SourceCreatedAt: mstr(manifest, "created_at"), FreeholdyVersion: mstr(manifest, "freeholdy_version"),
		DeployMode: mstr(manifest, "deploy_mode"), ArchiveBytes: st.Size(), Volumes: []PlannedVolume{},
		Env: []EnvReview{}, Notes: []string{}, DeadNodeProject: dead}
	if node != "" {
		plan.Node = &node
	}
	if row != nil {
		plan.BackupID = &row.ID
	}
	if v, ok := mnum(manifest, "version"); ok {
		plan.SourceVersion = intPtr(int(v))
	}
	if sk, ok := manifest["skipped"].([]any); ok {
		plan.Skipped = sk
	} else {
		plan.Skipped = []any{}
	}
	plan.Headless = plan.DeployMode != "compose" && manifest["container_port"] == nil
	oldBase := archiveBaseDomain(manifest)
	newBase := config.S.BaseDomain()
	for _, e := range mlist(manifest, "volumes") {
		anon, _ := e["anonymous"].(bool)
		pv := PlannedVolume{From: mstr(e, "name"), Label: mstr(e, "label"), Anonymous: anon}
		if b, ok := mnum(e, "bytes"); ok {
			pv.Bytes = b
		}
		if to, ok := renamedVolume(oldName, newName, pv.From, anon); ok {
			pv.To = to
		}
		plan.Volumes = append(plan.Volumes, pv)
	}
	envs, pluginEnv, err := archiveEnvFiles(path, manifest)
	if err != nil {
		return nil, err
	}
	for _, scope := range sortedKeys(envs) {
		plan.Env = append(plan.Env, reviewEnv(scope, envs[scope], oldName, newName, oldBase, newBase))
	}
	if pluginEnv != nil {
		r := reviewEnv(".env", *pluginEnv, oldName, newName, oldBase, newBase)
		plan.PluginEnv = &r
	}
	if mstr(manifest, "custom_domain") != "" {
		plan.Notes = append(plan.Notes, fmt.Sprintf("The custom domain %s is not carried over — set it again once the project runs", mstr(manifest, "custom_domain")))
	}
	if oldBase == "" {
		plan.Notes = append(plan.Notes, "The archive does not record its server's base domain, so only the project name is rewritten in the env files")
	}
	plan.Notes = append(plan.Notes, "Settings an app stored inside its own data (a URL saved in its database) are not rewritten")

	restoresMu.Lock()
	restores[plan.RestoreID] = &stagedRestore{plan: plan, path: path, temp: src.UploadPath != "", manifest: manifest, created: time.Now()}
	restoresMu.Unlock()
	return &plan, nil
}

// deadNodeProject is the archive's own project when it is still there but on a node
// that is not connected.
func deadNodeProject(row *models.Backup, oldName string) *DeadProject {
	var p *models.Project
	if row != nil {
		if set, _ := models.GetBackupSet(DB, row.SetID); set != nil && set.ProjectID != nil {
			p, _ = models.GetProjectByID(DB, *set.ProjectID)
		}
	} else if oldName != "" {
		p, _ = models.GetProject(DB, oldName)
	}
	if p == nil || p.NodeID == nil {
		return nil
	}
	n, _ := models.GetNodeByID(DB, *p.NodeID)
	if n == nil {
		return nil
	}
	st, err := GetNodeStatus(n.Name)
	if err != nil || st == nil || st.Status == "connected" {
		return nil
	}
	return &DeadProject{Name: p.Name, Node: n.Name, Status: st.Status}
}

// archiveBaseDomain is the base domain the archive's server had ("" = unknown).
func archiveBaseDomain(m map[string]any) string {
	if b := mstr(m, "base_domain"); b != "" {
		return b
	}
	// Older archives: a dockerfile project's default subdomain is {project}.{base}.
	if sub, name := mstr(m, "subdomain"), mstr(m, "project"); name != "" && strings.HasPrefix(sub, name+".") {
		return strings.TrimPrefix(sub, name+".")
	}
	return ""
}

// renamedVolume maps an archived named volume {old}_{key} onto {new}_{key}.
func renamedVolume(oldName, newName, volume string, anonymous bool) (string, bool) {
	if anonymous || !strings.HasPrefix(volume, oldName+"_") {
		return "", false
	}
	return newName + "_" + strings.TrimPrefix(volume, oldName+"_"), true
}

// archiveEnvFiles reads the archive's env files (scope → text) and project/.env.
func archiveEnvFiles(path string, manifest map[string]any) (map[string]string, *string, error) {
	envs := map[string]string{}
	for _, entry := range mlist(manifest, "env") {
		file := mstr(entry, "file")
		if _, err := withMember(path, file, func(r io.Reader) error {
			data, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			base := filepath.Base(file)
			scope := env.ProjectScope
			if base != "_project.env" {
				scope = strings.TrimSuffix(strings.TrimPrefix(base, "svc-"), ".env")
			}
			envs[scope] = env.StripGenerated(strings.ToValidUTF8(string(data), "�"))
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	var plugin *string
	if _, err := withMember(path, "project/.env", func(r io.Reader) error {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		s := strings.ToValidUTF8(string(data), "�")
		plugin = &s
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return envs, plugin, nil
}

func reviewEnv(scope, text, oldName, newName, oldBase, newBase string) EnvReview {
	out := RewriteForProject(text, oldName, newName, oldBase, newBase)
	r := EnvReview{Scope: scope, Original: text, Content: out, Changes: []EnvChange{}}
	before, after := strings.Split(text, "\n"), strings.Split(out, "\n")
	for i := range before {
		if i < len(after) && before[i] != after[i] {
			r.Changes = append(r.Changes, EnvChange{Scope: scope, Line: i + 1, Before: before[i], After: after[i]})
		}
	}
	return r
}

// RewriteForProject replaces what text holds of the old project: its hosts under the old
// base domain, the old base domain itself, and the old name as a whole token (not inside
// another word or a hyphenated name).
func RewriteForProject(text, oldName, newName, oldBase, newBase string) string {
	if oldBase != "" && newBase != "" {
		text = strings.ReplaceAll(text, oldName+"."+oldBase, newName+"."+newBase)
		if oldBase != newBase {
			text = strings.ReplaceAll(text, oldBase, newBase)
		}
	}
	if oldName != "" && oldName != newName {
		re := regexp.MustCompile(`(^|[^a-z0-9-])` + regexp.QuoteMeta(oldName) + `($|[^a-z0-9-])`)
		// Twice: adjacent tokens share the separator between them.
		for i := 0; i < 2; i++ {
			text = re.ReplaceAllString(text, "${1}"+newName+"${2}")
		}
	}
	return text
}

// domainPrefixFor keeps the archive's subdomain scheme (a plugin's domain_prefix) under
// the new name; nil = the default scheme.
func domainPrefixFor(manifest map[string]any, oldName, newName, oldBase string) *string {
	if oldBase == "" {
		return nil
	}
	label := func(sub string) (string, bool) {
		if !strings.HasSuffix(sub, "."+oldBase) && sub != oldBase {
			return "", false
		}
		return strings.TrimSuffix(strings.TrimSuffix(sub, oldBase), "."), true
	}
	swap := func(l string) *string {
		if !strings.Contains(l, oldName) {
			return nil // a fixed label would collide with the old project's
		}
		s := strings.ReplaceAll(l, oldName, newName)
		return &s
	}
	if mstr(manifest, "deploy_mode") != "compose" {
		l, ok := label(mstr(manifest, "subdomain"))
		if !ok || l == oldName {
			return nil
		}
		return swap(l)
	}
	var exposed []map[string]any
	for _, s := range mlist(manifest, "services") {
		if s["exposed"] == true && mstr(s, "subdomain") != "" {
			exposed = append(exposed, s)
		}
	}
	if len(exposed) == 0 {
		return nil
	}
	if len(exposed) == 1 {
		l, ok := label(mstr(exposed[0], "subdomain"))
		if !ok || l == mstr(exposed[0], "name")+"."+oldName {
			return nil
		}
		return swap(l)
	}
	var prefix *string
	for _, s := range exposed {
		l, ok := label(mstr(s, "subdomain"))
		rest, cut := strings.CutPrefix(l, mstr(s, "name")+".")
		if !ok || !cut || (prefix != nil && *prefix != rest) {
			return nil
		}
		prefix = &rest
	}
	if prefix == nil || *prefix == oldName {
		return nil
	}
	return swap(*prefix)
}

// DeployRequest is DeployFromBackup's input: the reviewed env files.
type DeployRequest struct {
	RestoreID         string
	Env               map[string]string // scope → text; absent scopes use the proposal
	PluginEnv         *string
	DeleteDeadProject bool
}

// DeployFromBackup creates the project prepared under req.RestoreID and starts its
// restore job. Returns the project and the job key.
func DeployFromBackup(name string, req DeployRequest) (*models.Project, string, error) {
	st := takeRestore(req.RestoreID)
	if st == nil {
		return nil, "", apierr.New(http.StatusNotFound,
			"No prepared restore with this restore_id (it expires after an hour) — prepare it again")
	}
	release := func() {
		if st.temp {
			os.Remove(st.path)
		}
	}
	if st.plan.Project != name {
		release()
		return nil, "", badRequest(fmt.Sprintf("restore %s was prepared for '%s', not '%s'", req.RestoreID, st.plan.Project, name))
	}
	dead := st.plan.DeadNodeProject
	if !req.DeleteDeadProject {
		dead = nil
	}
	if err := nameFree(name, dead); err != nil {
		release()
		return nil, "", err
	}
	if dead != nil {
		if p, _ := models.GetProject(DB, dead.Name); p != nil {
			// Its node is gone: the remote steps fail fast and are reported, the row goes.
			if _, err := DeleteProject(p, false, false); err != nil {
				release()
				return nil, "", err
			}
		}
	}
	p, err := createRestoredProject(name, st, req)
	if err != nil {
		release()
		return nil, "", err
	}
	key := ProjectJobKey(p)
	logPath := registerMulti(key, "backup_deploy", []string{"deploy-from-backup", name})
	go restoreProjectJob(p.ID, st, key, logPath)
	return p, key, nil
}

// createRestoredProject is the synchronous part: the row, its files and env, provisioning.
func createRestoredProject(name string, st *stagedRestore, req DeployRequest) (*models.Project, error) {
	m := st.manifest
	p := models.NewProject(name)
	p.DisplayOrder = NextDisplayOrder()
	if err := p.Insert(DB); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			nginxCleanup(name)
			os.RemoveAll(absProjectDir(name))
			env.RemoveProject(name)
			models.DeleteProject(DB, p.ID)
		}
	}()
	node := ""
	if st.plan.Node != nil {
		node = *st.plan.Node
	}
	if err := PlaceProject(p, node); err != nil {
		return nil, err
	}
	dir := absProjectDir(name)
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := safeExtract(st.path, "project/", dir); err != nil {
		return nil, err
	}
	// Generated for the old name; provisioning and the job write them again.
	os.Remove(filepath.Join(dir, "docker-compose.override.yml"))
	os.Remove(filepath.Join(dir, compose.PinFile))
	for _, r := range st.plan.Env {
		text := r.Content
		if t, given := req.Env[r.Scope]; given {
			text = t
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if _, problems := env.Parse(text); len(problems) > 0 {
			return nil, apierr.New(http.StatusUnprocessableEntity,
				fmt.Sprintf("env for scope '%s': %s", r.Scope, strings.Join(problems, "; ")))
		}
		if err := models.UpsertEnvFile(DB, p.ID, r.Scope, text); err != nil {
			return nil, err
		}
	}
	if st.plan.PluginEnv != nil {
		text := st.plan.PluginEnv.Content
		if req.PluginEnv != nil {
			text = *req.PluginEnv
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(text), 0o600); err != nil {
			return nil, err
		}
	}
	prefix := domainPrefixFor(m, st.plan.SourceProject, name, archiveBaseDomain(m))
	if st.plan.DeployMode == "compose" {
		text, err := readText(filepath.Join(dir, "docker-compose.yml"))
		if err != nil {
			return nil, badRequest("The archive has no project/docker-compose.yml — a compose project cannot be deployed from it")
		}
		if _, err := ProvisionCompose(p, text, prefix); err != nil {
			return nil, err
		}
	} else {
		if st.plan.Headless {
			if err := ProvisionDockerfileHeadless(p); err != nil {
				return nil, err
			}
		} else {
			n, _ := mnum(m, "container_port")
			cport := intPtr(int(n))
			if err := ProvisionDockerfile(p, cport, prefix); err != nil {
				return nil, err
			}
		}
		if ws, _ := m["websocket"].(bool); ws && !p.Websocket {
			p.Websocket = true
		}
	}
	p.Source = strPtr("backup")
	if err := p.Save(DB); err != nil {
		return nil, err
	}
	ok = true
	return p, nil
}

func nginxCleanup(name string) {
	var d, e []string
	TeardownNginx(name, &d, &e)
}

// restoreProjectJob loads the images as v1, fills the volumes and starts the project.
func restoreProjectJob(projectID int64, st *stagedRestore, jobKey, logPath string) {
	log := func(msg string) { appendLog(logPath, msg) }
	workDir := filepath.Join(BackupsRoot(), "_restore", st.plan.RestoreID)
	os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)
	if st.temp {
		defer os.Remove(st.path)
	}
	fail := func(err error) {
		logf(log, "── deploy from backup failed: %v ──", err)
		log("── the project row stays so you can inspect it — delete it to try again ──")
		finishCode(jobKey, 1, false)
	}
	defer func() {
		if r := recover(); r != nil {
			fail(fmt.Errorf("%v", r))
		}
	}()
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		fail(fmt.Errorf("project %d vanished", projectID))
		return
	}
	name, mode := p.Name, p.DeployMode
	logf(log, "── deploying '%s' from a backup of '%s' (v%s, %s) ──", name, st.plan.SourceProject,
		optIntStr(st.plan.SourceVersion), st.plan.SourceCreatedAt)
	h := SyncedHost(name)

	// images → v1
	var services []string
	img, container := VersionNames(name, 1)
	for _, entry := range mlist(st.manifest, "images") {
		tag := img
		if mode == "compose" {
			tag = ComposeVersionTag(name, mstr(entry, "service"), 1)
			services = append(services, mstr(entry, "service"))
		}
		if err := loadArchiveImage(h, st.path, workDir, entry, tag, log); err != nil {
			fail(err)
			return
		}
	}

	// volumes
	entries, _, err := restoreDataMembers(st.path, filepath.Join(workDir, "volumes"), log)
	if err != nil {
		fail(err)
		return
	}
	envFile := env.ProjectEnvFile(DB, p)
	projectDir := absProjectDir(name)
	var byTarget map[string]string
	if mode == "compose" {
		if err := writePinFile(projectDir, name, 1, services); err != nil {
			fail(err)
			return
		}
		plan, err := rewriteComposeOverride(p)
		if err != nil {
			fail(err)
			return
		}
		byTarget = map[string]string{}
		for _, svc := range sortedKeys(plan.Mounts) {
			for _, m := range plan.Mounts[svc] {
				if _, seen := byTarget[m.Target]; !seen {
					byTarget[m.Target] = docker.NamedVolume(name, m.Key)
				}
			}
		}
	} else {
		byTarget = map[string]string{}
		for _, path := range imageVolumes(HostOf(name), img) {
			byTarget[path] = docker.NamedVolume(name, docker.MountKey(path))
		}
	}
	var matched []volumeMatch
	var unmatched []string
	for _, e := range entries {
		if to, ok := renamedVolume(st.plan.SourceProject, name, e.name, e.anonymous); ok {
			matched = append(matched, volumeMatch{e, to})
		} else if to, ok := byTarget[e.label]; ok {
			matched = append(matched, volumeMatch{e, to})
		} else {
			unmatched = append(unmatched, e.name)
		}
	}
	if len(unmatched) > 0 {
		fail(fmt.Errorf("no volume of '%s' matches the archived volume(s) %s — refusing to drop their data",
			name, strings.Join(unmatched, ", ")))
		return
	}
	if mode == "compose" {
		makeBindDirs(name, projectDir, envFile, log)
		log("── creating the stack (not started) ──")
		if code := runPhase(h, jobKey, logPath, composeFilesCmd(name, projectDir, true, envFile, "up", "--no-start", "--no-build"), ""); code != 0 {
			fail(fmt.Errorf("docker compose up --no-start failed (exit %d)", code))
			return
		}
	}
	existing := ExistingVolumes(HostOf(name))
	var restored []string
	for _, m := range matched {
		if !existing[m.target] {
			if mode == "compose" {
				fail(fmt.Errorf("the stack does not use a volume '%s' for the archived %s — refusing to drop its data", m.target, m.entry.name))
				return
			}
			key := strings.TrimPrefix(m.target, name+"_")
			r := HostOf(name).Run(runner.Cmd{Argv: []string{"docker", "volume", "create",
				"--label", docker.VolumeProjectLabel + "=" + name, "--label", docker.VolumeKeyLabel + "=" + key, m.target},
				Timeout: 60 * time.Second})
			if !r.OK() {
				fail(fmt.Errorf("docker volume create %s: %s", m.target, strings.TrimSpace(r.Stderr)))
				return
			}
		}
		logf(log, "── restoring %s → %s ──", m.entry.name, m.target)
		if code := runPhase(h, jobKey, logPath, VolumeRestoreCmd(m.target), m.entry.path); code != 0 {
			fail(fmt.Errorf("restore of volume '%s' failed (exit %d)", m.target, code))
			return
		}
		restored = append(restored, m.target)
	}
	ForgetSizes(restored)

	// start
	if mode == "compose" {
		if code := composeUp(name, projectDir, envFile, jobKey, logPath, nil); code != 0 {
			fail(fmt.Errorf("docker compose up failed (exit %d)", code))
			return
		}
		p, _ = models.GetProjectByID(DB, projectID)
		if err := composePromote(p, 1, projectDir, log); err != nil {
			fail(err)
			return
		}
	} else {
		argv := rollbackScript(name, HostOf(name).BindIP(), models.VersionArchived, img, container, p.LocalPort, p.ContainerPort, envFile, "")
		if code := runPhase(h, jobKey, logPath, argv, ""); code != 0 {
			fail(fmt.Errorf("starting the container failed (exit %d)", code))
			return
		}
		if s := docker.ContainerStatus(HostOf(name), container); s != "running" {
			fail(fmt.Errorf("container '%s' is not running (%s)", container, s))
			return
		}
		p, _ = models.GetProjectByID(DB, projectID)
		v := &models.ProjectVersion{ProjectID: p.ID, Version: 1, ImageName: strPtr(img), ContainerName: strPtr(container),
			LocalPort: p.LocalPort, Status: models.VersionActive}
		if err := v.Insert(DB); err != nil {
			fail(err)
			return
		}
		p.VersionCounter, p.ContainerName, p.ImageName = 1, strPtr(container), strPtr(img)
		if err := p.Save(DB); err != nil {
			fail(err)
			return
		}
	}
	logf(log, "── '%s' is running as v1, restored from %s (%d volume(s)) ──", name, st.plan.SourceProject, len(restored))
	logWarnings(p, log)
	finishCode(jobKey, 0, false)
}

// mnum reads a manifest number (json.Number from ReadManifest, float64 elsewhere).
func mnum(m map[string]any, key string) (int64, bool) {
	switch v := m[key].(type) {
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	}
	return 0, false
}

func optIntStr(n *int) string {
	if n == nil {
		return "?"
	}
	return fmt.Sprint(*n)
}

// loadArchiveImage docker-loads one archived image on h and tags it as tag.
func loadArchiveImage(h host.Host, tarPath, workDir string, entry map[string]any, tag string, log func(string)) error {
	file := mstr(entry, "file")
	staged := filepath.Join(workDir, "image.tar")
	found, err := withMember(tarPath, file, func(r io.Reader) error {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		out, err := os.Create(staged)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, gz)
		out.Close()
		return err
	})
	defer os.Remove(staged)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("archive is missing %s", file)
	}
	logf(log, "── loading image %s ──", mstr(entry, "tag"))
	// docker load re-creates the archive's own tag; what it pointed at before is put back
	// afterwards (or the tag removed), so loading never repoints another project's image.
	orig := mstr(entry, "tag")
	prev := ""
	if pr := h.Run(runner.Cmd{Argv: []string{"docker", "image", "inspect", "-f", "{{.Id}}", orig}, Timeout: 30 * time.Second}); pr.OK() {
		prev = strings.TrimSpace(pr.Stdout)
	}
	r := runFile(h, staged, time.Duration(config.S.BackupTransferTimeout)*time.Second, "docker", "load")
	if !r.OK() {
		msg := strings.TrimSpace(r.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(r.Stdout)
		}
		return fmt.Errorf("docker load failed: %s", msg)
	}
	log(strings.TrimSpace(r.Stdout))
	if tr := h.Run(runner.Cmd{Argv: []string{"docker", "tag", orig, tag}, Timeout: 60 * time.Second}); !tr.OK() {
		return fmt.Errorf("docker tag failed: %s", strings.TrimSpace(tr.Stderr))
	}
	if orig != tag {
		if prev != "" {
			h.Run(runner.Cmd{Argv: []string{"docker", "tag", prev, orig}, Timeout: 60 * time.Second})
		} else {
			h.Run(runner.Cmd{Argv: []string{"docker", "rmi", orig}, Timeout: 60 * time.Second})
		}
	}
	logf(log, "── tagged %s ──", tag)
	return nil
}

// makeBindDirs creates the host directories behind local-driver bind volumes (a plugin's
// data folder, which its install.sh would have made): the volume exists only as a name
// until a container mounts it, and that mount fails on a missing directory.
func makeBindDirs(name, projectDir, envFile string, log func(string)) {
	r := HostOf(name).Run(runner.Cmd{Argv: composeFilesCmd(name, projectDir, true, envFile, "config", "--format", "json"),
		Timeout: 60 * time.Second})
	if !r.OK() {
		return
	}
	var cfg struct {
		Volumes map[string]struct {
			Driver     string            `json:"driver"`
			DriverOpts map[string]string `json:"driver_opts"`
		} `json:"volumes"`
	}
	if json.Unmarshal([]byte(r.Stdout), &cfg) != nil {
		return
	}
	var dirs []string
	for _, v := range cfg.Volumes {
		dev := v.DriverOpts["device"]
		if strings.Contains(v.DriverOpts["o"], "bind") && filepath.IsAbs(dev) {
			dirs = append(dirs, dev)
		}
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		if HostOf(name).Run(runner.Cmd{Argv: []string{"mkdir", "-p", d}, Timeout: 30 * time.Second}).OK() {
			logf(log, "── created %s for a bind volume ──", d)
		}
	}
}
