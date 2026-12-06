// Package apierr is the error type every layer returns when a failure should reach the
// client as FastAPI's HTTPException did: a status code plus {"detail": "message"}.
//
// It lives apart from internal/api so the services the handlers call (internal/core) can
// return it without importing the HTTP layer — the Python services raised HTTPException
// in exactly the same places.
package apierr

import (
	"errors"
	"fmt"
	"net/http"
)

// Error is FastAPI's HTTPException body. Every client (fhcli, the web UI,
// ci/redeploy.sh, the fhdeploy skill) reads `detail`.
type Error struct {
	Status  int               `json:"-"`
	Detail  string            `json:"detail"`
	Headers map[string]string `json:"-"`
}

func (e *Error) Error() string  { return e.Detail }
func (e *Error) GetStatus() int { return e.Status }

// GetHeaders lets huma send e.g. WWW-Authenticate with a 401.
func (e *Error) GetHeaders() http.Header {
	h := http.Header{}
	for k, v := range e.Headers {
		h.Set(k, v)
	}
	return h
}

// New builds an Error.
func New(status int, detail string) *Error { return &Error{Status: status, Detail: detail} }

// Newf builds an Error with a formatted detail.
func Newf(status int, format string, a ...any) *Error {
	return &Error{Status: status, Detail: fmt.Sprintf(format, a...)}
}

// As returns err as an *Error when it is one.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// Detail is the client-facing message of any error: an Error's detail, else err.Error().
func Detail(err error) string {
	if e, ok := As(err); ok {
		return e.Detail
	}
	return err.Error()
}
