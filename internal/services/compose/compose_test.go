package compose

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/services/scan"
)

// internal/testdata/golden/scan_compose.json was produced by the Python scan and
// compose_service modules.
type golden struct {
	Exposed []struct {
		In   string `json:"in"`
		Port *int   `json:"port"`
	} `json:"exposed"`
	WS []struct {
		In string `json:"in"`
		WS bool   `json:"ws"`
	} `json:"ws"`
	Compose map[string]struct {
		In       string    `json:"in"`
		Services []Service `json:"services"`
		Error    string    `json:"error"`
	} `json:"compose"`
	Override struct {
		Services []Service           `json:"services"`
		Env      map[string][]string `json:"env"`
		Text     string              `json:"text"`
	} `json:"override"`
	OverrideNoEnv string `json:"override_noenv"`
}

func load(t *testing.T) golden {
	data, err := os.ReadFile("../../testdata/golden/scan_compose.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestScanMatchesPython(t *testing.T) {
	g := load(t)
	for _, c := range g.Exposed {
		want := 0
		if c.Port != nil {
			want = *c.Port
		}
		if got := scan.ExposedPort(c.In); got != want {
			t.Errorf("ExposedPort(%q) = %d, want %d", c.In, got, want)
		}
	}
	for _, c := range g.WS {
		if got := scan.UsesWebsocket(c.In); got != c.WS {
			t.Errorf("UsesWebsocket(%q) = %v", c.In, got)
		}
	}
}

func TestParseServicesMatchesPython(t *testing.T) {
	for name, c := range load(t).Compose {
		got, err := ParseServices(c.In)
		if c.Error != "" {
			if err == nil || err.Error() != c.Error {
				t.Errorf("%s: err = %v, want %q", name, err, c.Error)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.Services) {
			gj, _ := json.Marshal(got)
			wj, _ := json.Marshal(c.Services)
			t.Errorf("%s:\n got  %s %v\n want %s", name, gj, err, wj)
		}
	}
}

func TestOverrideMatchesPython(t *testing.T) {
	g := load(t)
	if got := RenderOverride("demo", "127.0.0.1", g.Override.Services, g.Override.Env, nil); got != g.Override.Text {
		t.Errorf("override:\n%s\nwant:\n%s", got, g.Override.Text)
	}
	if got := RenderOverride("demo", "127.0.0.1", g.Override.Services[:1], nil, nil); got != g.OverrideNoEnv {
		t.Errorf("override (no env):\n%s\nwant:\n%s", got, g.OverrideNoEnv)
	}
}

// The freeholdy.stateless label, in both label forms.
func TestParseServicesStateless(t *testing.T) {
	got, err := ParseServices(`services:
  ui:
    image: alpine/socat
    ports: ["127.0.0.1::8080"]
    labels:
      freeholdy.stateless: "true"
  web:
    image: nginx
    labels: ["freeholdy.stateless=1", "freeholdy.proxy=tcp"]
  db:
    image: postgres
    labels:
      freeholdy.stateless: "no"
`)
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Stateless || !got[1].Stateless || got[2].Stateless || got[1].Proxy != "tcp" || got[0].Proxy != "http" {
		t.Fatalf("services = %+v", got)
	}
}
