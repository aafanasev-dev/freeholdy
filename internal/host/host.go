// Package host is the seam between freeholdy's control logic (DB, nginx, ports, versions)
// and the machine a project's containers run on.
//
// Everything that touches a project's machine — a synchronous docker query, a background
// job script, a docker exec pty, a `docker save` or volume tar stream — goes through a
// Host. Local runs it on this machine (the code freeholdy always had, moved here); Remote
// (remote.go) asks a FreeholdyNode agent to run the very same operation on its machine,
// and that agent serves its requests with Local. So every host operation has exactly one
// implementation, and a node behaves like the main server by construction.
//
// Paths are mirrored, not translated: a node keeps a project's files at the same absolute
// paths as the main server (PROJECTS_DIR/{name}, DATA_DIR/env/{name}, …), so the job
// scripts freeholdy generates run on a node verbatim. The main server stays the source of
// truth for those trees and Push-es them to a node before a job that reads them; Pull
// brings back what a job wrote (a plugin install.sh's generated .env).
package host

import (
	"fmt"
	"io"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Host runs a project's processes and holds its files.
type Host interface {
	// Name is "" for the main machine, else the node's name.
	Name() string
	// BindIP is the address containers publish their loopback ports on and nginx proxies
	// to: 127.0.0.1 on the main machine, the node's WireGuard address on a node.
	BindIP() string

	// Run runs one command synchronously (a docker query, a short docker action).
	Run(c runner.Cmd) runner.Result
	// Start runs a command in the background, its output going to c.Stdout/c.Stderr.
	Start(c StartCmd) (Proc, error)
	// Pty runs a command on a pseudo-terminal (docker exec -it, interactive install.sh).
	Pty(c PtyCmd) (PtyProc, error)

	// Push makes the host's copy of each local path (a file or a directory tree) equal to
	// this machine's, deleting what is gone. A path missing here is removed there.
	Push(paths ...string) error
	// Pull is the reverse: make this machine's copy equal to the host's.
	Pull(paths ...string) error
	// Exists reports whether a path exists on the host.
	Exists(path string) bool
	// RemoveAll deletes a path on the host (a no-op for a missing one).
	RemoveAll(path string) error
}

// StartCmd describes a background process.
type StartCmd struct {
	Argv   []string
	Dir    string
	Env    []string // nil = inherit
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Proc is a running background process. Its process group is its own, so Terminate stops
// everything it started.
type Proc interface {
	// Wait blocks until the process exits and returns its exit code in Popen's convention
	// (-SIGNUM when killed, -1 when it could not be waited on).
	Wait() int
	// Terminate sends SIGTERM to the process group, then SIGKILL after grace. It does not
	// wait.
	Terminate(grace time.Duration)
}

// PtyCmd describes a pseudo-terminal session.
type PtyCmd struct {
	Argv []string
	Dir  string
	Env  []string
	// Raw is for an interactive shell (the shell owns echo and line editing); otherwise
	// the pty stays in line mode with echo off, because clients echo locally.
	Raw bool
}

// PtyProc is a running pty session: read its output, write its input.
type PtyProc interface {
	io.ReadWriter
	Resize(rows, cols int)
	Proc
	// Close releases the terminal.
	Close() error
}

// local is the main machine; set once at startup and never nil.
var local Host = Local{}

// LocalHost is this machine.
func LocalHost() Host { return local }

// Unavailable is the host of a project bound to a node that cannot be resolved (its row
// is gone, or the node layer is not set up). Every operation fails with ErrUnreachable:
// a node project must never quietly run on the main machine instead.
type Unavailable struct {
	NodeName string
	Reason   string
}

func (u Unavailable) err() error {
	return fmt.Errorf("%w: node '%s': %s", ErrUnreachable, u.NodeName, u.Reason)
}

func (u Unavailable) Name() string   { return u.NodeName }
func (u Unavailable) BindIP() string { return "127.0.0.1" }
func (u Unavailable) Run(runner.Cmd) runner.Result {
	e := u.err()
	return runner.Result{Code: -1, Err: e, Stderr: e.Error()}
}
func (u Unavailable) Start(StartCmd) (Proc, error) { return nil, u.err() }
func (u Unavailable) Pty(PtyCmd) (PtyProc, error)  { return nil, u.err() }
func (u Unavailable) Push(...string) error         { return u.err() }
func (u Unavailable) Pull(...string) error         { return u.err() }
func (u Unavailable) Exists(string) bool           { return false }
func (u Unavailable) RemoveAll(string) error       { return u.err() }
