package nginx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

// internal/testdata/golden/nginx.json was rendered by the Python nginx_service.
type goldenCase struct {
	Name       string         `json:"name"`
	Project    string         `json:"project"`
	Parts      []Endpoint     `json:"parts"`
	Extra      *string        `json:"extra"`
	Stream     *string        `json:"stream"`
	CertOK     []string       `json:"cert_ok"`
	HTTP       string         `json:"http"`
	SSL        string         `json:"ssl"`
	StreamConf string         `json:"stream_conf"`
	SNIMap     string         `json:"sni_map"`
	Settings   StreamSettings `json:"settings"`
}

func TestRenderMatchesPython(t *testing.T) {
	data, err := os.ReadFile("../../testdata/golden/nginx.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Cases       []goldenCase `json:"cases"`
		SNIListener string       `json:"sni_listener"`
	}
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	config.Load(filepath.Join(t.TempDir(), "none.env"))
	config.S.ProjectsDir = t.TempDir()
	config.S.CertbotWebroot = "/var/www/certbot"
	config.S.NginxStreamsDir = "/etc/nginx/freeholdy-streams"
	config.S.NginxStreamSocketDir = "/run/freeholdy-nginx"
	config.S.StreamSNIPort = 5432

	for _, c := range g.Cases {
		dir := filepath.Join(config.S.ProjectsDir, c.Project)
		os.MkdirAll(dir, 0o755)
		if c.Extra != nil {
			os.WriteFile(filepath.Join(dir, extraConfName), []byte(*c.Extra), 0o644)
		}
		if c.Stream != nil {
			os.WriteFile(filepath.Join(dir, StreamSettingsName), []byte(*c.Stream), 0o644)
		}
		var tcp []Endpoint
		for _, p := range c.Parts {
			if p.isTCP() {
				tcp = append(tcp, p)
			}
		}
		ok := map[string]bool{}
		for _, s := range c.CertOK {
			ok[s] = true
		}
		conf, smap := StreamConfig(c.Project, tcp, ok)
		for _, chk := range []struct{ what, got, want string }{
			{"http", HTTPConfig(c.Parts), c.HTTP},
			{"ssl", SSLConfig(c.Project, c.Parts), c.SSL},
			{"stream", conf, c.StreamConf},
			{"sni map", smap, c.SNIMap},
		} {
			if chk.got != chk.want {
				t.Errorf("%s/%s:\n--- got\n%q\n--- want\n%q", c.Name, chk.what, chk.got, chk.want)
			}
		}
		gs, _ := json.Marshal(LoadStreamSettings(c.Project))
		ws, _ := json.Marshal(c.Settings)
		if string(gs) != string(ws) {
			t.Errorf("%s/settings: %s, want %s", c.Name, gs, ws)
		}
	}
	if got := SNIListenerConfig(); got != g.SNIListener {
		t.Errorf("sni listener:\n%q\nwant\n%q", got, g.SNIListener)
	}
}
