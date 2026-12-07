package core

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// gitFake answers the git queries UpdateCandidates makes: origin/main `mainAhead` commits
// ahead, and tags (newest first) with how far each is ahead of HEAD.
func gitFake(mainAhead string, tags []string, tagAhead map[string]string) *runner.Fake {
	f := &runner.Fake{}
	f.On("git rev-list --count HEAD..origin/main", runner.Result{Stdout: mainAhead + "\n"})
	for tag, n := range tagAhead {
		f.On("git rev-list --count HEAD.."+tag, runner.Result{Stdout: n + "\n"})
	}
	f.On("git tag -l", runner.Result{Stdout: strings.Join(tags, "\n") + "\n"})
	f.On("git show origin/main:version.json", runner.Result{Stdout: `{"version": "3.4.0-dev", "type": "dev"}`})
	f.On("git show v3.4.0:version.json", runner.Result{Stdout: `{"version":"3.4.0"}`})
	f.On("git rev-parse --short origin/main^{commit}", runner.Result{Stdout: "abc1234\n"})
	f.On("git log -20 --format=%h %s HEAD..origin/main", runner.Result{Stdout: "abc1234 newest\ndef5678 older\n"})
	f.On("systemctl is-active", runner.Result{Code: 3}) // the update unit is not running
	return f
}

func TestUpdateCandidates(t *testing.T) {
	cases := []struct {
		name      string
		mainAhead string
		tags      []string
		tagAhead  map[string]string
		want      []string // "ref:ahead"
	}{
		{"main ahead, newest tag already contained", "3", []string{"v3.4.0", "v3.3.0"}, map[string]string{"v3.4.0": "0"}, []string{"main:3"}},
		{"main and a newer tag", "5", []string{"v3.4.0", "v3.3.0"}, map[string]string{"v3.4.0": "2"}, []string{"main:5", "v3.4.0:2"}},
		{"only the newest tag counts", "0", []string{"v3.4.0", "v3.3.0"}, map[string]string{"v3.4.0": "0", "v3.3.0": "4"}, nil},
		{"nothing newer, no tags", "0", nil, nil, nil},
		{"CI's rolling builds tag is skipped", "1", []string{"builds", "v3.4.0"}, map[string]string{"builds": "1", "v3.4.0": "1"}, []string{"main:1", "v3.4.0:1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer gitFake(tc.mainAhead, tc.tags, tc.tagAhead).Install()()
			var got []string
			for _, c := range UpdateCandidates() {
				got = append(got, c.Ref+":"+strconv.Itoa(c.Ahead))
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("candidates = %v, want %v", got, tc.want)
			}
		})
	}

	defer gitFake("2", nil, nil).Install()()
	c := UpdateCandidates()[0]
	if c.Kind != "main" || c.Version != "3.4.0-dev" || c.SHA != "abc1234" || len(c.Commits) != 2 || c.Commits[0] != "abc1234 newest" {
		t.Fatalf("main candidate = %+v", c)
	}
}

func writeState(t *testing.T, files map[string]string) {
	t.Helper()
	dir := updateDir()
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpdateStatus(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "absent.env"))
	config.S.DataDir = t.TempDir()
	defer gitFake("0", nil, nil).Install()()
	now := time.Now().UTC()
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"never ran", nil, "idle"},
		{"started, no exit code", map[string]string{"started_at": now.Format(time.RFC3339), "ref": "main"}, "running"},
		{"finished ok", map[string]string{"started_at": now.Format(time.RFC3339), "exit_code": "0\n"}, "done"},
		{"finished with an error", map[string]string{"started_at": now.Format(time.RFC3339), "exit_code": "1\n"}, "failed"},
		{"stale: no exit code hours later", map[string]string{"started_at": now.Add(-3 * time.Hour).Format(time.RFC3339)}, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeState(t, tc.files)
			var info UpdateInfo
			updateStatus(&info)
			if info.Status != tc.want {
				t.Fatalf("status = %s, want %s", info.Status, tc.want)
			}
		})
	}

	// The log tail drops ANSI colours and keeps the last lines.
	writeState(t, map[string]string{"started_at": now.Format(time.RFC3339), "exit_code": "0",
		"update.log": "\x1b[0;32m✓\x1b[0m  first\nsecond\n"})
	var info UpdateInfo
	updateStatus(&info)
	if info.LogTail != "✓  first\nsecond" {
		t.Fatalf("log tail = %q", info.LogTail)
	}
}

func TestStartUpdate(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "absent.env"))
	config.S.DataDir = t.TempDir()
	app := t.TempDir()
	t.Chdir(app)
	os.WriteFile(filepath.Join(app, "update.sh"), []byte("#!/bin/bash\n"), 0o755)
	unit := filepath.Join(t.TempDir(), "freeholdy.service")
	os.WriteFile(unit, []byte("[Service]\n"), 0o644)
	saved := UpdateServiceFile
	UpdateServiceFile = unit
	defer func() { UpdateServiceFile = saved }()

	status := func(err error) int {
		var ae *apierr.Error
		if errors.As(err, &ae) {
			return ae.Status
		}
		return 0
	}

	f := gitFake("2", nil, nil)
	defer f.Install()()

	if _, err := StartUpdate("v9.9.9"); status(err) != http.StatusBadRequest {
		t.Fatalf("unknown ref: err = %v", err)
	}

	info, err := StartUpdate("main")
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != "running" || info.Ref != "main" {
		t.Fatalf("started: %+v", info)
	}
	var launch string
	for _, l := range f.Lines() {
		if strings.HasPrefix(l, "sudo -n systemd-run") {
			launch = l
		}
	}
	if !strings.Contains(launch, "--unit=freeholdy-update") || !strings.Contains(launch, "--working-directory="+app) ||
		!strings.Contains(launch, "-y -v 'main'") || !strings.Contains(launch, filepath.Join(updateDir(), "update.sh")) {
		t.Fatalf("launch = %q", launch)
	}
	if b, _ := os.ReadFile(filepath.Join(updateDir(), "update.sh")); string(b) != "#!/bin/bash\n" {
		t.Fatalf("the script copy is %q", b)
	}

	if _, err := StartUpdate("main"); status(err) != http.StatusConflict {
		t.Fatalf("second start: err = %v", err)
	}

	// systemd-run failing leaves no half-started state behind.
	writeState(t, nil)
	f.On("sudo -n systemd-run", runner.Result{Code: 1, Stderr: "Unit freeholdy-update.service already exists."})
	if _, err := StartUpdate("main"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("failed launch: err = %v", err)
	}
	var after UpdateInfo
	updateStatus(&after)
	if after.Status != "idle" {
		t.Fatalf("after a failed launch status = %s", after.Status)
	}
}

// A forced check that finds a fetch already in flight (a poll started it) waits for that
// fetch instead of answering at once from the refs it is about to replace.
func TestMaybeFetchWaitsForInFlightFetch(t *testing.T) {
	done := make(chan struct{})
	fetchState.Lock()
	fetchState.running, fetchState.done = true, done
	fetchState.Unlock()
	defer func() {
		fetchState.Lock()
		fetchState.running, fetchState.done = false, nil
		fetchState.Unlock()
	}()

	returned := make(chan struct{})
	go func() { maybeFetch(true, true); close(returned) }()
	select {
	case <-returned:
		t.Fatal("maybeFetch returned before the in-flight fetch ended")
	case <-time.After(50 * time.Millisecond):
	}
	close(done)
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("maybeFetch did not return once the in-flight fetch ended")
	}

	// Without wait it never blocks, in flight or not.
	fetchState.Lock()
	fetchState.done = make(chan struct{})
	fetchState.Unlock()
	start := time.Now()
	maybeFetch(true, false)
	if time.Since(start) > time.Second {
		t.Fatal("maybeFetch without wait blocked")
	}
}
