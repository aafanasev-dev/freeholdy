package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
)

func postJSON(t *testing.T, s *Server, path, token string, in any) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	b, _ := json.Marshal(in)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Real-IP", "203.0.113.7")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

func mint(t *testing.T, s *Server, role string) string {
	t.Helper()
	plain := "tok-" + role
	if _, err := models.CreateToken(s.DB, role, models.HashToken(plain), role, nil); err != nil {
		t.Fatal(err)
	}
	return plain
}

func TestNodeRegistration(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.WGDisabled = true
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)
	nodeTok := mint(t, s, models.RoleNode)
	admin := mint(t, s, models.RoleAdmin)
	_, pub, _ := wg.GenerateKey()

	req := nodeapi.RegisterRequest{Name: "box1", WGPubkey: pub, AgentPort: 7070, AgentAddr: "127.0.0.1:7070"}
	if rec, _ := postJSON(t, s, "/nodes/register", "", req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	rec, b := postJSON(t, s, "/nodes/register", nodeTok, req)
	if rec.Code != 200 {
		t.Fatalf("register: %d %s", rec.Code, b)
	}
	var resp nodeapi.RegisterResponse
	json.Unmarshal(b, &resp)
	if resp.NodeID == 0 || resp.NodeSecret == "" || resp.WGIP != "10.88.0.2" || resp.PublicIP != "203.0.113.7" || len(resp.Roots) == 0 {
		t.Fatalf("register response: %+v", resp)
	}

	// The same name with another key and no secret is someone else's node.
	_, otherPub, _ := wg.GenerateKey()
	dup := req
	dup.WGPubkey = otherPub
	if rec, _ := postJSON(t, s, "/nodes/register", nodeTok, dup); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate name: %d", rec.Code)
	}
	// The same machine (same key) that lost its secret recovers with a node token: same
	// address, a new secret, the old one no longer valid.
	rec, b = postJSON(t, s, "/nodes/register", nodeTok, req)
	var rec2 nodeapi.RegisterResponse
	json.Unmarshal(b, &rec2)
	if rec.Code != 200 || rec2.NodeID != resp.NodeID || rec2.WGIP != resp.WGIP || rec2.NodeSecret == "" || rec2.NodeSecret == resp.NodeSecret {
		t.Fatalf("recovery: %d %s", rec.Code, b)
	}
	resp.NodeSecret = rec2.NodeSecret
	// With id + secret it is a re-registration: same address, no new secret.
	_, pub2, _ := wg.GenerateKey()
	req.WGPubkey, req.NodeID, req.NodeSecret = pub2, resp.NodeID, resp.NodeSecret
	rec, b = postJSON(t, s, "/nodes/register", "", req)
	var again nodeapi.RegisterResponse
	json.Unmarshal(b, &again)
	if rec.Code != 200 || again.WGIP != resp.WGIP || again.NodeSecret != "" {
		t.Fatalf("re-register: %d %s", rec.Code, b)
	}
	req.NodeSecret = "wrong"
	if rec, _ := postJSON(t, s, "/nodes/register", "", req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: %d", rec.Code)
	}

	// Heartbeat with the secret; a wrong one is refused.
	hb := nodeapi.HeartbeatRequest{}
	hb.Hardware.CPUs = 4
	if rec, b := postJSON(t, s, "/nodes/1/heartbeat", resp.NodeSecret, hb); rec.Code != 200 {
		t.Fatalf("heartbeat: %d %s", rec.Code, b)
	}
	if rec, _ := postJSON(t, s, "/nodes/1/heartbeat", "nope", hb); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad heartbeat: %d", rec.Code)
	}

	// Admins see it connected (no WireGuard here: a fresh heartbeat is enough).
	rec, list := doList(t, s, "/nodes", admin)
	if rec.Code != 200 || len(list) != 1 || list[0]["status"] != "connected" || list[0]["name"] != "box1" {
		t.Fatalf("list: %d %v", rec.Code, list)
	}
	hw, _ := list[0]["hardware"].(map[string]any)
	if hw["cpus"] != float64(4) {
		t.Fatalf("hardware not stored: %v", hw)
	}

	// A node token can do nothing else.
	if rec, _ := do(t, s, http.MethodGet, "/nodes", nodeTok); rec.Code != http.StatusForbidden {
		t.Fatalf("node token listing nodes: %d", rec.Code)
	}
	if rec, _ := do(t, s, http.MethodGet, "/projects/", nodeTok); rec.Code != http.StatusForbidden {
		t.Fatalf("node token listing projects: %d", rec.Code)
	}

	// Removal.
	if rec, _ := do(t, s, http.MethodDelete, "/nodes/box1", admin); rec.Code != 200 {
		t.Fatalf("remove: %d", rec.Code)
	}
	if rec, _ := do(t, s, http.MethodGet, "/nodes/box1", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("removed node still there: %d", rec.Code)
	}
}

func doList(t *testing.T, s *Server, path, token string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out []map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}
