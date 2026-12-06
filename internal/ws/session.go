package ws

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/shell"
)

var (
	activeMu sync.Mutex
	active   = map[string]bool{}
)

// TryAcquire claims the one-interactive-session-per-key slot.
func TryAcquire(key string) bool {
	activeMu.Lock()
	defer activeMu.Unlock()
	if active[key] {
		return false
	}
	active[key] = true
	return true
}

// Release frees the slot.
func Release(key string) {
	activeMu.Lock()
	defer activeMu.Unlock()
	delete(active, key)
}

const killGrace = 5 * time.Second

// RunSession runs argv on a pty bridged to an accepted, authenticated socket and
// registers it as an external job under jobKey (so GET /status shows the transcript and
// abort works). It returns the exit code, or nil when the client disconnected mid-run —
// then the process group has been killed and the job marked aborted. The caller holds the
// session slot and sends the exit/error frames.
//
// raw=true is for an interactive shell (`docker exec -it`): the pty is raw and the shell
// owns echo and line editing. raw=false (install.sh prompts) keeps line mode with echo
// off, because clients echo locally.
func RunSession(c *Conn, argv []string, dir string, env []string, jobKey, operation string, raw bool) (*int, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer master.Close()
	if err := configureTTY(int(slave.Fd()), raw); err != nil {
		slave.Close()
		return nil, err
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		return nil, err
	}
	slave.Close()

	logf, err := jobs.NewLogFile(operation)
	if err != nil {
		killGroup(cmd)
		return nil, err
	}
	defer logf.Close()
	job := jobs.RegisterExternal(jobKey, operation, argv, cmd.Process, logf.Name())

	outDone := make(chan struct{})
	go func() { // pty → log + socket
		defer close(outDone)
		dec := &utf8Decoder{}
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if text := dec.decode(buf[:n]); text != "" {
					logf.WriteString(text)
					c.Send("stdout", "data", text)
				}
			}
			if err != nil { // Linux ptys report EIO at EOF once the child exits
				return
			}
		}
	}()

	inCtx, cancelIn := context.WithCancel(c.ctx)
	defer cancelIn()
	inDone := make(chan error, 1)
	go func() { // socket → pty
		for {
			msg, err := c.ReadJSON(inCtx)
			if errors.Is(err, ErrNotJSON) {
				c.Send("error", "message", "expected JSON frames")
				continue
			}
			if err != nil {
				inDone <- err
				return
			}
			switch Str(msg, "type") {
			case "stdin":
				master.WriteString(Str(msg, "data"))
			case "resize":
				rows, _ := msg["rows"].(float64)
				cols, _ := msg["cols"].(float64)
				if rows > 0 && cols > 0 {
					pty.Setsize(master, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
				}
			}
		}
	}()

	select {
	case <-outDone:
		// pty EOF — the child exited on its own.
		cancelIn()
		err := cmd.Wait()
		code := exitCode(cmd, err)
		jobs.FinishJob(job, &code, false)
		return &code, nil
	case <-inDone:
		// The client went away: kill the process and report "gone".
		killGroup(cmd)
		cmd.Wait()
		code := exitCode(cmd, nil)
		jobs.FinishJob(job, &code, true)
		return nil, nil
	}
}

func configureTTY(fd int, raw bool) error {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return err
	}
	if raw { // cfmakeraw, as tty.setraw does
		t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
		t.Oflag &^= unix.OPOST
		t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
		t.Cflag &^= unix.CSIZE | unix.PARENB
		t.Cflag |= unix.CS8
		t.Cc[unix.VMIN] = 1
		t.Cc[unix.VTIME] = 0
	} else {
		t.Lflag &^= unix.ECHO
	}
	return unix.IoctlSetTermios(fd, unix.TCSETS, t)
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	syscall.Kill(-pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		deadline := time.Now().Add(killGrace)
		for time.Now().Before(deadline) {
			if syscall.Kill(pid, 0) != nil {
				close(done)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		syscall.Kill(-pid, syscall.SIGKILL)
		close(done)
	}()
	<-done
}

func exitCode(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState != nil {
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal())
		}
		return cmd.ProcessState.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// DefaultExecShell is the shell an exec opens when the client names none: bash, else
// busybox ash, else sh (dash on Debian has no line editing at all).
var DefaultExecShell = []string{
	"sh", "-c",
	"if command -v bash >/dev/null 2>&1; then exec bash; " +
		"elif command -v ash >/dev/null 2>&1; then exec ash; else exec sh; fi",
}

// execEnv: colours and readline keys for xterm.js, and bash history written per command
// (closing the web UI's exec modal kills the client, so history saved only at exit would
// be lost).
var execEnv = []string{"-e", "TERM=xterm-256color", "-e", "PROMPT_COMMAND=history -a"}

// RunExecSession bridges an accepted, authenticated socket to `docker exec -it` in
// container. command overrides the default shell.
func RunExecSession(c *Conn, container, cwd, jobKey, command string) {
	if docker.ContainerStatus(container) != "running" {
		c.Reject(4409, "container '"+container+"' is not running")
		return
	}
	if !TryAcquire(jobKey) {
		c.Reject(4409, "an exec session is already in progress")
		return
	}
	defer Release(jobKey)
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		cwd = "/"
	}
	argv := append([]string{"docker", "exec", "-it"}, execEnv...)
	argv = append(argv, container)
	words, err := shell.Split(command)
	if err != nil {
		c.Reject(4400, "bad command: "+err.Error())
		return
	}
	if len(words) == 0 {
		words = DefaultExecShell
	}
	argv = append(argv, words...)
	c.Send("ready")
	code, err := RunSession(c, argv, cwd, os.Environ(), jobKey, "exec", true)
	if err != nil {
		c.Reject(1011, err.Error())
		return
	}
	if code == nil {
		return
	}
	c.Send("exit", "code", *code)
	c.Close(1000, "")
}

// StreamJob tails a background job's log to the socket until the job finishes and returns
// its exit code. It does not own the process: a client disconnect just stops the stream
// (nil), and an {"type":"abort"} frame aborts the job. -1 when no job appears within 5s
// (the POST that launched it may still be racing). The caller sends exit/close frames.
func StreamJob(c *Conn, jobKey string) *int {
	const poll = 200 * time.Millisecond
	job := jobs.Get(jobKey)
	for waited := time.Duration(0); job == nil && waited < 5*time.Second; waited += poll {
		time.Sleep(poll)
		job = jobs.Get(jobKey)
	}
	if job == nil {
		code := -1
		return &code
	}

	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			msg, err := c.ReadJSON(ctx)
			if errors.Is(err, ErrNotJSON) {
				continue
			}
			if err != nil {
				return
			}
			if Str(msg, "type") == "abort" {
				jobs.Abort(jobKey)
			}
		}
	}()

	var offset int64
	dec := &utf8Decoder{}
	for {
		// Sample status before reading: once the job is seen finished, the read that
		// follows is guaranteed to include its complete log.
		running := job.Status() == jobs.Running
		if f, err := os.Open(job.LogPath); err == nil {
			f.Seek(offset, 0)
			buf := make([]byte, 64<<10)
			for {
				n, rerr := f.Read(buf)
				if n > 0 {
					offset += int64(n)
					if text := dec.decode(buf[:n]); text != "" {
						c.Send("stdout", "data", text)
					}
				}
				if rerr != nil || n == 0 {
					break
				}
			}
			f.Close()
		}
		if !running {
			// Abort flips the status before the exit code is recorded; wait briefly so
			// a real code is returned rather than nil ("client disconnected").
			for i := 0; i < 40 && job.ExitCode() == nil; i++ {
				time.Sleep(25 * time.Millisecond)
			}
			if code := job.ExitCode(); code != nil {
				return code
			}
			code := -1
			return &code
		}
		select {
		case <-gone:
			return nil
		case <-time.After(poll):
		}
	}
}
