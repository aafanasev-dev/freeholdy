package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
)

// Agent self-update. The main server offers its own version in a heartbeat response; the
// agent downloads that binary from GET /nodes/{id}/agent-binary, checks it, and hands the
// switch to a script running outside its own service (systemd-run): the script points
// bin/freeholdy-node at the new build, restarts the service and waits for the new agent
// to report in (run/agent-ok). If it does not, the script points the link back, restarts
// the old agent and leaves run/update-failed behind, which the agent reports and which
// keeps it from retrying that version for failedRetryAfter.
//
// Paths are relative to the agent's working directory (the install dir, /opt/freeholdy-node).

const (
	binDir           = "bin"
	runDir           = "run"
	agentOKFile      = "run/agent-ok"
	updateFailedFile = "run/update-failed"
	failedRetryAfter = 6 * time.Hour
	// retryAfter is the back-off after a failure before the switch (a download that broke
	// off, a binary the main server is still building): soon, not hours.
	retryAfter      = 10 * time.Minute
	downloadTimeout = 10 * time.Minute
	// keepBuilds is how many builds besides the current one bin/ keeps (prune_binaries).
	keepBuilds = 3
)

var (
	updating atomic.Bool
	// lastAttempt is the last failure before the switch (in memory: a restart retries).
	lastAttempt atomic.Pointer[failedUpdate]
)

// switchAgent runs the switch script; tests replace it.
var switchAgent = func(appDir, version, prev string) error { return runSwitchScript(appDir, version, prev, "check") }

// switchScript is run as root by systemd-run: $1 install dir, $2 new version, $3 the
// link target to go back to, $4 "check" (wait for the new agent to report in, roll back
// if it does not) or "plain" (an agent from before auto-update, which cannot report in).
const switchScript = `set -u
app="$1" ver="$2" prev="$3" mode="${4:-check}"
bin="$app/bin" run="$app/run"
link() { ln -sfn "$1" "$bin/.freeholdy-node.switch" && mv -T "$bin/.freeholdy-node.switch" "$bin/freeholdy-node"; }
owner="$(stat -c %U:%G "$bin")"
mkdir -p "$run"; chown "$owner" "$run"
rm -f "$run/agent-ok"
link "freeholdy-node.$ver"; chown -h "$owner" "$bin/freeholdy-node"
systemctl restart freeholdy-node
[ "$mode" = plain ] && exit 0
for _ in $(seq 90); do
    [ "$(cat "$run/agent-ok" 2>/dev/null)" = "$ver" ] && exit 0
    sleep 1
done
reason="the new agent did not report to the main server within 90s"
systemctl is-active --quiet freeholdy-node || reason="the new agent did not stay up"
logs="$(journalctl -u freeholdy-node -n 4 --no-pager -o cat 2>/dev/null | tr '\n' ' ' | cut -c1-300)"
if [ -e "$bin/$prev" ]; then
    link "$prev"; chown -h "$owner" "$bin/freeholdy-node"
    systemctl restart freeholdy-node
else
    reason="$reason, and the previous build $prev is gone, so it was kept"
fi
printf '%s\n%s\n%s: %s\n' "$ver" "$(date +%s)" "$reason" "$logs" > "$run/update-failed"
chown "$owner" "$run/update-failed"
exit 1
`

func runSwitchScript(appDir, version, prev, mode string) error {
	argv := []string{"systemd-run", "--unit=freeholdy-node-switch-" + strconv.FormatInt(time.Now().Unix(), 10),
		"--collect", "--quiet", "bash", "-c", switchScript, "switch", appDir, version, prev, mode}
	if os.Geteuid() != 0 {
		argv = append([]string{"sudo", "-n"}, argv...)
	}
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("starting the switch: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// failedUpdate is what run/update-failed records: the version, when, and why.
type failedUpdate struct {
	Version string
	At      time.Time
	Reason  string
}

func readFailedUpdate() *failedUpdate {
	b, err := os.ReadFile(updateFailedFile)
	if err != nil {
		return nil
	}
	parts := strings.SplitN(string(b), "\n", 3)
	if len(parts) < 3 {
		return nil
	}
	sec, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	return &failedUpdate{Version: parts[0], At: time.Unix(sec, 0), Reason: strings.TrimSpace(parts[2])}
}

// updateError is what the heartbeat reports: a failed switch still inside its back-off,
// else the last failure before the switch.
func updateError() string {
	f := readFailedUpdate()
	if f == nil || f.Version == commit || time.Since(f.At) > failedRetryAfter {
		f = lastAttempt.Load()
	}
	if f == nil || f.Version == commit {
		return ""
	}
	return fmt.Sprintf("update to %s failed %s ago: %s", f.Version, time.Since(f.At).Round(time.Minute), f.Reason)
}

// markHealthy runs after the first successful heartbeat of this process: it tells a
// waiting switch script that this version works, and clears a failure of this version.
func markHealthy() {
	os.MkdirAll(runDir, 0o755)
	os.WriteFile(agentOKFile, []byte(commit), 0o644)
	if f := readFailedUpdate(); f != nil && f.Version == commit {
		os.Remove(updateFailedFile)
	}
	pruneBuilds()
}

// maybeUpdate starts a self-update when the main server offers another version.
func maybeUpdate(ctx context.Context, cfg *nodeConfig, offer *nodeapi.AgentUpdate) {
	if offer == nil || offer.Version == "" || offer.Version == commit || !cfg.AutoUpdate {
		return
	}
	if f := readFailedUpdate(); f != nil && f.Version == offer.Version && time.Since(f.At) < failedRetryAfter {
		return
	}
	if f := lastAttempt.Load(); f != nil && f.Version == offer.Version && time.Since(f.At) < retryAfter {
		return
	}
	if !updating.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer updating.Store(false)
		if err := selfUpdate(ctx, cfg, offer); err != nil {
			log.Printf("self-update to %s: %v", offer.Version, err)
			lastAttempt.Store(&failedUpdate{Version: offer.Version, At: time.Now(), Reason: err.Error()})
		}
	}()
}

func selfUpdate(ctx context.Context, cfg *nodeConfig, offer *nodeapi.AgentUpdate) error {
	if strings.ContainsAny(offer.Version, "/\\ \n") || strings.HasPrefix(offer.Version, ".") {
		return fmt.Errorf("refusing version name %q", offer.Version)
	}
	log.Printf("main server runs %s — updating this agent from %s", offer.Version, commit)
	target := filepath.Join(binDir, "freeholdy-node."+offer.Version)
	if err := downloadAgent(ctx, cfg, offer, target); err != nil {
		return err
	}
	prev, err := os.Readlink(filepath.Join(binDir, "freeholdy-node"))
	if err != nil {
		return fmt.Errorf("reading the current bin/freeholdy-node link: %v", err)
	}
	app, err := os.Getwd()
	if err != nil {
		return err
	}
	log.Printf("switching to %s (the previous build %s stays for a rollback)", offer.Version, prev)
	return switchAgent(app, offer.Version, prev)
}

// downloadAgent fetches the offered binary into target, verified by size, sha256 and by
// running it: it must report the offered version.
func downloadAgent(ctx context.Context, cfg *nodeConfig, offer *nodeapi.AgentUpdate, target string) error {
	base, err := cfg.apiBase()
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, base+"/nodes/"+cfg.NodeID+"/agent-binary", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Secret)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("download: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("download: %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	part := target + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	defer os.Remove(part)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, offer.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("download: %v", err)
	}
	if n != offer.Size {
		return fmt.Errorf("download: got %d bytes, expected %d", n, offer.Size)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(sum, offer.SHA256) {
		return fmt.Errorf("download: checksum %s does not match %s", sum, offer.SHA256)
	}
	if err := os.Chmod(part, 0o755); err != nil {
		return err
	}
	vctx, vcancel := context.WithTimeout(ctx, 20*time.Second)
	defer vcancel()
	out, err := exec.CommandContext(vctx, part, "version").Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != offer.Version {
		return fmt.Errorf("the downloaded binary reports %q (%v), not %s", got, err, offer.Version)
	}
	return os.Rename(part, target)
}

// pruneBuilds keeps the running build plus the keepBuilds newest others, like
// scripts/binary_lib.sh::prune_binaries.
func pruneBuilds() {
	cur, err := os.Readlink(filepath.Join(binDir, "freeholdy-node"))
	if err != nil {
		return
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return
	}
	type build struct {
		name string
		mod  time.Time
	}
	var others []build
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "freeholdy-node.") || name == cur || strings.HasSuffix(name, ".part") || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			others = append(others, build{name, info.ModTime()})
		}
	}
	sort.Slice(others, func(i, j int) bool { return others[i].mod.After(others[j].mod) })
	for i, b := range others {
		if i >= keepBuilds {
			os.Remove(filepath.Join(binDir, b.name))
		}
	}
}

// runSwitch is `freeholdy-node switch VERSION`: the auto-update switch (with its health
// check and rollback) for a build already in bin/ — a manual upgrade or rollback.
func runSwitch(args []string) error {
	if len(args) != 1 || args[0] == "" {
		return fmt.Errorf("usage: freeholdy-node switch VERSION (a bin/freeholdy-node.VERSION file)")
	}
	version := args[0]
	if _, err := os.Stat(filepath.Join(binDir, "freeholdy-node."+version)); err != nil {
		return fmt.Errorf("no build %s in bin/: %v", version, err)
	}
	prev, err := os.Readlink(filepath.Join(binDir, "freeholdy-node"))
	if err != nil {
		return fmt.Errorf("reading bin/freeholdy-node: %v", err)
	}
	if prev == "freeholdy-node."+version {
		fmt.Println("already on", version)
		return nil
	}
	app, err := os.Getwd()
	if err != nil {
		return err
	}
	// A build from before auto-update never writes run/agent-ok; waiting for it would
	// always roll back. Its usage text is how to tell.
	help, _ := exec.Command(filepath.Join(binDir, "freeholdy-node."+version), "help").CombinedOutput()
	if !strings.Contains(string(help), "switch V") {
		fmt.Printf("%s predates auto-update and cannot confirm it started: switching without a health check\n", version)
		return runSwitchScript(app, version, prev, "plain")
	}
	if err := switchAgent(app, version, prev); err != nil {
		return err
	}
	fmt.Printf("switching %s → %s in the background; within 90s it either reports in (%s) or is rolled back (%s)\n",
		prev, version, agentOKFile, updateFailedFile)
	return nil
}
