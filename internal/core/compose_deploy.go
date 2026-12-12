package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// Compose mode: build-first blue/green with a brief switch. Build + pull run while the old
// stack keeps serving; each service's resolved image is retagged
// `freeholdy_{name}_{service}:v{N}` and pinned via docker-compose.images.yml, then a short
// `down` + `up -d --no-build` switches over. A version keeps its pinned images plus a
// snapshot of the project dir under {DATA_DIR}/versions/{name}/v{N}/. Statuses are
// active | archived only. Jobs run under `compose:{name}`.

// ComposeJobKey is the key compose deploys, rollbacks and lifecycle calls run under.
func ComposeJobKey(name string) string { return "compose:" + name }

// ComposeVersionTag is the retained per-service image tag for version n.
func ComposeVersionTag(project, service string, n int) string {
	return fmt.Sprintf("freeholdy_%s_%s:v%d", project, service, n)
}

func composeVersionsRoot(project string) string {
	return filepath.Join(config.S.DataDir, "versions", project)
}

// ComposeSnapshotDir is version n's file snapshot.
func ComposeSnapshotDir(project string, n int) string {
	return filepath.Join(composeVersionsRoot(project), fmt.Sprintf("v%d", n))
}

// composeFilesCmd is `docker compose` on the project's compose + override files, plus the
// image-pin override when pins is set.
func composeFilesCmd(name, projectDir string, pins bool, envFile string, args ...string) []string {
	cmd := docker.ComposeCmd(name, projectDir, envFile)
	if pins {
		cmd = append(cmd, "-f", filepath.Join(projectDir, compose.PinFile))
	}
	return append(cmd, args...)
}

func newLogFile() string {
	f, err := jobs.NewLogFile("deploy")
	if err != nil {
		return filepath.Join(os.TempDir(), "freeholdy_deploy_fallback.log")
	}
	f.Close()
	return f.Name()
}

func aborted(jobKey string) bool {
	job := jobs.Get(jobKey)
	return job != nil && job.Status() == jobs.Aborted
}

// runPhase runs one subprocess of a multi-phase job, appending its output to the job log
// and pointing the job at it so an abort stops the right process. stdinPath feeds a file
// on stdin ("" = none).
func runPhase(h host.Host, jobKey, logPath string, argv []string, stdinPath string) int {
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return -1
	}
	defer f.Close()
	c := host.StartCmd{Argv: argv, Stdout: f, Stderr: f}
	if stdinPath != "" {
		in, err := os.Open(stdinPath)
		if err != nil {
			fmt.Fprintf(f, "%v\n", err)
			return -1
		}
		defer in.Close()
		c.Stdin = in
	}
	proc, err := h.Start(c)
	if err != nil {
		fmt.Fprintf(f, "failed to start %s: %v\n", argv[0], err)
		return -1
	}
	jobs.SetProcess(jobKey, proc)
	return proc.Wait()
}

func registerMulti(jobKey, operation string, argv []string) string {
	logPath := newLogFile()
	jobs.RegisterExternal(jobKey, operation, argv, nil, logPath)
	return logPath
}

func finishCode(jobKey string, code int, abortedFlag bool) { jobs.Finish(jobKey, &code, abortedFlag) }

type composeSpec struct {
	Image string
	Build bool
}

// resolveComposeServices resolves the stack via `docker compose config`: service →
// {image after build/pull, has build}. Build-only services get compose's default
// `{project}-{service}` tag.
func resolveComposeServices(name, projectDir, envFile string) (map[string]composeSpec, error) {
	r := SyncedHost(name).Run(runner.Cmd{Argv: composeFilesCmd(name, projectDir, false, envFile, "config", "--format", "json")})
	if r.Err != nil || r.Code != 0 {
		msg := strings.TrimSpace(r.Stderr)
		if r.Err != nil && msg == "" {
			msg = r.Err.Error()
		}
		return nil, fmt.Errorf("docker compose config failed: %s", msg)
	}
	var doc struct {
		Services map[string]map[string]any `json:"services"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &doc); err != nil {
		return nil, err
	}
	out := map[string]composeSpec{}
	for svc, spec := range doc.Services {
		img, _ := spec["image"].(string)
		if img == "" {
			img = name + "-" + svc
		}
		_, build := spec["build"]
		out[svc] = composeSpec{Image: img, Build: build}
	}
	if len(out) == 0 {
		return nil, errors.New("docker compose config returned no services")
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func writePinFile(projectDir, name string, n int, services []string) error {
	return os.WriteFile(filepath.Join(projectDir, compose.PinFile), []byte(compose.RenderPins(name, n, services)), 0o644)
}

// composeVersionImageTags lists the retained `freeholdy_{name}_{svc}:v{version}` tags on
// disk (every version when version is nil).
func composeVersionImageTags(name string, version *int) []string {
	r := run(HostOf(name), "docker", "images", "--format", "{{.Repository}}:{{.Tag}}")
	if !r.OK() {
		return nil
	}
	suffix := `v\d+`
	if version != nil {
		suffix = fmt.Sprintf("v%d", *version)
	}
	re := regexp.MustCompile(`^freeholdy_` + regexp.QuoteMeta(name) + `_[a-z0-9][a-z0-9-]*:` + suffix + `$`)
	var out []string
	for _, line := range strings.Split(r.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if re.MatchString(line) {
			out = append(out, line)
		}
	}
	return out
}

func removeComposeVersionArtifacts(name string, version int) {
	for _, tag := range composeVersionImageTags(name, &version) {
		docker.RemoveImage(HostOf(name), tag)
	}
	os.RemoveAll(ComposeSnapshotDir(name, version))
}

// RemoveAllComposeVersionArtifacts drops every retained version tag + all snapshots
// (teardown). Returns how many tags were removed.
func RemoveAllComposeVersionArtifacts(name string) int {
	tags := composeVersionImageTags(name, nil)
	for _, tag := range tags {
		docker.RemoveImage(HostOf(name), tag)
	}
	os.RemoveAll(composeVersionsRoot(name))
	return len(tags)
}

func composePruneArchived(p *models.Project, log func(string)) error {
	archived, err := archivedOldestFirst(p.ID)
	if err != nil {
		return err
	}
	for i := 0; i < len(archived)-p.BackupLimit; i++ {
		v := archived[i]
		logf(log, "── pruning archived v%d (limit %d) ──", v.Version, p.BackupLimit)
		removeComposeVersionArtifacts(p.Name, v.Version)
		if err := models.DeleteVersion(DB, v.ID); err != nil {
			return err
		}
	}
	return nil
}

// composeVerify: every exposed service runs; an unexposed one at least exists.
func composeVerify(p *models.Project, log func(string)) bool {
	services, _ := models.ListServices(DB, p.ID)
	ok := true
	for _, s := range services {
		st := docker.ContainerStatus(HostFor(p), s.ContainerName)
		if (s.Exposed && st != "running") || (!s.Exposed && st == "not_found") {
			logf(log, "── service '%s' (%s) is %s ──", s.Name, s.ContainerName, st)
			ok = false
		}
	}
	return ok
}

// archiveOtherVersions marks every active/inactive version but keep archived.
func archiveOtherVersions(p *models.Project, keep int, log func(string), what string) error {
	versions, err := models.VersionsByID(DB, p.ID)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if v.Version != keep && (v.Status == models.VersionActive || v.Status == models.VersionInactive) {
			logf(log, "── archiving v%d%s ──", v.Version, what)
			v.Status = models.VersionArchived
			v.LocalPort = nil
			if err := v.Save(DB); err != nil {
				return err
			}
		}
	}
	return composePruneArchived(p, log)
}

func snapshotProject(projectDir, snap string) error {
	os.RemoveAll(snap)
	if err := os.MkdirAll(filepath.Dir(snap), 0o755); err != nil {
		return err
	}
	return copyTree(projectDir, snap, true)
}

func composePromote(p *models.Project, n int, projectDir string, log func(string)) error {
	snap := ComposeSnapshotDir(p.Name, n)
	if err := snapshotProject(projectDir, snap); err != nil {
		return err
	}
	logf(log, "── snapshot saved to %s ──", snap)
	v := &models.ProjectVersion{ProjectID: p.ID, Version: n, Status: models.VersionActive,
		PluginVersion: p.PluginStagedVersion}
	if err := v.Insert(DB); err != nil {
		return err
	}
	if n > p.VersionCounter {
		p.VersionCounter = n
	}
	if err := p.Save(DB); err != nil {
		return err
	}
	return archiveOtherVersions(p, n, log, " (images + snapshot kept)")
}

func composeRecoverPrevious(name string, prev int, jobKey, logPath string, log func(string)) {
	snap := ComposeSnapshotDir(name, prev)
	if !isDir(snap) {
		logf(log, "── no snapshot for v%d — cannot recover automatically ──", prev)
		return
	}
	logf(log, "── recovering previous v%d from %s ──", prev, snap)
	code := runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, snap, true, "", "up", "-d", "--no-build"), "")
	if code == 0 {
		logf(log, "── recovery succeeded — v%d is serving again ──", prev)
	} else {
		log("── recovery FAILED — stack is down ──")
	}
}

// ComposeBluegreenDeploy deploys the next version of a compose project (see the file
// comment). Returns the job key.
func ComposeBluegreenDeploy(projectID int64) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	name := p.Name
	n := p.VersionCounter + 1
	var prev *int
	if active, _ := models.ActiveVersion(DB, p.ID); active != nil {
		prev = intPtr(active.Version)
	}
	if _, err := env.Materialize(DB, p); err != nil {
		return "", err
	}
	envFile := env.ProjectEnvFile(DB, p)
	projectDir := absProjectDir(name)
	jobKey := ComposeJobKey(name)
	logPath := registerMulti(jobKey, "deploy", []string{"compose-bluegreen-deploy", name})
	go composeDeployJob(projectID, name, n, prev, projectDir, jobKey, logPath, envFile)
	return jobKey, nil
}

func composeDeployJob(projectID int64, name string, n int, prev *int, projectDir, jobKey, logPath, envFile string) {
	log := func(msg string) { appendLog(logPath, msg) }
	var greenTags []string
	fail := func(code int, msg string, cleanupTags bool) {
		log(msg)
		if cleanupTags {
			for _, t := range greenTags {
				docker.RemoveImage(HostOf(name), t)
			}
		}
		finishCode(jobKey, code, aborted(jobKey))
	}
	or1 := func(c int) int {
		if c == 0 {
			return 1
		}
		return c
	}
	defer func() {
		if r := recover(); r != nil {
			fail(1, fmt.Sprintf("── deploy error: %v ──", r), true)
		}
	}()

	logf(log, "── resolving services for v%d ──", n)
	services, err := resolveComposeServices(name, projectDir, envFile)
	if err != nil {
		fail(1, fmt.Sprintf("── deploy error: %v ──", err), true)
		return
	}

	log("── docker compose build ──")
	code := runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, false, envFile, "build", "--progress=plain"), "")
	if aborted(jobKey) || code != 0 {
		fail(or1(code), fmt.Sprintf("── build failed (exit %d) — current version kept ──", code), true)
		return
	}

	pullSet := map[string]bool{}
	for _, s := range services {
		if !s.Build {
			pullSet[s.Image] = true
		}
	}
	if len(pullSet) > 0 {
		log("── docker pull ──")
		lines := []string{"set -e"}
		for _, img := range sortedKeys(pullSet) {
			lines = append(lines, "docker pull "+q(img))
		}
		code = runPhase(SyncedHost(name), jobKey, logPath, []string{"bash", "-c", strings.Join(lines, "\n")}, "")
		if aborted(jobKey) || code != 0 {
			fail(or1(code), fmt.Sprintf("── pull failed (exit %d) — current version kept ──", code), true)
			return
		}
	}

	logf(log, "── tagging images as v%d ──", n)
	names := sortedKeys(services)
	for _, svc := range names {
		tag := ComposeVersionTag(name, svc, n)
		r := run(HostOf(name), "docker", "tag", services[svc].Image, tag)
		if !r.OK() {
			fail(1, fmt.Sprintf("── tagging %s → %s failed: %s — current version kept ──",
				services[svc].Image, tag, strings.TrimSpace(r.Stderr)), true)
			return
		}
		greenTags = append(greenTags, tag)
	}
	if err := writePinFile(projectDir, name, n, names); err != nil {
		fail(1, fmt.Sprintf("── deploy error: %v ──", err), true)
		return
	}
	if p, err := models.GetProjectByID(DB, projectID); err == nil && p != nil {
		// The new images may declare VOLUMEs of their own: re-plan the named volumes.
		if _, err := rewriteComposeOverride(p); err != nil {
			fail(1, fmt.Sprintf("── deploy error: %v ──", err), true)
			return
		}
	}
	if aborted(jobKey) {
		fail(1, "── aborted — current version kept ──", true)
		return
	}
	captured := captureComposeMounts(name)

	log("── switching: docker compose down ──")
	code = runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, false, envFile, "down"), "")
	if aborted(jobKey) || code != 0 {
		fail(or1(code), fmt.Sprintf("── down failed (exit %d) ──", code), true)
		return
	}
	logf(log, "── switching: docker compose up (v%d) ──", n)
	code = composeUp(name, projectDir, envFile, jobKey, logPath, captured)
	if aborted(jobKey) || code != 0 {
		logf(log, "── up failed (exit %d) ──", code)
		if prev != nil {
			composeRecoverPrevious(name, *prev, jobKey, logPath, log)
		}
		fail(or1(code), "── deploy failed ──", true)
		return
	}

	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		fail(1, fmt.Sprintf("── deploy error: %v ──", err), true)
		return
	}
	healthy := composeVerify(p, log)
	if err := composePromote(p, n, projectDir, log); err != nil {
		fail(1, fmt.Sprintf("── deploy error: %v ──", err), true)
		return
	}
	if !healthy {
		prevS := "<version>"
		if prev != nil {
			prevS = fmt.Sprint(*prev)
		}
		logf(log, "── v%d deployed but some services are not running — roll back with: fhcli rollback %s %s ──", n, name, prevS)
		finishCode(jobKey, 1, false)
		return
	}
	logf(log, "── v%d is now active ──", n)
	logWarnings(p, log)
	backupAfterDeploy(projectID, n, log)
	finishCode(jobKey, 0, false)
}

// ComposeRestart recreates a stack's containers on the images it already runs (`up -d
// --no-build` on the pin file when there is one) so an edited env is picked up.
func ComposeRestart(name, projectDir, envFile string) (string, error) {
	jobKey := ComposeJobKey(name)
	logPath := registerMulti(jobKey, "compose_up", []string{"compose-restart", name})
	go func() {
		defer func() {
			if r := recover(); r != nil {
				appendLog(logPath, fmt.Sprintf("── restart error: %v ──", r))
				finishCode(jobKey, 1, false)
			}
		}()
		code := composeUp(name, projectDir, envFile, jobKey, logPath, nil)
		finishCode(jobKey, code, aborted(jobKey))
	}()
	return jobKey, nil
}

// ComposeMissingImages lists services whose image is absent — what an `up --no-build`
// would fail on. Never fails: an unresolvable stack yields nil.
func ComposeMissingImages(name, projectDir, envFile string) []string {
	images := compose.ReadPins(filepath.Join(projectDir, compose.PinFile))
	if len(images) == 0 {
		specs, err := resolveComposeServices(name, projectDir, envFile)
		if err != nil {
			return nil
		}
		images = map[string]string{}
		for svc, s := range specs {
			images[svc] = s.Image
		}
	}
	var missing []string
	for _, svc := range sortedKeys(images) {
		if !docker.ImageExists(HostOf(name), images[svc]) {
			missing = append(missing, svc)
		}
	}
	return missing
}

// ── volume restore ──────────────────────────────────────────────────────────────

// VolumeRestore replaces a volume's contents with a staged tar as a job under the
// project's own key: stop the containers, wipe + extract, start them again. The dockerfile
// path `docker start`s the same container (an anonymous volume belongs to it).
func VolumeRestore(projectID int64, volume, tarPath string) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	envFile := env.ProjectEnvFile(DB, p)
	projectDir := absProjectDir(p.Name)
	jobKey := ProjectJobKey(p)
	logPath := registerMulti(jobKey, "volume_restore", []string{"volume-restore", p.Name, volume})
	go volumeRestoreJob(p.Name, p.DeployMode, deref(p.ContainerName), volume, tarPath, projectDir, jobKey, logPath, envFile)
	return jobKey, nil
}

func volumeRestoreJob(name, mode, container, volume, tarPath, projectDir, jobKey, logPath, envFile string) {
	log := func(msg string) { appendLog(logPath, msg) }
	fail := func(code int, msg string) {
		log(msg)
		finishCode(jobKey, code, aborted(jobKey))
	}
	defer os.Remove(tarPath)
	defer func() {
		if r := recover(); r != nil {
			fail(1, fmt.Sprintf("── volume restore error: %v ──", r))
		}
	}()
	st, err := os.Stat(tarPath)
	if err != nil {
		fail(1, fmt.Sprintf("── volume restore error: %v ──", err))
		return
	}
	logf(log, "── restoring volume '%s' from a %d byte archive ──", volume, st.Size())

	log("── stopping containers ──")
	code := 0
	switch {
	case mode == "compose":
		code = runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, false, envFile, "stop"), "")
	case container != "":
		code = runPhase(SyncedHost(name), jobKey, logPath, []string{"docker", "stop", "--time", "10", container}, "")
	}
	if aborted(jobKey) {
		c := code
		if c == 0 {
			c = 1
		}
		fail(c, "── aborted before the volume was touched ──")
		return
	}
	if code != 0 {
		fail(code, fmt.Sprintf("── stop failed (exit %d) — volume left untouched ──", code))
		return
	}

	log("── wiping volume and extracting archive ──")
	restoreCode := runPhase(SyncedHost(name), jobKey, logPath, VolumeRestoreCmd(volume), tarPath)
	ForgetSizes([]string{volume})
	if restoreCode != 0 {
		logf(log, "── extract failed (exit %d) — starting containers anyway ──", restoreCode)
	}

	log("── starting containers ──")
	code = 0
	switch {
	case mode == "compose":
		code = composeUp(name, projectDir, envFile, jobKey, logPath, nil)
	case container != "":
		code = runPhase(SyncedHost(name), jobKey, logPath, []string{"docker", "start", container}, "")
	}
	if code != 0 {
		fail(code, fmt.Sprintf("── containers failed to start (exit %d) ──", code))
		return
	}
	if restoreCode != 0 {
		fail(restoreCode, fmt.Sprintf("── restore failed (exit %d); containers are back up ──", restoreCode))
		return
	}
	logf(log, "── volume '%s' restored ──", volume)
	finishCode(jobKey, 0, false)
}

// ── compose rollback ────────────────────────────────────────────────────────────

// ComposeRollbackToVersion makes an archived compose version active again: down the
// current stack, restore the version's snapshot, re-provision, `up` the retained tags.
func ComposeRollbackToVersion(projectID int64, version int, dataBackupID *int64) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	name := p.Name
	projectDir := absProjectDir(name)
	jobKey := ComposeJobKey(name)
	logPath := registerMulti(jobKey, "rollback", []string{"compose-rollback", name, fmt.Sprintf("v%d", version)})
	go composeRollbackJob(projectID, name, version, projectDir, jobKey, logPath, dataBackupID)
	return jobKey, nil
}

func composeRollbackJob(projectID int64, name string, version int, projectDir, jobKey, logPath string, dataBackupID *int64) {
	log := func(msg string) { appendLog(logPath, msg) }
	fail := func(code int, msg string) {
		log(msg)
		finishCode(jobKey, code, aborted(jobKey))
	}
	defer func() {
		if r := recover(); r != nil {
			fail(1, fmt.Sprintf("── rollback error: %v ──", r))
		}
	}()
	currentEnvFile := func() string {
		p, err := models.GetProjectByID(DB, projectID)
		if err != nil || p == nil {
			return ""
		}
		env.Materialize(DB, p)
		return env.ProjectEnvFile(DB, p)
	}
	or1 := func(c int) int {
		if c == 0 {
			return 1
		}
		return c
	}

	snap := ComposeSnapshotDir(name, version)
	envFile := currentEnvFile()
	captured := captureComposeMounts(name)
	if fileExists(compose.OverrideFilePath(name)) {
		log("── docker compose down (current version) ──")
		code := runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, false, envFile, "down"), "")
		if aborted(jobKey) || code != 0 {
			fail(or1(code), fmt.Sprintf("── down failed (exit %d) — rollback stopped ──", code))
			return
		}
	}

	logf(log, "── restoring v%d snapshot ──", version)
	os.RemoveAll(projectDir)
	if err := copyTree(snap, projectDir, false); err != nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}

	log("── re-provisioning services + nginx ──")
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}
	text, err := readText(compose.ComposeFilePath(name))
	if err != nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}
	if _, err := ProvisionCompose(p, text, nil); err != nil {
		if e, ok := apierr.As(err); ok {
			fail(1, fmt.Sprintf("── re-provision failed: %s ──", e.Detail))
		} else {
			fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		}
		return
	}

	envFile = currentEnvFile()
	logf(log, "── docker compose up (v%d) ──", version)
	code := composeUp(name, projectDir, envFile, jobKey, logPath, captured)
	if aborted(jobKey) || code != 0 {
		fail(or1(code), fmt.Sprintf("── up failed (exit %d) ──", code))
		return
	}

	p, err = models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}
	healthy := composeVerify(p, log)
	target, err := models.GetVersion(DB, p.ID, version)
	if err != nil || target == nil {
		fail(1, fmt.Sprintf("── rollback error: version %d vanished ──", version))
		return
	}
	target.Status = models.VersionActive
	if err := target.Save(DB); err != nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}
	if err := archiveOtherVersions(p, version, log, ""); err != nil {
		fail(1, fmt.Sprintf("── rollback error: %v ──", err))
		return
	}
	logf(log, "── rolled back to v%d ──", version)
	if dataBackupID != nil {
		restoreVersionData(projectID, *dataBackupID, jobKey, log)
	}
	if healthy {
		finishCode(jobKey, 0, false)
	} else {
		finishCode(jobKey, 1, false)
	}
}

// ── startup backfills ───────────────────────────────────────────────────────────

// BackfillComposeVersions gives pre-versioning compose projects an active v1 (retag their
// running containers' images, pin, snapshot). Best-effort; returns projects backfilled.
func BackfillComposeVersions() int {
	projects, err := models.ProjectsWhere(DB, `deploy_mode = 'compose' AND version_counter = 0`)
	if err != nil {
		return 0
	}
	n := 0
	for _, p := range projects {
		if backfillComposeProject(p) {
			n++
		}
	}
	return n
}

func backfillComposeProject(p *models.Project) bool {
	versions, _ := models.ListVersions(DB, p.ID)
	services, _ := models.ListServices(DB, p.ID)
	if len(versions) > 0 || len(services) == 0 {
		return false
	}
	name := p.Name
	projectDir := absProjectDir(name)
	if !fileExists(compose.ComposeFilePath(name)) {
		return false
	}
	images := map[string]string{}
	for _, s := range services {
		r := run(HostOf(name), "docker", "inspect", "--format", "{{.Image}}", s.ContainerName)
		if !r.OK() {
			return false
		}
		images[s.Name] = strings.TrimSpace(r.Stdout)
	}
	for _, svc := range sortedKeys(images) {
		if r := run(HostOf(name), "docker", "tag", images[svc], ComposeVersionTag(name, svc, 1)); !r.OK() {
			return false
		}
	}
	if writePinFile(projectDir, name, 1, sortedKeys(images)) != nil {
		return false
	}
	if snapshotProject(projectDir, ComposeSnapshotDir(name, 1)) != nil {
		return false
	}
	v := &models.ProjectVersion{ProjectID: p.ID, Version: 1, Status: models.VersionActive}
	if v.Insert(DB) != nil {
		return false
	}
	p.VersionCounter = 1
	return p.Save(DB) == nil
}

// BackfillUnexposedServices adds rows for compose services that predate unexposed-service
// tracking. Returns rows inserted.
func BackfillUnexposedServices() int {
	projects, err := models.ProjectsWhere(DB, `deploy_mode = 'compose'`)
	if err != nil {
		return 0
	}
	inserted := 0
	for _, p := range projects {
		text, err := readText(compose.ComposeFilePath(p.Name))
		if err != nil {
			continue
		}
		parsed, err := compose.ParseServices(text)
		if err != nil {
			continue
		}
		existing := map[string]bool{}
		rows, _ := models.ListServices(DB, p.ID)
		for _, r := range rows {
			existing[r.Name] = true
		}
		for _, s := range parsed {
			if existing[s.Name] || s.Exposed {
				continue
			}
			row := &models.ComposeService{ProjectID: p.ID, Name: s.Name, Exposed: false,
				ContainerName: fmt.Sprintf("freeholdy_%s_%s", p.Name, s.Name), Websocket: s.Websocket, Proxy: "http"}
			if row.Insert(DB) == nil {
				inserted++
			}
		}
	}
	return inserted
}
