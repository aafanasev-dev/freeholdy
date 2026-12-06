// Package image statically inspects an uploaded `docker save` archive: the Go port of
// app/services/image_service.py.
//
// Provisioning (port, subdomain, nginx) happens before the deploy job loads the image, so
// the facts a Dockerfile scan would give are read straight from the archive's image
// config: TCP ExposedPorts (base-image ones included), a WebSocket hint from history,
// labels, env and command, and the platform. Both layouts are read — the classic
// manifest.json and pure OCI (index.json → manifest blob → config blob) — from plain,
// gzip, bzip2 or xz tars.
package image

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ulikunitz/xz"

	"github.com/aafanasev-dev/freeholdy/internal/pyfmt"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/scan"
)

const maxJSON = 16 << 20

var archAliases = map[string]string{"x86_64": "amd64", "aarch64": "arm64", "armv7l": "arm", "i386": "386", "i686": "386"}

// NormArch maps uname-style names to Go/OCI ones ("" stays "").
func NormArch(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	if a == "" {
		return ""
	}
	if v, ok := archAliases[a]; ok {
		return v
	}
	return a
}

// Info is what an archive reveals.
type Info struct {
	Ports        []int    `json:"ports"`
	UDPPorts     []int    `json:"udp_ports"`
	Websocket    bool     `json:"websocket"`
	Architecture *string  `json:"architecture"`
	OS           *string  `json:"os"`
	RepoTags     []string `json:"repo_tags"`
}

// UserError is an inspection failure whose message is shown to the user (a 400).
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func userErr(format string, a ...any) error { return &UserError{fmt.Sprintf(format, a...)} }

// archive holds the small JSON members of a tar, indexed by normalized name. Image
// archives are read in one sequential pass (compressed streams cannot seek).
type archive struct{ files map[string][]byte }

func normName(n string) string { return strings.TrimPrefix(n, "./") }

func openArchive(path string) (*archive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, userErr("Uploaded data is not a docker image archive (expected `docker save` output: .tar or .tar.gz)")
	}
	defer f.Close()
	// (gzip/xz failures below use the same message as tarfile's ReadError.)
	br := bufio.NewReaderSize(f, 1<<16)
	magic, _ := br.Peek(6)
	var r io.Reader = br
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, userErr("Uploaded data is not a docker image archive (expected `docker save` output: .tar or .tar.gz)")
		}
		r = gz
	case bytes.HasPrefix(magic, []byte("BZh")):
		r = bzip2.NewReader(br)
	case bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		xr, err := xz.NewReader(br)
		if err != nil {
			return nil, userErr("Uploaded data is not a docker image archive (expected `docker save` output: .tar or .tar.gz)")
		}
		r = xr
	}
	const notArchive = "Uploaded data is not a docker image archive (expected `docker save` output: .tar or .tar.gz)"
	tr := tar.NewReader(r)
	a := &archive{files: map[string][]byte{}}
	for first := true; ; first = false {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if first {
				return nil, userErr(notArchive) // an empty file
			}
			return a, nil
		}
		if err != nil {
			if first {
				return nil, userErr(notArchive)
			}
			return nil, userErr("The image archive is corrupt or truncated: %v", err)
		}
		if h.Typeflag != tar.TypeReg || h.Size > maxJSON || h.Size == 0 {
			continue
		}
		// Keep only members that are JSON documents; layers are skipped after one byte,
		// so a multi-gigabyte archive is never buffered.
		head := make([]byte, 1)
		if _, err := io.ReadFull(tr, head); err != nil {
			return nil, userErr("The image archive is corrupt or truncated: %v", err)
		}
		if head[0] != '{' && head[0] != '[' {
			continue
		}
		rest, err := io.ReadAll(tr)
		if err != nil {
			return nil, userErr("The image archive is corrupt or truncated: %v", err)
		}
		a.files[normName(h.Name)] = append(head, rest...)
	}
}

func (a *archive) json(name string) any {
	name = normName(name)
	if name == "" {
		return nil
	}
	data, ok := a.files[name]
	if !ok {
		return nil
	}
	var v any
	if pyfmt.DecodeJSON(data, &v) != nil {
		return nil
	}
	return v
}

func blobPath(digest string) string {
	algo, hex, _ := strings.Cut(digest, ":")
	return "blobs/" + algo + "/" + hex
}

func mget(v any, key string) any {
	if m, ok := v.(map[string]any); ok {
		return m[key]
	}
	return nil
}

func strOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func list(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func (a *archive) ociConfig(index any) (map[string]any, []string, error) {
	manifests := list(mget(index, "manifests"))
	var tags []string
	for _, m := range manifests {
		ann := mget(m, "annotations")
		t := strOf(mget(ann, "io.containerd.image.name"))
		if t == "" {
			t = strOf(mget(ann, "org.opencontainers.image.ref.name"))
		}
		if t != "" {
			tags = append(tags, t)
		}
	}
	for depth := 0; ; {
		if len(manifests) != 1 {
			return nil, nil, userErr("The archive holds %d images/platforms — upload an archive of exactly one "+
				"image (docker save one tag, or build for a single --platform)", len(manifests))
		}
		doc, ok := a.json(blobPath(strOf(mget(manifests[0], "digest")))).(map[string]any)
		if !ok {
			return nil, nil, userErr("The archive's OCI manifest blob is missing or unreadable")
		}
		if _, nested := doc["manifests"]; nested && depth < 4 {
			manifests = list(doc["manifests"])
			depth++
			continue
		}
		cfg, ok := a.json(blobPath(strOf(mget(doc["config"], "digest")))).(map[string]any)
		if !ok {
			return nil, nil, userErr("The archive's image config blob is missing or unreadable")
		}
		return cfg, tags, nil
	}
}

// Inspect reads an archive's config without loading it. Errors are *UserError.
func Inspect(path string) (*Info, error) {
	a, err := openArchive(path)
	if err != nil {
		return nil, err
	}
	var cfgDoc map[string]any
	tags := []string{}
	if manifest := list(a.json("manifest.json")); len(manifest) > 0 {
		if len(manifest) != 1 {
			return nil, userErr("The archive holds %d images — upload an archive of exactly one image", len(manifest))
		}
		for _, t := range list(mget(manifest[0], "RepoTags")) {
			if s := strOf(t); s != "" {
				tags = append(tags, s)
			}
		}
		var ok bool
		if cfgDoc, ok = a.json(strOf(mget(manifest[0], "Config"))).(map[string]any); !ok {
			return nil, userErr("The archive's image config is missing or unreadable")
		}
	} else {
		index, ok := a.json("index.json").(map[string]any)
		if !ok {
			return nil, userErr("Not a docker image archive: no manifest.json or index.json inside " +
				"(expected `docker save` output)")
		}
		var t []string
		if cfgDoc, t, err = a.ociConfig(index); err != nil {
			return nil, err
		}
		if t != nil {
			tags = t
		}
	}

	cfg := cfgDoc["config"]
	if !pyfmt.Truthy(cfg) {
		cfg = cfgDoc["Config"]
	}
	tcp, udp := map[int]bool{}, map[int]bool{}
	if ports, ok := mget(cfg, "ExposedPorts").(map[string]any); ok {
		for key := range ports {
			port, proto, _ := strings.Cut(key, "/")
			if n, ok := pyfmt.DigitsInt(port); ok {
				if strings.ToLower(proto) == "udp" {
					udp[n] = true
				} else {
					tcp[n] = true
				}
			}
		}
	}
	var text []string
	for _, h := range list(cfgDoc["history"]) {
		if hm, ok := h.(map[string]any); ok {
			if v, ok := hm["created_by"]; ok {
				text = append(text, pyfmt.Str(v))
			} else {
				text = append(text, "")
			}
		}
	}
	if labels, ok := mget(cfg, "Labels").(map[string]any); ok {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			text = append(text, k+"="+pyfmt.Str(labels[k]))
		}
	}
	for _, key := range []string{"Env", "Cmd", "Entrypoint"} {
		for _, v := range list(mget(cfg, key)) {
			text = append(text, pyfmt.Str(v))
		}
	}
	info := &Info{
		Ports: sortedKeys(tcp), UDPPorts: sortedKeys(udp), RepoTags: tags,
		Websocket: scan.UsesWebsocket(strings.Join(text, "\n")),
	}
	if arch := NormArch(strOf(cfgDoc["architecture"])); arch != "" {
		info.Architecture = &arch
	}
	if osName, ok := cfgDoc["os"].(string); ok {
		info.OS = &osName
	}
	return info, nil
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// HostArchitecture is the docker daemon's architecture ("" when docker cannot be asked,
// in which case the check is skipped).
func HostArchitecture() string {
	r := runner.RunTimeout(15*time.Second, "docker", "info", "--format", "{{.Architecture}}")
	if !r.OK() || strings.TrimSpace(r.Stdout) == "" {
		return ""
	}
	return NormArch(r.Stdout)
}

// CheckRunnable refuses an image the target host cannot execute. hostArch is the
// target's architecture; "" asks this machine's docker.
func CheckRunnable(info *Info, hostArch string) error {
	if info.OS != nil && *info.OS != "" && *info.OS != "linux" {
		return userErr("The image is built for '%s', but this host runs linux containers", *info.OS)
	}
	host := NormArch(hostArch)
	if host == "" {
		host = HostArchitecture()
	}
	if host != "" && info.Architecture != nil && *info.Architecture != host {
		return userErr("The image is built for %s, but this server is %s — rebuild it with "+
			"`docker build --platform linux/%s`", *info.Architecture, host, host)
	}
	return nil
}
