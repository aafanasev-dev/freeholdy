package plugin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

func write(t *testing.T, path, content string) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscovery(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "none.env"))
	root := t.TempDir()
	config.S.PluginsDir = root
	write(t, root+"/web/plugin.json", `{"description": "d", "container_port": "8080", "interactive": 1, "category": "message brokers"}`)
	write(t, root+"/web/Dockerfile", "FROM x")
	write(t, root+"/web/ABOUT.md", "# About")
	write(t, root+"/pg/plugin.json", `{"name": "PostgreSQL", "deploy_mode": "compose", "domain_prefix": "{project}", "type": "weird", "category": "Games"}`)
	write(t, root+"/pg/docker-compose.yml", "services: {}")
	write(t, root+"/pg/install.sh", "#!/bin/sh")
	write(t, root+"/pg/sub/file", "x")
	write(t, root+"/bad/plugin.json", `{"domain_prefix": "-x"}`)
	write(t, root+"/bad/Dockerfile", "FROM x")
	write(t, root+"/nofile/plugin.json", `{}`)
	write(t, root+"/apex/plugin.json", `{"domain_prefix": null, "type": "system"}`)
	write(t, root+"/apex/Dockerfile", "FROM x")

	ps := List()
	if len(ps) != 3 || ps[0].Name != "apex" || ps[1].Name != "PostgreSQL" || ps[2].Name != "web" {
		t.Fatalf("List = %+v", ps)
	}
	web := Get("web")
	if *web.ContainerPort != 8080 || web.Interactive || web.About != "# About" || web.Type != "plugin" || web.DomainPrefix != nil {
		t.Fatalf("web = %+v", web)
	}
	pg := Get("pg")
	if pg.ContainerPort != nil || pg.Type != "plugin" || *pg.ResolveDomainPrefix("db1") != "db1" || !pg.HasInstall {
		t.Fatalf("pg = %+v", pg)
	}
	if web.Category != "Message Brokers" || pg.Category != "Others" {
		t.Fatalf("categories web=%q pg=%q", web.Category, pg.Category)
	}
	if apex := Get("apex"); *apex.DomainPrefix != "" || apex.Type != "system" || apex.Category != "Others" {
		t.Fatalf("apex = %+v", apex)
	}
	if Get("../etc") != nil || Get("..") != nil || Get("bad") != nil {
		t.Fatal("traversal or invalid plugin resolved")
	}
	dst := t.TempDir()
	if _, err := StageCompose(pg, dst); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"docker-compose.yml", "install.sh", "sub/file"} {
		if _, err := os.Stat(filepath.Join(dst, f)); err != nil {
			t.Errorf("%s not staged", f)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "plugin.json")); err == nil {
		t.Error("plugin.json staged")
	}
}
