package jobs

import (
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"strings"
	"testing"
	"time"
)

func wait(t *testing.T, j *Job) {
	t.Helper()
	select {
	case <-j.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("job did not finish")
	}
}

func TestSpawnRecordsOutputAndStatus(t *testing.T) {
	j, err := Spawn(host.LocalHost(), "t:ok", "build", []string{"bash", "-c", "echo out; echo err >&2"})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, j)
	if j.Status() != Done || *j.ExitCode() != 0 {
		t.Fatalf("status %s code %v", j.Status(), j.ExitCode())
	}
	if logs := Logs("t:ok"); !strings.Contains(logs, "out") || !strings.Contains(logs, "err") {
		t.Fatalf("logs = %q", logs)
	}

	j2, _ := Spawn(host.LocalHost(), "t:ok", "build", []string{"bash", "-c", "exit 3"})
	wait(t, j2)
	if j2.Status() != Error || *j2.ExitCode() != 3 {
		t.Fatalf("status %s code %v", j2.Status(), j2.ExitCode())
	}
}

func TestAbortKillsTheProcessGroup(t *testing.T) {
	// The child sleep is in the same group; aborting must not leave it waiting 30s.
	j, _ := Spawn(host.LocalHost(), "t:abort", "build", []string{"bash", "-c", "sleep 30 & wait"})
	time.Sleep(200 * time.Millisecond)
	ok, msg := Abort("t:abort")
	if !ok || msg != "Job 'build' aborted" {
		t.Fatalf("Abort = %v %q", ok, msg)
	}
	wait(t, j)
	if j.Status() != Aborted {
		t.Fatalf("status = %s", j.Status())
	}
	if ok, msg := Abort("t:abort"); ok || msg != "Job is not running (current status: aborted)" {
		t.Fatalf("second Abort = %v %q", ok, msg)
	}
	if ok, msg := Abort("t:none"); ok || msg != "No job found for this part" {
		t.Fatalf("Abort(missing) = %v %q", ok, msg)
	}
}

func TestExternalJob(t *testing.T) {
	f, _ := NewLogFile("deploy")
	f.WriteString("phase 1\n")
	f.Close()
	j := RegisterExternal("t:ext", "deploy", []string{"deploy"}, nil, f.Name())
	if !IsRunning("t:ext") {
		t.Fatal("external job should be running")
	}
	code := 0
	Finish("t:ext", &code, false)
	if j.Status() != Done || Logs("t:ext") != "phase 1\n" {
		t.Fatalf("status %s logs %q", j.Status(), Logs("t:ext"))
	}
}
