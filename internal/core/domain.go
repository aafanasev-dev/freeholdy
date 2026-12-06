package core

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
	"github.com/aafanasev-dev/freeholdy/internal/services/plugin"
)

// Moving the whole server to a new base domain — the port of domain_service.py. One
// server-wide background job: preflight (prove DNS by issuing the api.{new} cert while the
// old vhost keeps answering) → switch (.env, the API vhost, cert-manager.sh, settings in
// memory) → projects (re-base auto subdomains, re-run nginx/certbot) → webui (rebuild the
// bundle, which bakes the API URL). The job lives in memory only.

const (
	apiConfName        = "freeholdy.conf"
	webuiDeployTimeout = 30 * time.Minute
)

var alwaysMove = map[string]bool{"freeholdy-help": true}

// DomainJob is the state GET /system/domain/status reports.
type DomainJob struct {
	Status                string   `json:"status"`
	Phase                 string   `json:"phase"`
	Message               string   `json:"message"`
	OldDomain             string   `json:"old_domain"`
	NewDomain             string   `json:"new_domain"`
	ReconfigureProjects   bool     `json:"reconfigure_projects"`
	ReassignCustomDomains bool     `json:"reassign_custom_domains"`
	StartedAt             string   `json:"started_at"`
	FinishedAt            *string  `json:"finished_at"`
	Log                   []string `json:"log"`
}

var (
	domainMu  sync.Mutex
	domainJob *DomainJob
)

// ErrDomainUnchanged / ErrDomainBusy are mapped to 400 / 409 by the router.
var ErrDomainBusy = errors.New("a base domain change is already running")

func isoNow() string { return db.Now().ISO() }

// CurrentDomainJob is a copy of the job, or nil.
func CurrentDomainJob() *DomainJob {
	domainMu.Lock()
	defer domainMu.Unlock()
	if domainJob == nil {
		return nil
	}
	c := *domainJob
	c.Log = append([]string{}, domainJob.Log...)
	return &c
}

func dlog(msg string) {
	log.Printf("domain change: %s", msg)
	domainMu.Lock()
	defer domainMu.Unlock()
	if domainJob != nil {
		domainJob.Log = append(domainJob.Log, msg)
	}
}

func dphase(phase string) {
	domainMu.Lock()
	if domainJob != nil {
		domainJob.Phase = phase
	}
	domainMu.Unlock()
	dlog("── " + phase + " ──")
}

func dfinish(status, msg string) {
	domainMu.Lock()
	if domainJob != nil {
		domainJob.Status = status
		domainJob.Message = msg
		f := isoNow()
		domainJob.FinishedAt = &f
		if status == "done" {
			domainJob.Phase = "done"
		}
	}
	domainMu.Unlock()
	dlog(msg)
}

// StartDomainChange starts the job. Returns a *ValueError when the domain is unchanged
// and ErrDomainBusy when one is already running.
func StartDomainChange(newDomain string, reconfigure, reassignCustom bool) (*DomainJob, error) {
	old := config.S.BaseDomain()
	if newDomain == old {
		return nil, &ValueError{fmt.Sprintf("'%s' is already the base domain", newDomain)}
	}
	domainMu.Lock()
	if domainJob != nil && domainJob.Status == "running" {
		domainMu.Unlock()
		return nil, ErrDomainBusy
	}
	domainJob = &DomainJob{Status: "running", Phase: "preflight", OldDomain: old, NewDomain: newDomain,
		ReconfigureProjects: reconfigure, ReassignCustomDomains: reassignCustom, StartedAt: isoNow(), Log: []string{}}
	domainMu.Unlock()
	go runDomainChange(old, newDomain, reconfigure, reassignCustom)
	return CurrentDomainJob(), nil
}

// ── API vhost ───────────────────────────────────────────────────────────────────

func proxyLocation() string {
	return fmt.Sprintf(`    location / {
        proxy_pass         http://127.0.0.1:%d;
        proxy_set_header   Host              $host;
        proxy_set_header   X-Real-IP         $remote_addr;
        proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header   X-Forwarded-Proto $scheme;
        # WebSocket support (interactive plugin installs); long read timeout so an
        # idle install session isn't cut off while the user thinks / certbot runs.
        proxy_http_version 1.1;
        proxy_set_header   Upgrade           $http_upgrade;
        proxy_set_header   Connection        "upgrade";
        proxy_read_timeout 3600s;
    }
`, config.S.Port)
}

func acmeLocation() string {
	return fmt.Sprintf("    location /.well-known/acme-challenge/ {\n        root %s;\n    }\n", config.S.CertbotWebroot)
}

const uploadComment = "    # Chunked uploads send ~1 MiB pieces; this gives headroom over nginx's 1m default.\n    client_max_body_size 8m;\n\n"

// APIHTTPBlock is the port-80 API vhost for host.
func APIHTTPBlock(host string) string {
	return "server {\n    listen 80;\n" + "    server_name " + host + ";\n\n" + uploadComment +
		acmeLocation() + "\n" + proxyLocation() + "}\n"
}

// APISSLBlocks is the redirect + 443 API vhost for host.
func APISSLBlocks(host string) string {
	return "server {\n    listen 80;\n" + "    server_name " + host + ";\n\n" + acmeLocation() + "\n" +
		"    location / {\n        return 301 https://$host$request_uri;\n    }\n}\n\n" +
		"server {\n    listen 443 ssl;\n" + "    server_name " + host + ";\n\n" +
		"    ssl_certificate     /etc/letsencrypt/live/" + host + "/fullchain.pem;\n" +
		"    ssl_certificate_key /etc/letsencrypt/live/" + host + "/privkey.pem;\n" +
		"    ssl_protocols       TLSv1.2 TLSv1.3;\n\n" + uploadComment + proxyLocation() + "}\n"
}

func apiConfPaths() (string, string) {
	return filepath.Join(config.S.NginxSitesAvailable, apiConfName), filepath.Join(config.S.NginxSitesEnabled, apiConfName)
}

func readAPIConf() *string {
	path, _ := apiConfPaths()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	s := string(data)
	return &s
}

func writeRootFile(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o644); err == nil {
		return nil
	}
	cmd := exec.Command("sudo", "-n", "tee", path)
	cmd.Stdin = strings.NewReader(content)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cannot write %s: %s", path, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func applyAPIConf(content string, previous *string) error {
	path, link := apiConfPaths()
	if err := writeRootFile(path, content); err != nil {
		return err
	}
	if _, err := os.Lstat(link); err != nil {
		runner.Run("sudo", "-n", "ln", "-sf", path, link)
	}
	if ok, msg := nginx.TestConfig(); !ok {
		if previous != nil {
			writeRootFile(path, *previous)
			nginx.Reload()
		}
		return fmt.Errorf("nginx config test failed: %s", msg)
	}
	nginx.Reload()
	return nil
}

// ── .env and cert-manager.sh ────────────────────────────────────────────────────

var baseDomainLineRE = regexp.MustCompile(`^\s*(export\s+)?BASE_DOMAIN\s*=`)

func writeEnvBaseDomain(newDomain string) error {
	path := config.S.EnvFile
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = splitLines(string(data))
	}
	var out []string
	replaced := false
	for _, l := range lines {
		if baseDomainLineRE.MatchString(l) {
			if !replaced {
				out = append(out, "BASE_DOMAIN="+newDomain)
				replaced = true
			}
			continue
		}
		out = append(out, l)
	}
	if !replaced {
		out = append(out, "BASE_DOMAIN="+newDomain)
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o644)
}

// splitLines is str.splitlines() for \n / \r\n text.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

var certManagerAPIRE = regexp.MustCompile(`(?m)^( *)"api\.[^"]*"`)

func updateCertManager(newAPI string) {
	path := filepath.Join(filepath.Dir(config.S.EnvFile), "scripts", "cert-manager.sh")
	data, err := os.ReadFile(path)
	if err == nil {
		text := certManagerAPIRE.ReplaceAllString(string(data), `${1}"`+strings.ReplaceAll(newAPI, "$", "$$")+`"`)
		err = os.WriteFile(path, []byte(text), 0o755)
	}
	if err != nil {
		dlog(fmt.Sprintf("warning: could not update cert-manager.sh: %v", err))
	}
}

// ── projects ────────────────────────────────────────────────────────────────────

// RebaseHost maps x.{old} → x.{new} and {old} → {new}; anything else → "" (not moved).
func RebaseHost(host, old, new string) string {
	switch {
	case host == "":
		return ""
	case host == old:
		return new
	case strings.HasSuffix(host, "."+old):
		return host[:len(host)-len(old)] + new
	}
	return ""
}

func moveProject(p *models.Project, old, new string, reassignCustom bool) error {
	var changes []string
	rebase := func(sub, custom **string) {
		if moved := RebaseHost(deref(*sub), old, new); moved != "" {
			changes = append(changes, fmt.Sprintf("%s → %s", deref(*sub), moved))
			*sub = strPtr(moved)
		}
		if reassignCustom && deref(*custom) != "" {
			changes = append(changes, fmt.Sprintf("custom %s cleared", deref(*custom)))
			*custom = nil
		}
	}
	if p.DeployMode == "compose" {
		services, err := models.ListServices(DB, p.ID)
		if err != nil {
			return err
		}
		for _, s := range services {
			if !s.Exposed {
				continue
			}
			rebase(&s.Subdomain, &s.CustomDomain)
			if err := s.Save(DB); err != nil {
				return err
			}
		}
	} else {
		rebase(&p.Subdomain, &p.CustomDomain)
		if err := p.Save(DB); err != nil {
			return err
		}
	}
	res, skipped, err := ReapplyNginx(p)
	if err != nil {
		return err
	}
	if skipped {
		dlog(p.Name + ": no public endpoint — skipped")
		return nil
	}
	detail := strings.Join(changes, ", ")
	if detail == "" {
		detail = "unchanged hosts"
	}
	if res.Error != "" {
		dlog(fmt.Sprintf("%s: %s — nginx error: %s", p.Name, detail, res.Error))
		return nil
	}
	var failed []string
	for _, d := range sortedKeys(res.SSL) {
		if !res.SSL[d].Success {
			failed = append(failed, d)
		}
	}
	state := "SSL ok"
	if len(failed) > 0 {
		state = fmt.Sprintf("HTTP only for %s (cert failed — retry SSL later)", strings.Join(failed, ", "))
	}
	dlog(fmt.Sprintf("%s: %s — %s", p.Name, detail, state))
	return nil
}

func redeployWebUI(p *models.Project) error {
	pl := plugin.Get(p.Name)
	if pl == nil || pl.DeployMode != "dockerfile" || pl.Install == "" {
		dlog(p.Name + ": no matching plugin to re-stage — skipped")
		return nil
	}
	path, err := plugin.StageDockerfile(pl, compose.ProjectDir(p.Name))
	if err != nil {
		return err
	}
	p.DockerfilePath = strPtr(path)
	if err := p.Save(DB); err != nil {
		return err
	}
	dlog(fmt.Sprintf("%s: rebuilding against https://api.%s…", p.Name, config.S.BaseDomain()))
	key, err := BluegreenDeploy(p.ID, pl.Install, pl.Dir, "")
	if err != nil {
		return err
	}
	deadline := time.Now().Add(webuiDeployTimeout)
	for time.Now().Before(deadline) {
		job := jobs.Get(key)
		if job == nil || job.Status() != jobs.Running {
			break
		}
		time.Sleep(2 * time.Second)
	}
	job := jobs.Get(key)
	if job != nil && job.Status() == "done" {
		dlog(p.Name + ": rebuilt and live")
		return nil
	}
	lines := splitLines(jobs.Logs(key))
	if len(lines) > 15 {
		lines = lines[len(lines)-15:]
	}
	st := "no job"
	if job != nil {
		st = job.Status()
	}
	return fmt.Errorf("%s rebuild did not finish (%s)\n%s", p.Name, st, strings.Join(lines, "\n"))
}

func runDomainChange(old, new string, reconfigure, reassignCustom bool) {
	oldAPI, newAPI := "api."+old, "api."+new
	defer func() {
		if r := recover(); r != nil {
			log.Printf("base domain change failed: %v", r)
			dfinish("error", fmt.Sprintf("failed: %v", r))
		}
	}()
	dphase("preflight")
	previous := readAPIConf()
	if err := applyAPIConf(APIHTTPBlock(oldAPI)+"\n"+APIHTTPBlock(newAPI), previous); err != nil {
		dfinish("error", fmt.Sprintf("could not add %s to nginx: %v — nothing changed", newAPI, err))
		return
	}
	dlog(fmt.Sprintf("issuing a certificate for %s…", newAPI))
	if ok, msg := nginx.IssueCert(newAPI); !ok {
		if previous != nil {
			if err := applyAPIConf(*previous, nil); err != nil {
				dlog(fmt.Sprintf("warning: restoring the old API vhost failed: %v", err))
			}
		}
		if len(msg) > 1500 {
			msg = msg[len(msg)-1500:]
		}
		dfinish("error", fmt.Sprintf("certificate for %s failed — point DNS for %s and *.%s at this server and retry. Nothing was changed.\n%s",
			newAPI, newAPI, new, msg))
		return
	}
	dlog(fmt.Sprintf("certificate for %s issued", newAPI))

	dphase("switch")
	if err := applyAPIConf(APISSLBlocks(newAPI), previous); err != nil {
		dfinish("error", fmt.Sprintf("failed: %v", err))
		return
	}
	dlog(fmt.Sprintf("API vhost now serves https://%s only", newAPI))
	if err := writeEnvBaseDomain(new); err != nil {
		dfinish("error", fmt.Sprintf("failed: %v", err))
		return
	}
	config.S.SetBaseDomain(new)
	updateCertManager(newAPI)
	dlog("BASE_DOMAIN=" + new)

	dphase("projects")
	projects, err := models.ProjectsWhere(DB, `deploy_mode != 'pending' ORDER BY name`)
	if err != nil {
		dfinish("error", fmt.Sprintf("failed: %v", err))
		return
	}
	var webui []*models.Project
	for _, p := range projects {
		always := p.Type == "system" || alwaysMove[p.Name]
		if !(reconfigure || always) {
			continue
		}
		if err := moveProject(p, old, new, reassignCustom); err != nil {
			dlog(fmt.Sprintf("%s: failed — %v", p.Name, err))
		}
		if p.Type == "system" && p.DeployMode == "dockerfile" {
			webui = append(webui, p)
		}
	}
	if !reconfigure {
		dlog("other projects left on their current domains (reconfigure was off)")
	}
	dphase("webui")
	if len(webui) == 0 {
		dlog("no web UI project installed")
	}
	for _, p := range webui {
		if err := redeployWebUI(p); err != nil {
			dfinish("error", fmt.Sprintf("failed: %v", err))
			return
		}
	}
	dfinish("done", "base domain is now "+new)
}
