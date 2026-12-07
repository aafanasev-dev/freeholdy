package backuptargets

// The `node` transport: a FreeholdyNode keeps archives in one flat directory (Target.Path,
// under the node's mirrored DATA_DIR), reached through its agent: a streamed `cat` in each
// direction, plus short commands for df / ls / rm / sha256sum. Nothing here is specific to a
// remote machine — Node is a host.Host, so a test can hand in host.Local.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// NodeTargets lists the node targets (set by core once the node layer is up).
var NodeTargets func() []*Target

// NodeTargetName is the target name of a node.
func NodeTargetName(node string) string { return "node:" + node }

// NodeOf is the node a target name refers to ("" when it is not a node target).
func NodeOf(target string) string {
	if name, ok := strings.CutPrefix(target, "node:"); ok {
		return name
	}
	return ""
}

func (t *Target) nodePath(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return "", fmt.Errorf("invalid archive name %q", name)
	}
	return strings.TrimRight(t.Path, "/") + "/" + name, nil
}

func (t *Target) transferTimeout() time.Duration {
	return time.Duration(config.S.BackupTransferTimeout) * time.Second
}

func (t *Target) nodeRun(timeout time.Duration, argv ...string) runner.Result {
	if t.Node == nil {
		return runner.Result{Code: -1, Err: fmt.Errorf("node '%s' is not available", t.Host)}
	}
	return t.Node.Run(runner.Cmd{Argv: argv, Timeout: timeout})
}

func resultErr(r runner.Result) string {
	if r.Err != nil && strings.TrimSpace(r.Stderr) == "" {
		return r.Err.Error()
	}
	return strings.TrimSpace(firstNonEmpty(r.Stderr, r.Stdout))
}

// nodeFree creates the archive directory and returns the bytes free on its filesystem.
func (t *Target) nodeFree() (int64, error) {
	r := t.nodeRun(60*time.Second, "sh", "-c", `mkdir -p "$1" && df -P -B1 "$1" | awk 'NR==2{print $4}'`, "sh", t.Path)
	if !r.OK() {
		return 0, fmt.Errorf("node '%s': %s", t.Host, resultErr(r))
	}
	n, err := strconv.ParseInt(strings.TrimSpace(r.Stdout), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("node '%s': cannot read free space from %q", t.Host, strings.TrimSpace(r.Stdout))
	}
	return n, nil
}

// stream runs argv on the node with stdin/stdout attached, bounded by the transfer timeout.
func (t *Target) stream(argv []string, stdin io.Reader, stdout io.Writer) error {
	if t.Node == nil {
		return fmt.Errorf("node '%s' is not available", t.Host)
	}
	var stderr bytes.Buffer
	proc, err := t.Node.Start(host.StartCmd{Argv: argv, Stdin: stdin, Stdout: stdout, Stderr: &stderr})
	if err != nil {
		return err
	}
	done := make(chan int, 1)
	go func() { done <- proc.Wait() }()
	select {
	case code := <-done:
		if code != 0 {
			return fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr.String()))
		}
		return nil
	case <-time.After(t.transferTimeout()):
		proc.Terminate(0)
		<-done
		return fmt.Errorf("transfer timed out after %ds", config.S.BackupTransferTimeout)
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (t *Target) nodeSHA256(path string) (string, error) {
	r := t.nodeRun(t.transferTimeout(), "sha256sum", path)
	if !r.OK() {
		return "", fmt.Errorf("%s", resultErr(r))
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(r.Stdout), " ")
	return sum, nil
}

func (t *Target) nodeUpload(local, remote string) (bool, string) {
	dest, err := t.nodePath(remote)
	if err != nil {
		return false, err.Error()
	}
	st, err := os.Stat(local)
	if err != nil {
		return false, err.Error()
	}
	free, err := t.nodeFree()
	if err != nil {
		return false, err.Error()
	}
	if free < st.Size()+64<<20 { // leave some headroom on the node
		return false, fmt.Sprintf("node '%s' has %d bytes free at %s, the archive needs %d", t.Host, free, t.Path, st.Size())
	}
	f, err := os.Open(local)
	if err != nil {
		return false, err.Error()
	}
	defer f.Close()
	// Written to .part and renamed, so a listing never shows a half-copied archive.
	if err := t.stream([]string{"sh", "-c", `cat > "$1.part" && mv -f "$1.part" "$1"`, "sh", dest}, f, nil); err != nil {
		t.nodeRun(60*time.Second, "rm", "-f", dest+".part")
		return false, fmt.Sprintf("upload to node '%s' failed: %v", t.Host, err)
	}
	want, err := fileSHA256(local)
	if err != nil {
		return false, err.Error()
	}
	got, err := t.nodeSHA256(dest)
	if err != nil {
		return false, fmt.Sprintf("node '%s': cannot verify %s: %v", t.Host, dest, err)
	}
	if got != want {
		t.nodeRun(60*time.Second, "rm", "-f", dest)
		return false, fmt.Sprintf("node '%s': checksum mismatch after upload (got %s, want %s)", t.Host, got, want)
	}
	return true, t.Name + ":" + dest
}

func (t *Target) nodeDownload(remote, local string) (bool, string) {
	src, err := t.nodePath(remote)
	if err != nil {
		return false, err.Error()
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return false, err.Error()
	}
	tmp := local + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return false, err.Error()
	}
	err = t.stream([]string{"cat", src}, nil, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return false, fmt.Sprintf("fetch from node '%s' failed: %v", t.Host, err)
	}
	if err := os.Rename(tmp, local); err != nil {
		os.Remove(tmp)
		return false, err.Error()
	}
	return true, local
}

func (t *Target) nodeList() (bool, []string, string) {
	r := t.nodeRun(60*time.Second, "sh", "-c", `mkdir -p "$1" && ls -1 "$1"`, "sh", t.Path)
	if !r.OK() {
		return false, nil, fmt.Sprintf("node '%s': %s", t.Host, resultErr(r))
	}
	var names []string
	for _, l := range strings.Split(r.Stdout, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasSuffix(l, ".part") {
			names = append(names, l)
		}
	}
	return true, names, ""
}

func (t *Target) nodeDelete(remote string) (bool, string) {
	path, err := t.nodePath(remote)
	if err != nil {
		return false, err.Error()
	}
	if r := t.nodeRun(60*time.Second, "rm", "-f", path); !r.OK() {
		return false, fmt.Sprintf("node '%s': %s", t.Host, resultErr(r))
	}
	return true, "removed " + t.Name + ":" + path
}

func (t *Target) nodeCheck() (bool, string) {
	free, err := t.nodeFree()
	if err != nil {
		return false, err.Error()
	}
	ok, names, msg := t.nodeList()
	if !ok {
		return false, msg
	}
	return true, fmt.Sprintf("node target '%s' reachable (%d file(s) at %s, %.1f GiB free)",
		t.Name, len(names), t.Path, float64(free)/(1<<30))
}
