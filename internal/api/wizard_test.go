package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func TestInstallWizard(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // core.FreeholdyVersion reads version.json from the working directory
	os.WriteFile(filepath.Join(dir, "version.json"), []byte(`{"version":"9.8.7"}`), 0o644)
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	config.S.ProjectsDir = filepath.Join(dir, "projects")
	config.S.PluginsDir = filepath.Join(dir, "plugins")
	pdir := filepath.Join(config.S.PluginsDir, "demo")
	os.MkdirAll(pdir, 0o755)
	os.WriteFile(filepath.Join(pdir, "plugin.json"), []byte(`{"deploy_mode":"compose","interactive":true,"wizard":true}`), 0o644)
	os.WriteFile(filepath.Join(pdir, "docker-compose.yml"), []byte("services:\n  app:\n    image: x\n"), 0o644)
	os.WriteFile(filepath.Join(pdir, "install.sh"), []byte("#!/bin/bash\n"), 0o755)
	s := newTestServer(t)
	core.Init(s.DB)
	admin := mint(t, s, models.RoleAdmin)

	script := filepath.Join(core.AbsProjectDir("dm"), "install.sh")
	questions := `{"protocol":1,"title":"Demo","fields":[
		{"name":"mode","type":"select","options":["a","b"],"default":"a"},
		{"name":"port","type":"int","required":true,"show_if":{"mode":["b"]}}]}`
	f := (&runner.Fake{}).
		On("bash "+script+" questions", runner.Result{Stdout: questions}).
		On("bash "+script+" validate", runner.Result{Stdout: `{"ok":false,"errors":{"port":"port 80 is in use"}}`})
	defer f.Install()()

	rec, raw := postJSON(t, s, "/plugins/demo/add", admin, map[string]any{"project_name": "dm"})
	var add map[string]any
	json.Unmarshal(raw, &add)
	if rec.Code != 201 || add["wizard"] != true {
		t.Fatalf("add: %d %s", rec.Code, raw)
	}
	rec, b := do(t, s, http.MethodGet, "/plugins/demo/install/dm/questions", admin)
	if rec.Code != 200 || b["title"] != "Demo" || len(b["fields"].([]any)) != 2 {
		t.Fatalf("questions: %d %v", rec.Code, b)
	}

	// The declaration's own checks: 422 on the field, install.sh validate not run.
	rec, raw = postJSON(t, s, "/plugins/demo/install/dm/answers", admin, map[string]any{"answers": map[string]any{"mode": "b"}})
	var verr ValidationError
	json.Unmarshal(raw, &verr)
	if rec.Code != 422 || len(verr.Detail) != 1 || verr.Detail[0].Loc[2] != "port" || verr.Detail[0].Msg != "is required" {
		t.Fatalf("schema 422: %d %s", rec.Code, raw)
	}
	for _, l := range f.Lines() {
		if l == "bash "+script+" validate" {
			t.Fatal("validate ran on answers the declaration refuses")
		}
	}
	// The host check: install.sh validate's error lands on its field.
	rec, raw = postJSON(t, s, "/plugins/demo/install/dm/answers", admin, map[string]any{"answers": map[string]any{"mode": "b", "port": 80}})
	json.Unmarshal(raw, &verr)
	if rec.Code != 422 || verr.Detail[0].Msg != "port 80 is in use" {
		t.Fatalf("validate 422: %d %s", rec.Code, raw)
	}
	if _, ok := core.PendingAnswers("dm"); ok {
		t.Fatal("refused answers were stored")
	}

	f2 := (&runner.Fake{}).
		On("bash "+script+" questions", runner.Result{Stdout: questions}).
		On("bash "+script+" validate", runner.Result{Stdout: `{"ok":true,"errors":{}}`})
	defer f2.Install()()
	rec, raw = postJSON(t, s, "/plugins/demo/install/dm/answers", admin, map[string]any{"answers": map[string]any{"mode": "b", "port": 8080}})
	if rec.Code != 200 {
		t.Fatalf("answers: %d %s", rec.Code, raw)
	}
	if env, ok := core.PendingAnswers("dm"); !ok || len(env) != 2 || env[1] != "ANSWER_PORT=8080" {
		t.Fatalf("pending: %v", env)
	}

	guest := "tok-guest"
	p, _ := models.GetProject(s.DB, "dm")
	// The plugin's row records the freeholdy version it was installed with.
	if p.FreeholdyVersion == nil || *p.FreeholdyVersion != "9.8.7" {
		t.Fatalf("freeholdy_version = %v, want 9.8.7", p.FreeholdyVersion)
	}
	models.CreateToken(s.DB, "g", models.HashToken(guest), models.RoleGuest, []int64{p.ID})
	if rec, _ := do(t, s, http.MethodGet, "/plugins/demo/install/dm/questions", guest); rec.Code != 403 {
		t.Fatalf("guest: %d", rec.Code)
	}
	if rec, _ := do(t, s, http.MethodGet, "/plugins/demo/install/nope/questions", admin); rec.Code != 404 {
		t.Fatalf("unknown project: %d", rec.Code)
	}
	(&models.ComposeService{ProjectID: p.ID, Name: "app", ContainerName: "freeholdy_dm_app"}).Insert(s.DB)
	if rec, _ := do(t, s, http.MethodGet, "/plugins/demo/install/dm/questions", admin); rec.Code != 409 {
		t.Fatalf("provisioned: %d", rec.Code)
	}
	// Deleting the project forgets its answers.
	do(t, s, http.MethodDelete, "/projects/dm?delete_volumes=false", admin)
	if _, ok := core.PendingAnswers("dm"); ok {
		t.Fatal("answers outlived the project")
	}
}
