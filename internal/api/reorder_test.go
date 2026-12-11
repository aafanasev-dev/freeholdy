package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

func putJSON(t *testing.T, s *Server, path, token string, in any) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	b, _ := json.Marshal(in)
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

// The manual order may place a project's backups card anywhere (backup_display_order on the
// projects' scale); an order without items puts every backups card back after its project.
func TestReorderWithBackupItems(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)
	admin := mint(t, s, models.RoleAdmin)
	for _, n := range []string{"aa", "bb", "cc"} {
		if err := models.NewProject(n).Insert(s.DB); err != nil {
			t.Fatal(err)
		}
	}
	orders := func(n string) (int, *int) {
		p, err := models.GetProject(s.DB, n)
		if err != nil || p == nil {
			t.Fatalf("get %s: %v", n, err)
		}
		return p.DisplayOrder, p.BackupDisplayOrder
	}

	// bb's backups first, then cc, aa, bb. Unnamed projects sink below.
	rec, raw := putJSON(t, s, "/projects/order", admin, map[string]any{
		"names": []string{"cc", "aa"},
		"items": []map[string]string{{"kind": "backup", "name": "bb"}, {"kind": "project", "name": "cc"}, {"kind": "project", "name": "aa"}},
	})
	if rec.Code != 200 {
		t.Fatalf("reorder: %d %s", rec.Code, raw)
	}
	if d, b := orders("cc"); d != 1 || b != nil {
		t.Fatalf("cc = %d %v", d, b)
	}
	if d, b := orders("aa"); d != 2 || b != nil {
		t.Fatalf("aa = %d %v", d, b)
	}
	if d, b := orders("bb"); d != 3 || b == nil || *b != 0 {
		t.Fatalf("bb = %d %v", d, b)
	}
	// New rows still land on top: below the backups tile at 0 too.
	if n := core.NextDisplayOrder(); n != -1 {
		t.Fatalf("NextDisplayOrder = %d", n)
	}

	// The response carries it.
	rec, _ = do(t, s, http.MethodGet, "/projects/", admin)
	var list []map[string]any
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 3 || list[0]["name"] != "cc" || list[2]["name"] != "bb" || list[2]["backup_display_order"] != float64(0) || list[0]["backup_display_order"] != nil {
		t.Fatalf("GET /projects/ = %s", rec.Body.Bytes())
	}

	// items must agree with names.
	for _, bad := range []map[string]any{
		{"names": []string{"aa", "cc"}, "items": []map[string]string{{"kind": "project", "name": "cc"}, {"kind": "project", "name": "aa"}}},
		{"names": []string{"aa"}, "items": []map[string]string{{"kind": "project", "name": "aa"}, {"kind": "backup", "name": "aa"}, {"kind": "backup", "name": "aa"}}},
		{"names": []string{"aa"}, "items": []map[string]string{{"kind": "project", "name": "aa"}, {"kind": "backup", "name": "zz"}}},
	} {
		if rec, raw := putJSON(t, s, "/projects/order", admin, bad); rec.Code < 400 {
			t.Fatalf("bad order %v accepted: %d %s", bad, rec.Code, raw)
		}
	}
	if _, b := orders("bb"); b == nil || *b != 0 {
		t.Fatalf("a refused order changed bb: %v", b)
	}

	// An old client (names only) resets every backups position.
	if rec, raw := putJSON(t, s, "/projects/order", admin, map[string]any{"names": []string{"aa", "bb", "cc"}}); rec.Code != 200 {
		t.Fatalf("names only: %d %s", rec.Code, raw)
	}
	if d, b := orders("bb"); d != 1 || b != nil {
		t.Fatalf("bb after names-only = %d %v", d, b)
	}
}
