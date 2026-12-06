package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/nodeagent"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
)

var apiClient = &http.Client{Timeout: 30 * time.Second}

// post sends a JSON body to the main server's API with a bearer credential.
func post(ctx context.Context, cfg *nodeConfig, path, bearer string, in, out any) (int, error) {
	base, err := cfg.apiBase()
	if err != nil {
		return 0, err
	}
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := apiClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Detail any `json:"detail"`
		}
		msg := strings.TrimSpace(string(body))
		if json.Unmarshal(body, &e) == nil && e.Detail != nil {
			msg = fmt.Sprint(e.Detail)
		}
		return resp.StatusCode, fmt.Errorf("%s %s: %d %s", http.MethodPost, path, resp.StatusCode, msg)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// register (re-)registers with the main server, stores what it answered in .env and
// brings the tunnel up with the new settings.
func register(cfg *nodeConfig) (*nodeapi.RegisterResponse, error) {
	if cfg.Token == "" && cfg.Secret == "" {
		return nil, fmt.Errorf("NODE_TOKEN is not set in %s", cfg.path)
	}
	priv, pub, err := wg.LoadOrCreateKey(cfg.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("WireGuard key %s: %v", cfg.KeyPath, err)
	}
	req := nodeapi.RegisterRequest{
		Name: cfg.Name, WGPubkey: pub, AgentPort: cfg.AgentPort,
		Hardware: nodeagent.Hardware(cfg.DataDir, commit),
	}
	if !cfg.tunnel() {
		req.AgentAddr = cfg.Listen
	}
	if cfg.NodeID != "" && cfg.Secret != "" {
		req.NodeID, _ = strconv.ParseInt(cfg.NodeID, 10, 64)
		req.NodeSecret = cfg.Secret
	}
	bearer := cfg.Token
	if bearer == "" {
		bearer = cfg.Secret
	}
	var resp nodeapi.RegisterResponse
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	code, err := post(ctx, cfg, "/nodes/register", bearer, req, &resp)
	if code == http.StatusUnauthorized && req.NodeID != 0 && cfg.Token != "" {
		// The main server no longer knows this node (it was removed there): register
		// afresh with the token.
		req.NodeID, req.NodeSecret = 0, ""
		code, err = post(ctx, cfg, "/nodes/register", cfg.Token, req, &resp)
	}
	if err != nil {
		return nil, err
	}
	kv := map[string]string{
		"NODE_ID":      strconv.FormatInt(resp.NodeID, 10),
		"WG_IP":        resp.WGIP,
		"WG_ENDPOINT":  resp.ServerEndpoint,
		"MIRROR_ROOTS": strings.Join(resp.Roots, ":"),
		"DATA_DIR":     resp.DataDir,
	}
	if resp.NodeSecret != "" {
		kv["NODE_SECRET"] = resp.NodeSecret
		cfg.Secret = resp.NodeSecret
	}
	if err := cfg.save(kv); err != nil {
		return nil, fmt.Errorf("saving %s: %v", cfg.path, err)
	}
	cfg.NodeID, cfg.WGIP, cfg.Endpoint, cfg.Roots, cfg.DataDir = kv["NODE_ID"], resp.WGIP, resp.ServerEndpoint, resp.Roots, resp.DataDir
	if cfg.tunnel() {
		if err := wg.WriteConf(wg.NodeConfig(priv, resp.WGIP, resp.ServerPubkey, resp.ServerEndpoint)); err != nil {
			return nil, err
		}
		if err := wg.Up(); err != nil {
			return nil, err
		}
	}
	return &resp, nil
}

func runRegister(cfg *nodeConfig) error {
	resp, err := register(cfg)
	if err != nil {
		return err
	}
	fmt.Printf("registered as node %d '%s'\n", resp.NodeID, cfg.Name)
	fmt.Printf("  WireGuard address  %s (hub %s at %s)\n", resp.WGIP, resp.ServerWGIP, resp.ServerEndpoint)
	fmt.Printf("  agent API          %s\n", cfg.listenAddr())
	fmt.Printf("  mirrored roots     %s\n", strings.Join(resp.Roots, ", "))
	return nil
}

func runStatus(cfg *nodeConfig) error {
	if cfg.NodeID == "" {
		fmt.Println("not registered — run: freeholdy-node register")
		return nil
	}
	fmt.Printf("node %s '%s'\n  WireGuard address %s, hub %s\n  agent API %s\n", cfg.NodeID, cfg.Name, cfg.WGIP, cfg.Endpoint, cfg.listenAddr())
	if !cfg.tunnel() {
		fmt.Println("  tunnel: disabled (NODE_LISTEN)")
		return nil
	}
	auto := "on"
	if !cfg.AutoUpdate {
		auto = "off (AUTO_UPDATE=false)"
	}
	fmt.Printf("  agent %s, auto-update %s\n", commit, auto)
	if e := updateError(); e != "" {
		fmt.Printf("  last update: %s\n", e)
	}
	for _, st := range wg.Peers() {
		if st.LastHandshake.IsZero() {
			fmt.Println("  tunnel: no handshake yet")
		} else {
			fmt.Printf("  tunnel: last handshake %s ago\n", time.Since(st.LastHandshake).Round(time.Second))
		}
		return nil
	}
	fmt.Println("  tunnel: interface down")
	return nil
}
