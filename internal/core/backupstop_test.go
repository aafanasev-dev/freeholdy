package core

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func initTestDB(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	conn, err := db.Open(filepath.Join(dir, "freeholdy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	Init(conn)
}

// A backup stops the running containers, holds the deploy key while they are down, and
// starts exactly those again.
func TestStopForBackup(t *testing.T) {
	initTestDB(t)
	p := models.NewProject("app")
	p.DeployMode = "compose"
	if err := p.Insert(DB); err != nil {
		t.Fatal(err)
	}
	for _, svc := range []string{"web", "db", "worker"} {
		row := &models.ComposeService{ProjectID: p.ID, Name: svc, ContainerName: "freeholdy_app_" + svc, Proxy: "http"}
		if err := row.Insert(DB); err != nil {
			t.Fatal(err)
		}
	}
	f := &runner.Fake{}
	f.On("docker inspect --format {{.State.Status}}|{{index .Config.Labels \"freeholdy.cmd\"}} freeholdy_app_worker",
		runner.Result{Stdout: "exited|\n"})
	f.On("docker inspect", runner.Result{Stdout: "running|\n"})
	f.On("docker start freeholdy_app_db", runner.Result{Code: 1, Stderr: "boom"})
	defer f.Install()()

	var logged []string
	restart, err := stopForBackup(p, func(s string) { logged = append(logged, s) })
	if err != nil {
		t.Fatal(err)
	}
	if !jobs.IsRunning(ProjectJobKey(p)) {
		t.Fatal("the deploy key is not held while the containers are down")
	}
	if _, err := stopForBackup(p, func(string) {}); err == nil {
		t.Fatal("a second stop while the first holds the key must fail")
	}
	err = restart()
	if err == nil || !strings.Contains(err.Error(), "freeholdy_app_db") {
		t.Fatalf("restart error = %v, want one naming the container that did not start", err)
	}
	if jobs.IsRunning(ProjectJobKey(p)) {
		t.Fatal("the deploy key is still held after restart")
	}
	var stops, starts []string
	for _, l := range f.Lines() {
		if strings.HasPrefix(l, "docker stop") {
			stops = append(stops, l)
		}
		if strings.HasPrefix(l, "docker start") {
			starts = append(starts, l)
		}
	}
	if len(stops) != 2 || len(starts) != 2 || strings.Contains(strings.Join(starts, ";"), "worker") {
		t.Errorf("stops = %v, starts = %v (worker was not running and must be left alone)", stops, starts)
	}
}

func TestEnsureFree(t *testing.T) {
	f := &runner.Fake{}
	f.On("sh -c", runner.Result{Stdout: "1000\n"})
	defer f.Install()()
	h := host.LocalHost()
	if err := EnsureFree(h, "/data", 900); err != nil {
		t.Fatalf("900 (+10%% = 990) of 1000 free: %v", err)
	}
	err := EnsureFree(h, "/data", 950)
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != http.StatusInsufficientStorage || !strings.Contains(e.Detail, "need") {
		t.Fatalf("err = %v, want a 507", err)
	}
	f2 := &runner.Fake{}
	f2.On("sh -c", runner.Result{Code: 1, Stderr: "df: nope"})
	defer f2.Install()()
	if err := EnsureFree(h, "/data", 1<<40); err != nil {
		t.Fatalf("a failed probe must not refuse: %v", err)
	}
}
