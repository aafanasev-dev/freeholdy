// Package jobs tracks freeholdy's long-running background work (builds, deploys,
// restores, installs, exec sessions): the Go port of docker_service.py's job registry.
//
// One "last job" is kept per key (a container name, `compose:{project}`, `exec:…` …). Its
// output goes to a temporary log file that GET /status and the deploy WebSocket read at
// any time, and a running job can be aborted. A job is either spawned here (Spawn: one
// process, monitored by a goroutine) or registered by a caller that runs it itself
// (RegisterExternal: interactive sessions and multi-phase deploys, which report the
// outcome through Finish and may swap the process being aborted with SetProcess).
package jobs

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Status values.
const (
	Running = "running"
	Done    = "done"
	Error   = "error"
	Aborted = "aborted"
)

// Job is one tracked piece of background work.
type Job struct {
	Operation string
	Command   []string
	LogPath   string

	mu       sync.Mutex
	status   string
	exitCode *int
	proc     *os.Process // nil while a multi-phase job is between processes
	done     chan struct{}
}

// Status is running | done | error | aborted.
func (j *Job) Status() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

// ExitCode is the recorded exit code, nil while unknown.
func (j *Job) ExitCode() *int {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.exitCode == nil {
		return nil
	}
	c := *j.exitCode
	return &c
}

// Done is closed once the job's outcome is recorded.
func (j *Job) Done() <-chan struct{} { return j.done }

// Logs reads everything written to the job's log so far.
func (j *Job) Logs() string {
	b, err := os.ReadFile(j.LogPath)
	if err != nil {
		return ""
	}
	return string(b)
}

func (j *Job) finish(code *int, aborted bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.exitCode == nil {
		j.exitCode = code
	}
	if j.status == Running { // never overwrite "aborted" set by Abort
		switch {
		case aborted:
			j.status = Aborted
		case code != nil && *code == 0:
			j.status = Done
		default:
			j.status = Error
		}
	}
	select {
	case <-j.done:
	default:
		close(j.done)
	}
}

var (
	mu   sync.Mutex
	jobs = map[string]*Job{}
)

// register makes job the current one for key, deleting the previous finished job's log.
func register(key string, job *Job) {
	mu.Lock()
	defer mu.Unlock()
	if old := jobs[key]; old != nil && old.Status() != Running {
		os.Remove(old.LogPath)
	}
	jobs[key] = job
}

// NewLogFile creates the temp log file a job writes to.
func NewLogFile(operation string) (*os.File, error) {
	return os.CreateTemp("", "freeholdy_"+operation+"_*.log")
}

// Spawn runs argv in the background under key with stdout+stderr going to a fresh log
// file. The process gets its own process group so Abort stops everything it started.
func Spawn(key, operation string, argv []string) (*Job, error) {
	logf, err := NewLogFile(operation)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	job := &Job{Operation: operation, Command: argv, LogPath: logf.Name(), status: Running, done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(logf, "failed to start %s: %v\n", argv[0], err)
		logf.Close()
		code := -1
		register(key, job)
		job.finish(&code, false)
		return job, nil
	}
	job.proc = cmd.Process
	register(key, job)
	go func() {
		err := cmd.Wait()
		logf.Sync()
		logf.Close()
		code := ExitCodeOf(cmd, err)
		job.finish(&code, false)
	}()
	return job, nil
}

// ExitCodeOf is a finished command's exit status in Popen's convention (-SIGNUM when killed).
func ExitCodeOf(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState != nil {
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal()) // Popen's convention: -SIGNUM
		}
		return cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// RegisterExternal registers a job whose process the caller runs and finishes with
// Finish. proc may be nil for a multi-phase job that has not started its first process.
func RegisterExternal(key, operation string, argv []string, proc *os.Process, logPath string) *Job {
	job := &Job{Operation: operation, Command: argv, LogPath: logPath, status: Running, proc: proc, done: make(chan struct{})}
	register(key, job)
	return job
}

// SetProcess points an external job at its currently running process, so Abort stops
// the right one as a multi-phase job advances (nil between phases).
func SetProcess(key string, proc *os.Process) {
	mu.Lock()
	job := jobs[key]
	mu.Unlock()
	if job != nil {
		job.mu.Lock()
		job.proc = proc
		job.mu.Unlock()
	}
}

// Finish records the outcome of an external job.
func Finish(key string, code *int, aborted bool) {
	mu.Lock()
	job := jobs[key]
	mu.Unlock()
	if job != nil {
		job.finish(code, aborted)
	}
}

// FinishJob records the outcome of a specific external job (safe even if a newer job has
// since replaced it under the same key).
func FinishJob(job *Job, code *int, aborted bool) { job.finish(code, aborted) }

// Get returns the last job for key, or nil.
func Get(key string) *Job {
	mu.Lock()
	defer mu.Unlock()
	return jobs[key]
}

// Logs reads the last job's log for key ("" when there is none).
func Logs(key string) string {
	if j := Get(key); j != nil {
		return j.Logs()
	}
	return ""
}

// IsRunning reports whether key has a running job.
func IsRunning(key string) bool {
	j := Get(key)
	return j != nil && j.Status() == Running
}

// Abort terminates key's running job and marks it aborted. Returns (ok, message) like
// docker_service.abort_job.
func Abort(key string) (bool, string) {
	job := Get(key)
	if job == nil {
		return false, "No job found for this part"
	}
	job.mu.Lock()
	if job.status != Running {
		st := job.status
		job.mu.Unlock()
		return false, fmt.Sprintf("Job is not running (current status: %s)", st)
	}
	proc := job.proc
	job.status = Aborted
	job.mu.Unlock()
	if proc != nil {
		TerminateGroup(proc, 5*time.Second)
	}
	return true, fmt.Sprintf("Job '%s' aborted", job.Operation)
}

// TerminateGroup sends SIGTERM to proc's process group (falling back to the process),
// then SIGKILL after grace if it is still alive. It does not wait for the process.
func TerminateGroup(proc *os.Process, grace time.Duration) {
	pid := proc.Pid
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		proc.Signal(syscall.SIGTERM)
	}
	go func() {
		time.Sleep(grace)
		if syscall.Kill(pid, 0) == nil {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				proc.Kill()
			}
		}
	}()
}
