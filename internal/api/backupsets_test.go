package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Deleting a project keeps its backups as an orphaned set by default, which the
// /backup-sets routes list, serve and delete; delete_backups=true removes them with it.
func TestDeleteKeepsBackupSet(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	t.Setenv("BACKUP_ENV_FILE", filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	config.S.ProjectsDir = filepath.Join(dir, "projects")
	config.S.NginxConfigsDir = filepath.Join(dir, "nginx")
	config.S.NginxSitesAvailable = filepath.Join(dir, "nginx-a")
	config.S.NginxSitesEnabled = filepath.Join(dir, "nginx-e")
	s := newTestServer(t)
	core.Init(s.DB)
	defer (&runner.Fake{}).Install()()
	admin := mint(t, s, models.RoleAdmin)

	archive := func(p *models.Project, name string) *models.Backup {
		t.Helper()
		set, err := core.ScopeSet(p)
		if err != nil {
			t.Fatal(err)
		}
		size := int64(5)
		b := &models.Backup{ProjectID: &p.ID, SetID: set.ID, Filename: name, Status: "ok", SizeBytes: &size, CreatedAt: db.Now()}
		if err := b.Insert(s.DB); err != nil {
			t.Fatal(err)
		}
		(&models.BackupCopy{BackupID: b.ID, Location: models.CopyMain, Status: "ok"}).Insert(s.DB)
		os.WriteFile(core.ArchivePath(b), []byte("hello"), 0o644)
		return b
	}
	keep, drop := models.NewProject("keep"), models.NewProject("drop")
	keep.Insert(s.DB)
	drop.Insert(s.DB)
	kb := archive(keep, "keep-1.fhbak.tar")
	db2 := archive(drop, "drop-1.fhbak.tar")

	if rec, b := do(t, s, http.MethodDelete, "/projects/keep?delete_volumes=false", admin); rec.Code != 200 {
		t.Fatalf("delete keep: %d %v", rec.Code, b)
	}
	if rec, b := do(t, s, http.MethodDelete, "/projects/drop?delete_volumes=false&delete_backups=true", admin); rec.Code != 200 {
		t.Fatalf("delete drop: %d %v", rec.Code, b)
	}
	if !fileExists(core.ArchivePath(kb)) {
		t.Fatal("kept archive removed from disk")
	}
	if fileExists(core.ArchivePath(db2)) {
		t.Fatal("deleted project's archive left on disk")
	}

	rec, body := do(t, s, http.MethodGet, "/backup-sets", admin)
	if rec.Code != 200 {
		t.Fatalf("list sets: %d", rec.Code)
	}
	sets := body["sets"].([]any)
	if len(sets) != 1 {
		t.Fatalf("sets = %v", sets)
	}
	set := sets[0].(map[string]any)
	if set["name"] != "keep" || set["orphaned"] != true || set["project"] != nil || set["count"] != float64(1) {
		t.Fatalf("orphaned set = %v", set)
	}
	sid := strconv.FormatInt(kb.SetID, 10)
	if rec, body := do(t, s, http.MethodGet, "/backup-sets/"+sid, admin); rec.Code != 200 ||
		len(body["backups"].([]any)) != 1 || body["backups"].([]any)[0].(map[string]any)["project"] != "keep" {
		t.Fatalf("get set: %d %v", rec.Code, body)
	}
	rec, _ = do(t, s, http.MethodGet, "/backup-sets/"+sid+"/backups/"+strconv.FormatInt(kb.ID, 10)+"/download", admin)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("download: %d %q", rec.Code, rec.Body.String())
	}

	// A new project under the old name starts a set of its own.
	again := models.NewProject("keep")
	again.Insert(s.DB)
	if set, _ := core.ScopeSet(again); set.ID == kb.SetID {
		t.Fatal("a new project reused the orphaned set")
	}

	guest := "tok-guest"
	models.CreateToken(s.DB, "g", models.HashToken(guest), models.RoleGuest, []int64{again.ID})
	if rec, _ := do(t, s, http.MethodGet, "/backup-sets", guest); rec.Code != http.StatusForbidden {
		t.Fatalf("guest list: %d", rec.Code)
	}
	if rec, b := do(t, s, http.MethodDelete, "/backup-sets/"+sid, admin); rec.Code != 200 {
		t.Fatalf("delete set: %d %v", rec.Code, b)
	}
	if fileExists(core.ArchivePath(kb)) {
		t.Fatal("deleted set's archive left on disk")
	}
	if rec, _ := do(t, s, http.MethodGet, "/backup-sets/"+sid, admin); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted set still served: %d", rec.Code)
	}
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
