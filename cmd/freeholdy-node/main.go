// Command freeholdy-node is the FreeholdyNode agent: it joins a machine to a main
// freeholdy server over WireGuard and runs that server's projects on it.
//
//	freeholdy-node register   register with the main server (or re-register) and bring
//	                          the WireGuard tunnel up
//	freeholdy-node serve      run the agent API on the WireGuard address, heartbeat the
//	                          main server and re-register when the tunnel goes stale
//	freeholdy-node status     print this node's registration and tunnel state
//	freeholdy-node version    print the build revision
//
// Every command reads `.env` from the working directory (the systemd unit runs it from
// the install directory). node/install.sh writes the first one.
package main

import (
	"fmt"
	"os"
)

// commit is set at build time by build.sh (-ldflags "-X main.commit=…").
var commit = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "-h", "--help", "help":
		usage()
		return
	case "version":
		fmt.Println(commit)
		return
	}
	cfg, err := loadConfig(".env")
	if err != nil {
		fatal("config: %v", err)
	}
	switch cmd {
	case "register":
		err = runRegister(cfg)
	case "serve":
		err = runServe(cfg)
	case "status":
		err = runStatus(cfg)
	case "switch":
		err = runSwitch(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fatal("%v", err)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: freeholdy-node <command>

commands:
  register   register with the main freeholdy server and bring the tunnel up
  serve      run the agent (what the freeholdy-node systemd unit runs)
  status     show the registration and tunnel state
  switch V   switch to bin/freeholdy-node.V (already there) the way auto-update does:
             restart, wait for it to report in, roll back if it does not
  version    print the build revision

configuration (.env in the working directory):
  FREEHOLDY_DOMAIN   the main server's base domain (its API is https://api.<domain>)
  NODE_TOKEN         a 'node' token minted on the main server (Nodes tab, or
                     freeholdy token generate --role node)
  NODE_NAME          this node's name (default: the hostname)
  AGENT_PORT         the agent's port on the WireGuard address (default 7070)
`)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "freeholdy-node: "+format+"\n", a...)
	os.Exit(1)
}
