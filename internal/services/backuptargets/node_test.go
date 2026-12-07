package backuptargets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
)

// A node target driven through host.Local: the same commands the agent runs on a node.
func TestNodeTargetRoundTrip(t *testing.T) {
	dir := t.TempDir()
	config.Load(filepath.Join(dir, "absent.env"))
	t.Setenv("BACKUP_ENV_FILE", filepath.Join(dir, "absent.env"))
	store := filepath.Join(dir, "node", "node-backups")
	NodeTargets = func() []*Target {
		return []*Target{{Name: NodeTargetName("box1"), Type: "node", Host: "box1", Path: store, Node: host.Local{}, Online: true}}
	}
	defer func() { NodeTargets = nil }()

	tgt := Get("node:box1")
	if tgt == nil || NodeOf(tgt.Name) != "box1" || NodeOf("offsite") != "" {
		t.Fatalf("node target not listed: %+v", tgt)
	}
	pub := List()
	if len(pub) != 1 || pub[0].Type != "node" || pub[0].Online == nil || !*pub[0].Online {
		t.Fatalf("List = %+v", pub)
	}

	local := filepath.Join(dir, "main", "app-v1-20260101-000000.fhbak.tar")
	os.MkdirAll(filepath.Dir(local), 0o755)
	os.WriteFile(local, []byte(strings.Repeat("archive bytes ", 1000)), 0o644)

	ok, dest := tgt.Upload(local, filepath.Base(local))
	if !ok || dest != "node:box1:"+filepath.Join(store, filepath.Base(local)) {
		t.Fatalf("Upload = %v %q", ok, dest)
	}
	if ok, names, msg := tgt.ListRemote(); !ok || len(names) != 1 || names[0] != filepath.Base(local) {
		t.Fatalf("ListRemote = %v %v %q", ok, names, msg)
	}
	if ok, msg := tgt.Check(); !ok || !strings.Contains(msg, "1 file(s)") {
		t.Fatalf("Check = %v %q", ok, msg)
	}

	back := filepath.Join(dir, "fetched", "x.tar")
	if ok, msg := tgt.Download(filepath.Base(local), back); !ok {
		t.Fatalf("Download: %s", msg)
	}
	a, _ := os.ReadFile(local)
	b, _ := os.ReadFile(back)
	if string(a) != string(b) {
		t.Fatal("fetched archive differs")
	}
	if ok, _ := tgt.Download("../escape", back); ok {
		t.Fatal("a path outside the store was accepted")
	}
	if ok, _ := tgt.DeleteRemote(filepath.Base(local)); !ok {
		t.Fatal("DeleteRemote failed")
	}
	if _, err := os.Stat(filepath.Join(store, filepath.Base(local))); !os.IsNotExist(err) {
		t.Fatal("remote copy still there")
	}
}

func TestOnlyNodeTargetsDownload(t *testing.T) {
	rsync := &Target{Name: "offsite", Type: "rsync"}
	if rsync.CanDownload() {
		t.Fatal("rsync claims it can fetch back")
	}
	if ok, msg := rsync.Download("x.tar", "/tmp/x"); ok || !strings.Contains(msg, "only from node targets") {
		t.Fatalf("Download = %v %q", ok, msg)
	}
}
