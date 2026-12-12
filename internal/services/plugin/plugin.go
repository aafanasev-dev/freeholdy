// Package plugin discovers and stages the plugin catalog: the Go port of
// app/services/plugin_service.py.
//
// A plugin is a directory under PLUGINS_DIR holding a plugin.json manifest, a Dockerfile
// (dockerfile mode) or docker-compose.yml (compose mode), an optional install.sh and
// whatever assets those reference. Plugins are trusted in-repo content; there is no
// upload path.
package plugin

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
)

// Plugin is a normalized manifest.
type Plugin struct {
	// ID is the plugin's directory name: what Get takes and what projects.plugin_name
	// records (Name may differ — it is the manifest's display name).
	ID   string
	Name string
	// Version is plugin.json's "version" (major.minor.patch), "" when absent or invalid.
	// Bump it whenever the plugin's files change: it is what offers installed projects an
	// update.
	Version       string
	Description   string
	About         string
	DeployMode    string // dockerfile | compose
	ContainerPort *int   // dockerfile only
	HasInstall    bool
	Interactive   bool
	// Wizard: install.sh declares its questions (`install.sh questions`) and runs its pre
	// phase from answers instead of prompting. Compose + interactive only.
	Wizard bool
	Type   string // user | plugin | system
	// Category is the plugin catalog group, one of Categories ("Others" when unset or
	// unknown).
	Category string
	// DomainPrefix nil = not set (caller's default); "" pins to the base domain; may
	// contain {project}.
	DomainPrefix *string
	Dir          string
	Dockerfile   string
	ComposeFile  string
	Install      string
}

// Categories are the catalog groups, in display order. A plugin.json "category" outside
// this list (or none) falls back to the last one.
var Categories = []string{"Communication", "Storage", "Databases", "Message Brokers", "Others"}

// NormalizeCategory maps a manifest value to one of Categories, case-insensitively.
func NormalizeCategory(c string) (string, bool) {
	c = strings.TrimSpace(c)
	for _, k := range Categories {
		if strings.EqualFold(c, k) {
			return k, true
		}
	}
	return Categories[len(Categories)-1], c == ""
}

var (
	validTypes = map[string]bool{"user": true, "plugin": true, "system": true}
	validModes = map[string]bool{"dockerfile": true, "compose": true}
)

func validLabel(l string) bool {
	if len(l) < 1 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, r := range l {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// ValidDomainPrefix: "" (apex) or dot-separated DNS labels.
func ValidDomainPrefix(dp string) bool {
	if dp == "" {
		return true
	}
	dp = strings.TrimSuffix(dp, "\n") // re.match's `$` also matches before a final newline
	for _, l := range strings.Split(dp, ".") {
		if !validLabel(l) {
			return false
		}
	}
	return true
}

func root() string {
	p, _ := filepath.Abs(config.S.PluginsDir)
	return p
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func load(dir, name string) *Plugin {
	data, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return nil
	}
	var m map[string]any
	if pyfmt.DecodeJSON(data, &m) != nil || m == nil {
		return nil
	}
	getStr := func(key, def string) string {
		if v, ok := m[key]; ok {
			return pyfmt.Str(v)
		}
		return def
	}
	p := &Plugin{Dir: dir, DeployMode: getStr("deploy_mode", "dockerfile")}
	if !validModes[p.DeployMode] {
		return nil
	}
	dockerfile := filepath.Join(dir, "Dockerfile")
	composeFile := filepath.Join(dir, "docker-compose.yml")
	if p.DeployMode == "compose" {
		if !isFile(composeFile) {
			return nil
		}
		p.ComposeFile = composeFile
	} else {
		if !isFile(dockerfile) {
			return nil
		}
		port := 80
		if v, ok := m["container_port"]; ok {
			n, ok := pyfmt.ToInt(v)
			if !ok {
				return nil
			}
			port = n
		}
		p.ContainerPort = &port
		p.Dockerfile = dockerfile
	}
	p.Type = getStr("type", "plugin")
	if !validTypes[p.Type] {
		p.Type = "plugin"
	}
	p.ID = filepath.Base(dir)
	p.Name = name
	if v := getStr("version", ""); v != "" {
		if ValidVersion(v) {
			p.Version = v
		} else {
			log.Printf("Plugin %q has an invalid version %q (expected major.minor.patch) — ignored", name, v)
		}
	}
	if v := m["name"]; pyfmt.Truthy(v) {
		p.Name = pyfmt.Str(v)
	}
	if v, ok := m["domain_prefix"]; ok {
		dp := ""
		if v != nil {
			dp = pyfmt.Str(v)
		}
		if !ValidDomainPrefix(strings.ReplaceAll(dp, "{project}", "x")) {
			log.Printf("Plugin %q has an invalid domain_prefix %q — it must be a DNS-safe subdomain "+
				"label (lowercase letters, digits and hyphens; no leading/trailing hyphen). Skipping plugin.", name, dp)
			return nil
		}
		p.DomainPrefix = &dp
	}
	install := filepath.Join(dir, "install.sh")
	p.HasInstall = isFile(install)
	if p.HasInstall {
		p.Install = install
	}
	p.Interactive = pyfmt.Truthy(m["interactive"]) && p.HasInstall
	if pyfmt.Truthy(m["wizard"]) {
		if p.Interactive && p.DeployMode == "compose" {
			p.Wizard = true
		} else {
			log.Printf("Plugin %q sets \"wizard\" but is not an interactive compose plugin with an install.sh — ignored", name)
		}
	}
	if about, err := os.ReadFile(filepath.Join(dir, "ABOUT.md")); err == nil {
		p.About = string(about)
	}
	p.Description = getStr("description", "")
	cat, known := NormalizeCategory(getStr("category", ""))
	if !known {
		log.Printf("Plugin %q has an unknown category %q (one of %s) — listed under %s",
			name, getStr("category", ""), strings.Join(Categories, ", "), cat)
	}
	p.Category = cat
	return p
}

var versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// ValidVersion reports whether v is a plain major.minor.patch version.
func ValidVersion(v string) bool { return versionRe.MatchString(v) }

// CompareVersions compares two major.minor.patch versions numerically: -1, 0 or 1. An
// invalid version sorts below every valid one (two invalid ones are equal).
func CompareVersions(a, b string) int {
	va, vb := ValidVersion(a), ValidVersion(b)
	switch {
	case !va && !vb:
		return 0
	case !va:
		return -1
	case !vb:
		return 1
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// List returns every valid plugin, sorted by directory name.
func List() []*Plugin {
	entries, err := os.ReadDir(root())
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	var out []*Plugin
	for _, n := range names {
		dir := filepath.Join(root(), n)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		if p := load(dir, n); p != nil {
			out = append(out, p)
		}
	}
	return out
}

// Get resolves a plugin by directory name (nil when unknown or a traversal attempt).
func Get(name string) *Plugin {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil
	}
	dir := filepath.Join(root(), name)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	return load(dir, name)
}

// ResolveDomainPrefix fills a {project} placeholder with the project name.
func (p *Plugin) ResolveDomainPrefix(project string) *string {
	if p.DomainPrefix == nil {
		return nil
	}
	s := strings.ReplaceAll(*p.DomainPrefix, "{project}", project)
	return &s
}

// StageDockerfile copies the plugin's Dockerfile into the build context.
func StageDockerfile(p *Plugin, projectDir string) (string, error) {
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(projectDir, "Dockerfile")
	data, err := os.ReadFile(p.Dockerfile)
	if err != nil {
		return "", err
	}
	return dest, os.WriteFile(dest, data, 0o644)
}

// StageCompose copies a compose plugin's tree (minus plugin.json and ABOUT.md) into the
// project dir, so the compose file and its build contexts sit together.
func StageCompose(p *Plugin, projectDir string) (string, error) {
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(p.Dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Name() == "plugin.json" || e.Name() == "ABOUT.md" {
			continue
		}
		if err := CopyTree(filepath.Join(p.Dir, e.Name()), filepath.Join(projectDir, e.Name())); err != nil {
			return "", err
		}
	}
	return filepath.Join(projectDir, "docker-compose.yml"), nil
}

// CopyTree copies a file or directory recursively, preserving modes and mtimes (like
// shutil.copytree(dirs_exist_ok=True) / copy2). Symlinks are recreated as links.
func CopyTree(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		os.Remove(dst)
		return os.Symlink(target, dst)
	case st.IsDir():
		if err := os.MkdirAll(dst, st.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := CopyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		return os.Chtimes(dst, st.ModTime(), st.ModTime())
	default:
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		os.Chmod(dst, st.Mode().Perm())
		return os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
}
