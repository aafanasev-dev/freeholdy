package api

import (
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

func TestBackupRestoreRoute(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	t.Setenv("BACKUP_ENV_FILE", filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	s := newTestServer(t)
	core.Init(s.DB)

	app, other := models.NewProject("app"), models.NewProject("other")
	app.Insert(s.DB)
	other.Insert(s.DB)
	admin := mint(t, s, models.RoleAdmin)
	guest := "tok-guest-other"
	if _, err := models.CreateToken(s.DB, "g", models.HashToken(guest), models.RoleGuest, []int64{other.ID}); err != nil {
		t.Fatal(err)
	}
	gone := "node:gone"
	envOnly := &models.Backup{ProjectID: &app.ID, Filename: "app-1.fhbak.tar", Status: "ok", HasEnv: true, CreatedAt: db.Now()}
	envOnly.Insert(s.DB)
	remoteOnly := &models.Backup{ProjectID: &app.ID, Filename: "app-2.fhbak.tar", Status: "ok", HasVolumes: true,
		TargetName: &gone, RemoteStatus: "ok", CreatedAt: db.Now()}
	remoteOnly.Insert(s.DB)
	remoteOnly.LocalPresent = false
	remoteOnly.Save(s.DB)

	restore := func(tok string, id int64, body any) (int, string) {
		t.Helper()
		rec, b := postJSON(t, s, "/projects/app/backups/"+strconv.FormatInt(id, 10)+"/restore", tok, body)
		return rec.Code, string(b)
	}
	if code, _ := restore(guest, envOnly.ID, map[string]any{}); code != http.StatusNotFound && code != http.StatusForbidden {
		t.Fatalf("guest of another project: %d", code)
	}
	if code, _ := restore(admin, 999, map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("unknown backup: %d", code)
	}
	if code, b := restore(admin, envOnly.ID, map[string]any{"restore_env": false}); code != http.StatusBadRequest || !strings.Contains(b, "nothing to restore") {
		t.Fatalf("env-only archive without env: %d %s", code, b)
	}
	if code, b := restore(admin, remoteOnly.ID, map[string]any{}); code != http.StatusBadRequest || !strings.Contains(b, "does not exist any more") {
		t.Fatalf("archive at a vanished node: %d %s", code, b)
	}

	rec, _ := do(t, s, http.MethodGet, "/projects/app/backups/"+strconv.FormatInt(remoteOnly.ID, 10)+"/download", admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("download of a node-only archive: %d", rec.Code)
	}
	rec, body := do(t, s, http.MethodGet, "/projects/app/backups", admin)
	if rec.Code != 200 {
		t.Fatalf("list: %d", rec.Code)
	}
	for _, b := range body["backups"].([]any) {
		m := b.(map[string]any)
		if m["filename"] == remoteOnly.Filename && m["local_present"] != false {
			t.Fatalf("local_present not reported: %v", m)
		}
	}

	// Choosing a destination is admin-only.
	guestApp := "tok-guest-app"
	models.CreateToken(s.DB, "ga", models.HashToken(guestApp), models.RoleGuest, []int64{app.ID})
	if rec, b := postJSON(t, s, "/projects/app/backups", guestApp, map[string]any{"target": "node:x"}); rec.Code != http.StatusForbidden {
		t.Fatalf("guest picking a target: %d %s", rec.Code, b)
	}
	if rec, b := postJSON(t, s, "/projects/app/backups", admin, map[string]any{"target": "node:x"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown target: %d %s", rec.Code, b)
	}
}
