package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// A compose service labelled freeholdy.stateless has no volume on purpose: it is left
// out of the writable_layer warning, other volume-less services are not.
func TestProjectWarningsStateless(t *testing.T) {
	initTestDB(t)
	config.S.ProjectsDir = filepath.Join(t.TempDir(), "projects")
	dir := filepath.Join(config.S.ProjectsDir, "mq")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	text := `services:
  amqp:
    image: rabbitmq
    volumes: ["data:/var/lib/rabbitmq"]
  ui:
    image: alpine/socat
    labels:
      freeholdy.stateless: "true"
  worker:
    image: busybox
volumes:
  data: {}
`
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	p := models.NewProject("mq")
	p.DeployMode = "compose"
	if err := p.Insert(DB); err != nil {
		t.Fatal(err)
	}
	for _, svc := range []string{"amqp", "ui", "worker"} {
		row := &models.ComposeService{ProjectID: p.ID, Name: svc, ContainerName: "freeholdy_mq_" + svc, Proxy: "http"}
		if err := row.Insert(DB); err != nil {
			t.Fatal(err)
		}
	}
	ws := ProjectWarnings(p)
	if len(ws) != 1 || ws[0].Code != WarnWritableLayer ||
		ws[0].Message != "No volume for worker: anything written inside these containers is lost on every redeploy and is not in any backup." {
		t.Fatalf("warnings = %+v", ws)
	}
}
