package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/api"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
)

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("host", config.S.Host, "listen address")
	port := fs.Int("port", config.S.Port, "listen port")
	fs.Parse(args)

	conn, err := db.Open(db.Path(config.S.DataDir))
	if err != nil {
		return err
	}
	defer conn.Close()
	// What the Python lifespan did with init_db(), plus the schema upgrade update.sh used
	// to run separately — both are idempotent.
	if err := db.Prepare(conn, log.Writer()); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	core.Init(conn)
	// Startup backfills (app/main.py lifespan): rows for compose services that predate
	// unexposed-service tracking, and an active v1 for pre-versioning compose projects.
	if n := core.BackfillUnexposedServices(); n > 0 {
		log.Printf("Backfilled %d unexposed compose service row(s)", n)
	}
	if n := core.BackfillComposeVersions(); n > 0 {
		log.Printf("Backfilled %d compose project(s) as active v1", n)
	}
	if n := core.BackfillPluginNames(); n > 0 {
		log.Printf("Attributed %d plugin project(s) to their plugin", n)
	}
	core.MoveLegacyArchives()
	if config.S.Debug {
		log.Print("DEBUG mode: bearer-token auth is DISABLED — do not run like this in production")
	}

	srv := api.New(conn)
	// Automatic backups: one in-process goroutine evaluating cron expressions each minute.
	core.StartScheduler()
	core.SetMainVersion(commit)
	core.InitNodes()
	go core.PrefetchAgents() // nodes on another version update on their next heartbeat
	defer core.StopScheduler(2 * time.Second)
	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	httpSrv := &http.Server{Addr: addr, Handler: srv, ReadHeaderTimeout: 30 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		log.Printf("freeholdy %s listening on %s", commit, addr)
		errc <- httpSrv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Print("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		httpSrv.Shutdown(shutdownCtx)
	}
	return nil
}
