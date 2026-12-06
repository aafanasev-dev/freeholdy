package nginx

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func setupDirs(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "none.env"))
	root := t.TempDir()
	config.S.ProjectsDir = filepath.Join(root, "projects")
	config.S.NginxConfigsDir = filepath.Join(root, "configs")
	config.S.NginxSitesAvailable = filepath.Join(root, "available")
	config.S.NginxSitesEnabled = filepath.Join(root, "enabled")
	config.S.NginxStreamsDir = filepath.Join(root, "streams")
	config.S.CertbotWebroot = filepath.Join(root, "webroot")
	for _, d := range []string{config.S.NginxSitesAvailable, config.S.NginxSitesEnabled, config.S.NginxStreamsDir} {
		os.MkdirAll(d, 0o755)
	}
}

func TestSetupThreePassAndPartialCertFailure(t *testing.T) {
	setupDirs(t)
	f := (&runner.Fake{}).On("sudo certbot certonly --webroot -w "+config.S.CertbotWebroot+
		" --non-interactive --agree-tos --email "+config.S.CertbotEmail+" -d bad.example.com",
		runner.Result{Code: 1, Stderr: "DNS problem"})
	defer f.Install()()

	res := Setup("demo", []Endpoint{
		{Subdomain: "ok.example.com", LocalPort: 8101},
		{Subdomain: "bad.example.com", LocalPort: 8102},
		{Subdomain: "pg.example.com", LocalPort: 8103, Proxy: "tcp", Service: "pg"},
	})
	if res.Success || res.Error != "" || res.SSL["bad.example.com"].Message != "DNS problem" {
		t.Fatalf("result = %+v", res)
	}
	if !reflect.DeepEqual(res.Hosts, []string{"ok.example.com", "bad.example.com", "pg.example.com"}) {
		t.Fatalf("hosts = %v", res.Hosts)
	}
	var verbs []string
	for _, l := range f.Lines() {
		verbs = append(verbs, strings.Join(strings.Fields(l)[:3], " "))
	}
	want := []string{"sudo nginx -t", "sudo nginx -s", "sudo certbot certonly", "sudo certbot certonly",
		"sudo certbot certonly", "sudo nginx -t", "sudo nginx -s"}
	if !reflect.DeepEqual(verbs, want) {
		t.Fatalf("commands = %v", verbs)
	}
	ssl, _ := os.ReadFile(filepath.Join(config.S.NginxSitesAvailable, "freeholdy_demo.conf"))
	if !strings.Contains(string(ssl), "listen 443 ssl;\n    server_name ok.example.com") ||
		strings.Contains(string(ssl), "bad.example.com") {
		t.Fatalf("ssl config:\n%s", ssl)
	}
	if link, err := os.Readlink(filepath.Join(config.S.NginxSitesEnabled, "freeholdy_demo.conf")); err != nil || !strings.HasSuffix(link, "available/freeholdy_demo.conf") {
		t.Fatalf("symlink = %q %v", link, err)
	}
	// TCP endpoint with a cert → SNI map + the shared listener.
	if _, err := os.Stat(filepath.Join(config.S.NginxStreamsDir, sniListenerName)); err != nil {
		t.Fatal("SNI listener not written")
	}
	RemoveConfig("demo")
	if _, err := os.Stat(filepath.Join(config.S.NginxStreamsDir, sniListenerName)); err == nil {
		t.Fatal("SNI listener should go with the last map")
	}
	if HasConfig("demo") {
		t.Fatal("config not removed")
	}
}

func TestSetupRefusesTCPWithoutStreamSupport(t *testing.T) {
	setupDirs(t)
	os.RemoveAll(config.S.NginxStreamsDir)
	f := &runner.Fake{}
	defer f.Install()()
	res := Setup("pg", []Endpoint{{Subdomain: "pg.example.com", LocalPort: 1, Proxy: "tcp"}})
	if !strings.HasPrefix(res.Error, "nginx stream support is not installed") || len(f.Calls) != 0 {
		t.Fatalf("res = %+v calls = %v", res, f.Lines())
	}
}
