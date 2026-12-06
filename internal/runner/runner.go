// Package runner is the one place freeholdy runs external programs synchronously
// (docker, git, nginx, certbot, ssh-keygen, rsync …). Services call Run instead of
// os/exec directly so tests can swap in a fake (see Fake) that records every command and
// returns scripted results, asserting the exact argv the Python server issued.
//
// Long-running background work goes through internal/jobs instead, which owns real
// processes.
package runner

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// Result is what a finished command produced. Code is the exit status (-1 when the
// program could not be started or was killed by the timeout; Err says which).
type Result struct {
	Stdout string
	Stderr string
	Code   int
	Err    error
}

// OK reports a zero exit status.
func (r Result) OK() bool { return r.Err == nil && r.Code == 0 }

// TimedOut reports whether the command was killed by its timeout.
func (r Result) TimedOut() bool { return errors.Is(r.Err, context.DeadlineExceeded) }

// Cmd describes one invocation.
type Cmd struct {
	Argv    []string
	Dir     string
	Env     []string // nil = inherit
	Stdin   string
	Timeout time.Duration // 0 = none
}

// Runner runs commands synchronously.
type Runner interface {
	Run(c Cmd) Result
}

// Default is the runner services use. Tests replace it.
var Default Runner = Exec{}

// Run runs argv with Default and captures its output.
func Run(argv ...string) Result { return Default.Run(Cmd{Argv: argv}) }

// RunTimeout is Run with a timeout.
func RunTimeout(timeout time.Duration, argv ...string) Result {
	return Default.Run(Cmd{Argv: argv, Timeout: timeout})
}

// RunCmd runs a fully described command with Default.
func RunCmd(c Cmd) Result { return Default.Run(c) }

// Exec is the real runner.
type Exec struct{}

// Run implements Runner.
func (Exec) Run(c Cmd) Result {
	ctx := context.Background()
	var cancel context.CancelFunc
	if c.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Dir = c.Dir
	if c.Env != nil {
		cmd.Env = c.Env
	}
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := Result{Stdout: out.String(), Stderr: errb.String()}
	if ctx.Err() != nil {
		res.Code, res.Err = -1, ctx.Err()
		return res
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
	default:
		res.Code, res.Err = -1, err
	}
	return res
}
