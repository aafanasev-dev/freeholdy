package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// Authentication and authorization, ported from app/auth.py.
//
// requireToken only authenticates: it resolves the bearer token to an active row (nil in
// DEBUG mode, which every caller treats as admin) and grants nothing. Handlers declare
// what they need by calling requireAdmin or requireProject first, exactly where the
// Python routes declared the matching dependency.

var authHeaders = map[string]string{"WWW-Authenticate": "Bearer"}

func (s *Server) requireToken(ctx context.Context) (*models.Token, error) {
	if debug() {
		return nil, nil
	}
	plain, _ := ctx.Value(bearerKey).(string)
	if plain == "" {
		// FastAPI's HTTPBearer(auto_error=False) + require_token's own check.
		return nil, &HTTPError{Status: http.StatusUnauthorized, Detail: "Missing bearer token", Headers: authHeaders}
	}
	t, err := models.FindActiveToken(s.DB, plain)
	if err != nil {
		return nil, Err(http.StatusInternalServerError, err.Error())
	}
	if t == nil {
		return nil, &HTTPError{Status: http.StatusUnauthorized, Detail: "Invalid or inactive token", Headers: authHeaders}
	}
	if t.Role == models.RoleNode {
		return nil, Err(http.StatusForbidden, "A node token may only register a node")
	}
	return t, nil
}

// requireAdmin admits admin tokens (and DEBUG mode).
func (s *Server) requireAdmin(ctx context.Context) (*models.Token, error) {
	t, err := s.requireToken(ctx)
	if err != nil {
		return nil, err
	}
	if !t.IsAdmin() {
		return nil, Err(http.StatusForbidden, "This action requires an admin token")
	}
	return t, nil
}

// requireProject admits an admin, or a guest token scoped to project.
func (s *Server) requireProject(ctx context.Context, project string) (*models.Token, error) {
	t, err := s.requireToken(ctx)
	if err != nil {
		return nil, err
	}
	return t, authorizeProject(t, project)
}

// guestProjectNames is the sorted scope of a guest token, nil for an admin/DEBUG caller.
func guestProjectNames(t *models.Token) []string {
	if t.IsAdmin() {
		return nil
	}
	return t.Projects
}

// authorizeProject is the plain-function form, for routes whose project name arrives in
// the body (POST /git/add). The message is the same whether or not the project exists,
// so a guest never learns about projects outside its scope.
func authorizeProject(t *models.Token, project string) error {
	if t.IsAdmin() {
		return nil
	}
	allowed := guestProjectNames(t)
	if len(allowed) == 0 {
		return Err(http.StatusForbidden, "This guest token is not scoped to any project")
	}
	for _, p := range allowed {
		if p == project {
			return nil
		}
	}
	return Err(http.StatusForbidden, "This guest token is limited to: "+strings.Join(allowed, ", "))
}
