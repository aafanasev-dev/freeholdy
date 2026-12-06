package host

import (
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Local runs everything on this machine. Synchronous commands go through runner.Default,
// so tests that swap in runner.Fake see them.
type Local struct{}

// Name implements Host.
func (Local) Name() string { return "" }

// BindIP implements Host.
func (Local) BindIP() string { return "127.0.0.1" }

// Run implements Host.
func (Local) Run(c runner.Cmd) runner.Result { return runner.Default.Run(c) }

// Start implements Host.
func (Local) Start(c StartCmd) (Proc, error) {
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir = c.Dir
	if c.Env != nil {
		cmd.Env = c.Env
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &localProc{cmd: cmd}, nil
}

// Push implements Host: this machine already holds the files.
func (Local) Push(...string) error { return nil }

// Pull implements Host.
func (Local) Pull(...string) error { return nil }

// Exists implements Host.
func (Local) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// RemoveAll implements Host.
func (Local) RemoveAll(path string) error { return os.RemoveAll(path) }

type localProc struct{ cmd *exec.Cmd }

func (p *localProc) Wait() int { return ExitCode(p.cmd, p.cmd.Wait()) }

func (p *localProc) Terminate(grace time.Duration) { TerminateGroup(p.cmd.Process, grace) }

// ExitCode is a finished command's exit status in Popen's convention (-SIGNUM when killed).
func ExitCode(cmd *exec.Cmd, err error) int {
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

// TerminateGroup sends SIGTERM to proc's process group (falling back to the process),
// then SIGKILL after grace if it is still alive. It does not wait for the process.
func TerminateGroup(proc *os.Process, grace time.Duration) {
	if proc == nil {
		return
	}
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

// ── pty ─────────────────────────────────────────────────────────────────────────────

// Pty implements Host.
func (Local) Pty(c PtyCmd) (PtyProc, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	if err := configureTTY(int(slave.Fd()), c.Raw); err != nil {
		slave.Close()
		master.Close()
		return nil, err
	}
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		master.Close()
		return nil, err
	}
	slave.Close()
	return &localPty{localProc: localProc{cmd: cmd}, master: master}, nil
}

type localPty struct {
	localProc
	master *os.File
}

func (p *localPty) Read(b []byte) (int, error)  { return p.master.Read(b) }
func (p *localPty) Write(b []byte) (int, error) { return p.master.Write(b) }
func (p *localPty) Close() error                { return p.master.Close() }
func (p *localPty) Resize(rows, cols int) {
	pty.Setsize(p.master, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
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
