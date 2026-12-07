package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
)

// Archives shipped to a node outlive local retention, come back for a restore, and leave
// the list only once neither copy exists.
func TestNodeBackupRetentionAndFetch(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	t.Setenv("BACKUP_ENV_FILE", filepath.Join(dir, "absent.env"))
	config.S.DataDir = filepath.Join(dir, "data")
	conn, err := db.Open(filepath.Join(dir, "freeholdy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	Init(conn)
	store := filepath.Join(dir, "node-store")
	backuptargets.NodeTargets = func() []*backuptargets.Target {
		return []*backuptargets.Target{{Name: "node:n1", Type: "node", Host: "n1", Path: store, Node: host.Local{}}}
	}
	defer func() { backuptargets.NodeTargets = nil }()

	p := models.NewProject("app")
	if err := p.Insert(conn); err != nil {
		t.Fatal(err)
	}
	cfg, _ := GetBackupConfig(p)
	target := "node:n1"
	cfg.TargetName, cfg.KeepLocal, cfg.KeepRemote = &target, 1, 1
	cfg.Save(conn)
	tgt := backuptargets.Get(target)

	var rows []*models.Backup
	for i, name := range []string{"app-v1-20260101-000000.fhbak.tar", "app-v2-20260102-000000.fhbak.tar"} {
		path := BackupPath("app", name)
		os.WriteFile(path, []byte(strings.Repeat(name, 100+i)), 0o644)
		sum, _ := sha256File(path)
		ok, remote := tgt.Upload(path, name)
		if !ok {
			t.Fatalf("upload: %s", remote)
		}
		row := &models.Backup{ProjectID: &p.ID, Filename: name, Status: "ok", SHA256: &sum, HasVolumes: true,
			TargetName: &target, RemoteStatus: "ok", RemotePath: &remote, CreatedAt: db.Now()}
		row.CreatedAt.Time = row.CreatedAt.Time.Add(time.Duration(i-1) * time.Hour)
		if err := row.Insert(conn); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	old := rows[0]

	// keep_local 1: the older archive leaves this disk but its row stays.
	if err := PruneLocal(p, func(string) {}); err != nil {
		t.Fatal(err)
	}
	got, _ := models.GetBackup(conn, &p.ID, old.ID)
	if got == nil || got.LocalPresent || fileExists(BackupPath("app", old.Filename)) {
		t.Fatalf("after PruneLocal: row=%+v", got)
	}
	if msg := RestoreProblem(got); msg != "" {
		t.Fatalf("a node-held archive should be restorable: %s", msg)
	}

	// Fetching it back verifies the checksum.
	path, err := ensureLocal(p, got, func(string) {})
	if err != nil || !fileExists(path) {
		t.Fatalf("ensureLocal: %v", err)
	}
	if got, _ = models.GetBackup(conn, &p.ID, old.ID); !got.LocalPresent {
		t.Fatal("row not marked local again")
	}

	// A corrupted remote copy is refused and leaves nothing behind.
	os.Remove(path)
	got.LocalPresent = false
	got.Save(conn)
	os.WriteFile(filepath.Join(store, old.Filename), []byte("tampered"), 0o644)
	if _, err := ensureLocal(p, got, func(string) {}); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered archive accepted: %v", err)
	}
	if fileExists(path) {
		t.Fatal("tampered archive left on disk")
	}

	// keep_remote 1: the older one goes from the node, and with no copy left its row too.
	if err := PruneRemote(p, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got, _ = models.GetBackup(conn, &p.ID, old.ID); got != nil {
		t.Fatalf("row of an archive held nowhere survived: %+v", got)
	}
	if got, _ = models.GetBackup(conn, &p.ID, rows[1].ID); got == nil || got.RemoteStatus != "ok" || !got.LocalPresent {
		t.Fatalf("newest archive touched: %+v", got)
	}

	// A destination still in use keeps its node.
	if scopes, _ := models.BackupConfigsTargeting(conn, target); len(scopes) != 1 || scopes[0] != "app" {
		t.Fatalf("BackupConfigsTargeting = %v", scopes)
	}
}
