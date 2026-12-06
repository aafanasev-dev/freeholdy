package api

import (
	"net/http"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

// cors mirrors the Starlette CORSMiddleware the Python server installed: explicit origins
// (read live from config, because a base-domain move adds origins at runtime), no
// credentials, methods GET/POST/PUT/DELETE/OPTIONS, headers Authorization + Content-Type.
func cors(next http.Handler) http.Handler {
	const methods = "GET, POST, PUT, DELETE, OPTIONS"
	const headers = "Authorization, Content-Type"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		allowed := config.S.OriginAllowed(origin)
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h := w.Header()
			h.Add("Vary", "Origin")
			if !allowed {
				http.Error(w, "Disallowed CORS origin", http.StatusBadRequest)
				return
			}
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Methods", methods)
			h.Set("Access-Control-Allow-Headers", headers)
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusOK)
			return
		}
		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
		}
		next.ServeHTTP(w, r)
	})
}

// slashAliases serves the collection routes FastAPI declared with a trailing slash
// (`/projects/`, `/plugins/`) under the bare path too, and `/tokens/` under `/tokens`.
// FastAPI answered the other spelling with a redirect that clients (the web UI calls
// `/projects`) followed; rewriting in place gives the same result without the extra hop.
func slashAliases(next http.Handler) http.Handler {
	rewrite := map[string]string{
		"/projects": "/projects/",
		"/plugins":  "/plugins/",
		"/tokens/":  "/tokens",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to, ok := rewrite[r.URL.Path]; ok {
			r.URL.Path = to
			r.URL.RawPath = ""
		}
		next.ServeHTTP(w, r)
	})
}

// bearer extracts the token from an Authorization header ("" when absent/malformed).
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}
