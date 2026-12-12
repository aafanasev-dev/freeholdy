package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/image"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
	"github.com/aafanasev-dev/freeholdy/internal/shell"
)

// Blue/green deploys with archived versions — the port of deploy_service.py.
//
// Dockerfile mode: every deploy builds `freeholdy_{name}:v{N}` into container
// `freeholdy_{name}_v{N}` on its own loopback port, runs it, and only then switches nginx
// to it. The previous version is kept stopped (`inactive`) for a fast rollback; older ones
// are `archived` (image kept, container removed, port freed) up to Project.backup_limit.
// The build+run is a bash job; the nginx switch and version bookkeeping run in Go once it
// succeeds, both writing to one log under the stable job key `freeholdy_{name}`.

// DeployJobKey is the version-independent key a dockerfile deploy/rollback registers under.
func DeployJobKey(name string) string { return "freeholdy_" + name }

// VersionNames is (image, container) of version n.
func VersionNames(name string, n int) (string, string) {
	return fmt.Sprintf("freeholdy_%s:v%d", name, n), fmt.Sprintf("freeholdy_%s_v%d", name, n)
}

// ProjectJobKey is the job key a project's deploys run under, by mode.
func ProjectJobKey(p *models.Project) string {
	if p.DeployMode == "compose" {
		return ComposeJobKey(p.Name)
	}
	return DeployJobKey(p.Name)
}

func q(s string) string { return shell.Quote(s) }

func envFlag(envFile string) string {
	if envFile == "" || !fileExists(envFile) {
		return ""
	}
	return "--env-file " + q(envFile) + " "
}

func portFlag(bindIP string, local, container *int) string {
	if local == nil || container == nil {
		return ""
	}
	return fmt.Sprintf("-p %s:%d:%d ", bindIP, *local, *container)
}

func runLine(bindIP, container, img, envFile string, local, cport *int) string {
	return fmt.Sprintf(`docker run --detach --name %s --restart unless-stopped "${VOLS[@]}" %s%s%s`,
		q(container), envFlag(envFile), portFlag(bindIP, local, cport), q(img))
}

// volumeLines mount every VOLUME of img from the project's named volumes, migrating data
// from previous (the container being replaced, may be "") the first time; previous is
// started again if the script then fails.
func volumeLines(project, img, previous string) []string {
	lines := docker.NamedVolumeLines(project, img, previous, config.S.VolumeHelperImage)
	return append(lines, docker.RestartSourceLines(previous)...)
}

// checkRunLines: when the migration stopped previous, make sure the new container stays
// up before the script succeeds, so a crash-looping one fails here (and the trap starts
// previous again) instead of leaving both down.
func checkRunLines(container string) []string {
	return []string{
		`if [ "$FH_STOPPED" = 1 ]; then`,
		`  sleep 3`,
		fmt.Sprintf(`  if [ "$(docker container inspect -f '{{.State.Running}}' %s 2>/dev/null)" != true ]; then`, q(container)),
		fmt.Sprintf(`    echo "── %s is not running ──"; false`, container),
		`  fi`,
		`fi`,
	}
}

// deployScript is install.sh (optional) → docker build (or load an archive) → docker run.
func deployScript(project, bindIP, projectDir, installScript, pluginDir, img, container string, local, cport *int,
	envFile, previous, archive string) []string {
	dockerfile := filepath.Join(projectDir, "Dockerfile")
	lines := []string{"set -e"}
	if installScript != "" && fileExists(installScript) {
		pd := pluginDir
		if pd == "" {
			pd = projectDir
		}
		lines = append(lines,
			`echo "── running install.sh ──"`,
			"cd "+q(projectDir),
			fmt.Sprintf("PLUGIN_DIR=%s PROJECT_DIR=%s bash %s", q(pd), q(projectDir), q(installScript)))
	}
	if archive != "" {
		lines = append(lines, loadLines(archive, img)...)
	} else {
		lines = append(lines,
			fmt.Sprintf(`echo "── docker build %s ──"`, img),
			fmt.Sprintf("docker build --progress=plain -t %s -f %s %s", q(img), q(dockerfile), q(projectDir)))
	}
	lines = append(lines,
		fmt.Sprintf(`echo "── docker run %s ──"`, container),
		fmt.Sprintf("docker rm -f %s >/dev/null 2>&1 || true", q(container)))
	lines = append(lines, volumeLines(project, img, previous)...)
	lines = append(lines, runLine(bindIP, container, img, envFile, local, cport))
	lines = append(lines, checkRunLines(container)...)
	return []string{"bash", "-c", strings.Join(lines, "\n")}
}

// rollbackScript recreates a rollback target's container from its retained image (an
// inactive version too: a stopped container's environment is frozen at creation).
func rollbackScript(project, bindIP, targetStatus, img, container string, local, cport *int, envFile, previous string) []string {
	what := "recreating"
	if targetStatus == models.VersionInactive {
		what = "restarting"
	}
	lines := []string{
		"set -e",
		fmt.Sprintf(`echo "── %s %s from %s ──"`, what, container, img),
		fmt.Sprintf("docker rm -f %s >/dev/null 2>&1 || true", q(container)),
	}
	lines = append(lines, volumeLines(project, img, previous)...)
	lines = append(lines, runLine(bindIP, container, img, envFile, local, cport))
	lines = append(lines, checkRunLines(container)...)
	return []string{"bash", "-c", strings.Join(lines, "\n")}
}

// loadLines replace `docker build` for an uploaded `docker save` archive: load it, tag the
// loaded image as img, and put back whatever the archive's own RepoTags pointed at before
// (or remove them), so an archive tagged postgres:16 cannot repoint a tag other projects
// run. The archive is deleted when the script exits.
func loadLines(archive, img string) []string {
	var tags []string
	if info, err := image.Inspect(archive); err == nil {
		tags = info.RepoTags
	}
	lines := []string{
		fmt.Sprintf("trap 'rm -f %s' EXIT", q(archive)),
		fmt.Sprintf(`echo "── docker load (%s) ──"`, filepath.Base(archive)),
		"declare -A FH_PREV=()",
	}
	for _, t := range tags {
		lines = append(lines, fmt.Sprintf("FH_PREV[%s]=$(docker image inspect -f '{{.Id}}' %s 2>/dev/null || true)", q(t), q(t)))
	}
	lines = append(lines,
		fmt.Sprintf("FH_OUT=$(docker load -i %s)", q(archive)),
		`echo "$FH_OUT"`,
		"FH_REF=$(printf '%s\n' \"$FH_OUT\" | sed -n 's/^Loaded image\\( ID\\)\\{0,1\\}: //p' | tail -n 1)",
		`if [ -z "$FH_REF" ]; then echo "docker load reported no image" >&2; exit 1; fi`,
		fmt.Sprintf(`echo "── tag $FH_REF → %s ──"`, img),
		fmt.Sprintf(`docker tag "$FH_REF" %s`, q(img)),
		`for t in "${!FH_PREV[@]}"; do`,
		`  if [ -n "${FH_PREV[$t]}" ]; then docker tag "${FH_PREV[$t]}" "$t";`,
		`  else docker rmi "$t" >/dev/null 2>&1 || true; fi`,
		"done",
	)
	return lines
}

// ── job spawning + finalize ──────────────────────────────────────────────────────

type promoteFunc func(log func(string)) error

// spawn runs argv streaming to one log registered under jobKey, then — once it exits 0 and
// verifyContainer is running — runs promote (nginx switch + bookkeeping) in the
// background. cleanup runs when the job fails or is aborted.
func spawn(h host.Host, jobKey string, argv []string, verifyContainer string, promote promoteFunc, cleanup func()) (string, error) {
	logf, err := jobs.NewLogFile("deploy")
	if err != nil {
		return "", err
	}
	proc, err := h.Start(host.StartCmd{Argv: argv, Stdout: logf, Stderr: logf})
	if err != nil {
		logf.Close()
		return "", err
	}
	jobs.RegisterExternal(jobKey, "deploy", argv, proc, logf.Name())
	go func() {
		code := proc.Wait()
		logf.Sync()
		logf.Close()
		finalize(h, jobKey, code, logf.Name(), verifyContainer, promote, cleanup)
	}()
	return jobKey, nil
}

func finalize(h host.Host, jobKey string, code int, logPath, verifyContainer string, promote promoteFunc, cleanup func()) {
	log := func(msg string) { appendLog(logPath, msg) }
	fail := func(c int, aborted bool) {
		if cleanup != nil {
			cleanup()
		}
		jobs.Finish(jobKey, &c, aborted)
	}
	if job := jobs.Get(jobKey); job != nil && job.Status() == jobs.Aborted {
		log("── aborted — current version kept ──")
		fail(code, true)
		return
	}
	if code != 0 {
		logf(log, "── failed (exit %d) — current version kept ──", code)
		fail(code, false)
		return
	}
	if st := docker.ContainerStatus(h, verifyContainer); st != "running" {
		logf(log, "── container '%s' is not running (%s) — keeping current version ──", verifyContainer, st)
		fail(1, false)
		return
	}
	var perr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				perr = fmt.Errorf("%v", r)
			}
		}()
		perr = promote(log)
	}()
	if perr != nil {
		logf(log, "── post-deploy error: %v ──", perr)
		one := 1
		jobs.Finish(jobKey, &one, false)
		return
	}
	zero := 0
	jobs.Finish(jobKey, &zero, false)
}

// ── version bookkeeping ──────────────────────────────────────────────────────────

func switchNginx(p *models.Project, port int, log func(string)) {
	ep := []nginx.Endpoint{{Upstream: HostFor(p).BindIP(), Subdomain: p.EffectiveDomain(), LocalPort: port, Websocket: p.Websocket}}
	logf(log, "── switching nginx → 127.0.0.1:%d ──", port)
	if p.SSLEnabled {
		nginx.WriteSSLConfig(p.Name, ep)
	} else {
		nginx.WriteHTTPConfig(p.Name, ep)
	}
}

// demoteOthers: old active → inactive (stopped), old inactive → archived (container
// removed, port freed), then prune archived beyond backup_limit.
func demoteOthers(p *models.Project, keep int, log func(string)) error {
	versions, err := models.VersionsByID(DB, p.ID)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if v.Version == keep {
			continue
		}
		switch v.Status {
		case models.VersionActive:
			logf(log, "── stopping v%d (now inactive) ──", v.Version)
			docker.StopContainerSync(HostFor(p), deref(v.ContainerName))
			v.Status = models.VersionInactive
		case models.VersionInactive:
			logf(log, "── archiving v%d (removing container, keeping image) ──", v.Version)
			docker.RemoveContainer(HostFor(p), deref(v.ContainerName))
			v.LocalPort = nil
			v.Status = models.VersionArchived
		default:
			continue
		}
		if err := v.Save(DB); err != nil {
			return err
		}
	}
	return pruneArchived(p, log)
}

func archivedOldestFirst(projectID int64) ([]*models.ProjectVersion, error) {
	vs, err := models.VersionsWhere(DB, `project_id = ? AND status = 'archived'`, projectID)
	if err != nil {
		return nil, err
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].Version < vs[j].Version })
	return vs, nil
}

func pruneArchived(p *models.Project, log func(string)) error {
	archived, err := archivedOldestFirst(p.ID)
	if err != nil {
		return err
	}
	for i := 0; i < len(archived)-p.BackupLimit; i++ {
		v := archived[i]
		logf(log, "── pruning archived v%d (limit %d) ──", v.Version, p.BackupLimit)
		if v.ContainerName != nil {
			docker.RemoveContainer(HostFor(p), *v.ContainerName)
		}
		if v.ImageName != nil {
			docker.RemoveImage(HostFor(p), *v.ImageName)
		}
		if err := models.DeleteVersion(DB, v.ID); err != nil {
			return err
		}
	}
	return nil
}

// backupAfterDeploy starts the on-deploy backup when the project asked for one; it never
// fails the deploy.
func backupAfterDeploy(projectID int64, version int, log func(string)) {
	defer func() {
		if r := recover(); r != nil {
			logf(log, "── on-deploy backup could not start: %v ──", r)
		}
	}()
	if AfterDeploy(projectID, version) {
		logf(log, "── on-deploy backup of v%d started ──", version)
	}
}

// EnforceBackupLimit prunes archived versions beyond the limit now (after it is lowered).
func EnforceBackupLimit(projectID int64) error {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		return err
	}
	nop := func(string) {}
	if p.DeployMode == "compose" {
		return composePruneArchived(p, nop)
	}
	return pruneArchived(p, nop)
}

// ── entry points ─────────────────────────────────────────────────────────────────

// BluegreenDeploy builds + runs the next version of a dockerfile project, then switches
// nginx to it and shuffles/prunes older versions. installScript/pluginDir come from a
// plugin install; imageArchive (an uploaded `docker save`) replaces the build.
func BluegreenDeploy(projectID int64, installScript, pluginDir, imageArchive string) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	name := p.Name
	n := p.VersionCounter + 1
	first := p.VersionCounter == 0
	img, container := VersionNames(name, n)
	var green *int
	if p.LocalPort != nil { // not headless
		if first {
			green = intPtr(*p.LocalPort)
		} else {
			port, err := NextPort(nil)
			if err != nil {
				return "", err
			}
			green = &port
		}
	}
	activeContainer := ""
	if !first {
		activeContainer = deref(p.ContainerName)
	}
	projectDir := absProjectDir(name)
	if _, err := env.Materialize(DB, p); err != nil {
		return "", err
	}
	envFile := env.ProjectEnvFile(DB, p)

	argv := deployScript(name, HostOf(name).BindIP(), projectDir, installScript, pluginDir, img, container, green, p.ContainerPort,
		envFile, activeContainer, imageArchive)

	promote := func(log func(string)) error {
		p2, err := models.GetProjectByID(DB, projectID)
		if err != nil {
			return err
		}
		v := &models.ProjectVersion{ProjectID: p2.ID, Version: n, ImageName: strPtr(img),
			ContainerName: strPtr(container), LocalPort: green, Status: models.VersionActive,
			PluginVersion: p2.PluginStagedVersion}
		if err := v.Insert(DB); err != nil {
			return err
		}
		p2.VersionCounter = n
		if !first && green != nil {
			switchNginx(p2, *green, log)
		}
		p2.LocalPort = green
		p2.ContainerName = strPtr(container)
		p2.ImageName = strPtr(img)
		if err := p2.Save(DB); err != nil {
			return err
		}
		if err := demoteOthers(p2, n, log); err != nil {
			return err
		}
		logf(log, "── v%d is now active ──", n)
		logWarnings(p2, log)
		backupAfterDeploy(projectID, n, log)
		return nil
	}
	cleanup := func() {
		docker.RemoveContainer(HostOf(name), container)
		docker.RemoveImage(HostOf(name), img)
		if imageArchive != "" && isFile(imageArchive) {
			os.Remove(imageArchive)
		}
	}
	h := SyncedHost(name)
	key, err := spawn(h, DeployJobKey(name), argv, container, promote, cleanup)
	if h.Name() != "" && imageArchive != "" {
		// The node got its own copy before the job started (and its trap deletes it);
		// the main server's copy is no longer needed.
		os.Remove(imageArchive)
	}
	return key, err
}

// RollbackToVersion makes an inactive/archived version active again: recreate its
// container from the retained image with the current env, switch nginx, re-shuffle
// statuses. dataBackupID (optional) also restores that archive's volumes and env.
func RollbackToVersion(projectID int64, version int, dataBackupID *int64) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	name := p.Name
	target, err := models.GetVersion(DB, p.ID, version)
	if err != nil {
		return "", err
	}
	if target == nil {
		return "", fmt.Errorf("version %d not found", version)
	}
	var targetPort, newPort *int
	switch {
	case p.LocalPort == nil: // headless
	case target.Status == models.VersionInactive && target.LocalPort != nil:
		targetPort = intPtr(*target.LocalPort)
	default:
		port, err := NextPort(nil)
		if err != nil {
			return "", err
		}
		newPort, targetPort = &port, &port
	}
	activeContainer := ""
	if deref(p.ContainerName) != deref(target.ContainerName) {
		activeContainer = deref(p.ContainerName)
	}
	if _, err := env.Materialize(DB, p); err != nil {
		return "", err
	}
	envFile := env.ProjectEnvFile(DB, p)
	jobKey := DeployJobKey(name)
	container := deref(target.ContainerName)
	argv := rollbackScript(name, HostOf(name).BindIP(), target.Status, deref(target.ImageName), container, targetPort, p.ContainerPort,
		envFile, activeContainer)

	promote := func(log func(string)) error {
		p2, err := models.GetProjectByID(DB, projectID)
		if err != nil {
			return err
		}
		tgt, err := models.GetVersion(DB, p2.ID, version)
		if err != nil || tgt == nil {
			return fmt.Errorf("version %d vanished", version)
		}
		if newPort != nil {
			tgt.LocalPort = intPtr(*newPort)
		} else if targetPort == nil {
			tgt.LocalPort = nil
		}
		var port *int
		if targetPort != nil {
			port = tgt.LocalPort
		}
		if port != nil {
			switchNginx(p2, *port, log)
		}
		p2.LocalPort = port
		p2.ContainerName = tgt.ContainerName
		p2.ImageName = tgt.ImageName
		tgt.Status = models.VersionActive
		if err := tgt.Save(DB); err != nil {
			return err
		}
		if err := p2.Save(DB); err != nil {
			return err
		}
		if err := demoteOthers(p2, version, log); err != nil {
			return err
		}
		logf(log, "── rolled back to v%d ──", version)
		if dataBackupID != nil {
			restoreVersionData(projectID, *dataBackupID, jobKey, log)
		}
		return nil
	}
	return spawn(SyncedHost(name), jobKey, argv, container, promote, nil)
}
