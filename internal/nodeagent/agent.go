// Package nodeagent is the FreeholdyNode agent's API: it serves host.Local to the main
// freeholdy server over WireGuard (see internal/host/wire.go for the protocol), so a
// project on a node runs through exactly the code it would run through on the main
// machine.
package nodeagent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/aafanasev-dev/freeholdy/internal/fsync"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Server is the agent's HTTP handler.
type Server struct {
	// Secret authenticates the main server (Authorization: Bearer).
	Secret string
	// Roots are the absolute directories the main server may mirror files into (its
	// PROJECTS_DIR, DATA_DIR, plugins dir …). File calls outside them are refused.
	Roots []string
	// DataDir is the filesystem whose capacity Info reports.
	DataDir string
	// Version is the agent's build.
	Version string
	// Host runs the work; host.Local in production.
	Host host.Host
}

// Handler is the routed, authenticated API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/run", s.run)
	mux.HandleFunc("GET /v1/proc", s.proc)
	mux.HandleFunc("POST /v1/fs/manifest", s.manifest)
	mux.HandleFunc("POST /v1/fs/push", s.push)
	mux.HandleFunc("POST /v1/fs/pull", s.pull)
	mux.HandleFunc("GET /v1/fs/stat", s.stat)
	mux.HandleFunc("DELETE /v1/fs", s.remove)
	mux.HandleFunc("GET /v1/info", s.info)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if s.Secret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.Secret)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// ── commands ────────────────────────────────────────────────────────────────────────

func withEnv(extra []string) []string {
	if len(extra) == 0 {
		return nil
	}
	return append(os.Environ(), extra...)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	var req host.RunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Argv) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	res := s.Host.Run(runner.Cmd{Argv: req.Argv, Dir: req.Dir, Env: withEnv(req.Env), Stdin: req.Stdin,
		Timeout: time.Duration(req.TimeoutMS) * time.Millisecond})
	out := host.RunResponse{Stdout: res.Stdout, Stderr: res.Stderr, Code: res.Code, TimedOut: res.TimedOut()}
	if res.Err != nil && !out.TimedOut {
		out.Error = res.Err.Error()
	}
	writeJSON(w, out)
}

// streamWriter sends a process's output as binary frames tagged with the stream.
type streamWriter struct {
	mu     *sync.Mutex
	conn   *websocket.Conn
	ctx    context.Context
	stream byte
}

func (sw streamWriter) Write(b []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if err := sw.conn.Write(sw.ctx, websocket.MessageBinary, append([]byte{sw.stream}, b...)); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (s *Server) proc(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var mu sync.Mutex
	sendCtl := func(c host.ProcControl) {
		b, _ := json.Marshal(c)
		mu.Lock()
		conn.Write(ctx, websocket.MessageText, b)
		mu.Unlock()
	}
	_, b, err := conn.Read(ctx)
	var start host.ProcStart
	if err != nil || json.Unmarshal(b, &start) != nil || len(start.Argv) == 0 {
		conn.Close(websocket.StatusPolicyViolation, "expected a start frame")
		return
	}

	var proc host.Proc
	var input io.Writer
	var resize func(rows, cols int)
	var stdinW *io.PipeWriter
	outDone := make(chan struct{})
	if start.Pty {
		env := withEnv(start.Env)
		if env == nil {
			env = os.Environ()
		}
		p, err := s.Host.Pty(host.PtyCmd{Argv: start.Argv, Dir: start.Dir, Env: env, Raw: start.Raw})
		if err != nil {
			sendCtl(host.ProcControl{Type: "error", Message: err.Error()})
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}
		defer p.Close()
		proc, input, resize = p, p, p.Resize
		go func() { // the pty's output; it reports EIO once the child exits
			defer close(outDone)
			io.Copy(streamWriter{&mu, conn, ctx, host.StreamStdout}, p)
		}()
	} else {
		pr, pw := io.Pipe()
		stdinW = pw
		p, err := s.Host.Start(host.StartCmd{Argv: start.Argv, Dir: start.Dir, Env: withEnv(start.Env), Stdin: pr,
			Stdout: streamWriter{&mu, conn, ctx, host.StreamStdout}, Stderr: streamWriter{&mu, conn, ctx, host.StreamStderr}})
		if err != nil {
			sendCtl(host.ProcControl{Type: "error", Message: fmt.Sprintf("failed to start %s: %v", start.Argv[0], err)})
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}
		proc, input = p, pw
		close(outDone) // exec copies the output itself before Wait returns
	}

	exited := make(chan int, 1)
	go func() { exited <- proc.Wait() }()

	go func() { // client → process
		for {
			typ, b, err := conn.Read(ctx)
			if err != nil {
				// The main server went away: the process must not outlive its caller.
				proc.Terminate(5 * time.Second)
				if stdinW != nil {
					stdinW.CloseWithError(err)
				}
				return
			}
			if typ == websocket.MessageBinary {
				input.Write(b)
				continue
			}
			var c host.ProcControl
			if json.Unmarshal(b, &c) != nil {
				continue
			}
			switch c.Type {
			case "eof":
				if stdinW != nil {
					stdinW.Close()
				}
			case "terminate":
				proc.Terminate(time.Duration(c.GraceMS) * time.Millisecond)
			case "resize":
				if resize != nil && c.Rows > 0 && c.Cols > 0 {
					resize(c.Rows, c.Cols)
				}
			}
		}
	}()

	code := <-exited
	if stdinW != nil {
		stdinW.Close()
	}
	select {
	case <-outDone:
	case <-time.After(2 * time.Second):
	}
	sendCtl(host.ProcControl{Type: "exit", Code: code})
	conn.Close(websocket.StatusNormalClosure, "")
}

// ── files ───────────────────────────────────────────────────────────────────────────

// allowed resolves ?path= to a clean absolute path inside one of the roots.
func (s *Server) allowed(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" || !filepath.IsAbs(p) {
		return "", errors.New("path must be absolute")
	}
	p = filepath.Clean(p)
	for _, root := range s.Roots {
		root = filepath.Clean(root)
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			return p, nil
		}
	}
	return "", fmt.Errorf("path %s is outside the mirrored roots", p)
}

func (s *Server) pathOr400(w http.ResponseWriter, r *http.Request) (string, bool) {
	p, err := s.allowed(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return "", false
	}
	return p, true
}

func (s *Server) manifest(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pathOr400(w, r)
	if !ok {
		return
	}
	m, err := fsync.Scan(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, m)
}

func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pathOr400(w, r)
	if !ok {
		return
	}
	if err := fsync.ApplyPatch(p, r.Body); err != nil {
		log.Printf("push %s: %v", p, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pathOr400(w, r)
	if !ok {
		return
	}
	var theirs fsync.Manifest
	if err := json.NewDecoder(r.Body).Decode(&theirs); err != nil {
		http.Error(w, "bad manifest", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	if err := fsync.WritePatch(p, theirs, w); err != nil {
		log.Printf("pull %s: %v", p, err)
	}
}

func (s *Server) stat(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pathOr400(w, r)
	if !ok {
		return
	}
	writeJSON(w, map[string]bool{"exists": s.Host.Exists(p)})
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	p, ok := s.pathOr400(w, r)
	if !ok {
		return
	}
	for _, root := range s.Roots {
		if filepath.Clean(root) == p {
			http.Error(w, "refusing to remove a mirrored root", http.StatusForbidden)
			return
		}
	}
	if err := s.Host.RemoveAll(p); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, Hardware(s.DataDir, s.Version))
}
