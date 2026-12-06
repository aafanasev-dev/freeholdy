// Package nodeapi holds the request and response bodies a FreeholdyNode agent exchanges
// with the main server's public API (POST /nodes/register, POST /nodes/{id}/heartbeat).
// Both binaries import it, so the two ends cannot disagree on a field.
package nodeapi

import "github.com/aafanasev-dev/freeholdy/internal/host"

// RegisterRequest is sent with a `node` token. NodeID + NodeSecret identify a node that
// registered before (a re-registration after a key or address change); a first
// registration leaves them empty.
type RegisterRequest struct {
	Name       string        `json:"name"`
	WGPubkey   string        `json:"wg_pubkey"`
	AgentPort  int           `json:"agent_port"`
	Hardware   host.Hardware `json:"hardware"`
	NodeID     int64         `json:"node_id,omitempty"`
	NodeSecret string        `json:"node_secret,omitempty"`
	// AgentAddr is set by an agent that listens somewhere other than its WireGuard
	// address (NODE_LISTEN, local testing); the main server honours it only with
	// WG_DISABLED.
	AgentAddr string `json:"agent_addr,omitempty"`
}

// RegisterResponse tells the node how to reach the hub and where to mirror files.
// NodeSecret is returned on the first registration only.
type RegisterResponse struct {
	NodeID         int64    `json:"node_id"`
	NodeSecret     string   `json:"node_secret,omitempty"`
	WGIP           string   `json:"wg_ip"`
	ServerPubkey   string   `json:"server_pubkey"`
	ServerEndpoint string   `json:"server_endpoint"`
	ServerWGIP     string   `json:"server_wg_ip"`
	Roots          []string `json:"roots"`
	DataDir        string   `json:"data_dir"`
	PublicIP       string   `json:"public_ip"`
}

// HeartbeatRequest is sent with the node secret every 30 seconds.
type HeartbeatRequest struct {
	Hardware host.Hardware `json:"hardware"`
}

// HeartbeatResponse echoes the address the main server saw the node at, and says when
// the hub no longer sees the tunnel (the node then registers again).
type HeartbeatResponse struct {
	PublicIP   string `json:"public_ip"`
	TunnelDown bool   `json:"tunnel_down"`
}
