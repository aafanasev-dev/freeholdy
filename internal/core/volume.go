package core

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
)

// Docker volumes as a derived, project-scoped resource — the port of volume_service.py.
// Nothing is stored: a project's volumes are recomputed from docker and the compose file
// on every request. All volume I/O runs inside a helper container
// (`docker run --rm -v {volume}:/v {VOLUME_HELPER_IMAGE} …`), never on the host path,
// which is root-only.

var (
	// VolumeNameRE is docker's volume-name grammar, for names arriving in a URL.
	VolumeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	anonRE       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const (
	inspectTimeout = 15 * time.Second
	sizeTimeout    = 120 * time.Second
	archiveTimeout = 3600 * time.Second
	sizeCacheTTL   = 60 * time.Second
)

// VolumeInfo is one volume of a project (the API's VolumeInfo).
type VolumeInfo struct {
	Name       string   `json:"name"`
	Label      string   `json:"label"`
	Services   []string `json:"services"`
	Exists     bool     `json:"exists"`
	External   bool     `json:"external"`
	Anonymous  bool     `json:"anonymous"`
	SizeBytes  *int64   `json:"size_bytes"`
	SizeStatus string   `json:"size_status"`
	// Targets are the container paths it is mounted at right now (restore matching).
	Targets []string `json:"-"`
}

type sizeEntry struct {
	at   time.Time
	size *int64
}

var (
	sizeMu      sync.Mutex
	sizeCache   = map[string]sizeEntry{}
	sizePending = map[string]bool{}
)

func helperCmd(volume string, readOnly, stdin bool, args ...string) []string {
	mount := volume + ":/v"
	if readOnly {
		mount += ":ro"
	}
	cmd := []string{"docker", "run", "--rm"}
	if stdin {
		cmd = append(cmd, "-i")
	}
	cmd = append(cmd, "-v", mount, config.S.VolumeHelperImage)
	return append(cmd, args...)
}

func dockerShort(h host.Host, timeout time.Duration, args ...string) (bool, string) {
	r := h.Run(runner.Cmd{Argv: args, Timeout: timeout})
	if r.Err != nil {
		return false, r.Err.Error()
	}
	if r.Code != 0 {
		return false, strings.TrimSpace(r.Stderr)
	}
	return true, strings.TrimSpace(r.Stdout)
}

// ExistingVolumes is every volume the daemon knows.
func ExistingVolumes(h host.Host) map[string]bool {
	out := map[string]bool{}
	ok, text := dockerShort(h, inspectTimeout, "docker", "volume", "ls", "--format", "{{.Name}}")
	if ok {
		for _, n := range strings.Fields(text) {
			out[n] = true
		}
	}
	return out
}

type mount struct{ name, target string }

func containerVolumeMounts(h host.Host, container string) []mount {
	ok, text := dockerShort(h, inspectTimeout, "docker", "inspect", "-f", "{{json .Mounts}}", container)
	if !ok || text == "" {
		return nil
	}
	var raw []struct {
		Type        string
		Name        string
		Destination string
	}
	if json.Unmarshal([]byte(text), &raw) != nil {
		return nil
	}
	var out []mount
	for _, m := range raw {
		if m.Type == "volume" && m.Name != "" {
			out = append(out, mount{m.Name, m.Destination})
		}
	}
	return out
}

func composeLabelledVolumes(h host.Host, project string) map[string]string {
	return labelledVolumes(h, "com.docker.compose.project", "com.docker.compose.volume", project)
}

// freeholdyLabelledVolumes are the named volumes freeholdy created for a project
// (docker.NamedVolumeLines), name → key; found even while no container mounts them.
func freeholdyLabelledVolumes(h host.Host, project string) map[string]string {
	return labelledVolumes(h, docker.VolumeProjectLabel, docker.VolumeKeyLabel, project)
}

func labelledVolumes(h host.Host, projectLabel, keyLabel, project string) map[string]string {
	ok, text := dockerShort(h, inspectTimeout, "docker", "volume", "ls",
		"--filter", "label="+projectLabel+"="+project,
		"--format", `{{.Name}}	{{.Label "`+keyLabel+`"}}`)
	found := map[string]string{}
	if !ok {
		return found
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		name, key, _ := strings.Cut(line, "\t")
		name, key = strings.TrimSpace(name), strings.TrimSpace(key)
		if key == "" {
			key = name
		}
		found[name] = key
	}
	return found
}

func yamlStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func truthyYAML(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case float64:
		return x != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return true
}

// mountSource is the volume a service's `volumes:` entry refers to ("" = bind mount).
func mountSource(entry any) string {
	if m, ok := entry.(map[string]any); ok {
		if t, has := m["type"]; has && t != nil && t != "volume" {
			return ""
		}
		if truthyYAML(m["source"]) {
			return yamlStr(m["source"])
		}
		return ""
	}
	text := yamlStr(entry)
	source, _, _ := strings.Cut(text, ":")
	if source == "" || strings.ContainsAny(source[:1], "/.~$") {
		return ""
	}
	return source
}

type declaredVolume struct {
	label    string
	external bool
	services []string
}

func declaredComposeVolumes(project string) map[string]declaredVolume {
	data, err := os.ReadFile(compose.ComposeFilePath(project))
	if err != nil {
		return nil
	}
	var doc map[string]any
	if yaml.Unmarshal(data, &doc) != nil || doc == nil {
		return nil
	}
	declared, ok := doc["volumes"].(map[string]any)
	if !ok {
		return nil
	}
	users := map[string][]string{}
	if services, ok := doc["services"].(map[string]any); ok {
		names := sortedKeys(services)
		for _, svc := range names {
			spec, _ := services[svc].(map[string]any)
			list, _ := spec["volumes"].([]any)
			for _, e := range list {
				if src := mountSource(e); src != "" {
					users[src] = append(users[src], svc)
				}
			}
		}
	}
	out := map[string]declaredVolume{}
	for key, raw := range declared {
		spec, _ := raw.(map[string]any)
		ext := spec["external"]
		external := truthyYAML(ext)
		if _, isMap := ext.(map[string]any); isMap {
			external = true
		}
		var real string
		switch {
		case truthyYAML(spec["name"]):
			real = yamlStr(spec["name"])
		case external:
			real = key
		default:
			real = project + "_" + key
		}
		out[real] = declaredVolume{label: key, external: external, services: users[key]}
	}
	return out
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// ListProjectVolumes is every docker volume of the project: the volume mounts of its own
// containers, volumes labelled with its compose project, and the compose file's top-level
// `volumes:`. withSizes fills sizes (pending while measured in the background unless wait).
func ListProjectVolumes(p *models.Project, withSizes, wait bool) []VolumeInfo {
	h := HostFor(p)
	found := map[string]*VolumeInfo{}
	anonSet := map[string]bool{}
	touch := func(name string) *VolumeInfo {
		if v, ok := found[name]; ok {
			return v
		}
		v := &VolumeInfo{Name: name, Label: name, Services: []string{}, Exists: true}
		found[name] = v
		return v
	}
	type owner struct{ container, service string }
	var containers []owner
	if p.DeployMode == "compose" {
		services, _ := models.ListServices(DB, p.ID)
		for _, s := range services {
			if s.ContainerName != "" {
				containers = append(containers, owner{s.ContainerName, s.Name})
			}
		}
	} else if p.ContainerName != nil && *p.ContainerName != "" {
		containers = append(containers, owner{*p.ContainerName, p.Name})
	}
	for _, c := range containers {
		for _, m := range containerVolumeMounts(h, c.container) {
			e := touch(m.name)
			e.Services = appendUnique(e.Services, c.service)
			e.Targets = appendUnique(e.Targets, m.target)
			isAnon := anonRE.MatchString(m.name)
			if isAnon && m.target != "" {
				e.Label = m.target
			}
			e.Anonymous = isAnon
			anonSet[m.name] = true
		}
	}
	for name, key := range freeholdyLabelledVolumes(h, p.Name) {
		e := touch(name)
		if e.Label == name {
			e.Label = key
		}
	}
	if p.DeployMode == "compose" {
		for name, key := range composeLabelledVolumes(h, p.Name) {
			e := touch(name)
			if e.Label == name {
				e.Label = key
			}
		}
		live := ExistingVolumes(h)
		for name, spec := range declaredComposeVolumes(p.Name) {
			e := touch(name)
			e.Label = spec.label
			e.External = spec.external
			e.Exists = live[name]
			for _, s := range spec.services {
				e.Services = appendUnique(e.Services, s)
			}
		}
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]VolumeInfo, 0, len(names))
	for _, n := range names {
		e := found[n]
		if !anonSet[n] {
			e.Anonymous = anonRE.MatchString(n)
		}
		if withSizes && e.Exists {
			e.SizeBytes, e.SizeStatus = VolumeSize(h, n, wait, false)
		} else {
			e.SizeBytes, e.SizeStatus = nil, "unknown"
		}
		out = append(out, *e)
	}
	return out
}

// FindVolume resolves a volume name against the project's own volumes (nil = not its).
func FindVolume(p *models.Project, name string) *VolumeInfo {
	if !VolumeNameRE.MatchString(name) {
		return nil
	}
	for _, v := range ListProjectVolumes(p, false, false) {
		if v.Name == name {
			v := v
			return &v
		}
	}
	return nil
}

func measure(h host.Host, name string) *int64 {
	ok, out := dockerShort(h, sizeTimeout, helperCmd(name, true, false, "du", "-sb", "/v")...)
	if !ok {
		return nil
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return nil
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func sizeStatus(s *int64) string {
	if s != nil {
		return "ok"
	}
	return "unknown"
}

// VolumeSize is (bytes, ok|pending|unknown), cached for a minute; a miss is measured in
// the background unless wait.
func VolumeSize(h host.Host, name string, wait, refresh bool) (*int64, string) {
	sizeMu.Lock()
	cached, have := sizeCache[name]
	if have && !refresh && time.Since(cached.at) < sizeCacheTTL {
		sizeMu.Unlock()
		return cached.size, sizeStatus(cached.size)
	}
	if !wait {
		var prev *int64
		if have {
			prev = cached.size
		}
		if sizePending[name] {
			sizeMu.Unlock()
			return prev, "pending"
		}
		sizePending[name] = true
		sizeMu.Unlock()
		go func() {
			s := measure(h, name)
			sizeMu.Lock()
			sizeCache[name] = sizeEntry{time.Now(), s}
			delete(sizePending, name)
			sizeMu.Unlock()
		}()
		return prev, "pending"
	}
	sizeMu.Unlock()
	s := measure(h, name)
	sizeMu.Lock()
	sizeCache[name] = sizeEntry{time.Now(), s}
	delete(sizePending, name)
	sizeMu.Unlock()
	return s, sizeStatus(s)
}

// ForgetSizes drops cached sizes.
func ForgetSizes(names []string) {
	sizeMu.Lock()
	defer sizeMu.Unlock()
	for _, n := range names {
		delete(sizeCache, n)
	}
}

// TarVolume writes the whole volume to dest as an uncompressed tar.
func TarVolume(h host.Host, name, dest string) (bool, string) {
	out, err := os.Create(dest)
	if err != nil {
		return false, fmt.Sprintf("Archiving volume '%s' failed: %v", name, err)
	}
	argv := helperCmd(name, true, false, "tar", "cf", "-", "-C", "/v", ".")
	var stderr strings.Builder
	proc, err := h.Start(host.StartCmd{Argv: argv, Stdout: out, Stderr: &stderr})
	if err != nil {
		out.Close()
		return false, fmt.Sprintf("Archiving volume '%s' failed: %v", name, err)
	}
	done := make(chan int, 1)
	go func() { done <- proc.Wait() }()
	var code int
	select {
	case code = <-done:
	case <-time.After(archiveTimeout):
		proc.Terminate(0)
		<-done
		out.Close()
		return false, fmt.Sprintf("Archiving volume '%s' failed: timed out after %d seconds", name, int(archiveTimeout.Seconds()))
	}
	out.Close()
	if code != 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = "docker run failed"
		}
		return false, msg
	}
	st, _ := os.Stat(dest)
	return true, fmt.Sprintf("Archived volume '%s' (%d bytes)", name, st.Size())
}

const restoreSH = `rm -rf /v/* /v/.[!.]* /v/..?* 2>/dev/null; exec tar xf - -C /v`

// VolumeRestoreCmd wipes the volume and extracts a tar arriving on stdin.
func VolumeRestoreCmd(name string) []string {
	return helperCmd(name, false, true, "sh", "-c", restoreSH)
}

// RemoveVolumes runs `docker volume rm` on each; returns (details, errors), never fails.
func RemoveVolumes(h host.Host, names []string) ([]string, []string) {
	var details, errs []string
	for _, n := range names {
		ok, out := dockerShort(h, inspectTimeout, "docker", "volume", "rm", n)
		if ok {
			details = append(details, fmt.Sprintf("Volume '%s' removed", n))
		} else {
			errs = append(errs, fmt.Sprintf("volume rm %s: %s", n, out))
			details = append(details, fmt.Sprintf("Volume '%s' NOT removed (%s)", n, out))
		}
	}
	ForgetSizes(names)
	return details, errs
}
