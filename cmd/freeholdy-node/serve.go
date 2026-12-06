package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/nodeagent"
	"github.com/aafanasev-dev/freeholdy/internal/nodeapi"
	"github.com/aafanasev-dev/freeholdy/internal/services/wg"
)

const (
	heartbeatEvery = 30 * time.Second
	// staleTunnel is how old the last handshake may be before the node re-registers and
	// restarts its interface. With a 25s keepalive a healthy tunnel shakes hands every
	// two minutes.
	staleTunnel = 3 * time.Minute
)

func runServe(cfg *nodeConfig) error {
	if cfg.NodeID == "" || cfg.Secret == "" {
		log.Printf("not registered yet — registering")
		if _, err := register(cfg); err != nil {
			return fmt.Errorf("register: %v", err)
		}
	} else if cfg.tunnel() && !wg.IsUp() {
		if err := wg.Up(); err != nil {
			log.Printf("bringing the tunnel up: %v — re-registering", err)
			if _, err := register(cfg); err != nil {
				log.Printf("register: %v", err)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	agent := &nodeagent.Server{Secret: cfg.Secret, Roots: cfg.Roots, DataDir: cfg.DataDir, Version: commit, Host: host.Local{}}
	srv := &http.Server{Handler: agent.Handler(), ReadHeaderTimeout: 30 * time.Second}
	go listenLoop(ctx, cfg, srv)
	go heartbeatLoop(ctx, cfg, agent)

	<-ctx.Done()
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shut)
	return nil
}

// listenLoop binds the agent to its WireGuard address. The address exists only while the
// interface is up, so a failed bind is retried rather than fatal.
func listenLoop(ctx context.Context, cfg *nodeConfig, srv *http.Server) {
	for ctx.Err() == nil {
		addr := cfg.listenAddr()
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Printf("agent: cannot listen on %s (%v) — retrying", addr, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		log.Printf("agent API listening on %s", addr)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("agent: %v", err)
		}
		return
	}
}

// heartbeatLoop reports this machine to the main server every 30 seconds and repairs the
// tunnel: a changed public address, a stale handshake or the hub reporting the tunnel
// down all lead to a fresh registration (which also rewrites the WireGuard config).
func heartbeatLoop(ctx context.Context, cfg *nodeConfig, agent *nodeagent.Server) {
	lastIP := ""
	started := time.Now()
	healthy := false
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		reregister := false
		var resp nodeapi.HeartbeatResponse
		hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		code, err := post(hctx, cfg, "/nodes/"+cfg.NodeID+"/heartbeat", cfg.Secret,
			nodeapi.HeartbeatRequest{Hardware: nodeagent.Hardware(cfg.DataDir, commit), AgentVersion: commit,
				SelfUpdate: true, UpdateError: updateError()}, &resp)
		cancel()
		switch {
		case code == http.StatusUnauthorized || code == http.StatusNotFound:
			log.Printf("heartbeat refused (%v) — this node was removed on the main server; re-register with a new token", err)
		case err != nil:
			log.Printf("heartbeat: %v", err)
		default:
			if lastIP != "" && resp.PublicIP != lastIP {
				log.Printf("public address changed %s → %s", lastIP, resp.PublicIP)
				reregister = true
			}
			lastIP = resp.PublicIP
			if resp.TunnelDown {
				reregister = true
			}
			if !healthy {
				healthy = true
				markHealthy() // a switch script waiting on this version can stop waiting
			}
			maybeUpdate(ctx, cfg, resp.AgentUpdate)
		}
		if cfg.tunnel() && time.Since(started) > staleTunnel && tunnelStale() {
			log.Printf("no WireGuard handshake for %s", staleTunnel)
			reregister = true
		}
		if reregister && code != http.StatusUnauthorized && code != http.StatusNotFound {
			if _, err := register(cfg); err != nil {
				log.Printf("re-register: %v", err)
			} else {
				agent.Roots, agent.Secret = cfg.Roots, cfg.Secret
				started = time.Now() // give the new tunnel time to shake hands
				log.Printf("re-registered (WireGuard %s via %s)", cfg.WGIP, cfg.Endpoint)
				if cfg.tunnel() && tunnelStale() {
					if err := wg.Restart(); err != nil {
						log.Printf("restarting the tunnel: %v", err)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func tunnelStale() bool {
	peers := wg.Peers()
	if peers == nil {
		return true
	}
	for _, st := range peers {
		return st.LastHandshake.IsZero() || time.Since(st.LastHandshake) > staleTunnel
	}
	return true
}

func init() {
	log.SetFlags(0)
	log.SetOutput(os.Stderr)
}
