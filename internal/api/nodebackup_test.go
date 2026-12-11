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
	set, err := core.ScopeSet(app)
	if err != nil {
		t.Fatal(err)
	}
	envOnly := &models.Backup{ProjectID: &app.ID, SetID: set.ID, Filename: "app-1.fhbak.tar", Status: "ok", HasEnv: true, CreatedAt: db.Now()}
	envOnly.Insert(s.DB)
	(&models.BackupCopy{BackupID: envOnly.ID, Location: models.CopyMain, Status: "ok"}).Insert(s.DB)
	remoteOnly := &models.Backup{ProjectID: &app.ID, SetID: set.ID, Filename: "app-2.fhbak.tar", Status: "ok", HasVolumes: true,
		CreatedAt: db.Now()}
	remoteOnly.Insert(s.DB)
	(&models.BackupCopy{BackupID: remoteOnly.ID, Location: gone, Status: "ok"}).Insert(s.DB)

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

	// A guest may back up and restore only once an admin enabled backups for the project,
	// and may never delete an archive.
	if rec, b := postJSON(t, s, "/projects/app/backups", guestApp, map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("guest backup while disabled: %d %s", rec.Code, b)
	}
	if code, b := restore(guestApp, envOnly.ID, map[string]any{"restore_env": false}); code != http.StatusForbidden {
		t.Fatalf("guest restore while disabled: %d %s", code, b)
	}
	if rec, b := postJSON(t, s, "/projects/app/rollback", guestApp, map[string]any{"version": 1, "restore_data": true}); rec.Code == http.StatusOK {
		t.Fatalf("guest rollback with data while disabled: %d %s", rec.Code, b)
	}
	if rec, _ := do(t, s, http.MethodDelete, "/projects/app/backups/"+strconv.FormatInt(envOnly.ID, 10), guestApp); rec.Code != http.StatusForbidden {
		t.Fatalf("guest delete: %d", rec.Code)
	}
	if _, body := do(t, s, http.MethodGet, "/projects/app/backups", guestApp); body["enabled"] != false {
		t.Fatalf("enabled while disabled: %v", body["enabled"])
	}
	cfg, err := core.GetBackupConfig(app) // may already exist, disabled
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = true
	if err := cfg.Save(s.DB); err != nil {
		t.Fatal(err)
	}
	if _, body := do(t, s, http.MethodGet, "/projects/app/backups", guestApp); body["enabled"] != true {
		t.Fatalf("enabled once on: %v", body["enabled"])
	}
	// Past the guard: the archive itself is what refuses now.
	if code, b := restore(guestApp, envOnly.ID, map[string]any{"restore_env": false}); code != http.StatusBadRequest || !strings.Contains(b, "nothing to restore") {
		t.Fatalf("guest restore once enabled: %d %s", code, b)
	}
	if rec, _ := do(t, s, http.MethodDelete, "/projects/app/backups/"+strconv.FormatInt(envOnly.ID, 10), guestApp); rec.Code != http.StatusForbidden {
		t.Fatalf("guest delete once enabled: %d", rec.Code)
	}
}
