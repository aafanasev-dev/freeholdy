package models

import (
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

func TestProjectRoundTripCascadeAndPorts(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.Prepare(conn, nil); err != nil {
		t.Fatal(err)
	}
	p := NewProject("web")
	p.LocalPort = Int(8100)
	p.Subdomain = Str("web.example.com")
	if err := p.Insert(conn); err != nil {
		t.Fatal(err)
	}
	(&ComposeService{ProjectID: p.ID, Name: "api", Exposed: true, LocalPort: Int(8101), ContainerName: "c"}).Insert(conn)
	(&ProjectVersion{ProjectID: p.ID, Version: 1, LocalPort: Int(8102), Status: VersionActive}).Insert(conn)
	UpsertEnvFile(conn, p.ID, "", "A=1")
	UpsertEnvFile(conn, p.ID, "", "A=2")

	got, err := GetProject(conn, "web")
	if err != nil || got.EffectiveDomain() != "web.example.com" || *got.ContainerPort != 80 || got.BackupLimit != 5 {
		t.Fatalf("GetProject = %+v, %v", got, err)
	}
	if e, _ := GetEnvFile(conn, p.ID, ""); e == nil || e.Content != "A=2" {
		t.Fatalf("env upsert = %+v", e)
	}
	used, _ := UsedPorts(conn)
	if !used[8100] || !used[8101] || !used[8102] {
		t.Fatalf("UsedPorts = %v", used)
	}
	if last, _ := LastDeployedAt(conn, p.ID); !last.Valid() {
		t.Fatal("LastDeployedAt empty")
	}
	if err := DeleteProject(conn, p.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	conn.QueryRow(`SELECT (SELECT count(*) FROM compose_services) + (SELECT count(*) FROM project_versions)
		+ (SELECT count(*) FROM project_env_files)`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d child rows survived the delete", n)
	}
}
