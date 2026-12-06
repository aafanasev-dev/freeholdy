package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
)

func TestAgentAutoUpdate(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.WGDisabled = true
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)
	const want = "9.9.9-abc1234"
	core.SetMainVersion(want)
	defer core.SetMainVersion("")

	// The agent binary of this server's version, already in the store.
	bin := []byte("#!/bin/sh\necho " + want + "\n")
	store := filepath.Join(config.S.DataDir, "node-agent", "amd64")
	os.MkdirAll(store, 0o755)
	os.WriteFile(filepath.Join(store, "freeholdy-node."+want), bin, 0o755)
	sum := sha256.Sum256(bin)

	nodeTok := mint(t, s, models.RoleNode)
	admin := mint(t, s, models.RoleAdmin)
	_, pub, _ := wg.GenerateKey()
	rec, b := postJSON(t, s, "/nodes/register", nodeTok, nodeapi.RegisterRequest{Name: "box1", WGPubkey: pub, AgentPort: 7070})
	if rec.Code != 200 {
		t.Fatalf("register: %d %s", rec.Code, b)
	}
	var reg nodeapi.RegisterResponse
	json.Unmarshal(b, &reg)

	beat := func(req nodeapi.HeartbeatRequest) nodeapi.HeartbeatResponse {
		t.Helper()
		req.Hardware.Arch = "amd64"
		rec, b := postJSON(t, s, "/nodes/1/heartbeat", reg.NodeSecret, req)
		if rec.Code != 200 {
			t.Fatalf("heartbeat: %d %s", rec.Code, b)
		}
		var out nodeapi.HeartbeatResponse
		json.Unmarshal(b, &out)
		return out
	}
	status := func() map[string]any {
		t.Helper()
		_, list := doList(t, s, "/nodes", admin)
		return list[0]
	}

	// An agent that cannot update itself is never offered one, and shows as manual.
	if r := beat(nodeapi.HeartbeatRequest{AgentVersion: "3.2.1-8204d9a"}); r.AgentUpdate != nil {
		t.Fatalf("offered to an agent without self_update: %+v", r.AgentUpdate)
	}
	if st := status(); st["agent_update_status"] != "manual" || st["desired_version"] != want {
		t.Fatalf("status: %v", st)
	}

	// A self-updating agent on another version gets the binary's version, size and sum.
	r := beat(nodeapi.HeartbeatRequest{AgentVersion: "3.2.1-8204d9a", SelfUpdate: true})
	if r.AgentUpdate == nil || r.AgentUpdate.Version != want || r.AgentUpdate.Size != int64(len(bin)) ||
		r.AgentUpdate.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("offer: %+v", r.AgentUpdate)
	}
	if st := status(); st["agent_update_status"] != "updating" {
		t.Fatalf("status after offer: %v", st)
	}

	// It downloads the bytes with its secret; anything else is refused.
	get := func(secret string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/nodes/1/agent-binary", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: %d", rec.Code)
	}
	if rec := get(admin); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an API token is not a node secret: %d", rec.Code)
	}
	rec = get(reg.NodeSecret)
	if rec.Code != 200 || rec.Body.String() != string(bin) || rec.Header().Get("X-Agent-Version") != want {
		t.Fatalf("download: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}

	// A failure the agent reports is shown.
	beat(nodeapi.HeartbeatRequest{AgentVersion: "3.2.1-8204d9a", SelfUpdate: true, UpdateError: "update to x failed: boom"})
	if st := status(); st["agent_update_status"] != "failed" || st["agent_update_detail"] != "update to x failed: boom" {
		t.Fatalf("failed status: %v", st)
	}

	// Once it runs the version, nothing more is offered.
	if r := beat(nodeapi.HeartbeatRequest{AgentVersion: want, SelfUpdate: true}); r.AgentUpdate != nil {
		t.Fatalf("offered the version it runs: %+v", r.AgentUpdate)
	}
	if st := status(); st["agent_update_status"] != "up_to_date" || st["agent_version"] != want {
		t.Fatalf("up-to-date status: %v", st)
	}

	// NODE_AUTO_UPDATE=false turns it off.
	config.S.NodeAutoUpdate = false
	defer func() { config.S.NodeAutoUpdate = true }()
	if r := beat(nodeapi.HeartbeatRequest{AgentVersion: "1.0.0-old", SelfUpdate: true}); r.AgentUpdate != nil {
		t.Fatalf("offered with auto-update off")
	}
	if st := status(); st["agent_update_status"] != "disabled" {
		t.Fatalf("disabled status: %v", st)
	}
}
