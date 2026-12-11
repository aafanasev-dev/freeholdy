package core

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/nginx"
	"github.com/aafanasev-dev/freeholdy/internal/services/scan"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
)

// NextPort is the first free loopback port, considering dockerfile projects, compose
// services and blue/green version rows (projects.py::_next_port).
func NextPort(reserved map[int]bool) (int, error) {
	used, err := models.UsedPorts(DB)
	if err != nil {
		return 0, err
	}
	for port := config.S.PortRangeStart; port < config.S.PortRangeEnd; port++ {
		if !used[port] && !reserved[port] {
			return port, nil
		}
	}
	return 0, apierr.New(http.StatusInternalServerError, "No free ports available in configured range")
}

// AssertDomainAvailable is a 409 when domain is already some other component's custom
// domain or auto subdomain. excludeProject/excludeService (0 = none) skip the component
// being edited, so re-setting its own domain is fine.
func AssertDomainAvailable(domain string, excludeProject, excludeService int64) error {
	var n int
	if err := DB.QueryRow(`SELECT count(*) FROM projects WHERE (custom_domain = ? OR subdomain = ?) AND id != ?`,
		domain, domain, excludeProject).Scan(&n); err != nil {
		return err
	}
	var m int
	if err := DB.QueryRow(`SELECT count(*) FROM compose_services WHERE (custom_domain = ? OR subdomain = ?) AND id != ?`,
		domain, domain, excludeService).Scan(&m); err != nil {
		return err
	}
	if n+m > 0 {
		return apierr.Newf(http.StatusConflict, "Domain '%s' is already in use by another component", domain)
	}
	return nil
}

// ValidateProjectName slug-validates a name as a 422.
func ValidateProjectName(name string) error {
	if err := validate.Slug(name); err != nil {
		return apierr.New(http.StatusUnprocessableEntity, err.Error())
	}
	return nil
}

// NextDisplayOrder is the display_order a new project gets: one below the current
// minimum, so new rows land on top of the manual order. Backups tiles share that scale
// (backup_display_order), so they count too.
func NextDisplayOrder() int {
	var lowest *int
	DB.QueryRow(`SELECT min(v) FROM (SELECT display_order AS v FROM projects
		UNION ALL SELECT backup_display_order FROM projects WHERE backup_display_order IS NOT NULL)`).Scan(&lowest)
	if lowest == nil {
		return 0
	}
	return *lowest - 1
}

// GetOrCreateProject returns the project row, creating an empty pending one (committed)
// when it does not exist yet — what makes a deploy auto-create. created reports a new row.
func GetOrCreateProject(name string) (*models.Project, bool, error) {
	p, err := models.GetProject(DB, name)
	if err != nil || p != nil {
		return p, false, err
	}
	if err := ValidateProjectName(name); err != nil {
		return nil, false, err
	}
	p = models.NewProject(name)
	p.DisplayOrder = NextDisplayOrder()
	if err := p.Insert(DB); err != nil {
		return nil, false, err
	}
	return p, true, nil
}

// ApplyDeployEnv stores dotenv text supplied with a deploy. Blank text leaves any stored
// env untouched. Returns whether anything was stored.
func ApplyDeployEnv(p *models.Project, content *string) (bool, error) {
	if content == nil || strings.TrimSpace(*content) == "" {
		return false, nil
	}
	return true, models.UpsertEnvFile(DB, p.ID, env.ProjectScope, *content)
}

const nginxPermissionDetail = "Permission denied writing nginx config — run freeholdy with sudo or grant write access to nginx dirs"

// nginxFailure turns a failed nginx setup into the HTTP 500 the Python server raised.
func nginxFailure(msg string) error {
	if strings.Contains(strings.ToLower(msg), "permission denied") {
		return apierr.New(http.StatusInternalServerError, nginxPermissionDetail)
	}
	return apierr.New(http.StatusInternalServerError, msg)
}

func joinNonEmpty(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}

// ProvisionDockerfile wires a project as a single-container project: deploy mode, a
// loopback port + subdomain + docker names (each only when not set yet), and nginx/SSL.
// Idempotent. containerPort comes from EXPOSE or a plugin manifest; domainPrefix
// overrides the subdomain label (nil = the project name, "" = the apex). Saves on
// success; on an nginx failure the row is left as it was and a 500 is returned.
func ProvisionDockerfile(p *models.Project, containerPort *int, domainPrefix *string) error {
	snapshot := *p
	name := p.Name
	p.DeployMode = "dockerfile"
	if p.LocalPort == nil {
		port, err := NextPort(nil)
		if err != nil {
			*p = snapshot
			return err
		}
		p.LocalPort = &port
	}
	if p.Subdomain == nil || *p.Subdomain == "" {
		label := name
		if domainPrefix != nil {
			label = *domainPrefix
		}
		p.Subdomain = strPtr(joinNonEmpty(label, config.S.BaseDomain()))
	}
	if p.ImageName == nil || *p.ImageName == "" {
		p.ImageName = strPtr("freeholdy_" + name + ":latest")
	}
	if p.ContainerName == nil || *p.ContainerName == "" {
		p.ContainerName = strPtr("freeholdy_" + name)
	}
	if containerPort != nil {
		p.ContainerPort = intPtr(*containerPort)
	}
	res := nginx.Setup(name, []nginx.Endpoint{{Upstream: HostFor(p).BindIP(), Subdomain: p.EffectiveDomain(), LocalPort: *p.LocalPort, Websocket: p.Websocket}})
	if res.Error != "" {
		*p = snapshot
		nginx.RemoveConfig(name)
		return nginxFailure(res.Error)
	}
	if res.SSL[p.EffectiveDomain()].Success {
		p.SSLEnabled = true
	}
	return p.Save(DB)
}

// ProvisionDockerfileHeadless wires a project as a headless dockerfile project (no
// EXPOSE): docker names but no port, subdomain, vhost or certificate. A project that was
// exposed loses its nginx config here. Saves.
func ProvisionDockerfileHeadless(p *models.Project) error {
	name := p.Name
	wasExposed := p.LocalPort != nil
	p.DeployMode = "dockerfile"
	p.LocalPort = nil
	p.ContainerPort = nil
	p.Subdomain = nil
	p.CustomDomain = nil
	p.SSLEnabled = false
	p.Websocket = false
	if p.ImageName == nil || *p.ImageName == "" {
		p.ImageName = strPtr("freeholdy_" + name + ":latest")
	}
	if p.ContainerName == nil || *p.ContainerName == "" {
		p.ContainerName = strPtr("freeholdy_" + name)
	}
	if err := p.Save(DB); err != nil {
		return err
	}
	if wasExposed {
		var details, errs []string
		TeardownNginx(name, &details, &errs)
		for _, e := range errs {
			log.Printf("headless provision of '%s': %s", name, e)
		}
	}
	return nil
}

// ApplyWebsocket sets an exposed dockerfile project's WebSocket flag, regenerating its SSL
// vhost when it changed. The caller saves.
func ApplyWebsocket(p *models.Project, ws bool) {
	if ws == p.Websocket {
		return
	}
	p.Websocket = ws
	if p.SSLEnabled && p.LocalPort != nil {
		nginx.WriteSSLConfig(p.Name, []nginx.Endpoint{{Upstream: HostFor(p).BindIP(), Subdomain: p.EffectiveDomain(), LocalPort: *p.LocalPort, Websocket: ws}})
	}
}

// Manifest file names in precedence order: compose wins over a Dockerfile.
var composeManifests = []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"}

// DetectManifest scans a project root: ("compose", path), ("dockerfile", path) or ("", "").
func DetectManifest(baseDir string) (string, string) {
	for _, n := range composeManifests {
		if p := filepath.Join(baseDir, n); isFile(p) {
			return "compose", p
		}
	}
	if p := filepath.Join(baseDir, "Dockerfile"); isFile(p) {
		return "dockerfile", p
	}
	return "", ""
}

func readText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(data), "�"), nil
}

func provisionFromDockerfile(p *models.Project, path string) error {
	if ok, msg := docker.ValidateDockerfile(path); !ok {
		return apierr.New(http.StatusBadRequest, msg)
	}
	text, err := readText(path)
	if err != nil {
		return err
	}
	port := scan.ExposedPort(text)
	if port == 0 {
		if err := ProvisionDockerfileHeadless(p); err != nil {
			return err
		}
		p.DockerfilePath = strPtr(path)
		return p.Save(DB)
	}
	if err := ProvisionDockerfile(p, &port, nil); err != nil {
		return err
	}
	p.DockerfilePath = strPtr(path)
	ApplyWebsocket(p, scan.UsesWebsocket(text))
	return p.Save(DB)
}

// Autoprovision scans baseDir's root for a manifest and provisions the project from it.
// Returns the detected mode ("" = no manifest: a plain file sync). Provisioning clears the
// recorded git origin and stamps source "folder"; DeployFromGit re-stamps both.
func Autoprovision(p *models.Project, baseDir string) (string, error) {
	mode, manifest := DetectManifest(baseDir)
	if mode == "" {
		return "", nil
	}
	p.GitURL, p.GitBranch = nil, nil
	p.Source = strPtr("folder")
	if (p.DeployMode == "dockerfile" || p.DeployMode == "compose") && p.DeployMode != mode {
		return "", apierr.Newf(http.StatusBadRequest,
			"Project '%s' is already a %s project — remove and recreate it to change the deploy mode.",
			p.Name, p.DeployMode)
	}
	if mode == "compose" {
		text, err := readText(manifest)
		if err != nil {
			return "", err
		}
		if _, err := ProvisionCompose(p, text, nil); err != nil {
			return "", err
		}
		return mode, nil
	}
	return mode, provisionFromDockerfile(p, manifest)
}

// ── compose ──────────────────────────────────────────────────────────────────────

// ValidateTCPSettings is a 400 unless the project's nginx-stream.json describes a
// listener nginx can own (compose.py::validate_tcp_settings).
func ValidateTCPSettings(p *models.Project) error {
	st := nginx.LoadStreamSettings(p.Name)
	sniPort := config.S.StreamSNIPort
	port := 0
	if st.PublicPort != nil {
		port = *st.PublicPort
	}
	if !st.SNI && port == 0 {
		return apierr.Newf(http.StatusBadRequest,
			"%s: enable SNI or set a public_port — a TCP service needs at least one way in", nginx.StreamSettingsName)
	}
	rows, err := DB.Query(`SELECT DISTINCT p.name FROM projects p JOIN compose_services s ON s.project_id = p.id
		WHERE s.proxy = 'tcp' AND p.id != ?`, p.ID)
	if err != nil {
		return err
	}
	var others []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		others = append(others, n)
	}
	rows.Close()
	other := map[string]nginx.StreamSettings{}
	for _, n := range others {
		other[n] = nginx.LoadStreamSettings(n)
	}
	pub := func(s nginx.StreamSettings) int {
		if s.PublicPort == nil {
			return 0
		}
		return *s.PublicPort
	}
	if st.SNI {
		for _, n := range others {
			if pub(other[n]) == sniPort {
				return apierr.Newf(http.StatusBadRequest,
					"Project '%s' already uses port %d as its public port, so it can't be the shared SNI port", n, sniPort)
			}
		}
	}
	if port != 0 {
		if port < 1024 || port > 65535 {
			return apierr.Newf(http.StatusBadRequest, "public_port %d must be within 1024-65535", port)
		}
		if config.S.PortRangeStart <= port && port < config.S.PortRangeEnd {
			return apierr.Newf(http.StatusBadRequest, "public_port %d is inside freeholdy's container port range %d-%d",
				port, config.S.PortRangeStart, config.S.PortRangeEnd-1)
		}
		if port == config.S.Port || port == 80 || port == 443 {
			return apierr.Newf(http.StatusBadRequest, "public_port %d is reserved", port)
		}
		sniInUse := st.SNI
		for _, n := range others {
			sniInUse = sniInUse || other[n].SNI
		}
		if port == sniPort && sniInUse {
			return apierr.Newf(http.StatusBadRequest, "public_port %d is the shared SNI port — pick another one", port)
		}
		for _, n := range others {
			if pub(other[n]) == port {
				return apierr.Newf(http.StatusBadRequest, "public_port %d is already used by project '%s'", port, n)
			}
		}
	}
	return nil
}

// ProvisionCompose wires a compose project from its compose file: service rows (recreated),
// loopback ports, the override file, and nginx/SSL for the exposed services. Custom
// domains and prior auto subdomains survive a re-provision. domainPrefix overrides the
// `{service}.{project}.{domain}` scheme. Returns the services with LocalPort filled for
// exposed ones. On failure the previous service rows and project row are put back.
func ProvisionCompose(p *models.Project, composeText string, domainPrefix *string) ([]compose.Service, error) {
	name := p.Name
	services, err := compose.ParseServices(composeText)
	if err != nil {
		return nil, apierr.New(http.StatusBadRequest, err.Error())
	}
	snapshot := *p
	p.DeployMode = "compose"

	old, err := models.ListServices(DB, p.ID)
	if err != nil {
		return nil, err
	}
	priorCustom := map[string]string{}
	priorSub := map[string]string{}
	for _, s := range old {
		if s.CustomDomain != nil && *s.CustomDomain != "" {
			priorCustom[s.Name] = *s.CustomDomain
		}
		if s.Subdomain != nil && *s.Subdomain != "" {
			priorSub[s.Name] = *s.Subdomain
		}
	}
	rollback := func() {
		DB.Exec(`DELETE FROM compose_services WHERE project_id = ?`, p.ID)
		for _, s := range old {
			s.Restore(DB)
		}
		*p = snapshot
		p.Save(DB)
	}
	for _, s := range old {
		if err := models.DeleteService(DB, s.ID); err != nil {
			rollback()
			return nil, err
		}
	}
	// The deploy mode must be on the row before env materializing reads it.
	if err := p.Save(DB); err != nil {
		rollback()
		return nil, err
	}

	exposedCount := 0
	for _, s := range services {
		if s.Exposed {
			exposedCount++
		}
	}
	reserved := map[int]bool{}
	var endpoints []nginx.Endpoint
	rows := map[string]*models.ComposeService{}
	for i := range services {
		svc := &services[i]
		containerName := fmt.Sprintf("freeholdy_%s_%s", name, svc.Name)
		if !svc.Exposed {
			row := &models.ComposeService{ProjectID: p.ID, Name: svc.Name, Exposed: false,
				ContainerName: containerName, Websocket: svc.Websocket, Proxy: "http"}
			if err := row.Insert(DB); err != nil {
				rollback()
				return nil, err
			}
			continue
		}
		port, err := NextPort(reserved)
		if err != nil {
			rollback()
			return nil, err
		}
		reserved[port] = true
		var subdomain string
		switch {
		case domainPrefix != nil && exposedCount == 1:
			subdomain = joinNonEmpty(*domainPrefix, config.S.BaseDomain())
		case domainPrefix != nil:
			subdomain = joinNonEmpty(svc.Name, *domainPrefix, config.S.BaseDomain())
		default:
			subdomain = priorSub[svc.Name]
			if subdomain == "" {
				subdomain = fmt.Sprintf("%s.%s.%s", svc.Name, name, config.S.BaseDomain())
			}
		}
		proxy := svc.Proxy
		if proxy == "" {
			proxy = "http"
		}
		row := &models.ComposeService{ProjectID: p.ID, Name: svc.Name, Exposed: true,
			Subdomain: strPtr(subdomain), LocalPort: intPtr(port), ContainerPort: svc.ContainerPort,
			ContainerName: containerName, Websocket: svc.Websocket, Proxy: proxy}
		if c, ok := priorCustom[svc.Name]; ok {
			row.CustomDomain = strPtr(c)
		}
		if err := row.Insert(DB); err != nil {
			rollback()
			return nil, err
		}
		svc.LocalPort = intPtr(port)
		rows[svc.Name] = row
		endpoints = append(endpoints, nginx.Endpoint{Upstream: HostOf(name).BindIP(), Subdomain: row.EffectiveDomain(), LocalPort: port,
			Websocket: svc.Websocket, Proxy: proxy, Service: svc.Name})
	}

	envFiles, err := env.Materialize(DB, p)
	if err != nil {
		rollback()
		return nil, err
	}
	plan, err := composeVolumePlan(name, absProjectDir(name), composeText)
	if err != nil {
		rollback()
		return nil, err
	}
	composePath, _, err := compose.WriteFiles(name, composeText, HostOf(name).BindIP(), services, envFiles, plan)
	if err != nil {
		rollback()
		return nil, err
	}
	p.ComposePath = strPtr(composePath)

	for _, e := range endpoints {
		if e.Proxy == "tcp" {
			if err := ValidateTCPSettings(p); err != nil {
				rollback()
				return nil, err
			}
			break
		}
	}
	if len(endpoints) > 0 {
		res := nginx.Setup(name, endpoints)
		if res.Error != "" {
			rollback()
			nginx.RemoveConfig(name)
			return nil, nginxFailure(res.Error)
		}
		for _, row := range rows {
			if res.SSL[row.EffectiveDomain()].Success {
				row.SSLEnabled = true
				if err := row.Save(DB); err != nil {
					return nil, err
				}
			}
		}
	}
	return services, p.Save(DB)
}

// ReapplyNginx re-renders a provisioned project's nginx config from its current rows and
// (re)issues certificates, updating ssl_enabled. skipped: the project has no endpoint.
func ReapplyNginx(p *models.Project) (res nginx.SetupResult, skipped bool, err error) {
	var endpoints []nginx.Endpoint
	var services []*models.ComposeService
	switch {
	case p.DeployMode == "compose":
		services, err = models.ListServices(DB, p.ID)
		if err != nil {
			return res, false, err
		}
		for _, s := range services {
			if s.Exposed && s.LocalPort != nil && *s.LocalPort != 0 {
				endpoints = append(endpoints, nginx.Endpoint{Upstream: HostFor(p).BindIP(), Subdomain: s.EffectiveDomain(), LocalPort: *s.LocalPort,
					Websocket: s.Websocket, Proxy: s.Proxy, Service: s.Name})
			}
		}
	case p.DeployMode == "dockerfile" && p.LocalPort != nil && *p.LocalPort != 0 && p.EffectiveDomain() != "":
		endpoints = []nginx.Endpoint{{Upstream: HostFor(p).BindIP(), Subdomain: p.EffectiveDomain(), LocalPort: *p.LocalPort, Websocket: p.Websocket}}
	}
	if len(endpoints) == 0 {
		return nginx.SetupResult{Success: true, SSL: map[string]nginx.CertResult{}}, true, nil
	}
	res = nginx.Setup(p.Name, endpoints)
	if p.DeployMode == "compose" {
		for _, s := range services {
			s.SSLEnabled = s.Exposed && res.SSL[s.EffectiveDomain()].Success
			if err := s.Save(DB); err != nil {
				return res, false, err
			}
		}
		return res, false, nil
	}
	p.SSLEnabled = res.SSL[p.EffectiveDomain()].Success
	return res, false, p.Save(DB)
}
