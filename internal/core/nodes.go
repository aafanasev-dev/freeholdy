package core

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
)

// Node health thresholds.
const (
	heartbeatFresh = 90 * time.Second
	handshakeFresh = 3 * time.Minute
)

var (
	remotesMu sync.Mutex
	remotes   = map[int64]*host.Remote{}
	hubMu     sync.Mutex
)

// InitNodes wires node projects to their agents and brings the WireGuard hub up (in the
// background: a missing wireguard-tools must not stop the API from starting).
func InitNodes() {
	NodeHost = nodeHost
	backuptargets.NodeTargets = nodeBackupTargets
	if config.S.WGDisabled {
		return
	}
	go func() {
		nodes, _ := models.ListNodes(DB)
		if len(nodes) == 0 {
			return // no hub until the first node registers
		}
		if err := syncHub(); err != nil {
			log.Printf("WireGuard hub: %v", err)
		}
	}()
}

func nodeHost(id int64) host.Host {
	remotesMu.Lock()
	defer remotesMu.Unlock()
	if r := remotes[id]; r != nil {
		return r
	}
	n, err := models.GetNodeByID(DB, id)
	if err != nil || n == nil {
		return nil
	}
	r := remoteFor(n)
	remotes[id] = r
	return r
}

func remoteFor(n *models.Node) *host.Remote {
	addr := net.JoinHostPort(n.WGIP, strconv.Itoa(n.AgentPort))
	bind := n.WGIP
	if n.AgentAddr != nil && *n.AgentAddr != "" {
		addr = *n.AgentAddr
		if h, _, err := net.SplitHostPort(addr); err == nil {
			bind = h
		}
	}
	return host.NewRemote(n.Name, addr, n.Secret, bind)
}

func forgetRemote(id int64) {
	remotesMu.Lock()
	delete(remotes, id)
	remotesMu.Unlock()
}

// NodeBackupDir is where a node keeps the backup archives sent to it: one flat directory
// under the node's mirrored DATA_DIR (the agent may write there).
func NodeBackupDir() string { return filepath.Join(absDir(config.S.DataDir), "node-backups") }

// nodeBackupTargets makes every registered node a backup destination, `node:<name>`.
func nodeBackupTargets() []*backuptargets.Target {
	nodes, err := ListNodeStatus()
	if err != nil {
		return nil
	}
	out := make([]*backuptargets.Target, 0, len(nodes))
	for _, st := range nodes {
		out = append(out, &backuptargets.Target{
			Name: backuptargets.NodeTargetName(st.Node.Name), Type: "node", Host: st.Node.Name,
			Path: NodeBackupDir(), Node: nodeHost(st.Node.ID), Online: st.Status == "connected",
		})
	}
	return out
}

// NodeRemote is the agent client of a node.
func NodeRemote(n *models.Node) *host.Remote { return remoteFor(n) }

// HubEndpoint is the host:port nodes dial.
func HubEndpoint() string {
	if config.S.WGEndpoint != "" {
		return config.S.WGEndpoint
	}
	return fmt.Sprintf("api.%s:%d", config.S.BaseDomain(), config.S.WGPort)
}

func hubKeyPath() string { return filepath.Join(absDir(config.S.DataDir), "wg", "hub.key") }

// syncHub rewrites the hub's wg-quick file from the nodes table and applies it (bringing
// the interface up on first use).
func syncHub() error {
	hubMu.Lock()
	defer hubMu.Unlock()
	priv, _, err := wg.LoadOrCreateKey(hubKeyPath())
	if err != nil {
		return err
	}
	nodes, err := models.ListNodes(DB)
	if err != nil {
		return err
	}
	peers := make([]wg.Peer, 0, len(nodes))
	for _, n := range nodes {
		peers = append(peers, wg.Peer{PublicKey: n.WGPubkey, IP: n.WGIP})
	}
	if err := wg.WriteConf(wg.HubConfig(priv, config.S.WGPort, peers)); err != nil {
		return err
	}
	if err := wg.Up(); err != nil {
		return err
	}
	firewallOnce.Do(func() { wg.OpenFirewall(config.S.WGPort) })
	return nil
}

var firewallOnce sync.Once

// MirrorRoots are the directories a node mirrors at the same absolute paths: everything
// a job script or plugin install.sh reads or writes.
func MirrorRoots() []string {
	roots := []string{absDir(config.S.ProjectsDir), absDir(config.S.DataDir), absDir(config.S.PluginsDir)}
	return roots
}

func absDir(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

func randomSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// RegisterNode handles POST /nodes/register. bearer is the caller's plaintext token:
// a `node` (or admin) token for a first registration; a re-registration may instead
// prove itself with node_id + node_secret.
func RegisterNode(req nodeapi.RegisterRequest, bearer, remoteIP string) (*nodeapi.RegisterResponse, error) {
	if validate.Slug(req.Name) != nil {
		return nil, apierr.New(http.StatusUnprocessableEntity, "node name must be a DNS-safe slug (a-z, 0-9, '-')")
	}
	if !wg.ValidKey(req.WGPubkey) {
		return nil, apierr.New(http.StatusUnprocessableEntity, "wg_pubkey is not a WireGuard public key")
	}
	if req.AgentPort < 1 || req.AgentPort > 65535 {
		return nil, apierr.New(http.StatusUnprocessableEntity, "agent_port must be 1..65535")
	}
	var n *models.Node
	var err error
	if req.NodeID > 0 && req.NodeSecret != "" {
		n, err = models.GetNodeByID(DB, req.NodeID)
		if err != nil {
			return nil, err
		}
		if n == nil || subtle.ConstantTimeCompare([]byte(n.Secret), []byte(req.NodeSecret)) != 1 {
			return nil, apierr.New(http.StatusUnauthorized, "unknown node or wrong node secret — register again with a node token")
		}
	} else {
		t, err := models.FindActiveToken(DB, bearer)
		if err != nil {
			return nil, err
		}
		if t == nil || (t.Role != models.RoleNode && t.Role != models.RoleAdmin) {
			return nil, apierr.New(http.StatusUnauthorized, "registering a node needs an active node token")
		}
	}
	recovered := false
	if other, err := models.GetNode(DB, req.Name); err != nil {
		return nil, err
	} else if other != nil && (n == nil || other.ID != n.ID) {
		if n != nil || other.WGPubkey != req.WGPubkey {
			return nil, apierr.New(http.StatusConflict, fmt.Sprintf(
				"a node named '%s' is already registered — remove it in the Nodes tab first, or choose another NODE_NAME", req.Name))
		}
		// The same machine (same WireGuard key) registering again with a node token: it
		// lost its secret — an earlier attempt failed after the row was saved, or its .env
		// was reset. It keeps its address and gets a fresh secret.
		n, recovered = other, true
		n.Secret = randomSecret()
	}

	first := n == nil
	if first {
		nodes, err := models.ListNodes(DB)
		if err != nil {
			return nil, err
		}
		used := make([]string, 0, len(nodes))
		for _, o := range nodes {
			used = append(used, o.WGIP)
		}
		ip, err := wg.NextIP(used)
		if err != nil {
			return nil, apierr.New(http.StatusConflict, err.Error())
		}
		n = &models.Node{WGIP: ip, Secret: randomSecret(), RegisteredAt: db.Now()}
	}
	n.Name, n.WGPubkey, n.AgentPort, n.Hardware = req.Name, req.WGPubkey, req.AgentPort, req.Hardware
	n.AgentAddr = nil
	if req.AgentAddr != "" && config.S.WGDisabled {
		n.AgentAddr = &req.AgentAddr
	}
	if remoteIP != "" {
		n.PublicIP = &remoteIP
	}
	n.LastSeenAt = db.Now()
	if first {
		err = n.Insert(DB)
	} else {
		err = n.Save(DB)
	}
	if err != nil {
		return nil, err
	}
	forgetRemote(n.ID)

	_, hubPub, err := wg.LoadOrCreateKey(hubKeyPath())
	if err != nil {
		return nil, err
	}
	if !config.S.WGDisabled {
		if err := syncHub(); err != nil {
			if first {
				// Leave nothing behind, so a retry after the hub is fixed starts clean.
				models.DeleteNode(DB, n.ID)
				forgetRemote(n.ID)
			}
			return nil, apierr.New(http.StatusServiceUnavailable,
				"the main server could not bring up its WireGuard hub (fix it there, then register again): "+err.Error())
		}
	}
	resp := &nodeapi.RegisterResponse{
		NodeID: n.ID, WGIP: n.WGIP, ServerPubkey: hubPub, ServerEndpoint: HubEndpoint(), ServerWGIP: wg.HubIP,
		Roots: MirrorRoots(), DataDir: absDir(config.S.DataDir), PublicIP: remoteIP,
	}
	if first || recovered {
		resp.NodeSecret = n.Secret
	}
	return resp, nil
}

// NodeHeartbeat handles POST /nodes/{id}/heartbeat.
func NodeHeartbeat(id int64, secret string, req nodeapi.HeartbeatRequest, remoteIP string) (*nodeapi.HeartbeatResponse, error) {
	n, err := models.GetNodeByID(DB, id)
	if err != nil {
		return nil, err
	}
	if n == nil || subtle.ConstantTimeCompare([]byte(n.Secret), []byte(secret)) != 1 {
		return nil, apierr.New(http.StatusUnauthorized, "unknown node or wrong node secret")
	}
	n.Hardware = req.Hardware
	if req.AgentVersion != "" {
		n.Hardware.AgentVersion = req.AgentVersion
	}
	n.SelfUpdate = req.SelfUpdate
	n.UpdateError = nil
	if req.UpdateError != "" {
		n.UpdateError = &req.UpdateError
	}
	n.LastSeenAt = db.Now()
	if remoteIP != "" {
		n.PublicIP = &remoteIP
	}
	resp := &nodeapi.HeartbeatResponse{PublicIP: remoteIP, AgentUpdate: offerAgentUpdate(n)}
	if !config.S.WGDisabled {
		if peers := wg.Peers(); peers != nil {
			st := peers[n.WGPubkey]
			if st.Endpoint != "" {
				n.Endpoint = &st.Endpoint
			}
			resp.TunnelDown = st.LastHandshake.IsZero() || time.Since(st.LastHandshake) > handshakeFresh
		} else {
			// The hub interface is gone (reboot without wg-quick@ enabled, manual down):
			// bring it back, the node re-registers on the next beat anyway.
			go syncHub()
			resp.TunnelDown = true
		}
	}
	return resp, n.Save(DB)
}

// NodeStatus is one node's derived state.
type NodeStatus struct {
	Node          *models.Node
	Status        string // connected | tunnel_down | offline | registering
	LastHandshake *time.Time
	Projects      int
}

// ListNodeStatus reports every node with its state.
func ListNodeStatus() ([]NodeStatus, error) {
	nodes, err := models.ListNodes(DB)
	if err != nil {
		return nil, err
	}
	var peers map[string]wg.PeerState
	if !config.S.WGDisabled && len(nodes) > 0 {
		peers = wg.Peers()
	}
	out := make([]NodeStatus, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, statusOf(n, peers))
	}
	return out, nil
}

// GetNodeStatus is ListNodeStatus for one node (nil when there is none).
func GetNodeStatus(name string) (*NodeStatus, error) {
	n, err := models.GetNode(DB, name)
	if err != nil || n == nil {
		return nil, err
	}
	var peers map[string]wg.PeerState
	if !config.S.WGDisabled {
		peers = wg.Peers()
	}
	st := statusOf(n, peers)
	return &st, nil
}

func statusOf(n *models.Node, peers map[string]wg.PeerState) NodeStatus {
	st := NodeStatus{Node: n}
	st.Projects, _ = models.CountNodeProjects(DB, n.ID)
	beat := n.LastSeenAt.Valid() && time.Since(n.LastSeenAt.Time) < heartbeatFresh
	tunnel := beat // without WireGuard (local testing) the heartbeat is all there is
	if !config.S.WGDisabled {
		ps, ok := peers[n.WGPubkey]
		tunnel = ok && !ps.LastHandshake.IsZero() && time.Since(ps.LastHandshake) < handshakeFresh
		if ok && !ps.LastHandshake.IsZero() {
			t := ps.LastHandshake
			st.LastHandshake = &t
		}
		if ok && ps.Endpoint != "" {
			n.Endpoint = &ps.Endpoint
		}
	}
	switch {
	case tunnel:
		st.Status = "connected"
	case beat && st.LastHandshake == nil && time.Since(n.RegisteredAt.Time) < 2*time.Minute:
		st.Status = "registering"
	case beat:
		st.Status = "tunnel_down"
	default:
		st.Status = "offline"
	}
	return st
}

// PingNode asks the agent directly for its hardware (and stores it).
func PingNode(name string) (*models.Node, time.Duration, error) {
	n, err := models.GetNode(DB, name)
	if err != nil {
		return nil, 0, err
	}
	if n == nil {
		return nil, 0, apierr.New(http.StatusNotFound, fmt.Sprintf("Node '%s' not found", name))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	hw, err := remoteFor(n).Info(ctx)
	if err != nil {
		return n, 0, apierr.New(http.StatusServiceUnavailable, err.Error())
	}
	n.Hardware = *hw
	n.Save(DB)
	return n, time.Since(start), nil
}

// RemoveNode deletes a node that runs no project and drops its WireGuard peer.
func RemoveNode(name string) error {
	n, err := models.GetNode(DB, name)
	if err != nil {
		return err
	}
	if n == nil {
		return apierr.New(http.StatusNotFound, fmt.Sprintf("Node '%s' not found", name))
	}
	if c, _ := models.CountNodeProjects(DB, n.ID); c > 0 {
		return apierr.New(http.StatusBadRequest, fmt.Sprintf("Node '%s' still runs %d project(s) — remove them first", name, c))
	}
	if scopes, _ := models.BackupConfigsTargeting(DB, backuptargets.NodeTargetName(name)); len(scopes) > 0 {
		return apierr.New(http.StatusBadRequest, fmt.Sprintf(
			"Node '%s' is the backup destination of %s — point them elsewhere first (fhcli backup-config … --target)",
			name, strings.Join(scopes, ", ")))
	}
	if only, _ := models.OnlyCopiesAt(DB, backuptargets.NodeTargetName(name)); only > 0 {
		return apierr.New(http.StatusBadRequest, fmt.Sprintf(
			"Node '%s' holds the only copy of %d backup archive(s) — fetch them back or delete them first", name, only))
	}
	if err := models.DeleteNode(DB, n.ID); err != nil {
		return err
	}
	forgetRemote(n.ID)
	if !config.S.WGDisabled {
		wg.RemovePeer(n.WGPubkey)
		if err := syncHub(); err != nil {
			log.Printf("WireGuard hub: %v", err)
		}
	}
	return nil
}

// ResolveNode maps a deploy request's `node` field to a node id (nil = the main
// machine). It refuses an unknown node, and a node that is not connected.
func ResolveNode(name string) (*int64, error) {
	if name == "" {
		return nil, nil
	}
	st, err := GetNodeStatus(name)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, apierr.New(http.StatusBadRequest, fmt.Sprintf("Node '%s' not found", name))
	}
	if st.Status != "connected" {
		return nil, apierr.New(http.StatusServiceUnavailable, fmt.Sprintf("Node '%s' is %s — it cannot take a deploy now", name, st.Status))
	}
	id := st.Node.ID
	return &id, nil
}

// ErrNodeUnreachable reports whether err came from a node that could not be reached.
func ErrNodeUnreachable(err error) bool { return errors.Is(err, host.ErrUnreachable) }

// PlaceProject applies a deploy request's `node` field to p. A project's host is chosen
// once, when it is first provisioned: an empty field keeps it where it is, naming
// another host for a deployed project is refused (moving a project means removing and
// recreating it).
func PlaceProject(p *models.Project, nodeName string) error {
	if nodeName == "" {
		return nil
	}
	id, err := ResolveNode(nodeName)
	if err != nil {
		return err
	}
	if p.NodeID != nil && *p.NodeID == *id {
		return nil
	}
	if p.DeployMode != "pending" {
		where := "the main machine"
		if p.NodeID != nil {
			if n, _ := models.GetNodeByID(DB, *p.NodeID); n != nil {
				where = "node '" + n.Name + "'"
			}
		}
		return apierr.New(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' runs on %s — remove it and deploy again to move it to node '%s'", p.Name, where, nodeName))
	}
	p.NodeID = id
	return p.Save(DB)
}

// NodeName is the name of the node p runs on ("" for the main machine).
func NodeName(p *models.Project) string {
	if p == nil || p.NodeID == nil {
		return ""
	}
	if n, _ := models.GetNodeByID(DB, *p.NodeID); n != nil {
		return n.Name
	}
	return ""
}
