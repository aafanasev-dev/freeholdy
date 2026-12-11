package core

import (
	"fmt"
	"os"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
)

// DeleteResult is DELETE /projects/{name}'s outcome.
type DeleteResult struct {
	Status  string
	Message string
	Details []string
}

func record(ok bool, msg string, details, errs *[]string) {
	*details = append(*details, msg)
	if !ok {
		*errs = append(*errs, msg)
	}
}

func teardownCompose(p *models.Project, details, errs *[]string) {
	name := p.Name
	jobs.Abort(ComposeJobKey(name))
	cdir := absProjectDir(name)
	if fileExists(compose.OverrideFilePath(name)) {
		r := run(HostFor(p), docker.ComposeCmd(name, cdir, env.ProjectEnvFile(DB, p), "down", "--rmi", "all")...)
		status := "ok"
		if !r.OK() {
			status = "warning"
		}
		*details = append(*details, fmt.Sprintf("docker compose down (%s)", status))
		if !r.OK() {
			*errs = append(*errs, "compose down: "+strings.TrimSpace(r.Stderr))
		}
	}
	services, _ := models.ListServices(DB, p.ID)
	for _, s := range services {
		if docker.ContainerStatus(HostOf(name), s.ContainerName) != "not_found" {
			ok, msg := docker.RemoveContainer(HostOf(name), s.ContainerName)
			record(ok, msg, details, errs)
		}
	}
	versions, _ := models.ListVersions(DB, p.ID)
	if removed := RemoveAllComposeVersionArtifacts(name); removed > 0 || len(versions) > 0 {
		*details = append(*details, fmt.Sprintf("Removed %d retained version image tag(s) + snapshots", removed))
	}
	if isDir(cdir) {
		os.RemoveAll(cdir)
		*details = append(*details, fmt.Sprintf("Compose directory '%s' removed", cdir))
	}
	env.RemoveProject(name)
}

func teardownDockerfile(p *models.Project, details, errs *[]string) {
	jobs.Abort(DeployJobKey(p.Name))
	seenC, seenI := map[string]bool{}, map[string]bool{}
	versions, _ := models.VersionsByID(DB, p.ID)
	for _, v := range versions {
		if c := deref(v.ContainerName); c != "" && !seenC[c] {
			seenC[c] = true
			ok, msg := docker.RemoveContainer(HostFor(p), c)
			record(ok, msg, details, errs)
		}
		if i := deref(v.ImageName); i != "" && !seenI[i] {
			seenI[i] = true
			ok, msg := docker.RemoveImage(HostFor(p), i)
			record(ok, msg, details, errs)
		}
	}
	if c := deref(p.ContainerName); c != "" && !seenC[c] {
		ok, msg := docker.RemoveContainer(HostFor(p), c)
		record(ok, msg, details, errs)
	}
	if i := deref(p.ImageName); i != "" && !seenI[i] {
		ok, msg := docker.RemoveImage(HostFor(p), i)
		record(ok, msg, details, errs)
	}
	pdir := absProjectDir(p.Name)
	if isDir(pdir) {
		os.RemoveAll(pdir)
		*details = append(*details, fmt.Sprintf("Project directory '%s' removed", pdir))
	}
	env.RemoveProject(p.Name)
}

func teardownVolumes(h host.Host, volumes []VolumeInfo, del bool, details, errs *[]string) {
	if len(volumes) == 0 {
		return
	}
	var all, external, removable []string
	for _, v := range volumes {
		all = append(all, v.Name)
		if v.External {
			external = append(external, v.Name)
		} else {
			removable = append(removable, v.Name)
		}
	}
	if !del {
		*details = append(*details, "Volumes kept on disk: "+strings.Join(all, ", "))
		return
	}
	if len(external) > 0 {
		*details = append(*details, "External volumes kept (not owned by this project): "+strings.Join(external, ", "))
	}
	if len(removable) > 0 {
		d, e := RemoveVolumes(h, removable)
		*details = append(*details, d...)
		*errs = append(*errs, e...)
	}
}

// TeardownNginx removes a project's nginx config and reloads nginx; it always runs.
func TeardownNginx(name string, details, errs *[]string) {
	defer func() {
		if r := recover(); r != nil {
			*errs = append(*errs, fmt.Sprintf("Failed to remove nginx config: %v", r))
		}
	}()
	nginx.RemoveConfig(name)
	*details = append(*details, fmt.Sprintf("Nginx config 'freeholdy_%s.conf' removed", name))
	if ok, msg := nginx.TestConfig(); ok {
		nginx.Reload()
		*details = append(*details, "Nginx reloaded")
	} else {
		*errs = append(*errs, "Nginx config test failed after removal: "+msg)
	}
}

func guard(errs *[]string, prefix string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			*errs = append(*errs, fmt.Sprintf("%s: %v", prefix, r))
		}
	}()
	fn()
}

// DeleteProject is the full teardown: docker resources, volumes, nginx, then the row.
// Every phase runs even if an earlier one fails. The project's backups are kept as an
// orphaned backup set (deployable later) unless deleteBackups.
func DeleteProject(p *models.Project, deleteVolumes, deleteBackups bool) (DeleteResult, error) {
	var details, errs []string
	name := p.Name
	var volumes []VolumeInfo
	guard(&errs, "Volume lookup error", func() { volumes = ListProjectVolumes(p, false, false) })
	guard(&errs, "Docker teardown error", func() {
		if p.DeployMode == "compose" {
			teardownCompose(p, &details, &errs)
		} else {
			teardownDockerfile(p, &details, &errs)
		}
	})
	guard(&errs, "Volume teardown error", func() { teardownVolumes(HostFor(p), volumes, deleteVolumes, &details, &errs) })
	TeardownNginx(name, &details, &errs)
	if h := HostFor(p); h.Name() != "" {
		// The node's mirror of the project's trees (the main server already removed its own).
		for _, t := range projectTrees(name)[1:] {
			if err := h.RemoveAll(t); err != nil {
				errs = append(errs, fmt.Sprintf("Removing %s on node '%s': %v", t, h.Name(), err))
			}
		}
		details = append(details, fmt.Sprintf("Project files removed from node '%s'", h.Name()))
	}
	guard(&errs, "Backup teardown error", func() {
		set, err := models.FindScopeSet(DB, &p.ID)
		if err != nil || set == nil {
			return
		}
		if !deleteBackups {
			if n, _ := models.ListBackups(DB, set.ID); len(n) > 0 {
				details = append(details, fmt.Sprintf("%d backup(s) kept as backup set %d", len(n), set.ID))
			}
			return
		}
		d, err := DeleteSet(set)
		details = append(details, d...)
		if err != nil {
			errs = append(errs, "Deleting backups: "+err.Error())
		}
	})
	if err := models.DeleteProject(DB, p.ID); err != nil {
		return DeleteResult{}, err
	}
	details = append(details, fmt.Sprintf("Project '%s' deleted from database", name))
	if len(errs) == 0 {
		return DeleteResult{"ok", fmt.Sprintf("Project '%s' deleted successfully", name), details}, nil
	}
	return DeleteResult{"partial", fmt.Sprintf("Project '%s' deleted with %d warning(s)", name, len(errs)), details}, nil
}
