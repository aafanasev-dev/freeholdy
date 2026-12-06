// Package ws is freeholdy's WebSocket plumbing: the Go port of ws_session.py (the
// first-frame auth handshake and rejections) and interactive_service.py (a process on a
// pty bridged to a socket, `docker exec -it` shells, and tailing a background job's log).
//
// Every freeholdy socket opens the same way: the server accepts, the client's first
// frame must be {"type":"auth","token":…} (browsers cannot set an Authorization header on
// a WebSocket), and from then on JSON text frames flow:
//
//	client → server  {"type":"stdin","data":…}  {"type":"resize","rows":R,"cols":C}  {"type":"abort"}
//	server → client  {"type":"ready"}  {"type":"stdout","data":…}  {"type":"exit","code":N}
//	                 {"type":"error","message":…}
//
// Close codes: 4401 unknown/inactive token, 4403 valid token without permission,
// 4404 not found, 4409 busy.
package ws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// Conn is an accepted WebSocket.
type Conn struct {
	c   *websocket.Conn
	ctx context.Context
	wmu sync.Mutex

	// One goroutine owns every Read: coder/websocket closes the connection when a Read's
	// context is cancelled, so a consumer that stops listening (an input pump whose
	// process exited) must never cancel a Read itself. It reads from frames instead.
	readOnce sync.Once
	frames   chan frame
}

type frame struct {
	data []byte
	err  error
}

// ErrNotJSON is returned by ReadJSON for a frame that is not a JSON object.
var ErrNotJSON = errors.New("expected JSON frames")

// Accept upgrades the request. Origins are not checked, as with Starlette: every socket
// authenticates with a token in its first frame instead.
func Accept(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(16 << 20)
	return &Conn{c: c, ctx: r.Context()}, nil
}

// Context is the request's context (cancelled when the client goes away).
func (c *Conn) Context() context.Context { return c.ctx }

// SendJSON writes one JSON text frame.
func (c *Conn) SendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.c.Write(c.ctx, websocket.MessageText, b)
}

// Send is SendJSON for a frame given as key/value pairs.
func (c *Conn) Send(frameType string, kv ...any) error {
	m := map[string]any{"type": frameType}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return c.SendJSON(m)
}

// ReadJSON reads the next frame as a JSON object. A non-JSON frame is ErrNotJSON (the
// connection stays usable); any other error means the client is gone.
func (c *Conn) ReadJSON(ctx context.Context) (map[string]any, error) {
	c.readOnce.Do(func() {
		c.frames = make(chan frame)
		go func() {
			for {
				_, data, err := c.c.Read(c.ctx)
				select {
				case c.frames <- frame{data, err}:
				case <-c.ctx.Done():
					return
				}
				if err != nil {
					// Keep reporting the terminal error to later readers.
					for {
						select {
						case c.frames <- frame{nil, err}:
						case <-c.ctx.Done():
							return
						}
					}
				}
			}
		}()
	})
	var f frame
	select {
	case f = <-c.frames:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	var m map[string]any
	if err := json.Unmarshal(f.data, &m); err != nil || m == nil {
		return nil, ErrNotJSON
	}
	return m, nil
}

// Close closes with a status code.
func (c *Conn) Close(code int, reason string) {
	c.c.Close(websocket.StatusCode(code), reason)
}

// Reject sends an error frame and closes with code.
func (c *Conn) Reject(code int, message string) {
	c.Send("error", "message", message)
	c.Close(code, "")
}

// Str reads a string field of a frame ("" when absent; non-strings are formatted).
func Str(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// authorize reports whether raw is an active token allowed on this socket: admin only
// when project is "", otherwise admin or a guest scoped to project. DEBUG admits all.
func authorize(conn *sql.DB, raw, project string) (allowed, known bool) {
	if config.S.Debug {
		return true, true
	}
	if raw == "" {
		return false, false
	}
	t, err := models.FindActiveToken(conn, raw)
	if err != nil || t == nil {
		return false, false
	}
	if t.IsAdmin() {
		return true, true
	}
	if project == "" {
		return false, true
	}
	for _, p := range t.Projects {
		if p == project {
			return true, true
		}
	}
	return false, true
}

// Authenticate reads and checks the mandatory first auth frame. project "" admits admin
// tokens only; a project name also admits guest tokens scoped to it. On failure it has
// already sent an error frame and closed (4401 unknown/inactive, 4403 not permitted).
func Authenticate(c *Conn, conn *sql.DB, project string) bool {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	msg, err := c.ReadJSON(ctx)
	if err != nil {
		if errors.Is(err, ErrNotJSON) || errors.Is(err, context.DeadlineExceeded) {
			c.Reject(4401, "expected an auth frame within 10s")
		}
		return false
	}
	if Str(msg, "type") != "auth" {
		c.Reject(4401, "invalid or inactive token")
		return false
	}
	allowed, known := authorize(conn, Str(msg, "token"), project)
	if allowed {
		return true
	}
	if known {
		suffix := " — admin only"
		if project != "" {
			suffix = " — it is not scoped to project '" + project + "'"
		}
		c.Reject(4403, "this token is not permitted here"+suffix)
		return false
	}
	c.Reject(4401, "invalid or inactive token")
	return false
}

// utf8Decoder turns a byte stream into text without splitting a multi-byte character
// across frames (Python's incremental decoder with errors="replace").
type utf8Decoder struct{ pending []byte }

func (d *utf8Decoder) decode(b []byte) string {
	buf := append(d.pending, b...)
	d.pending = nil
	// Hold back an incomplete trailing sequence (at most 3 bytes).
	cut := len(buf)
	for i := len(buf) - 1; i >= 0 && i >= len(buf)-3; i-- {
		if utf8.RuneStart(buf[i]) {
			if !utf8.FullRune(buf[i:]) {
				cut = i
			}
			break
		}
	}
	d.pending = append([]byte(nil), buf[cut:]...)
	return toValidUTF8(buf[:cut])
}

func toValidUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	out := make([]rune, 0, len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		out = append(out, r) // RuneError for invalid bytes, like errors="replace"
		b = b[size:]
	}
	return string(out)
}
