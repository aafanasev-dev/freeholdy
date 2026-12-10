package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

const inspectFmt = `docker inspect --format {{.State.Status}}|{{index .Config.Labels "freeholdy.cmd"}} `

func TestPluginCommands(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)
	admin := mint(t, s, models.RoleAdmin)

	p := models.NewProject("pg")
	p.DeployMode = "compose"
	if err := p.Insert(s.DB); err != nil {
		t.Fatal(err)
	}
	(&models.ComposeService{ProjectID: p.ID, Name: "db", ContainerName: "freeholdy_pg_db", Proxy: "tcp"}).Insert(s.DB)
	(&models.ComposeService{ProjectID: p.ID, Name: "web", ContainerName: "freeholdy_pg_web", Proxy: "http"}).Insert(s.DB)

	f := (&runner.Fake{}).
		On(inspectFmt+"freeholdy_pg_db", runner.Result{Stdout: "running|1\n"}).
		On(inspectFmt+"freeholdy_pg_web", runner.Result{Stdout: "running|\n"}).
		On("docker exec freeholdy_pg_db /cmd.sh capabilities", runner.Result{Stdout: `{"protocol":1,"commands":[
			{"name":"databases.create","output":"object","params":[{"name":"name","required":true,"pattern":"^[a-z]+$"}]}]}`}).
		On("docker exec freeholdy_pg_db /cmd.sh databases.create --name app", runner.Result{
			Stdout: `{"ok":true,"message":"created","data":{"password":"x"},"secret":["password"]}`})
	defer f.Install()()

	rec, b := do(t, s, http.MethodGet, "/projects/pg/commands", admin)
	if rec.Code != 200 {
		t.Fatalf("list: %d %v", rec.Code, b)
	}
	svcs := b["services"].([]any)
	if len(svcs) != 1 || svcs[0].(map[string]any)["service"] != "db" || svcs[0].(map[string]any)["capabilities"] == nil {
		t.Fatalf("list body: %v", b)
	}

	// No service named: the only labelled one is used.
	rec, raw := postJSON(t, s, "/projects/pg/commands/databases.create", admin, map[string]any{"params": map[string]any{"name": "app"}})
	var res core.CmdResult
	json.Unmarshal(raw, &res)
	if rec.Code != 200 || !res.OK || res.Message != "created" || res.Secret[0] != "password" {
		t.Fatalf("run: %d %s", rec.Code, raw)
	}
	if rec, raw := postJSON(t, s, "/projects/pg/commands/databases.create", admin, map[string]any{"params": map[string]any{"name": "A!"}}); rec.Code != 400 {
		t.Fatalf("bad param: %d %s", rec.Code, raw)
	}
	if rec, _ := postJSON(t, s, "/projects/pg/commands/users.add", admin, map[string]any{}); rec.Code != 404 {
		t.Fatalf("unknown command: %d", rec.Code)
	}
	if rec, _ := postJSON(t, s, "/projects/pg/commands/databases.create", admin, map[string]any{"service": "web"}); rec.Code != 404 {
		t.Fatalf("unlabelled service: %d", rec.Code)
	}

	guest := "tok-guest"
	if _, err := models.CreateToken(s.DB, "g", models.HashToken(guest), models.RoleGuest, []int64{p.ID}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := do(t, s, http.MethodGet, "/projects/pg/commands", guest); rec.Code != 403 {
		t.Fatalf("guest list: %d", rec.Code)
	}
	for _, line := range f.Lines() {
		if strings.Contains(line, "--name A!") {
			t.Fatalf("invalid params reached docker: %s", line)
		}
	}
}

func TestPluginCommandsStoppedContainer(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)
	admin := mint(t, s, models.RoleAdmin)
	p := models.NewProject("app")
	p.DeployMode = "dockerfile"
	p.ContainerName = models.Str("freeholdy_app_v1")
	if err := p.Insert(s.DB); err != nil {
		t.Fatal(err)
	}
	f := (&runner.Fake{}).On(inspectFmt+"freeholdy_app_v1", runner.Result{Stdout: "exited|1\n"})
	defer f.Install()()
	if rec, raw := postJSON(t, s, "/projects/app/commands/users.list", admin, map[string]any{}); rec.Code != 409 {
		t.Fatalf("stopped: %d %s", rec.Code, raw)
	}
	rec, b := do(t, s, http.MethodGet, "/projects/app/commands", admin)
	svc := b["services"].([]any)[0].(map[string]any)
	if rec.Code != 200 || svc["status"] != "exited" || svc["error"] == nil {
		t.Fatalf("list stopped: %d %v", rec.Code, b)
	}
}
