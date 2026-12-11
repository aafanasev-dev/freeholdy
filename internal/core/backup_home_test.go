package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
)

func TestExtraTargets(t *testing.T) {
	got := ExtraTargets([]string{"node:a", " main", "", "node:b", "node:a", "main"}, "node:a")
	if len(got) != 2 || got[0] != "main" || got[1] != "node:b" {
		t.Fatalf("got %v", got)
	}
}

// An archive at a node home is copied to main and to a second node from there, and each
// location keeps its own count.
func TestNodeHomeCopiesAndRetention(t *testing.T) {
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
	storeA, storeB := filepath.Join(dir, "node-a"), filepath.Join(dir, "node-b")
	backuptargets.NodeTargets = func() []*backuptargets.Target {
		return []*backuptargets.Target{
			{Name: "node:a", Type: "node", Host: "a", Path: storeA, Node: host.Local{}, Online: true},
			{Name: "node:b", Type: "node", Host: "b", Path: storeB, Node: host.Local{}, Online: true},
		}
	}
	defer func() { backuptargets.NodeTargets = nil }()

	n := &models.Node{Name: "a", WGIP: "10.88.0.2", AgentPort: 7300}
	if err := n.Insert(conn); err != nil {
		t.Fatal(err)
	}
	p := models.NewProject("app")
	p.NodeID = &n.ID
	if err := p.Insert(conn); err != nil {
		t.Fatal(err)
	}
	cfg, _ := GetBackupConfig(p)
	if home := HomeLocation(p, cfg); home != "node:a" {
		t.Fatalf("home = %s", home)
	}
	cfg.Targets, cfg.KeepLocal, cfg.KeepRemote = []string{"main", "node:b"}, 2, 1
	cfg.Save(conn)
	set, _ := ScopeSet(p)

	var rows []*models.Backup
	for i, name := range []string{"app-s1-1.fhbak.tar", "app-s1-2.fhbak.tar", "app-s1-3.fhbak.tar"} {
		os.MkdirAll(storeA, 0o755)
		path := filepath.Join(storeA, name)
		os.WriteFile(path, []byte(name+" contents"), 0o644)
		sum, _ := sha256File(path)
		size := int64(len(name) + 9)
		row := &models.Backup{ProjectID: &p.ID, SetID: set.ID, Filename: name, Status: "ok", SHA256: &sum,
			SizeBytes: &size, CreatedAt: db.Now()}
		row.CreatedAt.Time = row.CreatedAt.Time.Add(time.Duration(i) * time.Hour)
		if err := row.Insert(conn); err != nil {
			t.Fatal(err)
		}
		pth := "node:a:" + path
		(&models.BackupCopy{BackupID: row.ID, Location: "node:a", Status: "ok", Path: &pth, SHA256: &sum}).Insert(conn)
		for _, loc := range ExtraTargets(cfg.Targets, "node:a") {
			(&models.BackupCopy{BackupID: row.ID, Location: loc, Status: "pending"}).Insert(conn)
		}
		row, _ = models.GetBackupByID(conn, row.ID)
		distributeCopies(row, "node:a", func(string) {})
		row, _ = models.GetBackupByID(conn, row.ID)
		for _, loc := range []string{"main", "node:b"} {
			if c := row.Copy(loc); c == nil || c.Status != "ok" {
				t.Fatalf("%s copy at %s: %+v", name, loc, c)
			}
		}
		if _, err := os.Stat(filepath.Join(storeB, name)); err != nil {
			t.Fatalf("not at node b: %v", err)
		}
		if got, _ := sha256File(ArchivePath(row)); got != sum {
			t.Fatalf("main copy checksum %s != %s", got, sum)
		}
		rows = append(rows, row)
	}
	if err := PruneLocal(p, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if err := PruneRemote(p, func(string) {}); err != nil {
		t.Fatal(err)
	}
	// home keeps 2: the oldest is gone from node a; main and node b keep 1 each (the newest).
	if _, err := os.Stat(filepath.Join(storeA, rows[0].Filename)); !os.IsNotExist(err) {
		t.Fatalf("oldest still at home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storeA, rows[1].Filename)); err != nil {
		t.Fatalf("second archive pruned at home: %v", err)
	}
	if b, _ := models.GetBackupByID(conn, rows[0].ID); b != nil {
		t.Fatalf("oldest archive still listed: %+v", b.Copies)
	}
	mid, _ := models.GetBackupByID(conn, rows[1].ID)
	if mid == nil || !copyOK(mid, "node:a") || copyOK(mid, "main") || copyOK(mid, "node:b") {
		t.Fatalf("middle archive copies: %+v", mid)
	}
	if _, err := os.Stat(ArchivePath(rows[1])); !os.IsNotExist(err) {
		t.Fatalf("middle archive still on main: %v", err)
	}
	last, _ := models.GetBackupByID(conn, rows[2].ID)
	for _, loc := range []string{"node:a", "main", "node:b"} {
		if !copyOK(last, loc) {
			t.Fatalf("newest archive lost its %s copy", loc)
		}
	}
}
