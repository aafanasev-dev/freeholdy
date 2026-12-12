// Package api is freeholdy's HTTP and WebSocket API: the Go port of app/main.py and
// app/routers/*. Routes, request and response bodies, status codes and error shapes match
// the Python server exactly, so fhcli, the web UI, ci/redeploy.sh and the Claude Code plugin
// (through fhcli) work against either.
//
// Typed JSON routes are registered through huma, which also generates the OpenAPI
// document served at /openapi.json and the explorer at /docs (FastAPI's equivalents).
// Routes huma cannot express — raw chunk uploads, ranged downloads, WebSockets — are
// plain chi handlers.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

// Server holds what every handler needs.
type Server struct {
	DB     *sql.DB
	Router chi.Router
	API    huma.API
}

type ctxKey int

const (
	bearerKey ctxKey = 1
	// clientIPKey is the caller's address: nginx's X-Real-IP, else the socket peer.
	clientIPKey ctxKey = 2
)

func clientIP(req *http.Request) string {
	if ip := strings.TrimSpace(req.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	if h, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
		return h
	}
	return req.RemoteAddr
}

// New builds the router with every route registered.
func New(conn *sql.DB) *Server {
	installErrorFormat()
	r := chi.NewRouter()
	r.Use(cors, slashAliases, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := context.WithValue(req.Context(), bearerKey, bearer(req))
			ctx = context.WithValue(ctx, clientIPKey, clientIP(req))
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})

	cfg := huma.DefaultConfig("freeholdy", "0.1.0")
	cfg.Info.Description = "Docker + Nginx orchestrator for pet projects on your_domain.com"
	cfg.OpenAPIPath = "/openapi"
	cfg.DocsPath = "/docs"
	cfg.SchemasPath = "/schemas"
	// No "$schema" link injected into response bodies: clients compare JSON shapes.
	cfg.CreateHooks = nil
	// pydantic ignored unknown body fields and treated every field with a default as
	// optional; required ones are tagged `required:"true"`.
	cfg.AllowAdditionalPropertiesByDefault = true
	cfg.FieldsOptionalByDefault = true
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"HTTPBearer": {Type: "http", Scheme: "bearer"},
	}

	s := &Server{DB: conn, Router: r}
	s.API = humachi.New(r, cfg)
	s.registerSystem()
	s.registerProjects()
	s.registerLifecycle()
	s.registerVersionsEnv()
	s.registerLogsTokens()
	s.registerVolumes()
	s.registerBackups()
	s.registerBackupSets()
	s.registerRestoreProject()
	s.registerPlugins()
	s.registerGitSystem()
	s.registerNodes()
	s.registerCommands()
	return s
}

// ServeHTTP makes Server an http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.Router.ServeHTTP(w, r) }

type healthOut struct {
	Body struct {
		Status string `json:"status"`
	}
}

type versionOut struct {
	// Raw so version.json is passed through verbatim, key order included.
	Body json.RawMessage
}

func (s *Server) registerSystem() {
	huma.Register(s.API, huma.Operation{
		OperationID: "health_health_get", Method: http.MethodGet, Path: "/health", Tags: []string{"system"},
		Summary: "Health",
	}, func(ctx context.Context, _ *struct{}) (*healthOut, error) {
		out := &healthOut{}
		out.Body.Status = "ok"
		return out, nil
	})

	// The version is read from version.json in the working directory on every call, as
	// the Python server read it next to the code — /version reflects the checkout.
	huma.Register(s.API, huma.Operation{
		OperationID: "version_version_get", Method: http.MethodGet, Path: "/version", Tags: []string{"system"},
		Summary: "Version",
	}, func(ctx context.Context, _ *struct{}) (*versionOut, error) {
		data, err := os.ReadFile("version.json")
		if err != nil {
			return nil, Err(http.StatusInternalServerError, "version.json not readable: "+err.Error())
		}
		if !json.Valid(data) {
			return nil, Err(http.StatusInternalServerError, "version.json is not valid JSON")
		}
		return &versionOut{Body: json.RawMessage(data)}, nil
	})
}

// debug reports whether auth is disabled (DEBUG=true in .env).
func debug() bool { return config.S.Debug }
