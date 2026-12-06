package ws

import (
	"context"
	"encoding/json"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

type client struct {
	t *testing.T
	c *websocket.Conn
}

func dial(t *testing.T, h http.HandlerFunc) *client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return &client{t, c}
}

func (cl *client) send(v any) {
	b, _ := json.Marshal(v)
	cl.c.Write(context.Background(), websocket.MessageText, b)
}

// readUntil collects frames until one of the given type arrives (or the socket closes).
func (cl *client) readUntil(typ string) ([]map[string]any, websocket.StatusCode) {
	var frames []map[string]any
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, data, err := cl.c.Read(ctx)
		if err != nil {
			return frames, websocket.CloseStatus(err)
		}
		var m map[string]any
		json.Unmarshal(data, &m)
		frames = append(frames, m)
		if m["type"] == typ {
			return frames, -1
		}
	}
}

func stdout(frames []map[string]any) string {
	var b strings.Builder
	for _, f := range frames {
		if f["type"] == "stdout" {
			b.WriteString(f["data"].(string))
		}
	}
	return b.String()
}

func TestAuthenticateCloseCodes(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "none.env"))
	conn, _ := db.Open(filepath.Join(t.TempDir(), "f.db"))
	defer conn.Close()
	db.Prepare(conn, nil)
	conn.Exec(`INSERT INTO projects (id, name, type, deploy_mode, backup_limit, version_counter, display_order)
		VALUES (1, 'web', 'user', 'pending', 5, 0, 0)`)
	models.CreateToken(conn, "g", models.HashToken("guest-secret"), models.RoleGuest, []int64{1})

	handler := func(project string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			c, err := Accept(w, r)
			if err != nil {
				return
			}
			if Authenticate(c, conn, project) {
				c.Send("ready")
				c.Close(1000, "")
			}
		}
	}
	for _, tc := range []struct {
		project, token string
		wantCode       websocket.StatusCode
	}{
		{"", "nope", 4401},
		{"", "guest-secret", 4403},      // guest on an admin-only socket
		{"other", "guest-secret", 4403}, // guest outside its scope
		{"web", "guest-secret", -1},     // allowed → ready
	} {
		cl := dial(t, handler(tc.project))
		cl.send(map[string]any{"type": "auth", "token": tc.token})
		frames, code := cl.readUntil("ready")
		if code != tc.wantCode {
			t.Errorf("project=%q token=%q: close %d, want %d (frames %v)", tc.project, tc.token, code, tc.wantCode, frames)
		}
	}
}

func TestRunSessionInteractive(t *testing.T) {
	cl := dial(t, func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		code, err := RunSession(c, host.LocalHost(), []string{"bash", "-c", `read -p "name? " n; echo "hello $n"; exit 7`},
			"/", os.Environ(), "t:session", "install", false)
		if err != nil || code == nil {
			c.Reject(1011, "no code")
			return
		}
		c.Send("exit", "code", *code)
		c.Close(1000, "")
	})
	frames, _ := cl.readUntil("stdout") // the prompt
	if !strings.Contains(stdout(frames), "name?") {
		t.Fatalf("no prompt: %v", frames)
	}
	cl.send(map[string]any{"type": "stdin", "data": "world\n"})
	frames, _ = cl.readUntil("exit")
	out := stdout(frames)
	if !strings.Contains(out, "hello world") || strings.Contains(out, "world\r\nhello") {
		t.Fatalf("output = %q (input must not be echoed back)", out)
	}
	if last := frames[len(frames)-1]; last["code"] != float64(7) {
		t.Fatalf("exit frame = %v", last)
	}
	if j := jobs.Get("t:session"); j == nil || j.Status() != jobs.Error || !strings.Contains(j.Logs(), "hello world") {
		t.Fatalf("job not recorded: %+v", j)
	}
}

func TestStreamJob(t *testing.T) {
	jobs.Spawn(host.LocalHost(), "t:stream", "build", []string{"bash", "-c", "echo step1; sleep 0.3; echo step2; exit 2"})
	cl := dial(t, func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		if code := StreamJob(c, "t:stream"); code != nil {
			c.Send("exit", "code", *code)
		}
		c.Close(1000, "")
	})
	frames, _ := cl.readUntil("exit")
	if out := stdout(frames); out != "step1\nstep2\n" {
		t.Fatalf("streamed %q", out)
	}
	if last := frames[len(frames)-1]; last["code"].(float64) != 2 {
		t.Fatalf("exit frame = %v", last)
	}
}

func TestUTF8DecoderHoldsSplitRunes(t *testing.T) {
	d := &utf8Decoder{}
	b := []byte("a—b") // em dash is 3 bytes
	if got := d.decode(b[:2]) + d.decode(b[2:3]) + d.decode(b[3:]); got != "a—b" {
		t.Fatalf("decoded %q", got)
	}
}
