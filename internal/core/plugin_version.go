package core

// Plugin versions: which plugin a project came from, which plugin version its active
// version runs, and whether the catalog offers a newer one.
//
// projects.plugin_name records the plugin (its directory name) and
// projects.plugin_staged_version the version whose files are in the project dir. A promoted
// deploy copies the staged version into project_versions.plugin_version, so the installed
// version is the active version's — a failed build never claims the new version, and a
// rollback shows the version it went back to.

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/plugin"
)

// PluginState is a plugin project's version standing.
type PluginState struct {
	Name string
	// Version is the active version's plugin version; "" = unknown (installed before
	// plugin versions existed, or never deployed).
	Version string
	// Latest is the catalog's version; "" when the plugin is gone or has none.
	Latest          string
	UpdateAvailable bool
	// System plugins are updated with freeholdy itself (update.sh), never from here.
	System bool
}

// PluginStateOf returns p's plugin standing, or nil when p is not (any longer) a plugin
// project: no plugin_name, or a later deploy of other files turned its source away from
// "plugin".
func PluginStateOf(p *models.Project) *PluginState {
	if p.PluginName == nil || *p.PluginName == "" || p.Source == nil || *p.Source != "plugin" {
		return nil
	}
	st := &PluginState{Name: *p.PluginName}
	if v, err := models.ActiveVersion(DB, p.ID); err == nil && v != nil && v.PluginVersion != nil {
		st.Version = *v.PluginVersion
	}
	if pl := plugin.Get(st.Name); pl != nil {
		st.Latest = pl.Version
		st.System = pl.Type == "system"
	}
	st.UpdateAvailable = !st.System && st.Latest != "" && p.DeployMode != "pending" &&
		(st.Version == "" || plugin.CompareVersions(st.Latest, st.Version) > 0)
	return st
}

// BackfillPluginNames attributes plugin rows created before projects.plugin_name existed
// to the plugin they were installed from, by the files it staged. Rows that match no plugin,
// or more than one, are left alone (no update is offered for them). Returns rows filled.
func BackfillPluginNames() int {
	projects, err := models.ProjectsWhere(DB, `source = 'plugin' AND plugin_name IS NULL`)
	if err != nil || len(projects) == 0 {
		return 0
	}
	catalog := plugin.List()
	n := 0
	for _, p := range projects {
		name := InferPlugin(p, catalog)
		if name == "" {
			continue
		}
		p.PluginName = &name
		if p.Save(DB) == nil {
			n++
		}
	}
	return n
}

// InferPlugin names the plugin of catalog that p's project dir was staged from, or "".
//   - compose: the plugin's compose services must be exactly p's. Among those, the plugin
//     with the largest share of its top-level files present in the dir wins. A plugin may
//     have gained files since the project was installed, so not all are required, but at
//     least half are, and a tie is no answer.
//   - dockerfile: the Dockerfile must be identical, and exactly one plugin may match.
func InferPlugin(p *models.Project, catalog []*plugin.Plugin) string {
	dir := compose.ProjectDir(p.Name)
	var services []string
	if p.DeployMode == "compose" {
		rows, err := models.ListServices(DB, p.ID)
		if err != nil || len(rows) == 0 {
			return ""
		}
		for _, s := range rows {
			services = append(services, s.Name)
		}
		sort.Strings(services)
	}
	best, bestScore, tie := "", 0.0, false
	var dockerMatches []string
	for _, pl := range catalog {
		if pl.DeployMode != p.DeployMode {
			continue
		}
		if p.DeployMode != "compose" {
			want, err1 := os.ReadFile(pl.Dockerfile)
			got, err2 := os.ReadFile(filepath.Join(dir, "Dockerfile"))
			if err1 == nil && err2 == nil && bytes.Equal(want, got) {
				dockerMatches = append(dockerMatches, pl.ID)
			}
			continue
		}
		score := composePluginScore(pl, dir, services)
		switch {
		case score < 0.5:
		case score > bestScore:
			best, bestScore, tie = pl.ID, score, false
		case score == bestScore:
			tie = true
		}
	}
	if p.DeployMode != "compose" {
		if len(dockerMatches) == 1 {
			return dockerMatches[0]
		}
		if len(dockerMatches) > 1 {
			log.Printf("plugin backfill: '%s' matches several plugins (%s) — left unattributed", p.Name, strings.Join(dockerMatches, ", "))
		}
		return ""
	}
	if tie {
		log.Printf("plugin backfill: '%s' matches several plugins equally — left unattributed", p.Name)
		return ""
	}
	return best
}

// composePluginScore is the share of pl's staged top-level entries present in dir, or -1
// when pl's compose services are not exactly services.
func composePluginScore(pl *plugin.Plugin, dir string, services []string) float64 {
	text, err := os.ReadFile(pl.ComposeFile)
	if err != nil {
		return -1
	}
	parsed, err := compose.ParseServices(string(text))
	if err != nil {
		return -1
	}
	var names []string
	for _, s := range parsed {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	if strings.Join(names, "\n") != strings.Join(services, "\n") {
		return -1
	}
	entries, err := os.ReadDir(pl.Dir)
	if err != nil {
		return -1
	}
	total, present := 0, 0
	for _, e := range entries {
		if n := e.Name(); n == "plugin.json" || n == "ABOUT.md" {
			continue
		}
		total++
		if _, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil {
			present++
		}
	}
	if total == 0 {
		return -1
	}
	return float64(present) / float64(total)
}
