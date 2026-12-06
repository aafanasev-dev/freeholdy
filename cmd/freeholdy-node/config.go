package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

// nodeConfig is the agent's .env. The keys below the line are written by `register`.
type nodeConfig struct {
	path string

	Domain    string // FREEHOLDY_DOMAIN
	API       string // FREEHOLDY_API: overrides https://api.<domain> (tests)
	Token     string // NODE_TOKEN
	Name      string // NODE_NAME
	AgentPort int    // AGENT_PORT
	Listen    string // NODE_LISTEN: host:port overriding <WG_IP>:<AGENT_PORT>, skips WireGuard
	KeyPath   string // WG_KEY_FILE
	// AutoUpdate (AUTO_UPDATE, default true): switch to the agent version the main
	// server offers. false pins this node to what node/update.sh installs.
	AutoUpdate bool

	NodeID   string   // NODE_ID
	Secret   string   // NODE_SECRET
	WGIP     string   // WG_IP
	Roots    []string // MIRROR_ROOTS (colon-separated)
	DataDir  string   // DATA_DIR on the main server = where projects keep data here
	Endpoint string   // WG_ENDPOINT (the hub's host:port, as last given)
}

func loadConfig(path string) (*nodeConfig, error) {
	v := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		v = config.ParseDotenv(string(b))
	}
	get := func(k, def string) string {
		if e, ok := os.LookupEnv(k); ok {
			return e
		}
		if s, ok := v[k]; ok && s != "" {
			return s
		}
		return def
	}
	host, _ := os.Hostname()
	c := &nodeConfig{
		path:     path,
		Domain:   get("FREEHOLDY_DOMAIN", ""),
		API:      get("FREEHOLDY_API", ""),
		Token:    get("NODE_TOKEN", ""),
		Name:     get("NODE_NAME", sanitizeName(host)),
		Listen:   get("NODE_LISTEN", ""),
		KeyPath:  get("WG_KEY_FILE", "wg/private.key"),
		NodeID:   get("NODE_ID", ""),
		Secret:   get("NODE_SECRET", ""),
		WGIP:     get("WG_IP", ""),
		DataDir:  get("DATA_DIR", ""),
		Endpoint: get("WG_ENDPOINT", ""),
	}
	c.AutoUpdate = true
	if b, err := config.ParseBool(get("AUTO_UPDATE", "true")); err == nil {
		c.AutoUpdate = b
	}
	port, err := strconv.Atoi(get("AGENT_PORT", "7070"))
	if err != nil {
		return nil, fmt.Errorf("AGENT_PORT: %v", err)
	}
	c.AgentPort = port
	for _, r := range strings.Split(get("MIRROR_ROOTS", ""), ":") {
		if r = strings.TrimSpace(r); r != "" {
			c.Roots = append(c.Roots, r)
		}
	}
	if !filepath.IsAbs(c.KeyPath) {
		if abs, err := filepath.Abs(c.KeyPath); err == nil {
			c.KeyPath = abs
		}
	}
	return c, nil
}

// apiBase is the main server's API URL.
func (c *nodeConfig) apiBase() (string, error) {
	if c.API != "" {
		return strings.TrimRight(c.API, "/"), nil
	}
	if c.Domain == "" {
		return "", fmt.Errorf("FREEHOLDY_DOMAIN is not set in %s", c.path)
	}
	return "https://api." + c.Domain, nil
}

// listenAddr is where the agent API listens.
func (c *nodeConfig) listenAddr() string {
	if c.Listen != "" {
		return c.Listen
	}
	return fmt.Sprintf("%s:%d", c.WGIP, c.AgentPort)
}

// tunnel reports whether this node uses WireGuard (NODE_LISTEN turns it off for local
// testing, where main and node share a machine).
func (c *nodeConfig) tunnel() bool { return c.Listen == "" }

// save rewrites the given keys in the .env file, keeping every other line as it is.
func (c *nodeConfig) save(kv map[string]string) error {
	var lines []string
	if b, err := os.ReadFile(c.path); err == nil {
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	done := map[string]bool{}
	for i, line := range lines {
		k, _, ok := strings.Cut(strings.TrimSpace(line), "=")
		k = strings.TrimSpace(strings.TrimPrefix(k, "export "))
		if val, want := kv[k]; ok && want {
			lines[i] = k + "=" + val
			done[k] = true
		}
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		if !done[k] {
			keys = append(keys, k)
		}
	}
	sortStrings(keys)
	for _, k := range keys {
		lines = append(lines, k+"="+kv[k])
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// sanitizeName turns a hostname into a DNS-safe slug.
func sanitizeName(h string) string {
	h = strings.ToLower(h)
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) < 2 {
		return "node"
	}
	return s
}
