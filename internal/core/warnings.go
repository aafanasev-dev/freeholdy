package core

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
)

// Warning is something about a project's data the user should know (ProjectResponse.warnings).
type Warning struct {
	Code    string `json:"code" doc:"writable_layer | not_backed_up"`
	Message string `json:"message"`
}

const (
	// WarnWritableLayer: a container with no project volume keeps its data in its
	// writable layer, which every redeploy discards and no backup contains.
	WarnWritableLayer = "writable_layer"
	// WarnNotBackedUp: external volumes and host paths are mounted but never backed up.
	WarnNotBackedUp = "not_backed_up"
)

// A version's image tag never changes what it points at, so its VOLUMEs are cached.
var (
	imageVolMu    sync.Mutex
	imageVolCache = map[string][]string{}
)

func cachedImageVolumes(project, img string) []string {
	key := HostOf(project).Name() + "\x00" + img
	imageVolMu.Lock()
	vols, ok := imageVolCache[key]
	imageVolMu.Unlock()
	if ok {
		return vols
	}
	vols = imageVolumes(HostOf(project), img)
	if vols != nil { // nil = not inspectable now: ask again next time
		imageVolMu.Lock()
		imageVolCache[key] = vols
		imageVolMu.Unlock()
	}
	return vols
}

// ProjectWarnings lists what the user should know about where a project's data lives.
func ProjectWarnings(p *models.Project) []Warning {
	out := []Warning{}
	switch p.DeployMode {
	case "dockerfile":
		img := deref(p.ImageName)
		if img == "" {
			return out
		}
		if vols := cachedImageVolumes(p.Name, img); vols != nil && len(vols) == 0 {
			out = append(out, Warning{WarnWritableLayer,
				"The image declares no VOLUME: anything the app writes inside its container is lost on every redeploy, restart and rollback, and is not in any backup. Add a VOLUME instruction for the paths it stores data in."})
		}
	case "compose":
		projectDir := absProjectDir(p.Name)
		text, err := readText(compose.ComposeFilePath(p.Name))
		if err != nil {
			return out
		}
		imgVols := map[string][]string{}
		for svc, img := range compose.ReadPins(filepath.Join(projectDir, compose.PinFile)) {
			imgVols[svc] = cachedImageVolumes(p.Name, img)
		}
		plan, err := compose.PlanVolumes(p.Name, text, projectDir, imgVols)
		if err != nil {
			return out
		}
		stateless := map[string]bool{}
		if svcs, err := compose.ParseServices(text); err == nil {
			for _, s := range svcs {
				stateless[s.Name] = s.Stateless
			}
		}
		rows, _ := models.ListServices(DB, p.ID)
		var bare []string
		for _, s := range rows {
			if !plan.Persistent[s.Name] && !stateless[s.Name] {
				bare = append(bare, s.Name)
			}
		}
		sort.Strings(bare)
		if len(bare) > 0 {
			out = append(out, Warning{WarnWritableLayer, fmt.Sprintf(
				"No volume for %s: anything written inside these containers is lost on every redeploy and is not in any backup.",
				strings.Join(bare, ", "))})
		}
		if len(plan.Unmanaged) > 0 {
			var items []string
			for _, u := range plan.Unmanaged {
				what := "host path"
				if u.Kind == "external" {
					what = "external volume"
				}
				items = append(items, fmt.Sprintf("%s %s → %s:%s", what, u.Source, u.Service, u.Target))
			}
			out = append(out, Warning{WarnNotBackedUp, "Not included in backups: " + strings.Join(items, "; ") + "."})
		}
	}
	return out
}

// logWarnings writes a project's warnings to a job log.
func logWarnings(p *models.Project, log func(string)) {
	for _, w := range ProjectWarnings(p) {
		logf(log, "  ⚠ %s", w.Message)
	}
}
