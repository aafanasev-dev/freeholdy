package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ulikunitz/xz"
)

// writeFixtures builds the image archives that internal/testdata/images/expected.json
// describes. They mirror what the Python capture script generated, so the archives
// themselves need not be committed.
func writeFixtures(t *testing.T, dir string) {
	t.Helper()
	cfg := map[string]any{
		"architecture": "x86_64", "os": "linux",
		"config": map[string]any{
			"ExposedPorts": map[string]any{"8080/tcp": map[string]any{}, "53/udp": map[string]any{}, "80": map[string]any{}, "x/tcp": map[string]any{}},
			"Labels":       map[string]any{"org.x": "socket.io server"},
			"Env":          []string{"PATH=/bin"},
			"Cmd":          []string{"node", "srv.js"},
		},
		"history": []any{map[string]any{"created_by": "RUN npm i"}, map[string]any{"empty_layer": true}},
	}
	classic := func(name string, n int, prefix string) []byte {
		entry := map[string]any{"Config": "abc.json", "RepoTags": []string{"app:1", ""}, "Layers": []any{}}
		manifest := make([]any, n)
		for i := range manifest {
			manifest[i] = entry
		}
		return tarOf(t, []member{
			{prefix + "abc.json", jsonOf(cfg)},
			{prefix + "layer/layer.tar", make([]byte, 2048)},
			{prefix + "manifest.json", jsonOf(manifest)},
		})
	}
	oci := func(nested bool, nplat int) []byte {
		ms := []member{
			{"blobs/sha256/cfg", jsonOf(map[string]any{"architecture": "arm64", "os": "linux",
				"Config": map[string]any{"ExposedPorts": map[string]any{"5432/tcp": map[string]any{}}}})},
			{"blobs/sha256/man", jsonOf(map[string]any{"config": map[string]any{"digest": "sha256:cfg"}, "layers": []any{}})},
		}
		if nested {
			plats := make([]any, nplat)
			for i := range plats {
				plats[i] = map[string]any{"digest": "sha256:man"}
			}
			ms = append(ms,
				member{"blobs/sha256/idx", jsonOf(map[string]any{"manifests": plats})},
				member{"index.json", jsonOf(map[string]any{"manifests": []any{map[string]any{"digest": "sha256:idx",
					"annotations": map[string]any{"io.containerd.image.name": "docker.io/library/pg:16"}}}})})
		} else {
			ms = append(ms, member{"index.json", jsonOf(map[string]any{"manifests": []any{map[string]any{"digest": "sha256:man",
				"annotations": map[string]any{"org.opencontainers.image.ref.name": "16"}}}})})
		}
		return tarOf(t, ms)
	}

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	gw.Write(classic("", 1, "./"))
	gw.Close()
	var xzBuf bytes.Buffer
	xw, err := xz.NewWriter(&xzBuf)
	if err != nil {
		t.Fatal(err)
	}
	xw.Write(classic("", 1, ""))
	xw.Close()

	files := map[string][]byte{
		"classic.tar":       classic("", 1, ""),
		"classic.tar.gz":    gz.Bytes(),
		"classic.tar.xz":    xzBuf.Bytes(),
		"multi.tar":         classic("", 2, ""),
		"oci.tar":           oci(false, 1),
		"oci_nested.tar":    oci(true, 1),
		"oci_multiplat.tar": oci(true, 2),
		"nomanifest.tar":    tarOf(t, []member{{"hello.txt", []byte("hi")}}),
		"junk.tar":          []byte(strings.Repeat("this is not a tar file at all", 40)),
		"empty.tar":         {},
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type member struct {
	name string
	data []byte
}

func jsonOf(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func tarOf(t *testing.T, ms []member) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, m := range ms {
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Mode: 0o644, Size: int64(len(m.data))}); err != nil {
			t.Fatal(err)
		}
		io.Copy(tw, bytes.NewReader(m.data))
	}
	tw.Close()
	return buf.Bytes()
}
