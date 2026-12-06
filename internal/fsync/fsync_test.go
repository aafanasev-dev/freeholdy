package fsync

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sync(t *testing.T, src, dst string) int {
	t.Helper()
	theirs, err := Scan(dst)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WritePatch(src, theirs, &buf); err != nil {
		t.Fatal(err)
	}
	n := buf.Len()
	if err := ApplyPatch(dst, &buf); err != nil {
		t.Fatal(err)
	}
	return n
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			out[rel] = "->" + l
		case info.IsDir():
			out[rel] = "dir"
		default:
			b, _ := os.ReadFile(p)
			out[rel] = string(b)
		}
		return nil
	})
	return out
}

func TestMirror(t *testing.T) {
	base := t.TempDir()
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	write(t, filepath.Join(src, "a.txt"), "A")
	write(t, filepath.Join(src, "sub/b.txt"), "B")
	os.Symlink("a.txt", filepath.Join(src, "link"))
	write(t, filepath.Join(dst, "stale/x"), "gone")

	sync(t, src, dst)
	if got, want := tree(t, dst), tree(t, src); !reflect.DeepEqual(got, want) {
		t.Fatalf("first sync:\n got %v\nwant %v", got, want)
	}

	// Unchanged trees send only the (empty) delete list.
	small := sync(t, src, dst)
	write(t, filepath.Join(src, "sub/b.txt"), "B2")
	os.Remove(filepath.Join(src, "a.txt"))
	if n := sync(t, src, dst); n <= small {
		t.Fatalf("a changed tree produced no bigger patch (%d <= %d)", n, small)
	}
	if got, want := tree(t, dst), tree(t, src); !reflect.DeepEqual(got, want) {
		t.Fatalf("second sync:\n got %v\nwant %v", got, want)
	}

	// A missing source removes the copy.
	os.RemoveAll(src)
	sync(t, src, dst)
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("dst should be gone: %v", err)
	}
}

func TestSingleFile(t *testing.T) {
	base := t.TempDir()
	src, dst := filepath.Join(base, "f.env"), filepath.Join(base, "copy/f.env")
	write(t, src, "K=1")
	sync(t, src, dst)
	if b, _ := os.ReadFile(dst); string(b) != "K=1" {
		t.Fatalf("got %q", b)
	}
}

func TestRejectsEscape(t *testing.T) {
	if _, err := join("/r", "../etc/passwd"); err != nil {
		t.Fatal("cleaned path should stay inside root")
	}
	p, _ := join("/r", "../etc/passwd")
	if p != "/r/etc/passwd" {
		t.Fatalf("escape not contained: %s", p)
	}
}
