package core

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Node agent auto-update. The version every node should run is this server's own build
// (main.commit, e.g. 3.2.1-8204d9a). The agent binary for each node architecture is
// fetched once into {DATA_DIR}/node-agent/<arch>/freeholdy-node.<version> through
// scripts/fetch_binary.sh (CI's build, else a cross-build in the build container) and
// offered in the heartbeat response; the node downloads it from
// GET /nodes/{id}/agent-binary and switches itself over.

const (
	agentFetchBackoff = 10 * time.Minute
	agentFetchTimeout = 30 * time.Minute
	// agentUpdateGrace is how long an offered update may take before the node is reported
	// as stuck rather than updating.
	agentUpdateGrace = 10 * time.Minute
)

var (
	mainVersion string // set by serve from main.commit

	agentMu      sync.Mutex
	agentFiles   = map[string]*AgentFile{}   // arch → ready binary of mainVersion
	agentFetch   = map[string]bool{}         // arch → fetch running
	agentFailure = map[string]agentFailRec{} // arch → last failed fetch
	// agentFetcher runs fetch_binary.sh; tests replace it.
	agentFetcher = runAgentFetch
	// agentSHA resolves the full commit of this server's build ("" = cannot).
	agentSHA = resolveMainSHA
)

type agentFailRec struct {
	at  time.Time
	msg string
}

// AgentFile is the agent binary for one architecture.
type AgentFile struct {
	Version string
	Arch    string
	Path    string
	SHA256  string
	Size    int64
}

// SetMainVersion records this server's build (main.commit).
func SetMainVersion(v string) { mainVersion = strings.TrimSpace(v) }

// MainVersion is this server's build as SetMainVersion recorded it ("" before serve sets it).
func MainVersion() string { return mainVersion }

// DesiredAgentVersion is the version nodes are moved to, and "" with a reason when auto
// update is off.
func DesiredAgentVersion() (string, string) {
	switch {
	case !config.S.NodeAutoUpdate:
		return "", "NODE_AUTO_UPDATE is off on the main server"
	case mainVersion == "" || mainVersion == "dev":
		return "", "the main server is a build without a version"
	}
	return mainVersion, ""
}

func agentStoreDir(arch string) string {
	return filepath.Join(absDir(config.S.DataDir), "node-agent", arch)
}

func agentPath(arch, version string) string {
	return filepath.Join(agentStoreDir(arch), "freeholdy-node."+version)
}

// AgentBinary returns the agent binary of the desired version for arch, or nil while it
// is not there yet — in which case a fetch is started (one per architecture, with a
// back-off after a failure). The string is the last fetch error, if any.
func AgentBinary(arch string) (*AgentFile, string) {
	version, _ := DesiredAgentVersion()
	if version == "" || (arch != "amd64" && arch != "arm64") {
		return nil, ""
	}
	agentMu.Lock()
	defer agentMu.Unlock()
	if f := agentFiles[arch]; f != nil && f.Version == version {
		return f, ""
	}
	// A file already in the store (fetched before a restart, or put there by hand).
	if f, err := describeAgent(arch, version); err == nil {
		agentFiles[arch] = f
		go pruneAgentStore(arch, version)
		return f, ""
	}
	fail := agentFailure[arch]
	if !agentFetch[arch] && (fail.at.IsZero() || time.Since(fail.at) > agentFetchBackoff) {
		agentFetch[arch] = true
		go fetchAgent(arch, version)
	}
	return nil, fail.msg
}

// AgentFetching reports whether a fetch for arch is under way.
func AgentFetching(arch string) bool {
	agentMu.Lock()
	defer agentMu.Unlock()
	return agentFetch[arch]
}

func describeAgent(arch, version string) (*AgentFile, error) {
	p := agentPath(arch, version)
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return nil, fmt.Errorf("empty agent binary %s", p)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return &AgentFile{Version: version, Arch: arch, Path: p, SHA256: hex.EncodeToString(h.Sum(nil)), Size: st.Size()}, nil
}

func fetchAgent(arch, version string) {
	err := agentFetcher(arch, version)
	var f *AgentFile
	if err == nil {
		f, err = describeAgent(arch, version)
	}
	agentMu.Lock()
	defer agentMu.Unlock()
	delete(agentFetch, arch)
	if err != nil {
		msg := fmt.Sprintf("could not get the %s agent binary for %s: %v", arch, version, err)
		log.Print(msg)
		agentFailure[arch] = agentFailRec{time.Now(), msg}
		return
	}
	delete(agentFailure, arch)
	agentFiles[arch] = f
	log.Printf("node agent %s for %s ready (%d bytes)", version, arch, f.Size)
	go pruneAgentStore(arch, version)
}

// runAgentFetch gets the binary through the one "get the binary for this sha" script.
func runAgentFetch(arch, version string) error {
	if strings.HasSuffix(version, "-dirty") {
		return fmt.Errorf("this server is a development build (%s): put the agent at %s by hand", version, agentPath(arch, version))
	}
	sha := agentSHA(version)
	if sha == "" {
		return fmt.Errorf("cannot resolve the commit of %s in the install directory", version)
	}
	dir := agentStoreDir(arch)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r := runner.RunTimeout(agentFetchTimeout, "bash", "scripts/fetch_binary.sh", "--binary", "freeholdy-node",
		"--arch", arch, "--sha", sha, "--version-name", version, "--bin-dir", dir, "--src", ".", "--no-link")
	if !r.OK() {
		msg := strings.TrimSpace(r.Stderr)
		if lines := strings.Split(msg, "\n"); len(lines) > 3 {
			msg = strings.Join(lines[len(lines)-3:], " / ")
		}
		if msg == "" && r.Err != nil {
			msg = r.Err.Error()
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// resolveMainSHA maps this build's short commit to the full one in the install checkout
// (update.sh resets it to the commit it installs).
func resolveMainSHA(version string) string {
	i := strings.LastIndex(version, "-")
	if i < 0 {
		return ""
	}
	short := version[i+1:]
	r := runner.Run("git", "rev-parse", "--verify", "--quiet", short+"^{commit}")
	if !r.OK() {
		return ""
	}
	return strings.TrimSpace(r.Stdout)
}

func pruneAgentStore(arch, keep string) {
	entries, _ := os.ReadDir(agentStoreDir(arch))
	for _, e := range entries {
		if e.Name() != "freeholdy-node."+keep {
			os.RemoveAll(filepath.Join(agentStoreDir(arch), e.Name()))
		}
	}
}

// PrefetchAgents gets the agent binary for every architecture a node runs on, so the
// first heartbeats after an update find it ready.
func PrefetchAgents() {
	if v, _ := DesiredAgentVersion(); v == "" {
		return
	}
	nodes, err := models.ListNodes(DB)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		if a := n.Hardware.Arch; a != "" && !seen[a] && n.Hardware.AgentVersion != mainVersion {
			seen[a] = true
			AgentBinary(a)
		}
	}
}

// offerAgentUpdate decides what a heartbeat (or registration) answers about the agent:
// an update when the node runs another version and can update itself. It updates n's
// bookkeeping; the caller saves n.
func offerAgentUpdate(n *models.Node) *nodeapi.AgentUpdate {
	version, _ := DesiredAgentVersion()
	if version == "" || !n.SelfUpdate {
		return nil
	}
	if n.Hardware.AgentVersion == version {
		n.UpdateOfferedAt = db.Time{}
		n.UpdateError = nil
		return nil
	}
	f, _ := AgentBinary(n.Hardware.Arch)
	if f == nil {
		return nil
	}
	if !n.UpdateOfferedAt.Valid() {
		n.UpdateOfferedAt = db.Now()
	}
	return &nodeapi.AgentUpdate{Version: f.Version, SHA256: f.SHA256, Size: f.Size}
}

// AgentUpdateStatus describes where a node's agent stands against this server's version:
// up_to_date | updating | pending_binary | failed | manual | disabled, plus a detail.
func AgentUpdateStatus(n *models.Node) (string, string) {
	version, why := DesiredAgentVersion()
	cur := n.Hardware.AgentVersion
	switch {
	case version == "":
		return "disabled", why
	case cur == version:
		return "up_to_date", ""
	case !n.SelfUpdate:
		return "manual", "this agent predates auto-update: run sudo bash /opt/freeholdy-node/src/node/update.sh on the node once"
	case n.UpdateError != nil && *n.UpdateError != "":
		return "failed", *n.UpdateError
	}
	arch := n.Hardware.Arch
	agentMu.Lock()
	ready := agentFiles[arch] != nil && agentFiles[arch].Version == version
	fetching := agentFetch[arch]
	fail := agentFailure[arch]
	agentMu.Unlock()
	switch {
	case !ready && fail.msg != "":
		return "failed", fail.msg
	case !ready && fetching:
		return "pending_binary", "the main server is getting the " + arch + " agent binary"
	case !ready:
		return "pending_binary", "offered on the node's next heartbeat"
	case n.UpdateOfferedAt.Valid() && time.Since(n.UpdateOfferedAt.Time) > agentUpdateGrace:
		return "failed", fmt.Sprintf("offered %s %s ago and the node still runs %s", version,
			time.Since(n.UpdateOfferedAt.Time).Round(time.Minute), cur)
	}
	return "updating", cur + " → " + version
}

// NodeAgentBinary authenticates a node by its secret and returns the agent binary for
// its architecture (GET /nodes/{id}/agent-binary).
func NodeAgentBinary(id int64, secret string) (*AgentFile, error) {
	n, err := models.GetNodeByID(DB, id)
	if err != nil {
		return nil, err
	}
	if n == nil || subtle.ConstantTimeCompare([]byte(n.Secret), []byte(secret)) != 1 {
		return nil, apierr.New(http.StatusUnauthorized, "unknown node or wrong node secret")
	}
	f, msg := AgentBinary(n.Hardware.Arch)
	if f == nil {
		if msg == "" {
			msg = "the agent binary for " + n.Hardware.Arch + " is not ready yet"
		}
		return nil, apierr.New(http.StatusServiceUnavailable, msg)
	}
	return f, nil
}
