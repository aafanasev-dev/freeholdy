package core

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func TestRewriteForProject(t *testing.T) {
	in := strings.Join([]string{
		"URL=https://shop.old.example",
		"MAIL=mail.old.example",
		"DB_HOST=freeholdy_shop_db",
		"VOL=shop_data",
		"PATH_X=/data/postgresql/shop/x",
		"OTHER=myshop shop-api SHOPPING",
		"BARE=shop",
	}, "\n")
	got := RewriteForProject(in, "shop", "store", "old.example", "new.example")
	want := strings.Join([]string{
		"URL=https://store.new.example",
		"MAIL=mail.new.example",
		"DB_HOST=freeholdy_store_db",
		"VOL=store_data",
		"PATH_X=/data/postgresql/store/x",
		"OTHER=myshop shop-api SHOPPING",
		"BARE=store",
	}, "\n")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	r := reviewEnv("", in, "shop", "store", "old.example", "new.example")
	if len(r.Changes) != 6 || r.Changes[0].Line != 1 || r.Changes[5].Line != 7 {
		t.Fatalf("changes = %+v", r.Changes)
	}
}

func TestDomainPrefixFor(t *testing.T) {
	cases := []struct {
		m    map[string]any
		want string // "" = nil
	}{
		{map[string]any{"deploy_mode": "dockerfile", "subdomain": "shop.ex.com"}, ""},
		{map[string]any{"deploy_mode": "dockerfile", "subdomain": "api-shop.ex.com"}, "api-store"},
		{map[string]any{"deploy_mode": "dockerfile", "subdomain": "fixed.ex.com"}, ""},
		{map[string]any{"deploy_mode": "compose", "services": []any{
			map[string]any{"name": "db", "exposed": true, "subdomain": "shop.ex.com"}}}, "store"},
		{map[string]any{"deploy_mode": "compose", "services": []any{
			map[string]any{"name": "web", "exposed": true, "subdomain": "web.shop.ex.com"},
			map[string]any{"name": "api", "exposed": true, "subdomain": "api.shop.ex.com"}}}, ""},
		{map[string]any{"deploy_mode": "compose", "services": []any{
			map[string]any{"name": "web", "exposed": true, "subdomain": "web.cloud-shop.ex.com"},
			map[string]any{"name": "api", "exposed": true, "subdomain": "api.cloud-shop.ex.com"}}}, "cloud-store"},
	}
	for i, c := range cases {
		got := domainPrefixFor(c.m, "shop", "store", "ex.com")
		if (got == nil) != (c.want == "") || (got != nil && *got != c.want) {
			t.Errorf("case %d: got %v, want %q", i, got, c.want)
		}
	}
}

// writeArchive builds a project archive with the given manifest and members.
func writeArchive(t *testing.T, path string, manifest map[string]any, members map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
		tw.Write(data)
	}
	m, _ := json.Marshal(manifest)
	add(backupManifest, m)
	for name, text := range members {
		data := []byte(text)
		if strings.HasSuffix(name, ".gz") {
			var gz bytes.Buffer
			w := gzip.NewWriter(&gz)
			w.Write(data)
			w.Close()
			data = gz.Bytes()
		}
		add(name, data)
	}
	tw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareFromBackup(t *testing.T) {
	initTestDB(t)
	defer (&runner.Fake{}).Install()()
	dir := t.TempDir()
	manifest := map[string]any{
		"format_version": 1, "scope": "project", "project": "shop", "deploy_mode": "dockerfile",
		"version": 3, "container_port": 8080, "subdomain": "shop.old.example", "base_domain": "old.example",
		"custom_domain": "shop.com",
		"images":        []any{map[string]any{"service": nil, "tag": "freeholdy_shop:v3", "file": "images/a.tar.gz"}},
		"volumes":       []any{map[string]any{"name": "shop_data", "label": "/data", "file": "volumes/shop_data.tar.gz", "anonymous": false, "bytes": 10}},
		"env":           []any{map[string]any{"file": "env/_project.env"}},
		"skipped":       []any{},
	}
	archive := filepath.Join(dir, "a.tar")
	writeArchive(t, archive, manifest, map[string]string{
		"images/a.tar.gz": "img", "volumes/shop_data.tar.gz": "vol",
		"env/_project.env":   "URL=https://shop.old.example\nKEEP=1\n",
		"project/Dockerfile": "FROM scratch\n", "project/.env": "HOST=shop.old.example\n",
	})

	plan, err := PrepareFromBackup("store", RestoreSource{UploadPath: archive}, "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.SourceVersion == nil || *plan.SourceVersion != 3 || plan.Volumes[0].Bytes != 10 {
		t.Fatalf("manifest numbers not read: %+v", plan)
	}
	if plan.SourceProject != "shop" || plan.Headless || len(plan.Volumes) != 1 || plan.Volumes[0].To != "store_data" {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Env) != 1 || len(plan.Env[0].Changes) != 1 || !strings.Contains(plan.Env[0].Content, "store.") {
		t.Fatalf("env review = %+v", plan.Env)
	}
	if plan.PluginEnv == nil || len(plan.PluginEnv.Changes) != 1 {
		t.Fatalf("plugin env = %+v", plan.PluginEnv)
	}
	if len(plan.Notes) < 2 {
		t.Fatalf("custom domain note missing: %v", plan.Notes)
	}

	// A taken name is a 409; a database archive and an archive without images are 400s.
	taken := models.NewProject("taken")
	taken.Insert(DB)
	status := func(err error) int {
		var ae *apierr.Error
		if errors.As(err, &ae) {
			return ae.Status
		}
		return 0
	}
	if _, err := PrepareFromBackup("taken", RestoreSource{UploadPath: archive}, ""); status(err) != http.StatusConflict {
		t.Fatalf("taken name: %v", err)
	}
	dbArchive := filepath.Join(dir, "db.tar")
	writeArchive(t, dbArchive, map[string]any{"scope": "database"}, nil)
	if _, err := PrepareFromBackup("x1", RestoreSource{UploadPath: dbArchive}, ""); status(err) != http.StatusBadRequest {
		t.Fatalf("database archive: %v", err)
	}
	noImages := filepath.Join(dir, "n.tar")
	writeArchive(t, noImages, map[string]any{"scope": "project", "project": "shop", "images": []any{}}, nil)
	if _, err := PrepareFromBackup("x2", RestoreSource{UploadPath: noImages}, ""); status(err) != http.StatusBadRequest {
		t.Fatalf("archive without images: %v", err)
	}
	// Deploying with an unknown restore id is a 404; a prepared one is used up once.
	if _, _, err := DeployFromBackup("store", DeployRequest{RestoreID: "nope"}); status(err) != http.StatusNotFound {
		t.Fatalf("unknown restore id: %v", err)
	}
	if _, _, err := DeployFromBackup("other", DeployRequest{RestoreID: plan.RestoreID}); status(err) != http.StatusBadRequest {
		t.Fatalf("restore id for another name: %v", err)
	}
}
