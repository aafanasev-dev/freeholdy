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
	want := []string{"sudo -n openssl", "sudo -n openssl", "sudo -n openssl", // pass 1: which certs exist
		"sudo nginx -t", "sudo nginx -s", "sudo certbot certonly", "sudo certbot certonly",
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

// scriptRunner answers certbot from a list of results (the last one repeats) and openssl
// from a fixed result; everything else succeeds silently.
type scriptRunner struct {
	certbot []runner.Result
	openssl runner.Result
	calls   []string
}

func (s *scriptRunner) Run(c runner.Cmd) runner.Result {
	line := strings.Join(c.Argv, " ")
	s.calls = append(s.calls, line)
	switch {
	case strings.HasPrefix(line, "sudo certbot"):
		r := s.certbot[0]
		if len(s.certbot) > 1 {
			s.certbot = s.certbot[1:]
		}
		return r
	case strings.HasPrefix(line, "sudo -n openssl"):
		return s.openssl
	}
	return runner.Result{}
}

func (s *scriptRunner) count(prefix string) int {
	n := 0
	for _, l := range s.calls {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func installScript(t *testing.T, s *scriptRunner) {
	old, oldDelay := runner.Default, certRetryDelay
	runner.Default, certRetryDelay = s, 0
	t.Cleanup(func() { runner.Default, certRetryDelay = old, oldDelay })
}

var busy = runner.Result{Code: 1, Stderr: "Another instance of Certbot is already running."}

func TestIssueCertRetriesWhileCertbotIsBusy(t *testing.T) {
	setupDirs(t)
	s := &scriptRunner{certbot: []runner.Result{busy, busy, {Stdout: "Successfully received certificate."}}}
	installScript(t, s)
	if ok, msg := IssueCert("ui.example.com"); !ok || !strings.Contains(msg, "Successfully") {
		t.Fatalf("IssueCert = %v %q", ok, msg)
	}
	if n := s.count("sudo certbot"); n != 3 {
		t.Fatalf("certbot ran %d times, want 3", n)
	}

	s = &scriptRunner{certbot: []runner.Result{busy}}
	installScript(t, s)
	if ok, _ := IssueCert("ui.example.com"); ok {
		t.Fatal("a certbot that stays busy must fail")
	}
	if n := s.count("sudo certbot"); n != certAttempts {
		t.Fatalf("certbot ran %d times, want %d", n, certAttempts)
	}

	// Any other failure is final at once.
	s = &scriptRunner{certbot: []runner.Result{{Code: 1, Stderr: "DNS problem"}}}
	installScript(t, s)
	if ok, _ := IssueCert("ui.example.com"); ok || s.count("sudo certbot") != 1 {
		t.Fatalf("DNS failure: ok=%v runs=%d", ok, s.count("sudo certbot"))
	}
}

func TestSetupKeepsHTTPSWithAValidCertificate(t *testing.T) {
	setupDirs(t)
	s := &scriptRunner{certbot: []runner.Result{busy},
		openssl: runner.Result{Stdout: "Certificate will not expire\n"}}
	installScript(t, s)
	conf := filepath.Join(config.S.NginxSitesAvailable, "freeholdy_webui.conf")

	// What pass 1 installs: HTTPS for the host that has a certificate, never HTTP-only.
	if got := InitialConfig("webui", []Endpoint{{Subdomain: "ui.example.com", LocalPort: 8100}},
		map[string]bool{"ui.example.com": true}); !strings.Contains(got, "listen 443 ssl;") || strings.Contains(got, "HTTP-only") {
		t.Fatalf("initial config:\n%s", got)
	}

	res := Setup("webui", []Endpoint{{Subdomain: "ui.example.com", LocalPort: 8100}})
	r := res.SSL["ui.example.com"]
	if !res.Success || !r.Success || !strings.Contains(r.Message, "kept the existing certificate") {
		t.Fatalf("result = %+v", res)
	}
	data, _ := os.ReadFile(conf)
	if !strings.Contains(string(data), "listen 443 ssl;\n    server_name ui.example.com") {
		t.Fatalf("final config:\n%s", data)
	}
	// A valid certificate means no waiting for a busy certbot: one attempt, then keep it.
	if n := s.count("sudo certbot"); n != 1 {
		t.Fatalf("certbot ran %d times with a valid certificate, want 1", n)
	}
	if ok, msg := EnsureCert("ui.example.com"); !ok || !strings.Contains(msg, "kept the existing certificate") {
		t.Fatalf("EnsureCert = %v %q", ok, msg)
	}
	if n := s.count("sudo certbot"); n != 2 {
		t.Fatalf("EnsureCert ran certbot %d times, want 1 more", n-1)
	}

	// Mixed: a host without a certificate stays HTTP-only next to the one that has it.
	mixed := InitialConfig("p", []Endpoint{{Subdomain: "a.example.com", LocalPort: 1}, {Subdomain: "b.example.com", LocalPort: 2}},
		map[string]bool{"a.example.com": true})
	if !strings.Contains(mixed, "listen 443 ssl;\n    server_name a.example.com") ||
		strings.Contains(mixed, "server_name b.example.com;\n\n    ssl_certificate") ||
		!strings.Contains(mixed, "server_name b.example.com") {
		t.Fatalf("mixed config:\n%s", mixed)
	}
}

func TestCertValidRefusesOddHosts(t *testing.T) {
	setupDirs(t)
	s := &scriptRunner{openssl: runner.Result{Stdout: "Certificate will not expire"}}
	installScript(t, s)
	for _, h := range []string{"../etc", "a/b.example.com", "x..example.com", "Example.com", "", "localhost"} {
		if CertValid(h) {
			t.Errorf("CertValid(%q) = true", h)
		}
	}
	if s.count("sudo -n openssl") != 0 {
		t.Fatalf("openssl ran for an invalid host: %v", s.calls)
	}
	if !CertValid("ui.example.com") {
		t.Fatal("valid host rejected")
	}
	// Success without openssl's positive answer is not proof.
	s.openssl = runner.Result{}
	if CertValid("ui.example.com") {
		t.Fatal("empty openssl output counted as valid")
	}
}
