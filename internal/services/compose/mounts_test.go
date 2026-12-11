package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mountsCompose = `services:
  web:
    image: nginx
    volumes:
      - ./docker-data/mail:/var/mail
      - ./docker-data/mail:/srv/mirror
      - ./cmd.sh:/cmd.sh:ro
      - ./tls:/tls:ro
      - ./conf.yml:/etc/conf.yml
      - /cache
      - /etc/letsencrypt:/etc/letsencrypt:ro
      - ${DATA_DIR}:/srv/data
      - ../outside:/outside
      - data:/data
      - type: tmpfs
        target: /tmp
  db:
    image: postgres
    volumes:
      - type: volume
        target: /var/lib/postgresql/data
      - shared:/shared
      - ext:/ext
volumes:
  data:
  shared:
    name: some-global-name
  ext:
    external: true
`

func TestPlanVolumes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "conf.yml"), []byte("x"), 0o644)
	plan, err := PlanVolumes("demo", mountsCompose, dir, map[string][]string{
		"web": {"/cache", "/usr/share/nginx/html"},
		"db":  {"/var/lib/postgresql/data"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for svc, ms := range plan.Mounts {
		for _, m := range ms {
			got[svc+" "+m.Target] = m.Key + " " + m.From
		}
	}
	mailFrom := "path:" + filepath.Join(dir, "docker-data/mail")
	want := map[string]string{
		"web /var/mail":               "docker-data-mail " + mailFrom,
		"web /srv/mirror":             "docker-data-mail " + mailFrom,
		"web /cache":                  "web-cache anon",
		"web /usr/share/nginx/html":   "web-usr-share-nginx-html anon",
		"db /var/lib/postgresql/data": "db-var-lib-postgresql-data anon",
	}
	if len(got) != len(want) {
		t.Errorf("mounts = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
	if plan.Renamed["shared"] != "some-global-name" || len(plan.Renamed) != 1 {
		t.Errorf("renamed = %v", plan.Renamed)
	}
	kinds := map[string]string{}
	for _, u := range plan.Unmanaged {
		kinds[u.Source] = u.Kind
	}
	for src, kind := range map[string]string{"/etc/letsencrypt": "host_path", "${DATA_DIR}": "host_path",
		"../outside": "host_path", "ext": "external"} {
		if kinds[src] != kind {
			t.Errorf("unmanaged %s = %q, want %q (all: %v)", src, kinds[src], kind, plan.Unmanaged)
		}
	}
	names := plan.VolumeNames("demo")
	for _, n := range []string{"demo_docker-data-mail", "demo_web-cache", "demo_shared"} {
		if _, ok := names[n]; !ok {
			t.Errorf("VolumeNames lacks %s: %v", n, names)
		}
	}
}

func TestPlanVolumesKeyCollision(t *testing.T) {
	text := "services:\n  web:\n    image: x\n    volumes:\n      - ./data:/a\n      - /b\nvolumes:\n  data:\n"
	plan, err := PlanVolumes("demo", text, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, m := range plan.Mounts["web"] {
		keys[m.Target] = m.Key
	}
	if keys["/a"] != "data-2" || keys["/b"] != "web-b" {
		t.Errorf("keys = %v", keys)
	}
}

func TestRenderOverrideVolumes(t *testing.T) {
	plan := &VolumePlan{
		Mounts:  map[string][]Mount{"web": {{Key: "web-cache", Target: "/cache"}, {Key: "conf", Target: "/c", ReadOnly: true}}},
		Renamed: map[string]string{"shared": "old"},
	}
	text := RenderOverride("demo", "127.0.0.1", []Service{{Name: "web"}}, nil, plan)
	for _, want := range []string{
		"    volumes:\n    - web-cache:/cache\n    - conf:/c:ro\n",
		"volumes:\n  conf:\n    name: demo_conf\n    labels:\n      freeholdy.project: demo\n      freeholdy.volume: conf\n",
		"  shared:\n    name: demo_shared\n",
		"  web-cache:\n    name: demo_web-cache\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("override lacks %q:\n%s", want, text)
		}
	}
}

// An image VOLUME covered by the service's `tmpfs:` key gets no named volume: compose
// refuses a volume and a tmpfs on one target ("already mounted as services.x.tmpfs").
func TestPlanVolumesTmpfsCoversImageVolume(t *testing.T) {
	text := `services:
  broker:
    image: apache/kafka
    volumes:
      - data:/var/lib/kafka/data
    tmpfs:
      - /etc/kafka/secrets
      - /mnt/shared/config:size=64m
  mongo:
    image: mongo
    tmpfs: /data/configdb
volumes:
  data:
`
	plan, err := PlanVolumes("demo", text, t.TempDir(), map[string][]string{
		"broker": {"/etc/kafka/secrets", "/mnt/shared/config", "/var/lib/kafka/data"},
		"mongo":  {"/data/configdb", "/data/db"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for svc, ms := range plan.Mounts {
		for _, m := range ms {
			got = append(got, svc+" "+m.Target)
		}
	}
	if len(got) != 1 || got[0] != "mongo /data/db" {
		t.Fatalf("mounts = %v, want only mongo /data/db", got)
	}
}
