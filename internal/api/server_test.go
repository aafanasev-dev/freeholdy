package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "freeholdy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	return New(conn)
}

func do(t *testing.T, s *Server, method, path, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

func TestHealthHasNoAuthAndNoSchemaLink(t *testing.T) {
	s := newTestServer(t)
	rec, body := do(t, s, http.MethodGet, "/health", "")
	if rec.Code != 200 || body["status"] != "ok" || len(body) != 1 {
		t.Fatalf("GET /health = %d %v", rec.Code, body)
	}
}

func TestErrorsUseFastAPIShape(t *testing.T) {
	s := newTestServer(t)
	_, err := s.requireToken(contextWithBearer(""))
	he, ok := err.(*HTTPError)
	if !ok || he.Status != 401 || he.Detail != "Missing bearer token" {
		t.Fatalf("missing token → %#v", err)
	}
	b, _ := json.Marshal(he)
	if string(b) != `{"detail":"Missing bearer token"}` {
		t.Fatalf("error body = %s", b)
	}
	_, err = s.requireToken(contextWithBearer("nope"))
	if he, ok := err.(*HTTPError); !ok || he.Detail != "Invalid or inactive token" {
		t.Fatalf("bad token → %#v", err)
	}
}

func TestCORSAllowsUIOrigin(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "absent.env"))
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodOptions, "/projects/", nil)
	req.Header.Set("Origin", "https://ui."+config.S.BaseDomain())
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Access-Control-Allow-Origin") != "https://ui."+config.S.BaseDomain() {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}
	config.S.SetBaseDomain("new.example")
	if !config.S.OriginAllowed("https://ui.new.example") || !config.S.OriginAllowed("https://ui.your_domain.com") {
		t.Fatal("a base-domain move must add the new origins and keep the old ones")
	}
}
