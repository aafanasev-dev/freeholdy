package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// HTTPError is FastAPI's HTTPException body: {"detail": "message"}. Every client
// (fhcli, the web UI, ci/redeploy.sh, the fhdeploy skill) reads `detail`, so every error
// the API returns has this shape.
type HTTPError struct {
	Status  int               `json:"-"`
	Detail  string            `json:"detail"`
	Headers map[string]string `json:"-"`
}

func (e *HTTPError) Error() string  { return e.Detail }
func (e *HTTPError) GetStatus() int { return e.Status }

// GetHeaders lets huma send e.g. WWW-Authenticate with a 401.
func (e *HTTPError) GetHeaders() http.Header {
	h := http.Header{}
	for k, v := range e.Headers {
		h.Set(k, v)
	}
	return h
}

// ValidationItem is one entry of FastAPI's 422 body.
type ValidationItem struct {
	Loc  []any  `json:"loc"`
	Msg  string `json:"msg"`
	Type string `json:"type"`
}

// ValidationError is FastAPI's 422 body: {"detail": [{loc, msg, type}, …]}.
type ValidationError struct {
	Detail []ValidationItem `json:"detail"`
}

func (e *ValidationError) Error() string {
	var parts []string
	for _, d := range e.Detail {
		parts = append(parts, d.Msg)
	}
	return strings.Join(parts, "; ")
}
func (e *ValidationError) GetStatus() int { return http.StatusUnprocessableEntity }

// Err builds an HTTPError; handlers return it like FastAPI code raised HTTPException.
func Err(status int, detail string) error { return &HTTPError{Status: status, Detail: detail} }

// Field422 is a single-field 422 in FastAPI's shape (what a pydantic validator raising
// ValueError produced): loc ["body", field].
func Field422(field, msg string) error {
	return &ValidationError{Detail: []ValidationItem{{Loc: []any{"body", field}, Msg: "Value error, " + msg, Type: "value_error"}}}
}

// installErrorFormat replaces huma's RFC 7807 errors with FastAPI's shapes.
func installErrorFormat() {
	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		if status == http.StatusUnprocessableEntity || (status == http.StatusBadRequest && len(errs) > 0 && hasDetail(errs)) {
			v := &ValidationError{}
			for _, e := range errs {
				var d *huma.ErrorDetail
				if errors.As(e, &d) {
					v.Detail = append(v.Detail, ValidationItem{Loc: splitLoc(d.Location), Msg: d.Message, Type: "value_error"})
				} else if e != nil {
					v.Detail = append(v.Detail, ValidationItem{Loc: []any{}, Msg: e.Error(), Type: "value_error"})
				}
			}
			if len(v.Detail) == 0 {
				v.Detail = []ValidationItem{{Loc: []any{}, Msg: msg, Type: "value_error"}}
			}
			return v
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
		return &HTTPError{Status: status, Detail: msg}
	}
}

func hasDetail(errs []error) bool {
	for _, e := range errs {
		var d *huma.ErrorDetail
		if errors.As(e, &d) {
			return true
		}
	}
	return false
}

// splitLoc turns huma's "body.name" / "path.project_name" into FastAPI's loc list.
func splitLoc(loc string) []any {
	if loc == "" {
		return []any{}
	}
	var out []any
	for _, p := range strings.Split(loc, ".") {
		out = append(out, p)
	}
	return out
}
