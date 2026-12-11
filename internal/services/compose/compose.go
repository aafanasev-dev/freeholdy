// Package compose parses compose-mode projects and generates their override file: the
// Go port of app/services/compose_service.py.
//
// freeholdy discovers a docker-compose.yml's services, exposes every service that
// publishes a TCP port at {service}.{project}.{base_domain}, and pins container names and
// loopback-only port bindings in a generated docker-compose.override.yml. UDP-only,
// host-networking and internal services are tracked but not exposed; their own host
// bindings pass through the compose merge untouched. The label `freeholdy.proxy: tcp`
// makes an exposed service a raw TCP endpoint (nginx stream) instead of HTTP; the label
// `freeholdy.stateless: "true"` marks a service that is meant to have no volume.
package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
	"github.com/aafanasev-dev/freeholdy/internal/services/scan"
	"github.com/aafanasev-dev/freeholdy/internal/validate"
)

// ProxyLabel marks a service as a TCP endpoint.
const ProxyLabel = "freeholdy.proxy"

// StatelessLabel marks a service that deliberately has no volume (no data warning).
const StatelessLabel = "freeholdy.stateless"

// Service describes one compose service. LocalPort is filled in by provisioning for
// exposed services.
type Service struct {
	Name          string `json:"name"`
	Exposed       bool   `json:"exposed"`
	ContainerPort *int   `json:"container_port"`
	Websocket     bool   `json:"websocket"`
	Proxy         string `json:"proxy"`
	Stateless     bool   `json:"stateless,omitempty"`
	LocalPort     *int   `json:"local_port,omitempty"`
}

// get reads a key from a decoded YAML mapping (string- or any-keyed).
func get(m any, key string) (any, bool) {
	switch mm := m.(type) {
	case map[string]any:
		v, ok := mm[key]
		return v, ok
	case map[any]any:
		v, ok := mm[key]
		return v, ok
	}
	return nil, false
}

func isMapping(v any) bool {
	switch v.(type) {
	case map[string]any, map[any]any:
		return true
	}
	return false
}

// pyStr is str(v) for the scalars YAML produces.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// truthy is Python truthiness for decoded YAML values.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case int:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case map[any]any:
		return len(x) > 0
	}
	return true
}

// containerPort is the in-container TCP port of one `ports:` entry (short or long form);
// UDP entries and anything unparseable give false.
func containerPort(entry any) (int, bool) {
	if isMapping(entry) {
		proto := "tcp"
		if p, ok := get(entry, "protocol"); ok {
			proto = pyStr(p)
		}
		if strings.ToLower(proto) == "udp" {
			return 0, false
		}
		target, ok := get(entry, "target")
		if !ok || target == nil {
			return 0, false
		}
		return pyfmt.Int(pyStr(target))
	}
	text := pyStr(entry)
	if i := strings.LastIndex(text, "/"); i >= 0 {
		proto := text[i+1:]
		text = text[:i]
		if strings.ToLower(strings.TrimSpace(proto)) == "udp" {
			return 0, false
		}
	}
	parts := strings.Split(text, ":")
	last := parts[len(parts)-1]
	last, _, _ = strings.Cut(last, "-")
	return pyfmt.Int(last)
}

// labelValue reads one label of a service spec (mapping or KEY=VALUE list form), "" when
// absent.
func labelValue(spec any, key string) string {
	labels, _ := get(spec, "labels")
	var value any
	if isMapping(labels) {
		value, _ = get(labels, key)
	} else if list, ok := labels.([]any); ok {
		for _, item := range list {
			k, val, _ := strings.Cut(pyStr(item), "=")
			if strings.TrimSpace(k) == key {
				value = val
			}
		}
	}
	if truthy(value) {
		return strings.TrimSpace(pyStr(value))
	}
	return ""
}

func proxyKind(spec any) string {
	if strings.ToLower(labelValue(spec, ProxyLabel)) == "tcp" {
		return "tcp"
	}
	return "http"
}

// isStateless: the service carries `freeholdy.stateless: "true"` — it keeps nothing
// worth persisting (a proxy sidecar), so having no volume is not a data warning.
func isStateless(spec any) bool {
	switch strings.ToLower(labelValue(spec, StatelessLabel)) {
	case "true", "1", "yes":
		return true
	}
	return false
}

// ParseServices reads a compose file into service descriptors, in file order. An error
// is returned for malformed YAML, a missing `services:` mapping, no services, or a
// service name that is not a DNS-safe slug (it becomes a subdomain label).
func ParseServices(text string) ([]Service, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("Invalid YAML: %v", err)
	}
	var servicesNode *yaml.Node
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		root := doc.Content[0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "services" {
				servicesNode = root.Content[i+1]
			}
		}
	}
	if servicesNode == nil || servicesNode.Kind != yaml.MappingNode {
		return nil, errors.New("Compose file has no 'services' mapping")
	}
	var out []Service
	for i := 0; i+1 < len(servicesNode.Content); i += 2 {
		name := servicesNode.Content[i].Value
		if err := validate.Slug(name); err != nil {
			return nil, err
		}
		var spec any
		if err := servicesNode.Content[i+1].Decode(&spec); err != nil {
			return nil, fmt.Errorf("Invalid YAML: %v", err)
		}
		if !truthy(spec) || !isMapping(spec) {
			spec = map[string]any{}
		}
		var port *int
		if ports, _ := get(spec, "ports"); truthy(ports) {
			if list, ok := ports.([]any); ok {
				for _, entry := range list {
					if p, ok := containerPort(entry); ok {
						port = &p
						break
					}
				}
			}
		}
		// Per-service WebSocket detection: this service's name and its YAML block only
		// (re-dumped from the decoded value, so comments never count).
		dumped, _ := yaml.Marshal(spec)
		out = append(out, Service{
			Name:          name,
			Exposed:       port != nil,
			ContainerPort: port,
			Websocket:     scan.UsesWebsocket(name + "\n" + string(dumped)),
			Proxy:         proxyKind(spec),
			Stateless:     isStateless(spec),
		})
	}
	if len(out) == 0 {
		return nil, errors.New("Compose file defines no services")
	}
	return out, nil
}

// ProjectDir is the single working directory of a project, for both deploy modes.
func ProjectDir(project string) string { return filepath.Join(config.S.ProjectsDir, project) }

// ComposeFilePath is the project's docker-compose.yml.
func ComposeFilePath(project string) string {
	return filepath.Join(ProjectDir(project), "docker-compose.yml")
}

// OverrideFilePath is the generated docker-compose.override.yml.
func OverrideFilePath(project string) string {
	return filepath.Join(ProjectDir(project), "docker-compose.override.yml")
}

// WriteFiles persists the uploaded compose file and a generated override, returning
// both paths.
func WriteFiles(project, composeText, bindIP string, services []Service, envFiles map[string][]string, plan *VolumePlan) (string, string, error) {
	if err := os.MkdirAll(ProjectDir(project), 0o755); err != nil {
		return "", "", err
	}
	cp := ComposeFilePath(project)
	if err := os.WriteFile(cp, []byte(composeText), 0o644); err != nil {
		return "", "", err
	}
	op, err := WriteOverride(project, bindIP, services, envFiles, plan)
	return cp, op, err
}

// RenderOverride is the override text: a deterministic container_name and
// `restart: unless-stopped` on every service, a 127.0.0.1-only port binding for exposed
// services, env_file entries (project file first, service file second — compose
// applies them in order, later wins) and, with a plan, the named-volume re-mappings and
// their top-level declarations. The layout is PyYAML's safe_dump with sort_keys=False, as
// the Python server wrote it.
func RenderOverride(project, bindIP string, services []Service, envFiles map[string][]string, plan *VolumePlan) string {
	var b strings.Builder
	b.WriteString("# Generated by freeholdy. Do not edit manually.\n")
	if len(services) == 0 {
		b.WriteString("services: {}\n")
		return b.String()
	}
	b.WriteString("services:\n")
	for _, s := range services {
		b.WriteString("  " + yamlScalar(s.Name) + ":\n")
		b.WriteString("    container_name: " + yamlScalar(fmt.Sprintf("freeholdy_%s_%s", project, s.Name)) + "\n")
		b.WriteString("    restart: unless-stopped\n")
		if s.Exposed && s.LocalPort != nil && s.ContainerPort != nil {
			b.WriteString(fmt.Sprintf("    ports:\n    - %s:%d:%d\n", bindIP, *s.LocalPort, *s.ContainerPort))
		}
		if paths := envFiles[s.Name]; len(paths) > 0 {
			b.WriteString("    env_file:\n")
			for _, p := range paths {
				b.WriteString("    - " + yamlScalar(p) + "\n")
			}
		}
		if plan != nil {
			renderServiceVolumes(&b, plan.Mounts[s.Name])
		}
	}
	renderTopVolumes(&b, project, plan)
	return b.String()
}

// yamlScalar emits a string plain when that round-trips as the same string, else
// single-quoted (PyYAML's choice for the values that appear here).
func yamlScalar(s string) string {
	var back any
	if err := yaml.Unmarshal([]byte(s), &back); err == nil {
		if str, ok := back.(string); ok && str == s && !strings.ContainsAny(s, "#'\"\n") &&
			strings.TrimSpace(s) == s && s != "" {
			return s
		}
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// WriteOverride (re)generates the override alone — a restart rewrites it so freshly
// edited env reaches the containers without re-provisioning — and returns its path.
func WriteOverride(project, bindIP string, services []Service, envFiles map[string][]string, plan *VolumePlan) (string, error) {
	p := OverrideFilePath(project)
	return p, os.WriteFile(p, []byte(RenderOverride(project, bindIP, services, envFiles, plan)), 0o644)
}

// PinFile is the generated override that pins every service to one version's images.
const PinFile = "docker-compose.images.yml"

// RenderPins is docker-compose.images.yml for version n: every service pinned to its
// retained `freeholdy_{project}_{service}:v{n}` tag, services sorted by name (PyYAML
// safe_dump layout, as the Python server wrote it).
func RenderPins(project string, n int, services []string) string {
	names := append([]string(nil), services...)
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Generated by freeholdy — pins this deploy's images. Do not edit manually.\n")
	if len(names) == 0 {
		b.WriteString("services: {}\n")
		return b.String()
	}
	b.WriteString("services:\n")
	for _, s := range names {
		b.WriteString("  " + yamlScalar(s) + ":\n")
		b.WriteString("    image: " + yamlScalar(fmt.Sprintf("freeholdy_%s_%s:v%d", project, s, n)) + "\n")
	}
	return b.String()
}

// ReadPins returns service → image from a pin file (nil when it is absent or malformed).
func ReadPins(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	out := map[string]string{}
	if svcs, ok := doc["services"].(map[string]any); ok {
		for name, spec := range svcs {
			if m, ok := spec.(map[string]any); ok {
				if img, ok := m["image"]; ok && img != nil && pyStr(img) != "" {
					out[name] = pyStr(img)
				}
			}
		}
	}
	return out
}
