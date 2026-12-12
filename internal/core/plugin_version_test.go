package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Old plugin rows are attributed by their files; the version standing then offers an update
// because the installed version is unknown, and stops offering it once the active version
// carries the catalog's.
func TestPluginBackfillAndState(t *testing.T) {
	initTestDB(t)
	root := t.TempDir()
	config.S.PluginsDir = filepath.Join(root, "plugins")
	config.S.ProjectsDir = filepath.Join(root, "projects")
	pl := config.S.PluginsDir
	writeFile(t, pl+"/cache/plugin.json", `{"version": "1.2.0", "deploy_mode": "compose"}`)
	writeFile(t, pl+"/cache/docker-compose.yml", "services:\n  redis:\n    image: redis:8\n")
	writeFile(t, pl+"/cache/start.sh", "#!/bin/sh")
	writeFile(t, pl+"/other/plugin.json", `{"version": "1.0.0", "deploy_mode": "compose"}`)
	writeFile(t, pl+"/other/docker-compose.yml", "services:\n  db:\n    image: postgres\n")
	writeFile(t, pl+"/help/plugin.json", `{"version": "2.0.0"}`)
	writeFile(t, pl+"/help/Dockerfile", "FROM nginx\n")

	mk := func(name, mode string, services ...string) *models.Project {
		p := models.NewProject(name)
		p.DeployMode = mode
		p.Type = "plugin"
		p.Source = strPtr("plugin")
		if err := p.Insert(DB); err != nil {
			t.Fatal(err)
		}
		for _, s := range services {
			svc := &models.ComposeService{ProjectID: p.ID, Name: s, ContainerName: "c_" + s, Proxy: "http"}
			if err := svc.Insert(DB); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	pj := config.S.ProjectsDir
	mk("cache-a", "compose", "redis")
	writeFile(t, pj+"/cache-a/docker-compose.yml", "changed since")
	writeFile(t, pj+"/cache-a/start.sh", "x")
	mk("cache-b", "compose", "redis") // installed before the plugin gained start.sh: still a match
	writeFile(t, pj+"/cache-b/docker-compose.yml", "x")
	mk("cache-c", "compose", "redis", "extra") // other services: not a match
	writeFile(t, pj+"/cache-c/docker-compose.yml", "x")
	writeFile(t, pj+"/cache-c/start.sh", "x")
	mk("bare", "compose", "redis") // none of the plugin's files: not a match
	mk("site", "dockerfile")
	writeFile(t, pj+"/site/Dockerfile", "FROM nginx\n")
	mk("site2", "dockerfile")
	writeFile(t, pj+"/site2/Dockerfile", "FROM nginx:edited\n")

	if n := BackfillPluginNames(); n != 3 {
		t.Fatalf("backfilled %d rows, want 3", n)
	}
	got := map[string]string{}
	for _, name := range []string{"cache-a", "cache-b", "cache-c", "bare", "site", "site2"} {
		p, _ := models.GetProject(DB, name)
		got[name] = models.Deref(p.PluginName)
	}
	if got["cache-a"] != "cache" || got["cache-b"] != "cache" || got["cache-c"] != "" || got["bare"] != "" ||
		got["site"] != "help" || got["site2"] != "" {
		t.Fatalf("plugin names = %v", got)
	}

	p, _ := models.GetProject(DB, "cache-a")
	st := PluginStateOf(p)
	if st == nil || st.Version != "" || st.Latest != "1.2.0" || !st.UpdateAvailable {
		t.Fatalf("unknown version must offer the update: %+v", st)
	}
	v := &models.ProjectVersion{ProjectID: p.ID, Version: 1, Status: models.VersionActive, PluginVersion: strPtr("1.2.0")}
	if err := v.Insert(DB); err != nil {
		t.Fatal(err)
	}
	if st := PluginStateOf(p); st.Version != "1.2.0" || st.UpdateAvailable {
		t.Fatalf("latest installed must not offer an update: %+v", st)
	}
	v.PluginVersion = strPtr("1.10.0") // newer than the catalog: never a downgrade
	v.Save(DB)
	if st := PluginStateOf(p); st.UpdateAvailable {
		t.Fatalf("a downgrade was offered: %+v", st)
	}
	v.PluginVersion = strPtr("1.1.9")
	v.Save(DB)
	if st := PluginStateOf(p); !st.UpdateAvailable {
		t.Fatalf("an older version must offer the update: %+v", st)
	}

	// A later upload of other files ends the plugin's updates.
	p.Source = strPtr("folder")
	p.Save(DB)
	if PluginStateOf(p) != nil {
		t.Fatal("a project no longer from its plugin must have no plugin state")
	}
}
