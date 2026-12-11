package api

import (
	"context"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeagent"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
)

var nodesTag = []string{"nodes"}

func (s *Server) registerNodes() {
	reg(s, http.MethodPost, "/nodes/register", "register_node_nodes_register_post",
		"Register (or re-register) a FreeholdyNode agent (node token)", nodesTag, s.registerNode)
	reg(s, http.MethodPost, "/nodes/{node_id}/heartbeat", "node_heartbeat_nodes__node_id__heartbeat_post",
		"A node agent's heartbeat (node secret)", nodesTag, s.nodeHeartbeat)
	s.raw(http.MethodGet, "/nodes/{node_id}/agent-binary", "agent_binary_nodes__node_id__agent_binary_get",
		"Download the agent binary of this server's version (node secret)", nodesTag, s.agentBinary)
	reg(s, http.MethodGet, "/nodes", "list_nodes_nodes_get", "List nodes with hardware and connection state (admin only)",
		nodesTag, s.listNodes)
	reg(s, http.MethodGet, "/nodes/{node_name}", "get_node_nodes__node_name__get", "One node (admin only)",
		nodesTag, s.getNode)
	reg(s, http.MethodPost, "/nodes/{node_name}/ping", "ping_node_nodes__node_name__ping_post",
		"Ask a node's agent directly over WireGuard (admin only)", nodesTag, s.pingNode)
	reg(s, http.MethodDelete, "/nodes/{node_name}", "remove_node_nodes__node_name__delete",
		"Remove a node that runs no project (admin only)", nodesTag, s.removeNode)
	reg(s, http.MethodGet, "/system/host", "get_main_host_system_host_get",
		"The main machine itself, shown like a node (admin only)", nodesTag, s.mainHost)
}

// MainHostResponse is the main machine as the Nodes page shows it next to the nodes.
type MainHostResponse struct {
	Name     string        `json:"name"`
	Hostname string        `json:"hostname"`
	Domain   string        `json:"domain"`
	WGIP     *string       `json:"wg_ip" doc:"The WireGuard hub address; null with WG_DISABLED."`
	Version  string        `json:"version"`
	Hardware host.Hardware `json:"hardware"`
	Projects int           `json:"projects" doc:"Projects that run on the main machine."`
	LowDisk  bool          `json:"low_disk" doc:"Less than 10 % of the data disk is free."`
}

func (s *Server) mainHost(ctx context.Context, _ *struct{}) (*body[MainHostResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	out := MainHostResponse{Name: "main", Domain: config.S.BaseDomain(), Version: core.MainVersion()}
	out.Hostname, _ = os.Hostname()
	// The same probe the agents report with, so the gauges compare like for like.
	out.Hardware = nodeagent.Hardware(config.S.DataDir, out.Version)
	out.LowDisk = core.LowDisk(out.Hardware)
	if !config.S.WGDisabled {
		out.WGIP = ptr(wg.HubIP)
	}
	projects, err := models.ListProjects(s.DB, nil)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.NodeID == nil && p.Type != "system" {
			out.Projects++
		}
	}
	return ok(out)
}

// NodeResponse is one node as the web UI and fhcli show it.
type NodeResponse struct {
	ID            int64         `json:"id"`
	Name          string        `json:"name"`
	Status        string        `json:"status" doc:"connected | tunnel_down | offline | registering"`
	WGIP          string        `json:"wg_ip"`
	Endpoint      *string       `json:"endpoint"`
	PublicIP      *string       `json:"public_ip"`
	Hardware      host.Hardware `json:"hardware"`
	Projects      int           `json:"projects"`
	RegisteredAt  *string       `json:"registered_at"`
	LastSeenAt    *string       `json:"last_seen_at"`
	LastHandshake *string       `json:"last_handshake"`
	PingMS        *int64        `json:"ping_ms,omitempty"`
	AgentVersion  string        `json:"agent_version"`
	// DesiredVersion is the version auto-update moves the node to ("" when it is off).
	DesiredVersion    string `json:"desired_version"`
	AgentUpdateStatus string `json:"agent_update_status" doc:"up_to_date | updating | pending_binary | failed | manual | disabled"`
	AgentUpdateDetail string `json:"agent_update_detail"`
	LowDisk           bool   `json:"low_disk" doc:"Less than 10 % of the node's data disk is free (last heartbeat)."`
}

func nodeResponse(st core.NodeStatus) NodeResponse {
	n := st.Node
	r := NodeResponse{ID: n.ID, Name: n.Name, Status: st.Status, WGIP: n.WGIP, Endpoint: n.Endpoint,
		PublicIP: n.PublicIP, Hardware: n.Hardware, Projects: st.Projects, AgentVersion: n.Hardware.AgentVersion,
		LowDisk: core.LowDisk(n.Hardware)}
	r.DesiredVersion, _ = core.DesiredAgentVersion()
	r.AgentUpdateStatus, r.AgentUpdateDetail = core.AgentUpdateStatus(n)
	if n.RegisteredAt.Valid() {
		r.RegisteredAt = ptr(n.RegisteredAt.ISO())
	}
	if n.LastSeenAt.Valid() {
		r.LastSeenAt = ptr(n.LastSeenAt.ISO())
	}
	if st.LastHandshake != nil {
		r.LastHandshake = ptr(st.LastHandshake.UTC().Format(time.RFC3339))
	}
	return r
}

type registerNodeIn struct {
	Body nodeapi.RegisterRequest
}

func (s *Server) registerNode(ctx context.Context, in *registerNodeIn) (*body[nodeapi.RegisterResponse], error) {
	plain, _ := ctx.Value(bearerKey).(string)
	ip, _ := ctx.Value(clientIPKey).(string)
	resp, err := core.RegisterNode(in.Body, plain, ip)
	if err != nil {
		return nil, err
	}
	return ok(*resp)
}

type heartbeatIn struct {
	NodeID int64 `path:"node_id"`
	Body   nodeapi.HeartbeatRequest
}

func (s *Server) nodeHeartbeat(ctx context.Context, in *heartbeatIn) (*body[nodeapi.HeartbeatResponse], error) {
	plain, _ := ctx.Value(bearerKey).(string)
	ip, _ := ctx.Value(clientIPKey).(string)
	resp, err := core.NodeHeartbeat(in.NodeID, strings.TrimSpace(plain), in.Body, ip)
	if err != nil {
		return nil, err
	}
	return ok(*resp)
}

// agentBinary streams the agent binary to a node (raw bytes, authenticated with the node
// secret like the heartbeat).
func (s *Server) agentBinary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chiParam(r, "node_id"), 10, 64)
	if err != nil {
		writeErr(w, Err(http.StatusNotFound, "Node not found"))
		return
	}
	f, err := core.NodeAgentBinary(id, strings.TrimSpace(bearer(r)))
	if err != nil {
		writeErr(w, err)
		return
	}
	file, err := os.Open(f.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("X-Agent-Version", f.Version)
	w.Header().Set("X-Agent-Sha256", f.SHA256)
	io.Copy(w, file)
}

func (s *Server) listNodes(ctx context.Context, _ *struct{}) (*body[[]NodeResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	list, err := core.ListNodeStatus()
	if err != nil {
		return nil, err
	}
	out := make([]NodeResponse, 0, len(list))
	for _, st := range list {
		out = append(out, nodeResponse(st))
	}
	return ok(out)
}

type nodePath struct {
	NodeName string `path:"node_name"`
}

func (s *Server) getNode(ctx context.Context, in *nodePath) (*body[NodeResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	st, err := core.GetNodeStatus(in.NodeName)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, Err(http.StatusNotFound, "Node '"+in.NodeName+"' not found")
	}
	return ok(nodeResponse(*st))
}

func (s *Server) pingNode(ctx context.Context, in *nodePath) (*body[NodeResponse], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	_, took, err := core.PingNode(in.NodeName)
	if err != nil {
		return nil, err
	}
	st, err := core.GetNodeStatus(in.NodeName)
	if err != nil || st == nil {
		return nil, err
	}
	r := nodeResponse(*st)
	r.PingMS = ptr(took.Milliseconds())
	return ok(r)
}

func (s *Server) removeNode(ctx context.Context, in *nodePath) (*body[StatusMessage], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	if err := core.RemoveNode(in.NodeName); err != nil {
		return nil, err
	}
	return ok(StatusMessage{Status: "ok", Message: "Node '" + in.NodeName + "' removed"})
}
