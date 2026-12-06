// Command freeholdy is the freeholdy server and its maintenance commands.
//
//	freeholdy serve [--host H] [--port P]   run the API server
//	freeholdy migrate                        bring the database to the current schema
//	freeholdy token generate|list|revoke     manage API tokens (see `freeholdy token -h`)
//	freeholdy version                        print the build revision
//
// Every command reads `.env` from the working directory, as the systemd unit runs it from
// the install directory.
package main

import (
	"fmt"
	"os"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

// commit is set at build time by build.sh (-ldflags "-X main.commit=…").
var commit = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		usage()
		return
	}
	if cmd == "version" {
		fmt.Println(commit)
		return
	}
	if err := config.Load(".env"); err != nil {
		fatal("config: %v", err)
	}
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "migrate":
		err = runMigrate(args)
	case "token":
		err = runToken(args)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fatal("%v", err)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: freeholdy <command> [options]

commands:
  serve      run the API server (--host, --port; defaults from .env HOST/PORT)
  migrate    bring the database to the current schema (idempotent)
  token      manage API tokens: generate --name N [--role admin|guest] [--project P]…,
             list, revoke --id N
  version    print the build revision
`)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "freeholdy: "+format+"\n", a...)
	os.Exit(1)
}
