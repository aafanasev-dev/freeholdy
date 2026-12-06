package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
)

// TestOpenAPIParity: every path + method the Python server published (captured in
// internal/testdata/openapi.json) is served by the Go server, and no extra ones appear.
func TestOpenAPIParity(t *testing.T) {
	data, err := os.ReadFile("../testdata/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /openapi.json = %d", rec.Code)
	}
	var got struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	ops := func(paths map[string]map[string]string) []string {
		var out []string
		for p, methods := range paths {
			for m, id := range methods {
				out = append(out, strings.ToUpper(m)+" "+p+" "+id)
			}
		}
		sort.Strings(out)
		return out
	}
	wantOps := map[string]map[string]string{}
	for p, methods := range want.Paths {
		wantOps[p] = map[string]string{}
		for m, op := range methods {
			id, _ := op.(map[string]any)["operationId"].(string)
			wantOps[p][m] = id
		}
	}
	gotOps := map[string]map[string]string{}
	for p, methods := range got.Paths {
		gotOps[p] = map[string]string{}
		for m, op := range methods {
			gotOps[p][m] = op.OperationID
		}
	}
	w, g := ops(wantOps), ops(gotOps)
	have := map[string]bool{}
	for _, x := range g {
		have[x] = true
	}
	need := map[string]bool{}
	for _, x := range w {
		need[x] = true
		if !have[x] {
			t.Errorf("missing operation: %s", x)
		}
	}
	for _, x := range g {
		if !need[x] {
			t.Errorf("extra operation: %s", x)
		}
	}
}
