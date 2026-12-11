package compose

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Named volumes for compose projects.
//
// Every data mount of a stack is a named volume whose name starts with the project name.
// A compose file may also use anonymous volumes (`- /data`, or an image VOLUME the file
// does not map), relative directory binds (`./docker-data:/var/mail`), or a declared
// volume with an explicit `name:` of its own. The generated override re-maps each of
// those by container path (compose merges a service's `volumes:` by target) to a named
// volume `{project}_{key}` declared with an explicit name and freeholdy labels.
//
// Left alone: declared volumes compose already names `{project}_{key}`, read-only binds
// and binds of files (configuration, not data), external volumes and absolute or
// interpolated host paths — the last two are reported as not backed up.

// Mount is one named-volume mount the override adds: volume `{project}_{Key}` at Target.
// From is where its data comes from the first time (migration): "anon" (whatever the
// old container had mounted at Target), "path:<abs>" (a bind's host directory) or
// "volume:<name>" (a declared volume's former explicit name); "" = nothing to migrate.
type Mount struct {
	Key      string `json:"key"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	From     string `json:"from"`
}

// Unmanaged is a mount freeholdy does not turn into a project volume: its data is not in
// any backup.
type Unmanaged struct {
	Service string `json:"service"`
	Source  string `json:"source"`
	Target  string `json:"target"`
	Kind    string `json:"kind"` // external | host_path
}

// rawMount is one `volumes:` entry of a service.
type rawMount struct {
	kind     string // volume | anon | bind | other
	source   string
	target   string
	readOnly bool
}

type declaredVol struct {
	external bool
	name     string
}

// MountKey turns a path into a volume key (docker.MountKey's twin, kept here so the
// compose package stays free of the docker one): lower case, runs outside [a-z0-9]
// become one '-', trimmed; "root" when empty.
func MountKey(p string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(p) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	key := strings.Trim(b.String(), "-")
	if key == "" {
		return "root"
	}
	return key
}

func parseShortMount(text string) rawMount {
	parts := strings.Split(text, ":")
	if len(parts) == 1 {
		return rawMount{kind: "anon", target: parts[0]}
	}
	m := rawMount{source: parts[0], target: parts[1]}
	if len(parts) > 2 {
		for _, opt := range strings.Split(parts[2], ",") {
			if opt == "ro" {
				m.readOnly = true
			}
		}
	}
	if strings.ContainsAny(m.source[:1], "/.~$") {
		m.kind = "bind"
	} else {
		m.kind = "volume"
	}
	return m
}

// str is a YAML scalar as text, "" for a missing or null value (pyStr renders nil as
// Python's "None").
func str(v any) string {
	if v == nil {
		return ""
	}
	return pyStr(v)
}

func parseLongMount(spec map[string]any) rawMount {
	m := rawMount{source: str(spec["source"]), target: str(spec["target"]), readOnly: truthy(spec["read_only"])}
	switch t := str(spec["type"]); t {
	case "", "volume":
		if m.source == "" {
			m.kind = "anon"
		} else {
			m.kind = "volume"
		}
	case "bind":
		m.kind = "bind"
	default:
		m.kind = "other" // tmpfs, npipe, cluster
	}
	return m
}

// parseMounts reads every service's `volumes:` and the top-level `volumes:` of a
// compose file.
func parseMounts(text string) (map[string][]rawMount, map[string]declaredVol, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, nil, fmt.Errorf("Invalid YAML: %v", err)
	}
	mounts := map[string][]rawMount{}
	if services, ok := doc["services"].(map[string]any); ok {
		for svc, raw := range services {
			spec, _ := raw.(map[string]any)
			// The `tmpfs:` key (a path or a list, each "path[:options]") covers its
			// targets: an image VOLUME there must get no named volume, which compose
			// would refuse next to the tmpfs.
			tmpfs, _ := spec["tmpfs"].([]any)
			if one, ok := spec["tmpfs"].(string); ok {
				tmpfs = []any{one}
			}
			for _, e := range tmpfs {
				if target, _, _ := strings.Cut(str(e), ":"); target != "" {
					mounts[svc] = append(mounts[svc], rawMount{target: target, kind: "other"})
				}
			}
			list, _ := spec["volumes"].([]any)
			for _, e := range list {
				switch v := e.(type) {
				case string:
					if v != "" {
						mounts[svc] = append(mounts[svc], parseShortMount(v))
					}
				case map[string]any:
					mounts[svc] = append(mounts[svc], parseLongMount(v))
				}
			}
		}
	}
	declared := map[string]declaredVol{}
	if vols, ok := doc["volumes"].(map[string]any); ok {
		for key, raw := range vols {
			spec, _ := raw.(map[string]any)
			ext := spec["external"]
			_, extMap := ext.(map[string]any)
			declared[key] = declaredVol{external: truthy(ext) || extMap, name: str(spec["name"])}
		}
	}
	return mounts, declared, nil
}

// VolumePlan is what the override does to a stack's volumes.
type VolumePlan struct {
	// Mounts are the per-service named-volume mounts the override adds.
	Mounts map[string][]Mount
	// Renamed are declared volumes whose explicit name lacks the project: the override
	// gives them `name: {project}_{key}`, key → their former name.
	Renamed map[string]string
	// Unmanaged mounts are not project volumes and not backed up.
	Unmanaged []Unmanaged
	// Persistent are the services with at least one project volume; the others keep
	// whatever they write in their container's writable layer.
	Persistent map[string]bool
}

// PlanVolumes decides the named volumes of a stack. projectDir resolves relative binds;
// imageVolumes are each service's image VOLUME paths (nil when not known yet).
func PlanVolumes(project, composeText, projectDir string, imageVolumes map[string][]string) (VolumePlan, error) {
	plan := VolumePlan{Mounts: map[string][]Mount{}, Renamed: map[string]string{}, Persistent: map[string]bool{}}
	mounts, declared, err := parseMounts(composeText)
	if err != nil {
		return plan, err
	}
	// owner of each key: a declared volume, a bind dir or a service path. A generated key
	// never collides with another owner's.
	owners := map[string]string{}
	for k := range declared {
		owners[k] = "declared:" + k
	}
	keyFor := func(base, owner string) string {
		k := base
		for i := 2; owners[k] != "" && owners[k] != owner; i++ {
			k = fmt.Sprintf("%s-%d", base, i)
		}
		owners[k] = owner
		return k
	}
	bindKeys := map[string]string{} // host dir → key, so binds of one dir share a volume
	svcs := make([]string, 0, len(mounts)+len(imageVolumes))
	seen := map[string]bool{}
	for s := range mounts {
		svcs, seen[s] = append(svcs, s), true
	}
	for s := range imageVolumes {
		if !seen[s] {
			svcs = append(svcs, s)
		}
	}
	sort.Strings(svcs)
	for _, svc := range svcs {
		targets := map[string]bool{}
		for _, m := range mounts[svc] {
			targets[path.Clean(m.target)] = true
			switch m.kind {
			case "anon":
				plan.Mounts[svc] = append(plan.Mounts[svc], Mount{Key: keyFor(svc+"-"+MountKey(m.target), svc+":"+path.Clean(m.target)),
					Target: m.target, ReadOnly: m.readOnly, From: "anon"})
			case "volume":
				d, ok := declared[m.source]
				if !ok || !d.external {
					plan.Persistent[svc] = true
				}
				switch {
				case ok && d.external:
					plan.Unmanaged = append(plan.Unmanaged, Unmanaged{svc, m.source, m.target, "external"})
				case ok && d.name != "" && !strings.HasPrefix(d.name, project+"_") && d.name != project:
					plan.Renamed[m.source] = d.name
				}
			case "bind":
				rel := m.source
				relative := strings.HasPrefix(rel, "./") || strings.HasPrefix(rel, "../") || rel == "."
				abs := filepath.Clean(filepath.Join(projectDir, rel))
				inside := abs == filepath.Clean(projectDir) || strings.HasPrefix(abs, filepath.Clean(projectDir)+string(filepath.Separator))
				if !relative || !inside {
					plan.Unmanaged = append(plan.Unmanaged, Unmanaged{svc, m.source, m.target, "host_path"})
					continue
				}
				if m.readOnly {
					continue // configuration shipped with the project
				}
				if st, err := os.Stat(abs); err == nil && !st.IsDir() {
					continue // a file bind is configuration too
				}
				key, ok := bindKeys[abs]
				if !ok {
					r, _ := filepath.Rel(projectDir, abs)
					key = keyFor(MountKey(r), "bind:"+abs)
					bindKeys[abs] = key
				}
				plan.Mounts[svc] = append(plan.Mounts[svc], Mount{Key: key, Target: m.target, From: "path:" + abs})
			}
		}
		for _, p := range imageVolumes[svc] {
			if targets[path.Clean(p)] {
				continue
			}
			plan.Mounts[svc] = append(plan.Mounts[svc], Mount{Key: keyFor(svc+"-"+MountKey(p), svc+":"+path.Clean(p)),
				Target: p, From: "anon"})
		}
	}
	for svc, ms := range plan.Mounts {
		if len(ms) > 0 {
			plan.Persistent[svc] = true
		}
	}
	return plan, nil
}

// VolumeNames are every volume name the plan manages for project (mounts + renamed), name → key.
func (pl VolumePlan) VolumeNames(project string) map[string]string {
	out := map[string]string{}
	for _, ms := range pl.Mounts {
		for _, m := range ms {
			out[project+"_"+m.Key] = m.Key
		}
	}
	for key := range pl.Renamed {
		out[project+"_"+key] = key
	}
	return out
}

// renderServiceVolumes appends a service's re-mapped mounts to the override.
func renderServiceVolumes(b *strings.Builder, mounts []Mount) {
	if len(mounts) == 0 {
		return
	}
	b.WriteString("    volumes:\n")
	for _, m := range mounts {
		entry := m.Key + ":" + m.Target
		if m.ReadOnly {
			entry += ":ro"
		}
		b.WriteString("    - " + yamlScalar(entry) + "\n")
	}
}

// The labels every freeholdy-managed volume carries (the twins of docker.VolumeProjectLabel
// and docker.VolumeKeyLabel).
const (
	volumeProjectLabel = "freeholdy.project"
	volumeKeyLabel     = "freeholdy.volume"
)

// renderTopVolumes declares the plan's volumes with explicit names and labels.
func renderTopVolumes(b *strings.Builder, project string, plan *VolumePlan) {
	if plan == nil {
		return
	}
	keys := map[string]bool{}
	for _, ms := range plan.Mounts {
		for _, m := range ms {
			keys[m.Key] = true
		}
	}
	for k := range plan.Renamed {
		keys[k] = true
	}
	if len(keys) == 0 {
		return
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	b.WriteString("volumes:\n")
	for _, k := range sorted {
		b.WriteString("  " + yamlScalar(k) + ":\n")
		b.WriteString("    name: " + yamlScalar(project+"_"+k) + "\n")
		b.WriteString("    labels:\n")
		b.WriteString("      " + volumeProjectLabel + ": " + yamlScalar(project) + "\n")
		b.WriteString("      " + volumeKeyLabel + ": " + yamlScalar(k) + "\n")
	}
}
