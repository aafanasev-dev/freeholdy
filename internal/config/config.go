// Package config loads freeholdy's settings: the same keys and defaults the Python
// server's app/config.py (pydantic-settings) used, read from `.env` in the working
// directory and overridden by process environment variables.
//
// BaseDomain and CORSOrigins can change at runtime (the base-domain move,
// internal/services/domain), so they are read through accessors guarded by a lock;
// every other field is fixed after Load.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Settings mirrors app/config.py field for field.
type Settings struct {
	DataDir               string
	NginxConfigsDir       string
	NginxSitesAvailable   string
	NginxSitesEnabled     string
	NginxStreamsDir       string
	NginxStreamSocketDir  string
	StreamSNIPort         int
	DockerfilesDir        string
	ComposeDir            string
	ProjectsDir           string
	PluginsDir            string
	PortRangeStart        int
	PortRangeEnd          int
	DefaultBackupLimit    int
	VolumeHelperImage     string
	DefaultBackupKeep     int
	BackupTransferTimeout int
	CertbotEmail          string
	CertbotWebroot        string
	Host                  string
	Port                  int
	Debug                 bool

	// WireGuard hub for FreeholdyNode agents.
	WGPort int // WG_PORT: the UDP port nodes dial (default 51820)
	// WGEndpoint (WG_ENDPOINT) is the host:port nodes dial; "" = api.<BASE_DOMAIN>:<WG_PORT>.
	WGEndpoint string
	// WGDisabled (WG_DISABLED) runs the node registry without managing a WireGuard
	// interface: for local testing, where agents listen on loopback.
	WGDisabled bool
	// NodeAutoUpdate (NODE_AUTO_UPDATE, default true): nodes update their agent to this
	// server's version on their next heartbeat.
	NodeAutoUpdate bool

	// EnvFile is the .env this configuration was read from (backup targets and the
	// base-domain move read and rewrite it themselves).
	EnvFile string

	mu          sync.RWMutex
	baseDomain  string
	corsOrigins []string
}

// S is the process-wide configuration, set by Load.
var S = defaults()

func defaults() *Settings {
	return &Settings{
		DataDir:               "data",
		NginxConfigsDir:       "nginx_configs",
		NginxSitesAvailable:   "/etc/nginx/sites-available",
		NginxSitesEnabled:     "/etc/nginx/sites-enabled",
		NginxStreamsDir:       "/etc/nginx/freeholdy-streams",
		NginxStreamSocketDir:  "/var/lib/freeholdy-nginx",
		StreamSNIPort:         5432,
		DockerfilesDir:        "dockerfiles",
		ComposeDir:            "compose",
		ProjectsDir:           "projects",
		PluginsDir:            "plugins",
		PortRangeStart:        8100,
		PortRangeEnd:          9000,
		DefaultBackupLimit:    5,
		VolumeHelperImage:     "alpine",
		DefaultBackupKeep:     5,
		BackupTransferTimeout: 3600,
		CertbotEmail:          "admin@your_domain.com",
		CertbotWebroot:        "/var/www/certbot",
		Host:                  "0.0.0.0",
		Port:                  8000,
		WGPort:                51820,
		NodeAutoUpdate:        true,
		EnvFile:               ".env",
		baseDomain:            "your_domain.com",
		corsOrigins: []string{
			"http://localhost:5173",
			"http://localhost:4173",
			"http://localhost:3000",
		},
	}
}

// Load reads envFile (missing is fine) and the process environment into S. Environment
// variables win over the file, as with pydantic-settings.
func Load(envFile string) error {
	s := defaults()
	s.EnvFile = envFile
	values := map[string]string{}
	if data, err := os.ReadFile(envFile); err == nil {
		for k, v := range ParseDotenv(string(data)) {
			values[k] = v
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", envFile, err)
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			values[k] = v
		}
	}
	if err := s.apply(values); err != nil {
		return err
	}
	s.injectBaseDomainOrigins()
	S = s
	return nil
}

func (s *Settings) apply(v map[string]string) error {
	str := func(key string, dst *string) {
		if x, ok := v[key]; ok {
			*dst = x
		}
	}
	var firstErr error
	num := func(key string, dst *int) {
		if x, ok := v[key]; ok {
			n, err := strconv.Atoi(strings.TrimSpace(x))
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s: not an integer: %q", key, x)
			}
			if err == nil {
				*dst = n
			}
		}
	}
	str("BASE_DOMAIN", &s.baseDomain)
	str("DATA_DIR", &s.DataDir)
	str("NGINX_CONFIGS_DIR", &s.NginxConfigsDir)
	str("NGINX_SITES_AVAILABLE", &s.NginxSitesAvailable)
	str("NGINX_SITES_ENABLED", &s.NginxSitesEnabled)
	str("NGINX_STREAMS_DIR", &s.NginxStreamsDir)
	str("NGINX_STREAM_SOCKET_DIR", &s.NginxStreamSocketDir)
	num("STREAM_SNI_PORT", &s.StreamSNIPort)
	str("DOCKERFILES_DIR", &s.DockerfilesDir)
	str("COMPOSE_DIR", &s.ComposeDir)
	str("PROJECTS_DIR", &s.ProjectsDir)
	str("PLUGINS_DIR", &s.PluginsDir)
	num("PORT_RANGE_START", &s.PortRangeStart)
	num("PORT_RANGE_END", &s.PortRangeEnd)
	num("DEFAULT_BACKUP_LIMIT", &s.DefaultBackupLimit)
	str("VOLUME_HELPER_IMAGE", &s.VolumeHelperImage)
	num("DEFAULT_BACKUP_KEEP", &s.DefaultBackupKeep)
	num("BACKUP_TRANSFER_TIMEOUT", &s.BackupTransferTimeout)
	str("CERTBOT_EMAIL", &s.CertbotEmail)
	str("CERTBOT_WEBROOT", &s.CertbotWebroot)
	str("HOST", &s.Host)
	num("PORT", &s.Port)
	num("WG_PORT", &s.WGPort)
	str("WG_ENDPOINT", &s.WGEndpoint)
	if x, ok := v["WG_DISABLED"]; ok {
		b, err := ParseBool(x)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("WG_DISABLED: %w", err)
		}
		s.WGDisabled = b
	}
	if x, ok := v["NODE_AUTO_UPDATE"]; ok {
		b, err := ParseBool(x)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("NODE_AUTO_UPDATE: %w", err)
		}
		s.NodeAutoUpdate = b
	}
	if x, ok := v["DEBUG"]; ok {
		b, err := ParseBool(x)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("DEBUG: %w", err)
		}
		s.Debug = b
	}
	if x, ok := v["CORS_ORIGINS"]; ok && strings.TrimSpace(x) != "" {
		var list []string
		if err := json.Unmarshal([]byte(x), &list); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("CORS_ORIGINS must be a JSON list of strings: %w", err)
			}
		} else {
			s.corsOrigins = list
		}
	}
	return firstErr
}

// ParseBool accepts what pydantic accepts for a bool setting.
func ParseBool(x string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(x)) {
	case "1", "true", "t", "yes", "y", "on":
		return true, nil
	case "0", "false", "f", "no", "n", "off", "":
		return false, nil
	}
	return false, fmt.Errorf("not a boolean: %q", x)
}

// The web UI is served at ui.{BASE_DOMAIN}; the apex is kept for clients served from the
// root domain. Both are put in front of the configured list, as app/config.py did.
func (s *Settings) injectBaseDomainOrigins() {
	for _, origin := range []string{"https://ui." + s.baseDomain, "https://" + s.baseDomain} {
		if !contains(s.corsOrigins, origin) {
			s.corsOrigins = append([]string{origin}, s.corsOrigins...)
		}
	}
}

// BaseDomain is the current base domain.
func (s *Settings) BaseDomain() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.baseDomain
}

// SetBaseDomain switches the base domain in memory and adds the new domain's UI origins
// to the CORS list. The old origins stay, so a browser tab still open on the old domain
// keeps working until the next restart.
func (s *Settings) SetBaseDomain(domain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.baseDomain = domain
	s.injectBaseDomainOrigins()
}

// CORSOrigins returns a copy of the allowed browser origins.
func (s *Settings) CORSOrigins() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.corsOrigins...)
}

// OriginAllowed reports whether a browser origin may call the API.
func (s *Settings) OriginAllowed(origin string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return contains(s.corsOrigins, origin)
}

func contains(list []string, x string) bool {
	for _, y := range list {
		if y == x {
			return true
		}
	}
	return false
}
