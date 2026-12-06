package nginx

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

func configFilename(project string) string { return "freeholdy_" + project + ".conf" }

// writeConfig stores a project's vhost: a local backup copy, sites-available, and a
// sites-enabled symlink.
func writeConfig(project, content string) (string, error) {
	name := configFilename(project)
	if err := os.MkdirAll(config.S.NginxConfigsDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(config.S.NginxConfigsDir, name), []byte(content), 0o644); err != nil {
		return "", err
	}
	available := filepath.Join(config.S.NginxSitesAvailable, name)
	if err := os.WriteFile(available, []byte(content), 0o644); err != nil {
		return "", err
	}
	enabled := filepath.Join(config.S.NginxSitesEnabled, name)
	if _, err := os.Stat(enabled); err != nil {
		os.Remove(enabled) // a dangling link
		if err := os.Symlink(available, enabled); err != nil {
			return "", err
		}
	}
	return available, nil
}

func removeIfPresent(path string) {
	if _, err := os.Lstat(path); err == nil {
		os.Remove(path)
	}
}

// RemoveConfig deletes a project's vhost (all three copies) and its stream files.
func RemoveConfig(project string) {
	name := configFilename(project)
	removeIfPresent(filepath.Join(config.S.NginxSitesEnabled, name))
	removeIfPresent(filepath.Join(config.S.NginxSitesAvailable, name))
	removeIfPresent(filepath.Join(config.S.NginxConfigsDir, name))
	removeStream(project)
}

// HasConfig reports whether a project has a vhost installed.
func HasConfig(project string) bool {
	_, err := os.Stat(filepath.Join(config.S.NginxSitesAvailable, configFilename(project)))
	return err == nil
}

// ── stream (raw TCP) files ───────────────────────────────────────────────────

func streamConfPath(project string) string {
	return filepath.Join(config.S.NginxStreamsDir, configFilename(project))
}

func sniMapPath(project string) string {
	return filepath.Join(config.S.NginxStreamsDir, "sni", "freeholdy_"+project+".map")
}

func streamBackupPath(project string) string {
	return filepath.Join(config.S.NginxConfigsDir, "stream_"+configFilename(project))
}

func writeOrRemove(path, content string) error {
	if content != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(content), 0o644)
	}
	removeIfPresent(path)
	return nil
}

// syncSNIListener keeps the shared listener present exactly while any SNI map exists,
// so STREAM_SNI_PORT is bound only when something uses it.
func syncSNIListener() error {
	maps, _ := filepath.Glob(filepath.Join(config.S.NginxStreamsDir, "sni", "*.map"))
	content := ""
	if len(maps) > 0 {
		content = SNIListenerConfig()
	}
	return writeOrRemove(filepath.Join(config.S.NginxStreamsDir, sniListenerName), content)
}

func writeStream(project string, tcp []Endpoint, certOK map[string]bool) (bool, error) {
	conf, smap := StreamConfig(project, tcp, certOK)
	if err := writeOrRemove(streamConfPath(project), conf); err != nil {
		return false, err
	}
	if err := writeOrRemove(sniMapPath(project), smap); err != nil {
		return false, err
	}
	writeOrRemove(streamBackupPath(project), conf) // convenience copy; never fatal
	if err := syncSNIListener(); err != nil {
		return false, err
	}
	return conf != "", nil
}

func removeStream(project string) {
	removeIfPresent(streamConfPath(project))
	removeIfPresent(sniMapPath(project))
	removeIfPresent(streamBackupPath(project))
	if StreamSupported() {
		syncSNIListener()
	}
}

// ── nginx and certbot commands ───────────────────────────────────────────────

// TestConfig is `sudo nginx -t`.
func TestConfig() (bool, string) {
	r := runner.Run("sudo", "nginx", "-t")
	return r.OK(), strings.TrimSpace(r.Stderr)
}

// Reload is `sudo nginx -s reload`.
func Reload() (bool, string) {
	r := runner.Run("sudo", "nginx", "-s", "reload")
	return r.OK(), strings.TrimSpace(r.Stderr)
}

// IssueCert requests a certificate with certbot's webroot authenticator. Webroot, not
// --nginx: freeholdy owns the nginx files, and the nginx plugin's checkpoint/revert
// rewriting fights that ownership and can leave a checkpoint that breaks all later
// issuance.
func IssueCert(host string) (bool, string) {
	os.MkdirAll(filepath.Join(config.S.CertbotWebroot, ".well-known", "acme-challenge"), 0o755)
	r := runner.Run("sudo", "certbot", "certonly",
		"--webroot", "-w", config.S.CertbotWebroot,
		"--non-interactive", "--agree-tos",
		"--email", config.S.CertbotEmail,
		"-d", host)
	return r.OK(), strings.TrimSpace(r.Stdout + r.Stderr)
}

// CertResult is one hostname's certbot outcome.
type CertResult struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SetupResult is setup_nginx's result. SSL lists hostnames in endpoint order (Hosts).
type SetupResult struct {
	Success bool
	SSL     map[string]CertResult
	Hosts   []string
	Error   string
}

// Setup is the full three-pass nginx + TLS setup for a project's endpoints: HTTP config
// and reload (so the ACME challenge is served), a certificate per hostname, then the SSL
// config (for hostnames that got one) and the stream files, and a final reload.
func Setup(project string, endpoints []Endpoint) SetupResult {
	res := SetupResult{SSL: map[string]CertResult{}}
	var tcp []Endpoint
	for _, e := range endpoints {
		if e.isTCP() {
			tcp = append(tcp, e)
		}
	}
	if len(tcp) > 0 && !StreamSupported() {
		res.Error = "nginx stream support is not installed — run " +
			"`sudo bash scripts/setup_nginx_stream.sh` on the server first"
		return res
	}

	if _, err := writeConfig(project, HTTPConfig(endpoints)); err != nil {
		res.Error = "nginx config write failed: " + err.Error()
		return res
	}
	if ok, msg := TestConfig(); !ok {
		res.Error = "nginx config test failed: " + msg
		return res
	}
	Reload()

	allOK := true
	certOK := map[string]bool{}
	for _, e := range endpoints {
		ok, msg := IssueCert(e.Subdomain)
		if _, seen := res.SSL[e.Subdomain]; !seen {
			res.Hosts = append(res.Hosts, e.Subdomain)
		}
		res.SSL[e.Subdomain] = CertResult{ok, msg}
		if !ok {
			allOK = false
		}
	}
	for h, r := range res.SSL {
		if r.Success {
			certOK[h] = true
		}
	}
	var sslParts []Endpoint
	for _, e := range endpoints {
		if certOK[e.Subdomain] {
			sslParts = append(sslParts, e)
		}
	}
	if len(sslParts) > 0 {
		if _, err := writeConfig(project, SSLConfig(project, sslParts)); err != nil {
			res.Error = "nginx config write failed: " + err.Error()
			return res
		}
	}
	wroteStream := false
	if StreamSupported() {
		var err error
		if wroteStream, err = writeStream(project, tcp, certOK); err != nil {
			res.Error = "nginx stream config write failed: " + err.Error()
			return res
		}
	}
	if len(sslParts) > 0 || wroteStream {
		if ok, msg := TestConfig(); ok {
			Reload()
		} else if wroteStream {
			// Most likely the stream side: pull it so nginx stays loadable.
			removeStream(project)
			if ok2, _ := TestConfig(); ok2 {
				Reload()
			}
			res.Error = "nginx stream config test failed: " + msg
			return res
		}
	}
	res.Success = allOK
	return res
}

// WriteSSLConfig rewrites a project's HTTPS config (certificates must exist) and reloads.
// Returns whether nginx accepted it.
func WriteSSLConfig(project string, endpoints []Endpoint) bool {
	if _, err := writeConfig(project, SSLConfig(project, endpoints)); err != nil {
		return false
	}
	ok, _ := TestConfig()
	if ok {
		Reload()
	}
	return ok
}

// WriteHTTPConfig rewrites a project's HTTP-only config and reloads (the blue/green switch
// for a project without a certificate).
func WriteHTTPConfig(project string, endpoints []Endpoint) bool {
	if _, err := writeConfig(project, HTTPConfig(endpoints)); err != nil {
		return false
	}
	ok, _ := TestConfig()
	if ok {
		Reload()
	}
	return ok
}
