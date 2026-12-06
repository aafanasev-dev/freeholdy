// Package fsync mirrors a directory tree between the main server and a node: the receiver
// sends a Manifest of what it holds, the sender answers with a Patch — a tar of every
// entry that differs plus a list of what to delete — and the receiver applies it. Only
// changed files cross the wire, so re-syncing a project before each job is cheap.
//
// A path may also be a single file or missing altogether: a missing source turns into
// "delete it on the other side".
package fsync

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Entry describes one file system entry, keyed by its slash path relative to the root
// ("." is the root itself).
type Entry struct {
	Mode  fs.FileMode `json:"mode"`
	Size  int64       `json:"size"`
	MTime int64       `json:"mtime"` // unix nanoseconds
	Link  string      `json:"link,omitempty"`
}

// Manifest is what a side holds under one root. A nil Manifest means the root does not
// exist.
type Manifest map[string]Entry

// deleteName is the first tar entry of a patch: a JSON list of relative paths to remove.
const deleteName = ".freeholdy-fsync-delete"

// Scan builds the manifest of root (nil when root does not exist).
func Scan(root string) (Manifest, error) {
	st, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m := Manifest{}
	if !st.IsDir() {
		m["."] = entryOf(root, st)
		return m, nil
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // vanished mid-walk
			}
			return err
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		m[filepath.ToSlash(rel)] = entryOf(p, info)
		return nil
	})
	return m, err
}

func entryOf(p string, info fs.FileInfo) Entry {
	e := Entry{Mode: info.Mode(), MTime: info.ModTime().UnixNano()}
	switch {
	case info.Mode().IsRegular():
		e.Size = info.Size()
	case info.Mode()&fs.ModeSymlink != 0:
		e.Link, _ = os.Readlink(p)
	}
	return e
}

func same(a, b Entry) bool {
	if a.Mode.Type() != b.Mode.Type() || a.Mode.Perm() != b.Mode.Perm() {
		return false
	}
	switch {
	case a.Mode.IsDir():
		return true
	case a.Mode&fs.ModeSymlink != 0:
		return a.Link == b.Link
	default:
		return a.Size == b.Size && a.MTime == b.MTime
	}
}

// WritePatch writes to w the patch that turns a tree described by theirs into root's
// current state.
func WritePatch(root string, theirs Manifest, w io.Writer) error {
	ours, err := Scan(root)
	if err != nil {
		return err
	}
	var del []string
	if ours == nil {
		if theirs != nil {
			del = []string{"."}
		}
	} else {
		for rel, e := range theirs {
			if o, ok := ours[rel]; !ok || o.Mode.Type() != e.Mode.Type() {
				del = append(del, rel)
			}
		}
	}
	tw := tar.NewWriter(w)
	list, _ := json.Marshal(del)
	if err := tw.WriteHeader(&tar.Header{Name: deleteName, Mode: 0o600, Size: int64(len(list)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(list); err != nil {
		return err
	}
	if ours != nil {
		// Parents first, so a directory exists before its files land in it.
		rels := make([]string, 0, len(ours))
		for rel := range ours {
			rels = append(rels, rel)
		}
		sortByDepth(rels)
		for _, rel := range rels {
			e := ours[rel]
			if t, ok := theirs[rel]; ok && same(e, t) {
				continue
			}
			if err := writeEntry(tw, root, rel, e); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

func sortByDepth(rels []string) {
	depth := func(s string) int {
		if s == "." {
			return -1
		}
		return strings.Count(s, "/")
	}
	// insertion-stable sort by (depth, name) without pulling in sort for a tiny helper
	for i := 1; i < len(rels); i++ {
		for j := i; j > 0; j-- {
			a, b := rels[j-1], rels[j]
			if depth(a) < depth(b) || (depth(a) == depth(b) && a <= b) {
				break
			}
			rels[j-1], rels[j] = b, a
		}
	}
}

func writeEntry(tw *tar.Writer, root, rel string, e Entry) error {
	full := root
	if rel != "." {
		full = filepath.Join(root, filepath.FromSlash(rel))
	}
	h := &tar.Header{Name: rel, Mode: int64(e.Mode.Perm()), ModTime: time.Unix(0, e.MTime), Format: tar.FormatPAX}
	switch {
	case e.Mode.IsDir():
		h.Typeflag = tar.TypeDir
		return tw.WriteHeader(h)
	case e.Mode&fs.ModeSymlink != 0:
		h.Typeflag, h.Linkname = tar.TypeSymlink, e.Link
		return tw.WriteHeader(h)
	case e.Mode.IsRegular():
		f, err := os.Open(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		h.Typeflag, h.Size = tar.TypeReg, st.Size()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		_, err = io.CopyN(tw, f, st.Size())
		return err
	default:
		return nil // sockets, devices, fifos are not mirrored
	}
}

// ApplyPatch applies a patch read from r to root.
func ApplyPatch(root string, r io.Reader) error {
	root = filepath.Clean(root)
	tr := tar.NewReader(r)
	first := true
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if first {
			first = false
			if h.Name != deleteName {
				return fmt.Errorf("fsync: not a patch")
			}
			var del []string
			if err := json.NewDecoder(tr).Decode(&del); err != nil {
				return err
			}
			for _, rel := range del {
				p, err := join(root, rel)
				if err != nil {
					return err
				}
				if err := os.RemoveAll(p); err != nil {
					return err
				}
			}
			continue
		}
		p, err := join(root, h.Name)
		if err != nil {
			return err
		}
		if err := noSymlinkParents(root, p); err != nil {
			return err
		}
		mode := fs.FileMode(h.Mode).Perm()
		switch h.Typeflag {
		case tar.TypeDir:
			if st, err := os.Lstat(p); err == nil && !st.IsDir() {
				os.RemoveAll(p)
			}
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			os.Chmod(p, mode)
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			os.RemoveAll(p)
			if err := os.Symlink(h.Linkname, p); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if st, err := os.Lstat(p); err == nil && st.IsDir() {
				os.RemoveAll(p)
			}
			tmp := p + ".fsync-tmp"
			f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				os.Remove(tmp)
				return err
			}
			f.Close()
			os.Chmod(tmp, mode)
			os.Chtimes(tmp, h.ModTime, h.ModTime)
			if err := os.Rename(tmp, p); err != nil {
				return err
			}
		}
	}
}

// join resolves a patch's relative path under root, refusing anything that escapes it.
func join(root, rel string) (string, error) {
	if rel == "." || rel == "" {
		return root, nil
	}
	clean := path.Clean("/" + rel)
	if clean == "/" || strings.Contains(rel, "\x00") {
		return "", fmt.Errorf("fsync: bad path %q", rel)
	}
	return filepath.Join(root, filepath.FromSlash(clean[1:])), nil
}

// noSymlinkParents refuses a path whose parent directories (below root) include a
// symlink: a patch must never write through a link it created itself.
func noSymlinkParents(root, p string) error {
	for dir := filepath.Dir(p); len(dir) > len(root); dir = filepath.Dir(dir) {
		if st, err := os.Lstat(dir); err == nil && st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fsync: %s is under a symlink", p)
		}
	}
	return nil
}
