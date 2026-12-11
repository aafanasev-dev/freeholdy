package core

// Where an archive is built and where copies of it go.
//
// A scope's archives have a home: main (this server) or, for a project that runs on a
// node, that node — the default there, so images and volumes never cross the tunnel just
// to be archived. The home holds the archives to keep_local. Every other location in the
// config's targets (`node:<name>`, a .env target, or "main" when the home is a node) gets
// a copy, verified by sha256 and kept to keep_remote. A failed copy never fails the backup.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
)

// Home values of a backup config.
const (
	HomeMain = "main"
	HomeNode = "node"
)

// HomeLocation is the copy location where p's archives are built: "main", or
// "node:<name>" for a project on a node unless its config pins the home to main.
func HomeLocation(p *models.Project, cfg *models.BackupConfig) string {
	if p == nil || p.NodeID == nil || (cfg != nil && cfg.Home != nil && *cfg.Home == HomeMain) {
		return models.CopyMain
	}
	n, _ := models.GetNodeByID(DB, *p.NodeID)
	if n == nil {
		return models.CopyMain
	}
	return backuptargets.NodeTargetName(n.Name)
}

// ExtraTargets are the configured copy locations besides home, de-duplicated in order.
func ExtraTargets(targets []string, home string) []string {
	var out []string
	seen := map[string]bool{home: true}
	for _, t := range targets {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// ValidateTargets checks copy locations: declared targets, nodes, or "main".
func ValidateTargets(targets []string) error {
	for _, t := range targets {
		if t == models.CopyMain {
			continue
		}
		if backuptargets.Get(t) == nil {
			return &ValueError{fmt.Sprintf("Unknown backup target '%s'", t)}
		}
	}
	return nil
}

// ── where the bytes go while building ───────────────────────────────────────────

// archiveSink writes an archive's big members: image saves and volume tars.
type archiveSink interface {
	saveImage(tag, member string, log func(string)) (int64, error)
	tarVolume(volume, member string, log func(string)) (int64, error)
}

// localSink streams them from the project's host into workDir on this server.
type localSink struct {
	h       host.Host
	workDir string
}

func (s localSink) saveImage(tag, member string, log func(string)) (int64, error) {
	dest := filepath.Join(s.workDir, member)
	os.MkdirAll(filepath.Dir(dest), 0o755)
	if !gzipStreamTo(s.h, []string{"docker", "save", tag}, dest, log) {
		return 0, fmt.Errorf("docker save failed for %s", tag)
	}
	st, err := os.Stat(dest)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (s localSink) tarVolume(volume, member string, log func(string)) (int64, error) {
	dest := filepath.Join(s.workDir, member)
	os.MkdirAll(filepath.Dir(dest), 0o755)
	raw := filepath.Join(s.workDir, "."+slug(volume)+".tar")
	defer os.Remove(raw)
	if ok, msg := TarVolume(s.h, volume, raw); !ok {
		return 0, errors.New(msg)
	}
	if err := gzipFile(raw, dest); err != nil {
		return 0, err
	}
	st, err := os.Stat(dest)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// nodeSink runs them on the node itself, into a work directory there.
type nodeSink struct {
	h       host.Host
	workDir string // on the node
}

// gzipTo runs argv on the node with its output gzipped into file; returns the file's size.
func (s nodeSink) gzipTo(file string, argv []string) (int64, error) {
	script := `f=$1; shift; mkdir -p "$(dirname "$f")" && "$@" | gzip -1 > "$f" && stat -c %s "$f"`
	r := s.h.Run(runner.Cmd{Argv: append([]string{"bash", "-o", "pipefail", "-c", script, "bash", file}, argv...),
		Timeout: archiveTimeout})
	if !r.OK() {
		return 0, fmt.Errorf("%s on the node failed: %s", strings.Join(argv[:min(3, len(argv))], " "), runErr(r))
	}
	return strconv.ParseInt(strings.TrimSpace(r.Stdout), 10, 64)
}

func (s nodeSink) saveImage(tag, member string, _ func(string)) (int64, error) {
	return s.gzipTo(s.workDir+"/"+member, []string{"docker", "save", tag})
}

func (s nodeSink) tarVolume(volume, member string, _ func(string)) (int64, error) {
	return s.gzipTo(s.workDir+"/"+member, helperCmd(volume, true, false, "tar", "cf", "-", "-C", "/v", "."))
}

func runErr(r runner.Result) string {
	if msg := strings.TrimSpace(r.Stderr); msg != "" {
		return msg
	}
	if r.Err != nil {
		return r.Err.Error()
	}
	return fmt.Sprintf("exit %d", r.Code)
}

// ── building at a node home ─────────────────────────────────────────────────────

// nodeHome is the node an archive is built on.
type nodeHome struct {
	target *backuptargets.Target
	h      host.Host
}

func resolveNodeHome(location string) (*nodeHome, error) {
	t := backuptargets.Get(location)
	if t == nil || t.Type != "node" || t.Node == nil {
		return nil, fmt.Errorf("backup home '%s' is not a registered node", location)
	}
	if !t.Online {
		return nil, fmt.Errorf("node '%s' is not connected — the backup was not taken", t.Host)
	}
	return &nodeHome{target: t, h: t.Node}, nil
}

// buildOnNode builds p's archive on its node: images and volumes are written there, the
// small part (manifest, env, project tree) is assembled in workDir here and sent over,
// and the node packs the archive into its backup directory. Returns the archive's path
// on the node, size and sha256.
func buildOnNode(nh *nodeHome, workDir string, p *models.Project, v *models.ProjectVersion, includeVolumes bool,
	filename string, log func(string)) (map[string]any, string, int64, string, error) {
	dir := nh.target.Path
	nodeWork := dir + "/.work-" + randHex(8)
	dest := dir + "/" + filename
	cleanup := func() {
		nh.h.Run(runner.Cmd{Argv: []string{"rm", "-rf", nodeWork, dest + ".part"}, Timeout: 5 * time.Minute})
	}
	if r := nh.h.Run(runner.Cmd{Argv: []string{"mkdir", "-p", nodeWork}, Timeout: 60 * time.Second}); !r.OK() {
		return nil, "", 0, "", fmt.Errorf("node '%s': %s", nh.target.Host, runErr(r))
	}
	defer cleanup()
	need := EstimateBackupBytes(p, v, includeVolumes, true)
	logf(log, "── building on node '%s', estimated size up to %s ──", nh.target.Host, HumanBytes(need))
	if err := EnsureFree(nh.h, dir, 2*need); err != nil {
		return nil, "", 0, "", err
	}
	manifest, err := buildProjectArchive(workDir, p, v, includeVolumes, nodeSink{h: nh.h, workDir: nodeWork}, log)
	if err != nil {
		return nil, "", 0, "", err
	}
	mdata, _ := marshalManifest(manifest)
	if err := os.WriteFile(filepath.Join(workDir, backupManifest), mdata, 0o644); err != nil {
		return nil, "", 0, "", err
	}
	meta := workDir + ".meta.tar"
	defer os.Remove(meta)
	if err := tarWorkDir(workDir, meta); err != nil {
		return nil, "", 0, "", err
	}
	f, err := os.Open(meta)
	if err != nil {
		return nil, "", 0, "", err
	}
	var stderr bytes.Buffer
	proc, err := nh.h.Start(host.StartCmd{Argv: []string{"tar", "-xf", "-", "-C", nodeWork}, Stdin: f, Stderr: &stderr})
	if err == nil {
		if code := proc.Wait(); code != 0 {
			err = fmt.Errorf("sending the manifest and files to the node failed: %s", strings.TrimSpace(stderr.String()))
		}
	}
	f.Close()
	if err != nil {
		return nil, "", 0, "", err
	}
	log("── packing archive on the node ──")
	pack := `cd "$1" && tar -cf "$2.part" -- * && mv -f "$2.part" "$2" && stat -c %s "$2" && sha256sum "$2"`
	r := nh.h.Run(runner.Cmd{Argv: []string{"bash", "-c", pack, "bash", nodeWork, dest},
		Timeout: time.Duration(config.S.BackupTransferTimeout) * time.Second})
	if !r.OK() {
		return nil, "", 0, "", fmt.Errorf("packing on node '%s' failed: %s", nh.target.Host, runErr(r))
	}
	lines := strings.Fields(r.Stdout)
	if len(lines) < 2 {
		return nil, "", 0, "", fmt.Errorf("node '%s': unexpected pack output %q", nh.target.Host, r.Stdout)
	}
	size, _ := strconv.ParseInt(lines[0], 10, 64)
	return manifest, dest, size, lines[1], nil
}

// ── extra copies ────────────────────────────────────────────────────────────────

// distributeCopies fills row's pending copies from its home. main is filled first, so
// it can be the source of the others; a copy between two remote places goes through a
// temporary file here.
func distributeCopies(row *models.Backup, home string, log func(string)) {
	var pending []*models.BackupCopy
	for _, c := range row.Copies {
		if c.Status == "pending" && c.Location != home {
			pending = append(pending, c)
		}
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Location == models.CopyMain })
	sum := models.Deref(row.SHA256)
	local := ""
	if home == models.CopyMain || copyOK(row, models.CopyMain) {
		local = ArchivePath(row)
	}
	var relay string
	defer func() {
		if relay != "" {
			os.Remove(relay)
		}
	}()
	fetch := func(dest string) error {
		t := backuptargets.Get(home)
		if t == nil {
			return fmt.Errorf("home '%s' is gone", home)
		}
		if row.SizeBytes != nil {
			if err := EnsureFree(host.LocalHost(), filepath.Dir(dest), *row.SizeBytes); err != nil {
				return err
			}
		}
		logf(log, "── fetching the archive from %s ──", home)
		if ok, msg := t.Download(row.Filename, dest); !ok {
			return errors.New(msg)
		}
		if got, _ := sha256File(dest); sum != "" && got != sum {
			os.Remove(dest)
			return fmt.Errorf("checksum mismatch after fetching from %s", home)
		}
		return nil
	}
	for _, c := range pending {
		fail := func(msg string) {
			c.Status, c.Message = "error", msg
			c.Attempts++
			logf(log, "  ! copy to %s: %s", c.Location, msg)
		}
		switch {
		case c.Location == models.CopyMain:
			if err := fetch(ArchivePath(row)); err != nil {
				fail(err.Error())
				break
			}
			c.Status, c.SHA256, c.Message = "ok", &sum, ""
			local = ArchivePath(row)
			logf(log, "── copied to main ──")
		default:
			t := backuptargets.Get(c.Location)
			if t == nil {
				fail(fmt.Sprintf("target '%s' is not declared", c.Location))
				break
			}
			src := local
			if src == "" {
				if relay == "" {
					relay = filepath.Join(SetDir(row.SetID), ".relay-"+randHex(8)+".tar")
					os.MkdirAll(filepath.Dir(relay), 0o755)
					if err := fetch(relay); err != nil {
						relay = ""
						fail(err.Error())
						break
					}
				}
				src = relay
			}
			logf(log, "── copying to %s target '%s' ──", t.Type, t.Name)
			ok, result := t.Upload(src, row.Filename)
			if !ok {
				fail(result)
				break
			}
			c.Status, c.Path, c.SHA256, c.Message = "ok", &result, &sum, ""
			logf(log, "── copied → %s ──", result)
		}
		c.Save(DB)
		if c.Status == "error" { // shown on the archive's row too
			row.Message = c.Message
			row.Save(DB)
		}
	}
}

func copyOK(b *models.Backup, loc string) bool {
	c := b.Copy(loc)
	return c != nil && c.Status == "ok"
}

// ── retention ───────────────────────────────────────────────────────────────────

// pruneAt keeps the newest `keep` ok copies of the set's archives at loc. A copy here on
// main goes with its file; elsewhere the destination deletes it and the copy is marked
// pruned. An archive left with no copy anywhere loses its row.
func pruneAt(setID int64, loc string, keep int, log func(string)) error {
	copies, err := models.CopiesAt(DB, setID, loc)
	if err != nil {
		return err
	}
	type held struct {
		c *models.BackupCopy
		b *models.Backup
	}
	var list []held
	for _, c := range copies {
		if c.Status != "ok" {
			continue
		}
		b, err := models.GetBackupByID(DB, c.BackupID)
		if err != nil || b == nil || b.Status != "ok" {
			continue
		}
		list = append(list, held{c, b})
	}
	sort.SliceStable(list, func(i, j int) bool {
		ti, tj := list[i].b.CreatedAt.Time, list[j].b.CreatedAt.Time
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return list[i].b.ID < list[j].b.ID
	})
	for i := 0; i < len(list)-keep; i++ {
		c, b := list[i].c, list[i].b
		if loc == models.CopyMain {
			os.Remove(ArchivePath(b))
		} else {
			t := backuptargets.Get(loc)
			if t == nil {
				continue
			}
			removed, m := t.DeleteRemote(b.Filename)
			if !removed {
				logf(log, "  ~ prune at %s failed for %s: %s", loc, b.Filename, m)
				continue
			}
		}
		if otherCopy(b, loc) == nil {
			logf(log, "── pruning %s at %s (keep %d) ──", b.Filename, loc, keep)
			if err := models.DeleteBackup(DB, b.ID); err != nil {
				return err
			}
			continue
		}
		logf(log, "── pruning the copy of %s at %s (keep %d) — kept at %s ──", b.Filename, loc, keep, otherCopy(b, loc).Location)
		if loc == models.CopyMain {
			err = models.DeleteCopy(DB, c.ID)
		} else {
			c.Status = "pruned"
			err = c.Save(DB)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ReadNodeCopy reads [offset, offset+length) of an archive this server does not hold from
// a connected node that does, so a node-home archive downloads like a local one. ok=false
// when no node copy is reachable.
func ReadNodeCopy(row *models.Backup, offset, length int64) (data []byte, total int64, ok bool, err error) {
	for _, c := range row.Copies {
		if c.Status != "ok" {
			continue
		}
		t := backuptargets.Get(c.Location)
		if t == nil || t.Type != "node" || t.Node == nil || !t.Online {
			continue
		}
		path := t.Path + "/" + row.Filename
		var out, stderr bytes.Buffer
		proc, err := t.Node.Start(host.StartCmd{Argv: []string{"dd", "if=" + path, "iflag=skip_bytes,count_bytes",
			"skip=" + strconv.FormatInt(offset, 10), "count=" + strconv.FormatInt(length, 10), "bs=1M", "status=none"},
			Stdout: &out, Stderr: &stderr})
		if err != nil {
			return nil, 0, true, err
		}
		if code := proc.Wait(); code != 0 {
			return nil, 0, true, fmt.Errorf("reading %s on node '%s' failed: %s", row.Filename, t.Host, strings.TrimSpace(stderr.String()))
		}
		if row.SizeBytes != nil {
			total = *row.SizeBytes
		}
		return out.Bytes(), total, true, nil
	}
	return nil, 0, false, nil
}
