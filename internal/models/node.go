package models

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
)

// Node is a row of `nodes`: a machine running the FreeholdyNode agent, reached over
// WireGuard at WGIP:AgentPort. Secret authenticates both directions — the agent's
// heartbeats to the main server and the main server's calls to the agent.
type Node struct {
	ID        int64
	Name      string
	WGPubkey  string
	WGIP      string
	AgentPort int
	// AgentAddr overrides WGIP:AgentPort (a node whose agent listens on loopback in a
	// local test setup, WG_DISABLED on the main server).
	AgentAddr    *string
	Secret       string
	Hardware     host.Hardware
	Endpoint     *string // the address WireGuard last saw it at
	PublicIP     *string // the address its last API call came from
	RegisteredAt db.Time
	LastSeenAt   db.Time
	// SelfUpdate: the agent replaces its own binary when offered one (agents from before
	// auto-update do not, and are updated by hand once).
	SelfUpdate bool
	// UpdateOfferedAt is when the main server last offered it a new agent; UpdateError the
	// last failed self-update the agent reported.
	UpdateOfferedAt db.Time
	UpdateError     *string
}

const nodeCols = `id, name, wg_pubkey, wg_ip, agent_port, agent_addr, secret, hardware, endpoint, public_ip, registered_at, last_seen_at,
	self_update, update_offered_at, update_error`

func scanNode(row interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var hw string
	if err := row.Scan(&n.ID, &n.Name, &n.WGPubkey, &n.WGIP, &n.AgentPort, &n.AgentAddr, &n.Secret, &hw, &n.Endpoint,
		&n.PublicIP, &n.RegisteredAt, &n.LastSeenAt, &n.SelfUpdate, &n.UpdateOfferedAt, &n.UpdateError); err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(hw), &n.Hardware)
	return &n, nil
}

func oneNode(q Querier, where string, arg any) (*Node, error) {
	n, err := scanNode(q.QueryRow(`SELECT `+nodeCols+` FROM nodes WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

// GetNode loads a node by name, or nil.
func GetNode(q Querier, name string) (*Node, error) { return oneNode(q, `name = ?`, name) }

// GetNodeByID loads a node by id, or nil.
func GetNodeByID(q Querier, id int64) (*Node, error) { return oneNode(q, `id = ?`, id) }

// ListNodes returns every node by name.
func ListNodes(q Querier) ([]*Node, error) {
	rows, err := q.Query(`SELECT ` + nodeCols + ` FROM nodes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (n *Node) hw() string {
	b, _ := json.Marshal(n.Hardware)
	return string(b)
}

// Insert adds the row and sets n.ID.
func (n *Node) Insert(q Querier) error {
	res, err := q.Exec(`INSERT INTO nodes (name, wg_pubkey, wg_ip, agent_port, agent_addr, secret, hardware, endpoint,
		public_ip, registered_at, last_seen_at, self_update, update_offered_at, update_error) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.Name, n.WGPubkey, n.WGIP, n.AgentPort, n.AgentAddr, n.Secret, n.hw(), n.Endpoint, n.PublicIP, n.RegisteredAt, n.LastSeenAt,
		n.SelfUpdate, n.UpdateOfferedAt, n.UpdateError)
	if err != nil {
		return err
	}
	n.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (n *Node) Save(q Querier) error {
	_, err := q.Exec(`UPDATE nodes SET name=?, wg_pubkey=?, wg_ip=?, agent_port=?, agent_addr=?, secret=?,
		hardware=?, endpoint=?, public_ip=?, registered_at=?, last_seen_at=?, self_update=?, update_offered_at=?,
		update_error=? WHERE id=?`,
		n.Name, n.WGPubkey, n.WGIP, n.AgentPort, n.AgentAddr, n.Secret, n.hw(), n.Endpoint, n.PublicIP, n.RegisteredAt, n.LastSeenAt,
		n.SelfUpdate, n.UpdateOfferedAt, n.UpdateError, n.ID)
	return err
}

// DeleteNode removes a node row.
func DeleteNode(q Querier, id int64) error {
	_, err := q.Exec(`DELETE FROM nodes WHERE id = ?`, id)
	return err
}

// CountNodeProjects is how many projects run on a node.
func CountNodeProjects(q Querier, id int64) (int, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM projects WHERE node_id = ?`, id).Scan(&n)
	return n, err
}
