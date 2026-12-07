package core

// Updating the server from the web UI.
//
// The upgrade itself is update.sh, unchanged: it already orders the work correctly
// (binary first, managed-plugin delete/re-add, DB backup + migrate, rollback hints). The
// server only starts it so that it survives the server's own restart, and reports on it:
//
//   - update.sh runs `systemctl stop freeholdy`, which would kill a child of the server, so
//     it is launched as a transient systemd unit (`sudo -n systemd-run --unit=freeholdy-update`)
//     in its own cgroup. The fixed unit name also refuses a second concurrent start.
//   - it rewrites the checkout (git reset --hard), so a copy of the script is run, never the
//     file bash would be reading while git replaces it. update.sh finds APP_DIR from the
//     service unit's WorkingDirectory, so the copy behaves the same.
//   - the server that starts an update is not the one that sees it end, so the state lives
//     in files under {DATA_DIR}/update/, not in memory.

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Overridable in tests.
var (
	UpdateUnitName    = "freeholdy-update"
	UpdateServiceFile = "/etc/systemd/system/freeholdy.service"
	UpdateScript      = "update.sh"
	updateStaleAfter  = 2 * time.Hour
	updateFetchEvery  = 15 * time.Minute
	updateBranch      = "main"
	ciBuildsTag       = "builds"
)

// UpdateCandidate is one revision the server could move to.
type UpdateCandidate struct {
	Ref     string   `json:"ref"`
	Kind    string   `json:"kind" doc:"main | tag"`
	Version string   `json:"version"`
	SHA     string   `json:"sha"`
	Ahead   int      `json:"ahead" doc:"Commits it has that this server does not."`
	Commits []string `json:"commits" doc:"Up to 20 of them, newest first, as 'sha subject'."`
}

// UpdateCurrent is what the server runs now.
type UpdateCurrent struct {
	Version string `json:"version"`
	SHA     string `json:"sha"`
	Build   string `json:"build" doc:"The running binary's version string."`
}

// UpdateInfo is GET /system/update.
type UpdateInfo struct {
	Current    UpdateCurrent     `json:"current"`
	Candidates []UpdateCandidate `json:"candidates"`
	FetchedAt  *string           `json:"fetched_at"`
	FetchError string            `json:"fetch_error"`
	Status     string            `json:"status" doc:"idle | running | done | failed"`
	Ref        string            `json:"ref" doc:"The revision the running (or last) update targets."`
	StartedAt  *string           `json:"started_at"`
	FinishedAt *string           `json:"finished_at"`
	ExitCode   *int              `json:"exit_code"`
	LogTail    string            `json:"log_tail"`
}

func updateDir() string {
	d, _ := filepath.Abs(filepath.Join(config.S.DataDir, "update"))
	return d
}

func updatePath(name string) string { return filepath.Join(updateDir(), name) }

func git(args ...string) runner.Result {
	return runner.RunCmd(runner.Cmd{Argv: append([]string{"git"}, args...), Timeout: 60 * time.Second})
}

// ── fetching origin ─────────────────────────────────────────────────────────────

var fetchState struct {
	sync.Mutex
	at      time.Time
	err     string
	running bool
	done    chan struct{} // closed when the in-flight fetch ends; nil while none runs
}

// fetchWaitCap bounds how long a forced check waits for a fetch.
var fetchWaitCap = 20 * time.Second

// fetchOrigin runs `git fetch` and records when and how it went, ending the in-flight
// state in the same critical section so a fetch started right after keeps its own done.
func fetchOrigin() {
	r := git("fetch", "--tags", "--prune", "origin")
	fetchState.Lock()
	defer fetchState.Unlock()
	fetchState.running = false
	if fetchState.done != nil {
		close(fetchState.done)
		fetchState.done = nil
	}
	fetchState.at = time.Now()
	fetchState.err = ""
	if !r.OK() {
		fetchState.err = strings.TrimSpace(r.Stderr + " " + r.Stdout)
		if fetchState.err == "" && r.Err != nil {
			fetchState.err = r.Err.Error()
		}
	}
}

// maybeFetch starts a background fetch when the last one is older than updateFetchEvery;
// with wait it also waits (up to fetchWaitCap) for the fetch in flight — the one it
// started, or one a poll had already started, whose result is just as fresh. A request
// never blocks on the network otherwise: it answers from the refs already fetched.
func maybeFetch(force, wait bool) {
	fetchState.Lock()
	due := force || time.Since(fetchState.at) > updateFetchEvery
	if due && !fetchState.running {
		fetchState.running = true
		fetchState.done = make(chan struct{})
		go fetchOrigin()
	}
	done := fetchState.done
	fetchState.Unlock()
	if wait && done != nil {
		select {
		case <-done:
		case <-time.After(fetchWaitCap):
		}
	}
}

// ── candidates ──────────────────────────────────────────────────────────────────

var versionField = regexp.MustCompile(`"version"\s*:\s*"([^"]+)"`)

func versionAt(rev string) string {
	r := git("show", rev+":version.json")
	if !r.OK() {
		return ""
	}
	m := versionField.FindStringSubmatch(r.Stdout)
	if m == nil {
		return ""
	}
	return m[1]
}

func candidate(ref, kind, rev string) *UpdateCandidate {
	r := git("rev-list", "--count", "HEAD.."+rev)
	if !r.OK() {
		return nil
	}
	ahead, _ := strconv.Atoi(strings.TrimSpace(r.Stdout))
	if ahead == 0 {
		return nil
	}
	c := &UpdateCandidate{Ref: ref, Kind: kind, Ahead: ahead, Version: versionAt(rev), Commits: []string{}}
	if r := git("rev-parse", "--short", rev+"^{commit}"); r.OK() {
		c.SHA = strings.TrimSpace(r.Stdout)
	}
	if r := git("log", "-20", "--format=%h %s", "HEAD.."+rev); r.OK() {
		for _, l := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if l != "" {
				c.Commits = append(c.Commits, l)
			}
		}
	}
	return c
}

// UpdateCandidates lists what is newer than HEAD: origin/main when it is ahead, and the
// newest tag when it is not already contained in HEAD.
func UpdateCandidates() []UpdateCandidate {
	out := []UpdateCandidate{}
	if c := candidate(updateBranch, "main", "origin/"+updateBranch); c != nil {
		out = append(out, *c)
	}
	// Newest by date, not by name: tag names here are not uniformly semver (v_2_0_0 sorts
	// above v3.4.2 by version). `builds` is CI's rolling pre-release tag, which follows main
	// on every push — it is not a release.
	if r := git("tag", "-l", "--sort=-creatordate"); r.OK() {
		for _, tag := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if tag = strings.TrimSpace(tag); tag != "" && tag != ciBuildsTag {
				if c := candidate(tag, "tag", tag); c != nil {
					out = append(out, *c)
				}
				break // only the newest tag is offered
			}
		}
	}
	return out
}

// ── state ───────────────────────────────────────────────────────────────────────

func readTrim(name string) (string, bool) {
	b, err := os.ReadFile(updatePath(name))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func logTail(n int) string {
	f, err := os.Open(updatePath("update.log"))
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, ansi.ReplaceAllString(sc.Text(), ""))
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, "\n")
}

func unitActive() bool {
	return runner.RunTimeout(10*time.Second, "systemctl", "is-active", "--quiet", UpdateUnitName).OK()
}

// updateStatus derives the update's state from its files (and the transient unit).
func updateStatus(info *UpdateInfo) {
	info.Status = "idle"
	started, ok := readTrim("started_at")
	if !ok {
		return
	}
	info.StartedAt = &started
	info.Ref, _ = readTrim("ref")
	info.LogTail = logTail(200)
	if code, ok := readTrim("exit_code"); ok {
		n, err := strconv.Atoi(code)
		if err != nil {
			n = -1
		}
		info.ExitCode = &n
		if st, err := os.Stat(updatePath("exit_code")); err == nil {
			t := st.ModTime().UTC().Format(time.RFC3339)
			info.FinishedAt = &t
		}
		info.Status = "failed"
		if n == 0 {
			info.Status = "done"
		}
		return
	}
	t, err := time.Parse(time.RFC3339, started)
	if unitActive() || (err == nil && time.Since(t) < updateStaleAfter) {
		info.Status = "running"
		return
	}
	info.Status = "failed" // no exit code and nothing running: it died (e.g. a reboot)
}

func currentRelease() UpdateCurrent {
	c := UpdateCurrent{Version: versionAt("HEAD"), Build: MainVersion()}
	if r := git("rev-parse", "--short", "HEAD"); r.OK() {
		c.SHA = strings.TrimSpace(r.Stdout)
	}
	return c
}

// GetUpdateInfo answers GET /system/update; refresh forces (and waits for) a fetch.
func GetUpdateInfo(refresh bool) UpdateInfo {
	maybeFetch(refresh, refresh)
	info := UpdateInfo{Current: currentRelease(), Candidates: UpdateCandidates()}
	fetchState.Lock()
	if !fetchState.at.IsZero() {
		t := fetchState.at.UTC().Format(time.RFC3339)
		info.FetchedAt = &t
	}
	info.FetchError = fetchState.err
	fetchState.Unlock()
	updateStatus(&info)
	return info
}

// ── starting ────────────────────────────────────────────────────────────────────

var startMu sync.Mutex

// StartUpdate launches update.sh for ref in the freeholdy-update transient unit.
func StartUpdate(ref string) (UpdateInfo, error) {
	startMu.Lock()
	defer startMu.Unlock()
	var cur UpdateInfo
	updateStatus(&cur)
	if cur.Status == "running" {
		return cur, apierr.New(http.StatusConflict, "An update is already running")
	}
	found := false
	for _, c := range UpdateCandidates() {
		if c.Ref == ref {
			found = true
		}
	}
	if !found {
		return cur, apierr.New(http.StatusBadRequest, fmt.Sprintf("'%s' is not a newer version this server can update to", ref))
	}
	appDir, err := os.Getwd()
	if err != nil {
		return cur, err
	}
	script, err := os.ReadFile(filepath.Join(appDir, UpdateScript))
	if err != nil {
		return cur, apierr.New(http.StatusBadRequest, "This checkout has no update.sh — update it by hand")
	}
	if _, err := os.Stat(UpdateServiceFile); err != nil {
		return cur, apierr.New(http.StatusBadRequest,
			"The freeholdy systemd unit is not installed here — only an installed server can update itself")
	}

	dir := updateDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return cur, err
	}
	for _, f := range []string{"update.log", "exit_code", "ref", "started_at", "update.sh"} {
		os.Remove(filepath.Join(dir, f))
	}
	copyPath := filepath.Join(dir, "update.sh")
	if err := os.WriteFile(copyPath, script, 0o755); err != nil {
		return cur, err
	}
	os.WriteFile(filepath.Join(dir, "ref"), []byte(ref+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "started_at"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)

	// Root (systemd-run runs it as root): update.sh wants root, and it chowns the checkout
	// back to the service user itself. Paths are single-quoted; none contains a quote.
	shell := fmt.Sprintf("bash '%s' -y -v '%s' > '%s' 2>&1; echo $? > '%s'",
		copyPath, ref, filepath.Join(dir, "update.log"), filepath.Join(dir, "exit_code"))
	r := runner.RunTimeout(30*time.Second, "sudo", "-n", "systemd-run",
		"--unit="+UpdateUnitName, "--collect", "--quiet",
		"--property=Type=exec", "--working-directory="+appDir,
		"--setenv=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"bash", "-c", shell)
	if !r.OK() {
		for _, f := range []string{"started_at", "ref"} {
			os.Remove(filepath.Join(dir, f))
		}
		msg := strings.TrimSpace(r.Stderr + " " + r.Stdout)
		if msg == "" && r.Err != nil {
			msg = r.Err.Error()
		}
		return cur, errors.New("could not start the update: " + msg)
	}
	info := UpdateInfo{Current: currentRelease(), Candidates: []UpdateCandidate{}}
	updateStatus(&info)
	info.Status = "running" // the unit may not report active yet
	return info, nil
}
