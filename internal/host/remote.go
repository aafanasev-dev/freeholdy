package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/aafanasev-dev/freeholdy/internal/fsync"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Remote is a node: every operation is a call to its FreeholdyNode agent over WireGuard.
type Remote struct {
	NodeName string
	// Addr is the agent's host:port (its WireGuard address and agent port).
	Addr   string
	Secret string
	// Bind is the address containers on the node publish on (the node's WireGuard IP).
	Bind string

	client *http.Client
	once   sync.Once

	// downUntil short-circuits calls for a while after the agent could not be reached,
	// so listing projects does not wait out a dial timeout per container.
	downMu    sync.Mutex
	downUntil time.Time
}

const downFor = 15 * time.Second

func (r *Remote) isDown() bool {
	r.downMu.Lock()
	defer r.downMu.Unlock()
	return time.Now().Before(r.downUntil)
}

func (r *Remote) markDown(down bool) {
	r.downMu.Lock()
	defer r.downMu.Unlock()
	if down {
		r.downUntil = time.Now().Add(downFor)
	} else {
		r.downUntil = time.Time{}
	}
}

var dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

// ErrUnreachable wraps every failure to talk to the agent.
var ErrUnreachable = errors.New("node unreachable")

// NewRemote builds a Remote.
func NewRemote(name, addr, secret, bindIP string) *Remote {
	return &Remote{NodeName: name, Addr: addr, Secret: secret, Bind: bindIP}
}

// Name implements Host.
func (r *Remote) Name() string { return r.NodeName }

// BindIP implements Host.
func (r *Remote) BindIP() string { return r.Bind }

func (r *Remote) http() *http.Client {
	r.once.Do(func() {
		r.client = &http.Client{Transport: &http.Transport{
			Proxy:                 nil,
			ResponseHeaderTimeout: 0,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			DialContext:           dialer.DialContext,
		}}
	})
	return r.client
}

func (r *Remote) url(path string, q url.Values) string {
	u := "http://" + r.Addr + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (r *Remote) unreachable(err error) error {
	r.markDown(true)
	return fmt.Errorf("%w: node '%s': %v", ErrUnreachable, r.NodeName, err)
}

func (r *Remote) fastFail() error {
	if r.isDown() {
		return fmt.Errorf("%w: node '%s' did not answer a moment ago", ErrUnreachable, r.NodeName)
	}
	return nil
}

// call does one HTTP request and returns the body of a 2xx answer.
func (r *Remote) call(ctx context.Context, method, path string, q url.Values, body io.Reader) (io.ReadCloser, error) {
	if err := r.fastFail(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, r.url(path, q), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.Secret)
	resp, err := r.http().Do(req)
	if err != nil {
		return nil, r.unreachable(err)
	}
	r.markDown(false)
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("node '%s': %s %s: %d %s", r.NodeName, method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return resp.Body, nil
}

func (r *Remote) callJSON(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	rc, err := r.call(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer rc.Close()
	if out == nil {
		io.Copy(io.Discard, rc)
		return nil
	}
	return json.NewDecoder(rc).Decode(out)
}

// workDir is where a node runs a process: the caller's directory made absolute, or the
// main server's own working directory. Main's paths may be relative to it (DATA_DIR=data)
// and the node mirrors them at the same absolute places, so they resolve the same there.
func workDir(d string) string {
	if d == "" {
		d = "."
	}
	return abs(d)
}

func abs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

// extraEnv is the part of env that differs from this process's own environment: what a
// caller added on purpose. The node keeps its own PATH, HOME and so on.
func extraEnv(env []string) []string {
	if env == nil {
		return nil
	}
	own := map[string]bool{}
	for _, kv := range os.Environ() {
		own[kv] = true
	}
	var out []string
	for _, kv := range env {
		if !own[kv] {
			out = append(out, kv)
		}
	}
	return out
}

// Run implements Host.
func (r *Remote) Run(c runner.Cmd) runner.Result {
	ctx := context.Background()
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout+30*time.Second)
		defer cancel()
	}
	var resp RunResponse
	err := r.callJSON(ctx, http.MethodPost, "/v1/run", nil, RunRequest{
		Argv: c.Argv, Dir: workDir(c.Dir), Env: extraEnv(c.Env), Stdin: c.Stdin, TimeoutMS: c.Timeout.Milliseconds(),
	}, &resp)
	if err != nil {
		return runner.Result{Code: -1, Err: err, Stderr: err.Error()}
	}
	res := runner.Result{Stdout: resp.Stdout, Stderr: resp.Stderr, Code: resp.Code}
	switch {
	case resp.TimedOut:
		res.Err = context.DeadlineExceeded
	case resp.Error != "":
		res.Err = errors.New(resp.Error)
	}
	return res
}

// Info asks the agent for its machine's hardware.
func (r *Remote) Info(ctx context.Context) (*Hardware, error) {
	var hw Hardware
	if err := r.callJSON(ctx, http.MethodGet, "/v1/info", nil, nil, &hw); err != nil {
		return nil, err
	}
	return &hw, nil
}

// ── files ───────────────────────────────────────────────────────────────────────────

// Push implements Host.
func (r *Remote) Push(paths ...string) error {
	for _, p := range paths {
		if err := r.push(p); err != nil {
			return err
		}
	}
	return nil
}

func (r *Remote) push(p string) error {
	p = abs(p)
	ctx := context.Background()
	q := url.Values{"path": {p}}
	var theirs fsync.Manifest
	if err := r.callJSON(ctx, http.MethodPost, "/v1/fs/manifest", q, nil, &theirs); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(fsync.WritePatch(p, theirs, pw)) }()
	rc, err := r.call(ctx, http.MethodPost, "/v1/fs/push", q, pr)
	pr.Close()
	if err != nil {
		return fmt.Errorf("pushing %s to node '%s': %w", p, r.NodeName, err)
	}
	rc.Close()
	return nil
}

// Pull implements Host.
func (r *Remote) Pull(paths ...string) error {
	for _, p := range paths {
		p = abs(p)
		ours, err := fsync.Scan(p)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(ours)
		rc, err := r.call(context.Background(), http.MethodPost, "/v1/fs/pull", url.Values{"path": {p}}, bytes.NewReader(b))
		if err != nil {
			return fmt.Errorf("pulling %s from node '%s': %w", p, r.NodeName, err)
		}
		err = fsync.ApplyPatch(p, rc)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Exists implements Host.
func (r *Remote) Exists(path string) bool {
	var out struct {
		Exists bool `json:"exists"`
	}
	if err := r.callJSON(context.Background(), http.MethodGet, "/v1/fs/stat", url.Values{"path": {abs(path)}}, nil, &out); err != nil {
		return false
	}
	return out.Exists
}

// RemoveAll implements Host.
func (r *Remote) RemoveAll(path string) error {
	return r.callJSON(context.Background(), http.MethodDelete, "/v1/fs", url.Values{"path": {abs(path)}}, nil, nil)
}

// ── processes ───────────────────────────────────────────────────────────────────────

func (r *Remote) dial(start ProcStart) (*websocket.Conn, error) {
	if err := r.fastFail(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+r.Addr+"/v1/proc", &websocket.DialOptions{
		HTTPClient: r.http(),
		HTTPHeader: http.Header{"Authorization": {"Bearer " + r.Secret}},
	})
	if err != nil {
		return nil, r.unreachable(err)
	}
	conn.SetReadLimit(64 << 20)
	b, _ := json.Marshal(start)
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		conn.CloseNow()
		return nil, r.unreachable(err)
	}
	return conn, nil
}

// remoteProc is one process socket.
type remoteProc struct {
	node   string
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	wmu    sync.Mutex
	done   chan struct{}
	code   int
	// stdout receives a pty's output (Read); for Start it is the caller's writer.
	stdout, stderr io.Writer
}

func (p *remoteProc) send(typ websocket.MessageType, b []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	return p.conn.Write(p.ctx, typ, b)
}

func (p *remoteProc) control(c ProcControl) error {
	b, _ := json.Marshal(c)
	return p.send(websocket.MessageText, b)
}

// readLoop routes output until the exit frame (or a lost connection: exit -1).
func (p *remoteProc) readLoop() {
	defer close(p.done)
	p.code = -1
	for {
		typ, b, err := p.conn.Read(p.ctx)
		if err != nil {
			if p.stderr != nil {
				fmt.Fprintf(p.stderr, "\n── lost connection to node '%s': %v ──\n", p.node, err)
			}
			return
		}
		if typ == websocket.MessageBinary {
			if len(b) == 0 {
				continue
			}
			w := p.stdout
			if b[0] == StreamStderr && p.stderr != nil {
				w = p.stderr
			}
			if w != nil {
				w.Write(b[1:])
			}
			continue
		}
		var c ProcControl
		if json.Unmarshal(b, &c) != nil {
			continue
		}
		switch c.Type {
		case "exit":
			p.code = c.Code
			p.conn.Close(websocket.StatusNormalClosure, "")
			return
		case "error":
			if p.stderr != nil {
				fmt.Fprintf(p.stderr, "%s\n", c.Message)
			}
			p.conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

func (p *remoteProc) Wait() int {
	<-p.done
	p.cancel()
	return p.code
}

func (p *remoteProc) Terminate(grace time.Duration) {
	if p.control(ProcControl{Type: "terminate", GraceMS: grace.Milliseconds()}) != nil {
		p.cancel() // the socket is gone: closing it kills the process on the node
	}
}

// Start implements Host.
func (r *Remote) Start(c StartCmd) (Proc, error) {
	conn, err := r.dial(ProcStart{Argv: c.Argv, Dir: workDir(c.Dir), Env: extraEnv(c.Env)})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &remoteProc{node: r.NodeName, conn: conn, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		stdout: c.Stdout, stderr: c.Stderr}
	if p.stdout == nil {
		p.stdout = io.Discard
	}
	go p.readLoop()
	go func() { // stdin pump
		if c.Stdin != nil {
			buf := make([]byte, 256<<10)
			for {
				n, err := c.Stdin.Read(buf)
				if n > 0 {
					if p.send(websocket.MessageBinary, append([]byte(nil), buf[:n]...)) != nil {
						return
					}
				}
				if err != nil {
					break
				}
			}
		}
		p.control(ProcControl{Type: "eof"})
	}()
	return p, nil
}

// Pty implements Host.
func (r *Remote) Pty(c PtyCmd) (PtyProc, error) {
	conn, err := r.dial(ProcStart{Argv: c.Argv, Dir: workDir(c.Dir), Env: extraEnv(c.Env), Pty: true, Raw: c.Raw})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	p := &remotePty{remoteProc: remoteProc{node: r.NodeName, conn: conn, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), stdout: pw, stderr: pw}, out: pr}
	go func() {
		p.readLoop()
		pw.Close()
	}()
	return p, nil
}

type remotePty struct {
	remoteProc
	out *io.PipeReader
}

func (p *remotePty) Read(b []byte) (int, error) { return p.out.Read(b) }

func (p *remotePty) Write(b []byte) (int, error) {
	if err := p.send(websocket.MessageBinary, append([]byte(nil), b...)); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (p *remotePty) Resize(rows, cols int) {
	p.control(ProcControl{Type: "resize", Rows: rows, Cols: cols})
}

func (p *remotePty) Close() error {
	p.out.Close()
	p.cancel()
	return nil
}
