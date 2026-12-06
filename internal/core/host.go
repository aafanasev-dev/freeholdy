package core

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// NodeHost resolves a node id to its Host. It is set by the node layer at startup; nil (or
// a nil result) means the main machine.
var NodeHost func(nodeID int64) host.Host

// HostFor is the machine p's containers run on: the main machine unless the project was
// deployed to a node.
//
// It fails closed: a project bound to a node whose host cannot be resolved gets a host on
// which every operation fails, never the main machine — running it here instead would
// put the containers on the wrong box without a word.
func HostFor(p *models.Project) host.Host {
	if p == nil || p.NodeID == nil {
		return host.LocalHost()
	}
	if NodeHost == nil {
		return host.Unavailable{NodeName: fmt.Sprintf("#%d", *p.NodeID), Reason: "the node layer is not started yet"}
	}
	if h := NodeHost(*p.NodeID); h != nil {
		return h
	}
	return host.Unavailable{NodeName: fmt.Sprintf("#%d", *p.NodeID), Reason: "no such node (was it removed?)"}
}

// HostOf is HostFor for a project known only by name (the main machine when there is no
// such row).
func HostOf(name string) host.Host {
	p, err := models.GetProject(DB, name)
	if err != nil {
		return host.Unavailable{NodeName: "?", Reason: "could not read project '" + name + "': " + err.Error()}
	}
	if p == nil {
		return host.LocalHost()
	}
	return HostFor(p)
}

// run runs argv on h synchronously.
func run(h host.Host, argv ...string) runner.Result { return h.Run(runner.Cmd{Argv: argv}) }

// runFile runs argv on h with the local file path on its stdin (streamed, so a node gets
// it without a copy on disk) and captures its output like runner.Run.
func runFile(h host.Host, path string, timeout time.Duration, argv ...string) runner.Result {
	in, err := os.Open(path)
	if err != nil {
		return runner.Result{Code: -1, Err: err}
	}
	defer in.Close()
	var out, errb bytes.Buffer
	proc, err := h.Start(host.StartCmd{Argv: argv, Stdin: in, Stdout: &out, Stderr: &errb})
	if err != nil {
		return runner.Result{Code: -1, Err: err}
	}
	done := make(chan int, 1)
	go func() { done <- proc.Wait() }()
	var timer <-chan time.Time
	if timeout > 0 {
		timer = time.After(timeout)
	}
	select {
	case code := <-done:
		return runner.Result{Stdout: out.String(), Stderr: errb.String(), Code: code}
	case <-timer:
		proc.Terminate(0)
		<-done
		return runner.Result{Stdout: out.String(), Stderr: errb.String(), Code: -1, Err: context.DeadlineExceeded}
	}
}

// projectTrees are the paths a project's jobs read on its host: the project directory,
// its materialized env files, its compose version snapshots, staged image archives, and
// the plugin sources a plugin's install.sh may read (PLUGIN_DIR).
func projectTrees(name string) []string {
	return []string{
		absDir(config.S.PluginsDir),
		absProjectDir(name),
		env.Dir(name),
		composeVersionsRoot(name),
		filepath.Join(config.S.DataDir, "images", name),
	}
}

// SyncedHost is HostOf for a job about to run: on a node it first mirrors the project's
// trees there, so the job sees exactly the files the main server holds. (Only changed
// files cross the wire; on the main machine this is a no-op.)
func SyncedHost(name string) host.Host {
	h := HostOf(name)
	if h.Name() != "" {
		if err := h.Push(projectTrees(name)...); err != nil {
			log.Printf("syncing project '%s' to node '%s': %v", name, h.Name(), err)
		}
	}
	return h
}

// PullProject brings back what a job on a node wrote into the project directory (a
// plugin install.sh's generated .env and secrets).
func PullProject(name string) {
	h := HostOf(name)
	if h.Name() != "" {
		if err := h.Pull(absProjectDir(name)); err != nil {
			log.Printf("pulling project '%s' from node '%s': %v", name, h.Name(), err)
		}
	}
}
