package core

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// Named volumes for compose stacks: the plan (compose.PlanVolumes) goes into the generated
// override, and the first `up` after it changes copies the data each new volume replaces
// (an anonymous volume, a bind directory, a renamed volume) into it, with the stack
// stopped. Every `up` of a stack goes through composeUp so that copy is never skipped.

// imageVolumes are the VOLUME paths an image declares: empty (not nil) when it declares
// none, nil when it cannot be inspected.
func imageVolumes(h host.Host, img string) []string {
	ok, out := dockerShort(h, inspectTimeout, "docker", "image", "inspect", "-f", "{{json .Config.Volumes}}", img)
	if !ok {
		return nil
	}
	var vols map[string]any
	if out != "" && out != "null" && json.Unmarshal([]byte(out), &vols) != nil {
		return nil
	}
	paths := make([]string, 0, len(vols))
	for p := range vols {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// composeVolumePlan is the stack's volume plan: its compose file plus the VOLUMEs of the
// images pinned in projectDir (none before the first build).
func composeVolumePlan(name, projectDir, composeText string) (*compose.VolumePlan, error) {
	imgVols := map[string][]string{}
	for svc, img := range compose.ReadPins(filepath.Join(projectDir, compose.PinFile)) {
		if vols := imageVolumes(HostOf(name), img); len(vols) > 0 {
			imgVols[svc] = vols
		}
	}
	plan, err := compose.PlanVolumes(name, composeText, projectDir, imgVols)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

// overrideServices are the compose.Service values the override is rendered from.
func overrideServices(p *models.Project) ([]compose.Service, error) {
	rows, err := models.ListServices(DB, p.ID)
	if err != nil {
		return nil, err
	}
	var svcs []compose.Service
	for _, s := range rows {
		svcs = append(svcs, compose.Service{Name: s.Name, Exposed: s.Exposed, LocalPort: s.LocalPort, ContainerPort: s.ContainerPort})
	}
	return svcs, nil
}

// rewriteComposeOverride regenerates a provisioned stack's override from its rows, its
// env and a fresh volume plan (after a build, the new images may declare new VOLUMEs).
func rewriteComposeOverride(p *models.Project) (*compose.VolumePlan, error) {
	projectDir := absProjectDir(p.Name)
	text, err := readText(compose.ComposeFilePath(p.Name))
	if err != nil {
		return nil, err
	}
	plan, err := composeVolumePlan(p.Name, projectDir, text)
	if err != nil {
		return nil, err
	}
	svcs, err := overrideServices(p)
	if err != nil {
		return nil, err
	}
	envFiles, err := env.Materialize(DB, p)
	if err != nil {
		return nil, err
	}
	if _, err := compose.WriteOverride(p.Name, HostFor(p).BindIP(), svcs, envFiles, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// composeMounts is what each of a stack's containers has mounted now: service → container
// path → source (a volume name, or a bind's host path). Read before a `down` removes them.
type composeMounts map[string]map[string]string

func captureComposeMounts(name string) composeMounts {
	out := composeMounts{}
	p, _ := models.GetProject(DB, name)
	if p == nil {
		return out
	}
	rows, _ := models.ListServices(DB, p.ID)
	h := HostOf(name)
	for _, s := range rows {
		ok, text := dockerShort(h, inspectTimeout, "docker", "container", "inspect", "-f", "{{json .Mounts}}", s.ContainerName)
		if !ok || text == "" {
			continue
		}
		var raw []struct {
			Type        string
			Name        string
			Source      string
			Destination string
		}
		if json.Unmarshal([]byte(text), &raw) != nil {
			continue
		}
		m := map[string]string{}
		for _, r := range raw {
			switch r.Type {
			case "volume":
				m[filepath.Clean(r.Destination)] = r.Name
			case "bind":
				m[filepath.Clean(r.Destination)] = r.Source
			}
		}
		out[s.Name] = m
	}
	return out
}

// volumeCopy is one migration: create volume, fill it from source ("" = nothing to copy).
type volumeCopy struct {
	volume, key, source string
	path                bool // source is a host directory (copied only when it exists)
}

// pendingVolumeCopies are the plan's volumes that do not exist yet, with their sources.
func pendingVolumeCopies(name string, plan *compose.VolumePlan, captured composeMounts) []volumeCopy {
	existing := ExistingVolumes(HostOf(name))
	seen := map[string]bool{}
	var out []volumeCopy
	add := func(c volumeCopy) {
		if existing[c.volume] || seen[c.volume] {
			return
		}
		seen[c.volume] = true
		out = append(out, c)
	}
	svcs := make([]string, 0, len(plan.Mounts))
	for s := range plan.Mounts {
		svcs = append(svcs, s)
	}
	sort.Strings(svcs)
	for _, svc := range svcs {
		for _, m := range plan.Mounts[svc] {
			c := volumeCopy{volume: docker.NamedVolume(name, m.Key), key: m.Key}
			switch {
			case m.From == "anon":
				c.source = captured[svc][filepath.Clean(m.Target)]
			case strings.HasPrefix(m.From, "path:"):
				c.source, c.path = strings.TrimPrefix(m.From, "path:"), true
			}
			if c.source == c.volume {
				c.source = ""
			}
			add(c)
		}
	}
	keys := make([]string, 0, len(plan.Renamed))
	for k := range plan.Renamed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(volumeCopy{volume: docker.NamedVolume(name, k), key: k, source: plan.Renamed[k]})
	}
	return out
}

// volumeCopyScript stops the stack's containers (when there is anything to copy) and
// creates + fills each pending volume.
func volumeCopyScript(name string, copies []volumeCopy, containers []string) []string {
	lines := []string{"set -e"}
	anySource := false
	for _, c := range copies {
		if c.source != "" {
			anySource = true
		}
	}
	if anySource {
		for _, c := range containers {
			lines = append(lines, fmt.Sprintf(`if [ "$(docker container inspect -f '{{.State.Running}}' %s 2>/dev/null)" = true ]; then `+
				`echo "── stopping %s to move its data into named volumes ──"; docker stop --time 10 %s >/dev/null; fi`, q(c), c, q(c)))
		}
	}
	for _, c := range copies {
		lines = append(lines,
			fmt.Sprintf(`docker volume create --label %s=%s --label %s=%s %s >/dev/null`,
				docker.VolumeProjectLabel, q(name), docker.VolumeKeyLabel, q(c.key), q(c.volume)))
		if c.source == "" {
			lines = append(lines, fmt.Sprintf(`echo "── volume %s created ──"`, c.volume))
			continue
		}
		check := strings.Join(docker.FreeCheckLines(q(c.source), config.S.VolumeHelperImage), "\n")
		cp := fmt.Sprintf("%s\ndocker run --rm -v %s:/from:ro -v %s:/to %s sh -c 'cp -a /from/. /to/'\necho \"── migrated %s → %s ──\"",
			check, q(c.source), q(c.volume), q(config.S.VolumeHelperImage), c.source, c.volume)
		if c.path {
			lines = append(lines, fmt.Sprintf("if [ -d %s ]; then\n%s\nelse echo \"── volume %s created ──\"; fi", q(c.source), cp, c.volume))
		} else {
			lines = append(lines, fmt.Sprintf("if docker volume inspect %s >/dev/null 2>&1; then\n%s\nelse echo \"── volume %s created ──\"; fi",
				q(c.source), cp, c.volume))
		}
	}
	return lines
}

// migrateComposeVolumes creates the plan's missing volumes, copying the data they
// replace; returns the phase's exit code (0 when there is nothing to do).
func migrateComposeVolumes(name string, plan *compose.VolumePlan, captured composeMounts, jobKey, logPath string) int {
	if plan == nil {
		return 0
	}
	copies := pendingVolumeCopies(name, plan, captured)
	if len(copies) == 0 {
		return 0
	}
	var containers []string
	if p, _ := models.GetProject(DB, name); p != nil {
		rows, _ := models.ListServices(DB, p.ID)
		for _, s := range rows {
			containers = append(containers, s.ContainerName)
		}
	}
	script := volumeCopyScript(name, copies, containers)
	return runPhase(SyncedHost(name), jobKey, logPath, []string{"bash", "-c", strings.Join(script, "\n")}, "")
}

// composeUp is `docker compose up -d --no-build` (pinned when a pin file exists) after
// migrating any volume the override introduces. captured nil = read the containers now
// (they still exist: stopped, not removed).
func composeUp(name, projectDir, envFile, jobKey, logPath string, captured composeMounts) int {
	if captured == nil {
		captured = captureComposeMounts(name)
	}
	if text, err := readText(compose.ComposeFilePath(name)); err == nil {
		if plan, err := composeVolumePlan(name, projectDir, text); err == nil {
			if code := migrateComposeVolumes(name, plan, captured, jobKey, logPath); code != 0 {
				return code
			}
		}
	}
	pins := fileExists(filepath.Join(projectDir, compose.PinFile))
	return runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, pins, envFile, "up", "-d", "--no-build"), "")
}
