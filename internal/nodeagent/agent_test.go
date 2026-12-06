package nodeagent

import (
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// remote starts an agent serving host.Local and returns a Remote pointed at it. roots
// are the directories the agent lets the caller mirror into.
func remote(t *testing.T, roots ...string) *host.Remote {
	t.Helper()
	s := &Server{Secret: "s3cret", Roots: roots, DataDir: t.TempDir(), Version: "test", Host: host.Local{}}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return host.NewRemote("n1", strings.TrimPrefix(srv.URL, "http://"), "s3cret", "10.88.0.2")
}

func TestRunAndAuth(t *testing.T) {
	r := remote(t)
	res := r.Run(runner.Cmd{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
	if res.Stdout != "out\n" || res.Stderr != "err\n" || res.Code != 3 || res.Err != nil {
		t.Fatalf("run: %+v", res)
	}
	res = r.Run(runner.Cmd{Argv: []string{"sleep", "5"}, Timeout: 100 * time.Millisecond})
	if !res.TimedOut() {
		t.Fatalf("expected a timeout: %+v", res)
	}
	bad := host.NewRemote("n1", r.Addr, "wrong", "")
	if res := bad.Run(runner.Cmd{Argv: []string{"true"}}); res.OK() {
		t.Fatal("a wrong secret must be refused")
	}
}

func TestStartStreams(t *testing.T) {
	r := remote(t)
	var out, errb bytes.Buffer
	p, err := r.Start(host.StartCmd{Argv: []string{"sh", "-c", "tr a-z A-Z; echo done >&2; exit 4"},
		Stdin: strings.NewReader("hello"), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatal(err)
	}
	if code := p.Wait(); code != 4 {
		t.Fatalf("exit %d", code)
	}
	if out.String() != "HELLO" || errb.String() != "done\n" {
		t.Fatalf("out=%q err=%q", out.String(), errb.String())
	}
}

func TestTerminate(t *testing.T) {
	r := remote(t)
	p, err := r.Start(host.StartCmd{Argv: []string{"sleep", "30"}, Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	p.Terminate(time.Second)
	done := make(chan int)
	go func() { done <- p.Wait() }()
	select {
	case code := <-done:
		if code == 0 {
			t.Fatal("terminated process reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminate did not stop the process")
	}
}

func TestPty(t *testing.T) {
	r := remote(t)
	p, err := r.Pty(host.PtyCmd{Argv: []string{"bash", "-c", `read -r n; echo "hi $n"; exit 2`}})
	if err != nil {
		t.Fatal(err)
	}
	p.Write([]byte("bob\n"))
	var out bytes.Buffer
	io.Copy(&out, p)
	if code := p.Wait(); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "hi bob") {
		t.Fatalf("pty output %q", out.String())
	}
}

func TestFilesOutsideRootsRefused(t *testing.T) {
	root := t.TempDir()
	r := remote(t, root)
	if err := r.RemoveAll("/etc"); err == nil {
		t.Fatal("removing outside the roots must fail")
	}
	if err := r.RemoveAll(root); err == nil {
		t.Fatal("removing a root itself must fail")
	}
	os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o644)
	if !r.Exists(filepath.Join(root, "f")) || r.Exists(filepath.Join(root, "nope")) {
		t.Fatal("stat")
	}
}

// Push and Pull over the wire. Main and node share this machine here, so both copies are
// the same directory: a sync must leave it intact (the diff logic itself is covered by
// internal/fsync's tests).
func TestPushPull(t *testing.T) {
	root := t.TempDir()
	r := remote(t, root)
	src := filepath.Join(root, "proj")
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.WriteFile(filepath.Join(src, "sub", "a"), []byte("A"), 0o644)
	// Pushing a path onto itself must be a no-op that leaves it intact.
	if err := r.Push(src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "sub", "a")); string(b) != "A" {
		t.Fatalf("self-push changed the file: %q", b)
	}
	if err := r.Pull(src); err != nil {
		t.Fatal(err)
	}
	// A missing local path deletes the node's copy.
	gone := filepath.Join(root, "gone")
	if err := r.Push(gone); err != nil {
		t.Fatal(err)
	}
}
