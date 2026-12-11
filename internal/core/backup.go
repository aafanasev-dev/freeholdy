package core

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ulikunitz/xz"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// Backup archives — the port of backup_service.py. A backup is one tar:
//
//	manifest.json
//	images/{slug}.tar.gz        docker save | gzip  (compose: one per service)
//	volumes/{volume}.tar.gz     the volume's tar, gzipped
//	env/_project.env, env/svc-{svc}.env
//	project/…                   the project tree (compose: the version's snapshot)
//
// Importing an archive mints an archived version (activated by the ordinary rollback).
// Creating one only reads docker, so it runs under its own `backup:{scope}` key; importing
// and restoring data recreate containers, so they take the project's deploy key.

const (
	backupFormatVersion = 1
	// SystemScope is the directory and job-key name of the database scope.
	SystemScope    = "_system"
	backupManifest = "manifest.json"
	dbMember       = "freeholdy.db.gz"
)

// ScopeName is the project's name, or the system scope for the database (p nil).
func ScopeName(p *models.Project) string {
	if p == nil {
		return SystemScope
	}
	return p.Name
}

func projectIDPtr(p *models.Project) *int64 {
	if p == nil {
		return nil
	}
	id := p.ID
	return &id
}

// BackupsRoot is where every set's archives live on this server (created on demand).
func BackupsRoot() string {
	d := filepath.Join(config.S.DataDir, "backups")
	os.MkdirAll(d, 0o755)
	return d
}

// SetDir is a backup set's archive directory on this server (created on demand). Sets
// are keyed by id, not project name: a set outlives its project, and a new project may
// take the old name.
func SetDir(setID int64) string {
	d := filepath.Join(config.S.DataDir, "backups", "sets", fmt.Sprint(setID))
	os.MkdirAll(d, 0o755)
	return d
}

// ArchivePath is an archive's path on this server; the filename is basenamed so it
// cannot escape.
func ArchivePath(b *models.Backup) string {
	return filepath.Join(SetDir(b.SetID), filepath.Base(b.Filename))
}

// ScopeSet is the scope's backup set (p nil = the database), created on first use.
func ScopeSet(p *models.Project) (*models.BackupSet, error) {
	set, err := models.FindScopeSet(DB, projectIDPtr(p))
	if err != nil || set != nil {
		return set, err
	}
	set = &models.BackupSet{Name: SystemScope, Kind: models.SetDatabase}
	if p != nil {
		set = &models.BackupSet{Name: p.Name, Kind: models.SetProject, DeployMode: &p.DeployMode,
			NodeID: p.NodeID, ProjectID: projectIDPtr(p)}
	}
	return set, set.Insert(DB)
}

// GetScopeBackup loads one of the scope's backups, or nil.
func GetScopeBackup(p *models.Project, id int64) (*models.Backup, error) {
	set, err := models.FindScopeSet(DB, projectIDPtr(p))
	if err != nil || set == nil {
		return nil, err
	}
	return models.GetBackup(DB, set.ID, id)
}

// CreateJobKey is the key a backup of scope runs under.
func CreateJobKey(scope string) string { return "backup:" + scope }

// RestoreJobKey is the key an import or data restore runs under: the project's deploy key.
func RestoreJobKey(p *models.Project) string { return ProjectJobKey(p) }

func slug(text string) string {
	var b strings.Builder
	for _, r := range text {
		if isAlnumRune(r) || r == '-' || r == '.' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func isAlnumRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r > 127 && (r >= 0x00C0)
}

func timestamp() string { return time.Now().UTC().Format("20060102-150405") }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FreeholdyVersion is version.json's "version" in the working directory ("" when unreadable).
func FreeholdyVersion() string {
	data, err := os.ReadFile("version.json")
	if err != nil {
		return ""
	}
	var v struct {
		Version string `json:"version"`
	}
	json.Unmarshal(data, &v)
	return v.Version
}

// ── config rows ─────────────────────────────────────────────────────────────────

// GetBackupConfig is the scope's config, created with defaults on first access.
func GetBackupConfig(p *models.Project) (*models.BackupConfig, error) {
	c, err := models.FindBackupConfig(DB, projectIDPtr(p))
	if err != nil || c != nil {
		return c, err
	}
	c = &models.BackupConfig{ProjectID: projectIDPtr(p), KeepLocal: config.S.DefaultBackupKeep, IncludeVolumes: true}
	return c, c.Insert(DB)
}

// ListBackups is the scope's backups with their copies, newest first.
func ListBackups(p *models.Project) ([]*models.Backup, error) {
	set, err := models.FindScopeSet(DB, projectIDPtr(p))
	if err != nil || set == nil {
		return nil, err
	}
	return models.ListBackups(DB, set.ID)
}

// ── archive assembly ────────────────────────────────────────────────────────────

func gzipStreamTo(h host.Host, argv []string, dest string, log func(string)) bool {
	out, err := os.Create(dest)
	if err != nil {
		logf(log, "  ! %v", err)
		return false
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	var stderr bytes.Buffer
	proc, err := h.Start(host.StartCmd{Argv: argv, Stdout: gz, Stderr: &stderr})
	if err != nil {
		gz.Close()
		logf(log, "  ! %v", err)
		return false
	}
	if code := proc.Wait(); code != 0 {
		gz.Close()
		logf(log, "  ! %s failed: %s", strings.Join(argv[:min(3, len(argv))], " "), strings.TrimSpace(stderr.String()))
		return false
	}
	return gz.Close() == nil
}

func gzipFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(out)
	if _, err := io.Copy(gz, in); err != nil {
		out.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

type imageRef struct{ service, tag string }

func versionImages(p *models.Project, v *models.ProjectVersion) []imageRef {
	if p.DeployMode == "compose" {
		if v == nil {
			return nil
		}
		var out []imageRef
		prefix := fmt.Sprintf("freeholdy_%s_", p.Name)
		for _, tag := range composeVersionImageTags(p.Name, &v.Version) {
			repo, _, _ := strings.Cut(tag, ":")
			out = append(out, imageRef{strings.TrimPrefix(repo, prefix), tag})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].service != out[j].service {
				return out[i].service < out[j].service
			}
			return out[i].tag < out[j].tag
		})
		return out
	}
	if v != nil && v.ImageName != nil && *v.ImageName != "" {
		return []imageRef{{"", *v.ImageName}}
	}
	if p.ImageName != nil && *p.ImageName != "" {
		return []imageRef{{"", *p.ImageName}}
	}
	return nil
}

func resolveVersion(p *models.Project, version *int) (*models.ProjectVersion, error) {
	if version != nil {
		return models.GetVersion(DB, p.ID, *version)
	}
	if a, err := models.ActiveVersion(DB, p.ID); err != nil || a != nil {
		return a, err
	}
	vs, err := models.ListVersions(DB, p.ID) // newest first
	if err != nil || len(vs) == 0 {
		return nil, err
	}
	return vs[0], nil
}

func projectSourceDir(p *models.Project, v *models.ProjectVersion) string {
	if p.DeployMode == "compose" && v != nil {
		if snap := ComposeSnapshotDir(p.Name, v.Version); isDir(snap) {
			return snap
		}
	}
	return compose.ProjectDir(p.Name)
}

func nullableStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nullableInt(n *int) any {
	if n == nil {
		return nil
	}
	return *n
}

// buildProjectArchive assembles a project archive's contents in workDir: the manifest's
// data, env files and project tree there, the images and volumes through sink (into
// workDir as well, or on the project's node when the archive is built there).
func buildProjectArchive(workDir string, p *models.Project, v *models.ProjectVersion, includeVolumes bool, sink archiveSink, log func(string)) (map[string]any, error) {
	services, _ := models.ListServices(DB, p.ID)
	svcList := []any{}
	for _, s := range services {
		svcList = append(svcList, map[string]any{"name": s.Name, "exposed": s.Exposed,
			"container_port": nullableInt(s.ContainerPort), "websocket": s.Websocket,
			"subdomain": nullableStr(s.Subdomain)})
	}
	var version any
	if v != nil {
		version = v.Version
	}
	images := []any{}
	volumes := []any{}
	envs := []any{}
	manifest := map[string]any{
		"format_version": backupFormatVersion, "scope": "project", "project": p.Name,
		"deploy_mode": p.DeployMode, "version": version, "created_at": db.Now().ISO(),
		"freeholdy_version": FreeholdyVersion(), "container_port": nullableInt(p.ContainerPort),
		"subdomain": nullableStr(p.Subdomain), "custom_domain": nullableStr(p.CustomDomain),
		"websocket": p.Websocket, "git_url": nullableStr(p.GitURL), "git_branch": nullableStr(p.GitBranch),
		"services": svcList, "base_domain": config.S.BaseDomain(),
	}

	// images
	refs := versionImages(p, v)
	if len(refs) > 0 {
		for _, ref := range refs {
			if !docker.ImageExists(HostFor(p), ref.tag) {
				logf(log, "  ~ image %s is gone — skipped", ref.tag)
				continue
			}
			member := "images/" + slug(ref.tag) + ".tar.gz"
			logf(log, "── saving image %s ──", ref.tag)
			size, err := sink.saveImage(ref.tag, member, log)
			if err != nil {
				return nil, err
			}
			var svc any
			if ref.service != "" {
				svc = ref.service
			}
			images = append(images, map[string]any{"service": svc, "tag": ref.tag, "file": member, "bytes": size})
		}
	} else {
		log("── no images to save (project has never been built) ──")
	}

	// env
	envSource := env.Dir(p.Name)
	if entries, err := os.ReadDir(envSource); err == nil {
		dest := filepath.Join(workDir, "env")
		os.MkdirAll(dest, 0o755)
		for _, e := range entries {
			src := filepath.Join(envSource, e.Name())
			if isFile(src) {
				st, _ := os.Stat(src)
				copyFile(src, filepath.Join(dest, e.Name()), st.Mode().Perm())
				envs = append(envs, map[string]any{"file": "env/" + e.Name()})
			}
		}
		if len(envs) > 0 {
			logf(log, "── %d env file(s) included ──", len(envs))
		}
	}

	// project tree
	source := projectSourceDir(p, v)
	if isDir(source) {
		if err := copyTree(source, filepath.Join(workDir, "project"), true); err != nil {
			return nil, err
		}
		manifest["has_project"] = true
		logf(log, "── project files copied from %s ──", source)
	} else {
		manifest["has_project"] = false
	}
	// volumes: with the project stopped, so a database is never copied mid-write
	if includeVolumes {
		var vols []VolumeInfo
		for _, vol := range ListProjectVolumes(p, false, false) {
			if vol.Exists && !vol.External {
				vols = append(vols, vol)
			}
		}
		if len(vols) > 0 {
			started := time.Now()
			restart, err := stopForBackup(p, log)
			if err != nil {
				return nil, err
			}
			tarErr := func() error {
				for _, vol := range vols {
					member := "volumes/" + slug(vol.Name) + ".tar.gz"
					logf(log, "── archiving volume %s ──", vol.Name)
					size, err := sink.tarVolume(vol.Name, member, log)
					if err != nil {
						logf(log, "  ! %v", err)
						return err
					}
					volumes = append(volumes, map[string]any{"name": vol.Name, "label": vol.Label, "file": member,
						"anonymous": vol.Anonymous, "bytes": size})
				}
				return nil
			}()
			startErr := restart()
			manifest["downtime_ms"] = time.Since(started).Milliseconds()
			if tarErr != nil {
				return nil, tarErr
			}
			if startErr != nil {
				return nil, startErr
			}
		}
		logf(log, "── %d volume(s) archived ──", len(volumes))
	} else {
		log("── volumes skipped (include_volumes=false) ──")
	}

	manifest["images"], manifest["volumes"], manifest["env"] = images, volumes, envs
	skipped := []any{}
	for _, w := range ProjectWarnings(p) {
		logf(log, "  ⚠ %s", w.Message)
		skipped = append(skipped, map[string]any{"code": w.Code, "message": w.Message})
	}
	manifest["skipped"] = skipped
	return manifest, nil
}

// stopForBackup stops the project's running containers so its volumes are archived at
// rest, holding the project's deploy job key meanwhile so no deploy, restart or restore
// runs into the gap. The returned func starts exactly the containers it stopped again and
// releases the key; it must always be called.
func stopForBackup(p *models.Project, log func(string)) (func() error, error) {
	key := ProjectJobKey(p)
	if IsBusy(key) {
		return nil, fmt.Errorf("project '%s' is busy with a %s job — the backup was not taken", p.Name, jobs.Get(key).Operation)
	}
	lockLog := newLogFile()
	appendLog(lockLog, fmt.Sprintf("── backup of '%s' in progress: containers stopped while its volumes are archived ──", p.Name))
	lock := jobs.RegisterExternal(key, "backup", []string{"backup", p.Name}, nil, lockLog)
	var containers []string
	if p.DeployMode == "compose" {
		rows, _ := models.ListServices(DB, p.ID)
		for _, s := range rows {
			containers = append(containers, s.ContainerName)
		}
	} else if c := deref(p.ContainerName); c != "" {
		containers = append(containers, c)
	}
	h := HostFor(p)
	var stopped []string
	for _, c := range containers {
		if docker.ContainerStatus(h, c) != "running" {
			continue
		}
		logf(log, "── stopping %s for a consistent copy ──", c)
		if r := run(h, "docker", "stop", "--time", "10", c); !r.OK() {
			logf(log, "  ! docker stop %s: %s", c, strings.TrimSpace(r.Stderr))
		}
		stopped = append(stopped, c)
	}
	return func() error {
		var failed []string
		for _, c := range stopped {
			logf(log, "── starting %s ──", c)
			if r := run(h, "docker", "start", c); !r.OK() {
				logf(log, "  ! docker start %s: %s", c, strings.TrimSpace(r.Stderr))
				failed = append(failed, c)
			}
		}
		code := 0
		if len(failed) > 0 {
			code = 1
		}
		jobs.FinishJob(lock, &code, false)
		if len(failed) > 0 {
			return fmt.Errorf("could not start %s again after the backup — start it by hand (restart)", strings.Join(failed, ", "))
		}
		return nil
	}, nil
}

// EstimateBackupBytes is an upper bound for a project archive: its images as docker
// reports them (uncompressed) plus its volumes' sizes. wait = measure sizes not cached yet;
// otherwise unknown sizes count as 0.
func EstimateBackupBytes(p *models.Project, v *models.ProjectVersion, includeVolumes, wait bool) int64 {
	h := HostFor(p)
	var n int64
	for _, ref := range versionImages(p, v) {
		n += ImageBytes(h, ref.tag)
	}
	if includeVolumes {
		for _, vol := range ListProjectVolumes(p, false, false) {
			if !vol.Exists || vol.External {
				continue
			}
			if size, _ := VolumeSize(h, vol.Name, wait, false); size != nil {
				n += *size
			}
		}
	}
	return n
}

// EnsureRestoreSpace checks the room an archive of archiveBytes needs to be restored on
// p's host: its compressed contents unpacked next to it on the main machine (a heuristic
// 2x), and as much again for docker's images and volumes on the project's own host.
func EnsureRestoreSpace(p *models.Project, archiveBytes int64) error {
	if err := EnsureFree(host.LocalHost(), BackupsRoot(), 2*archiveBytes); err != nil {
		return err
	}
	h := HostFor(p)
	return EnsureFree(h, DockerRoot(h), 2*archiveBytes)
}

// IsBusy reports whether a job runs under key.
func IsBusy(key string) bool { return jobs.IsRunning(key) }

func buildDatabaseArchive(workDir string, log func(string)) (map[string]any, error) {
	dbPath := db.Path(config.S.DataDir)
	if !fileExists(dbPath) {
		return nil, fmt.Errorf("database not found at %s", dbPath)
	}
	staged := filepath.Join(workDir, "freeholdy.db")
	// VACUUM INTO writes a consistent copy of the live database through the server's own
	// connection — what `sqlite3 .backup` gave the Python server, without the CLI.
	used := "sqlite VACUUM INTO"
	if _, err := DB.Exec(`VACUUM INTO ?`, staged); err != nil {
		logf(log, "  ~ VACUUM INTO failed (%v) — falling back to a file copy", err)
		os.Remove(staged)
		if err := copyFile(dbPath, staged, 0o600); err != nil {
			return nil, err
		}
		used = "file copy"
	}
	if err := gzipFile(staged, filepath.Join(workDir, dbMember)); err != nil {
		return nil, err
	}
	os.Remove(staged)
	logf(log, "── database captured via %s ──", used)
	return map[string]any{
		"format_version": backupFormatVersion, "scope": "database", "created_at": db.Now().ISO(),
		"freeholdy_version": FreeholdyVersion(), "database": dbMember, "method": used,
	}, nil
}

// tarWorkDir packs workDir's entries (sorted, recursively) into dest.
func tarWorkDir(workDir, dest string) error {
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(out, 1<<20)
	tw := tar.NewWriter(bw)
	walkErr := filepath.WalkDir(workDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == workDir {
			return nil
		}
		rel, _ := filepath.Rel(workDir, path)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			link, _ = os.Readlink(path)
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			return err
		}
		return nil
	})
	if walkErr == nil {
		walkErr = tw.Close()
	}
	if walkErr == nil {
		walkErr = bw.Flush()
	}
	if cerr := out.Close(); walkErr == nil {
		walkErr = cerr
	}
	return walkErr
}

// ── retention ───────────────────────────────────────────────────────────────────

// PruneLocal keeps the scope's home (main, or the project's node) to keep_local archives,
// oldest first. An archive another location still holds keeps its row, so it can be
// fetched back.
func PruneLocal(p *models.Project, log func(string)) error {
	cfg, err := GetBackupConfig(p)
	if err != nil {
		return err
	}
	set, err := ScopeSet(p)
	if err != nil {
		return err
	}
	return pruneAt(set.ID, HomeLocation(p, cfg), cfg.KeepLocal, log)
}

// otherCopy is an `ok` copy of b anywhere but at location, or nil.
func otherCopy(b *models.Backup, location string) *models.BackupCopy {
	for _, c := range b.Copies {
		if c.Location != location && c.Status == "ok" {
			return c
		}
	}
	return nil
}

// PruneRemote trims every configured extra location to keep_remote (0 = never prune
// there). A pruned copy stays listed as `pruned` while the archive has a copy elsewhere;
// an archive with no copy left loses its row.
func PruneRemote(p *models.Project, log func(string)) error {
	cfg, err := GetBackupConfig(p)
	if err != nil {
		return err
	}
	if cfg.KeepRemote < 1 {
		return nil
	}
	set, err := ScopeSet(p)
	if err != nil {
		return err
	}
	for _, loc := range ExtraTargets(cfg.Targets, HomeLocation(p, cfg)) {
		if err := pruneAt(set.ID, loc, cfg.KeepRemote, log); err != nil {
			return err
		}
	}
	return nil
}

// ── create ──────────────────────────────────────────────────────────────────────

// ValueError is a request problem the caller turns into a 400.
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

// CreateBackup builds an archive for a project (nil = the database) at the scope's home
// and copies it to the configured targets. includeVolumes/upload nil fall back to the
// scope's config (upload=false = no copies); a non-nil target replaces the configured
// targets for this one archive ("" = keep it at home only). Returns the job key.
func CreateBackup(projectID *int64, kind string, version *int, includeVolumes, upload *bool, target *string) (string, error) {
	var p *models.Project
	if projectID != nil {
		var err error
		if p, err = models.GetProjectByID(DB, *projectID); err != nil {
			return "", err
		}
		if p == nil {
			return "", &ValueError{fmt.Sprintf("project %d not found", *projectID)}
		}
	}
	scope := ScopeName(p)
	cfg, err := GetBackupConfig(p)
	if err != nil {
		return "", err
	}
	incl := cfg.IncludeVolumes
	if includeVolumes != nil {
		incl = *includeVolumes
	}
	home := HomeLocation(p, cfg)
	targets := cfg.Targets
	if target != nil {
		targets = nil
		if name := strings.TrimSpace(*target); name != "" {
			if err := ValidateTargets([]string{name}); err != nil {
				return "", err
			}
			targets = []string{name}
		}
	}
	if upload != nil && !*upload {
		targets = nil
	}
	extra := ExtraTargets(targets, home)
	var resolved *int
	if p != nil {
		v, err := resolveVersion(p, version)
		if err != nil {
			return "", err
		}
		if version != nil && v == nil {
			return "", &ValueError{fmt.Sprintf("version %d not found for project '%s'", *version, p.Name)}
		}
		if v != nil {
			resolved = intPtr(v.Version)
		}
		env.Materialize(DB, p)
	}
	suffix := ""
	if resolved != nil && *resolved != 0 {
		suffix = fmt.Sprintf("-v%d", *resolved)
	}
	set, err := ScopeSet(p)
	if err != nil {
		return "", err
	}
	// The set id keeps names unique across sets: a deleted project's archives and a new
	// project of the same name never collide at a shared destination.
	filename := fmt.Sprintf("%s-s%d%s-%s.fhbak.tar", scope, set.ID, suffix, timestamp())
	row := &models.Backup{ProjectID: projectIDPtr(p), SetID: set.ID, Version: resolved, Kind: kind, Filename: filename,
		Status: "creating"}
	if err := row.Insert(DB); err != nil {
		return "", err
	}
	for _, loc := range extra {
		c := &models.BackupCopy{BackupID: row.ID, Location: loc, Status: "pending"}
		if err := c.Insert(DB); err != nil {
			return "", err
		}
	}
	jobKey := CreateJobKey(scope)
	logPath := registerMulti(jobKey, "backup", []string{"backup", scope})
	go createJob(projectIDPtr(p), row.ID, scope, filename, resolved, incl, home, jobKey, logPath)
	return jobKey, nil
}

func createJob(projectID *int64, backupID int64, scope, filename string, version *int, includeVolumes bool, home, jobKey, logPath string) {
	log := func(msg string) { appendLog(logPath, msg) }
	var setID int64
	if r, _ := models.GetBackupByID(DB, backupID); r != nil {
		setID = r.SetID
	}
	workDir := filepath.Join(SetDir(setID), ".work-"+randHex(8))
	dest := filepath.Join(SetDir(setID), filepath.Base(filename))
	os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)

	failed := func(err error) {
		if row, _ := models.GetBackupByID(DB, backupID); row != nil {
			row.Status = "error"
			msg := err.Error()
			if len(msg) > 2000 {
				msg = msg[:2000]
			}
			row.Message = msg
			row.Save(DB)
		}
		logf(log, "── backup failed: %v ──", err)
		os.Remove(dest)
		finishCode(jobKey, 1, false)
	}
	defer func() {
		if r := recover(); r != nil {
			failed(fmt.Errorf("%v", r))
		}
	}()

	row, err := models.GetBackupByID(DB, backupID)
	if err != nil || row == nil {
		failed(fmt.Errorf("backup row %d vanished", backupID))
		return
	}
	var p *models.Project
	if projectID != nil {
		if p, err = models.GetProjectByID(DB, *projectID); err != nil || p == nil {
			failed(fmt.Errorf("project %d not found", *projectID))
			return
		}
	}
	logf(log, "── backup of %s → %s (home: %s) ──", scope, filename, home)
	var manifest map[string]any
	var size int64
	var sum, homePath string
	if p != nil && home != models.CopyMain {
		nh, err := resolveNodeHome(home)
		if err != nil {
			failed(err)
			return
		}
		v, err := resolveVersion(p, version)
		if err != nil {
			failed(err)
			return
		}
		if manifest, homePath, size, sum, err = buildOnNode(nh, workDir, p, v, includeVolumes, filename, log); err != nil {
			failed(err)
			return
		}
	} else {
		if p != nil {
			v, err := resolveVersion(p, version)
			if err != nil {
				failed(err)
				return
			}
			need := EstimateBackupBytes(p, v, includeVolumes, true)
			logf(log, "── estimated size: up to %s (twice that while packing) ──", HumanBytes(need))
			if err := EnsureFree(host.LocalHost(), SetDir(setID), 2*need); err != nil {
				failed(err)
				return
			}
			manifest, err = buildProjectArchive(workDir, p, v, includeVolumes, localSink{h: HostFor(p), workDir: workDir}, log)
			if err != nil {
				failed(err)
				return
			}
		} else {
			if manifest, err = buildDatabaseArchive(workDir, log); err != nil {
				failed(err)
				return
			}
		}
		mdata, _ := marshalManifest(manifest)
		if err := os.WriteFile(filepath.Join(workDir, backupManifest), mdata, 0o644); err != nil {
			failed(err)
			return
		}
		log("── packing archive ──")
		if err := tarWorkDir(workDir, dest); err != nil {
			failed(err)
			return
		}
		st, _ := os.Stat(dest)
		size = st.Size()
		sum, _ = sha256File(dest)
	}
	row.SizeBytes = &size
	row.SHA256 = &sum
	row.HasImages = nonEmptyList(manifest["images"])
	row.HasVolumes = nonEmptyList(manifest["volumes"])
	row.HasEnv = nonEmptyList(manifest["env"])
	row.HasProject = manifest["has_project"] == true || manifest["database"] != nil
	row.Status = "ok"
	row.Message = fmt.Sprintf("%d bytes", size)
	if err := row.Save(DB); err != nil {
		failed(err)
		return
	}
	hc := &models.BackupCopy{BackupID: row.ID, Location: home, Status: "ok", SHA256: &sum}
	if home != models.CopyMain {
		pth := home + ":" + homePath
		hc.Path = &pth
	}
	if err := hc.Insert(DB); err != nil {
		failed(err)
		return
	}
	logf(log, "── archive complete at %s: %d bytes, sha256 %s… ──", home, size, sum[:min(16, len(sum))])

	if row, err = models.GetBackupByID(DB, backupID); err == nil && row != nil {
		distributeCopies(row, home, log)
	}
	PruneLocal(p, log)
	PruneRemote(p, log)
	finishCode(jobKey, 0, false)
	log("── backup done ──")
}

func nonEmptyList(v any) bool {
	l, ok := v.([]any)
	return ok && len(l) > 0
}

// marshalManifest is json.dump(indent=2, sort_keys=True).
func marshalManifest(m map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ── reading archives ────────────────────────────────────────────────────────────

// IsTarfile is tarfile.is_tarfile: a readable tar, plain or gzip/bzip2/xz-compressed.
func IsTarfile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	br := bufio.NewReader(f)
	head, _ := br.Peek(6)
	var r io.Reader = br
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		gz, err := gzip.NewReader(br)
		if err != nil {
			return false
		}
		r = gz
	case bytes.HasPrefix(head, []byte("BZh")):
		r = bzip2.NewReader(br)
	case bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		xr, err := xz.NewReader(br)
		if err != nil {
			return false
		}
		r = xr
	}
	_, err = tar.NewReader(r).Next()
	return err == nil
}

// withMember calls fn with the content of the archive member named name.
func withMember(tarPath, name string, fn func(io.Reader) error) (bool, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	clean := strings.TrimPrefix(name, "./")
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if strings.TrimPrefix(hdr.Name, "./") == clean && hdr.Typeflag != tar.TypeDir {
			return true, fn(tr)
		}
	}
}

// ReadManifest is the archive's manifest, or a ValueError saying what is wrong.
func ReadManifest(tarPath string) (map[string]any, error) {
	if !IsTarfile(tarPath) {
		return nil, &ValueError{"not a tar archive"}
	}
	var manifest map[string]any
	found, err := withMember(tarPath, backupManifest, func(r io.Reader) error {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&manifest); err != nil {
			return &ValueError{fmt.Sprintf("%s is not valid JSON: %v", backupManifest, err)}
		}
		return nil
	})
	if err != nil {
		if ve, ok := err.(*ValueError); ok {
			return nil, ve
		}
		return nil, &ValueError{"not a tar archive"}
	}
	if !found {
		return nil, &ValueError{fmt.Sprintf("archive has no %s — not a freeholdy backup", backupManifest)}
	}
	fv := manifest["format_version"]
	if n, ok := fv.(json.Number); !ok || n.String() != "1" {
		shown := "None"
		if fv != nil {
			shown = fmt.Sprint(fv)
		}
		return nil, &ValueError{fmt.Sprintf("unsupported backup format_version %s (this server reads %d)", shown, backupFormatVersion)}
	}
	return manifest, nil
}

func mstr(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func mlist(m map[string]any, key string) []map[string]any {
	raw, _ := m[key].([]any)
	var out []map[string]any
	for _, e := range raw {
		if mm, ok := e.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}

// safeExtract extracts every member under prefix into destDir, refusing escapes.
func safeExtract(tarPath, prefix, destDir string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	root, _ := filepath.Abs(destDir)
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !strings.HasPrefix(hdr.Name, prefix) {
			continue
		}
		rel := strings.TrimLeft(hdr.Name[len(prefix):], "/")
		if rel == "" {
			continue
		}
		out := filepath.Join(root, rel)
		if out != root && !strings.HasPrefix(out, root+string(os.PathSeparator)) {
			return &ValueError{fmt.Sprintf("archive member '%s' escapes the destination", hdr.Name)}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(out, 0o755)
		case tar.TypeReg:
			os.MkdirAll(filepath.Dir(out), 0o755)
			w, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode).Perm()|0o200)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, tr)
			w.Close()
			if err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			os.MkdirAll(filepath.Dir(out), 0o755)
		}
	}
}

// ── import ──────────────────────────────────────────────────────────────────────

// ImportBackup loads an uploaded archive as a new archived version of the project, under
// the project's deploy job key. Returns the job key.
func ImportBackup(projectID int64, tarPath string) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", &ValueError{fmt.Sprintf("project %d not found", projectID)}
	}
	version := p.VersionCounter + 1
	set, err := ScopeSet(p)
	if err != nil {
		return "", err
	}
	jobKey := RestoreJobKey(p)
	logPath := registerMulti(jobKey, "backup_import", []string{"backup-import", p.Name, fmt.Sprintf("v%d", version)})
	go importJob(projectID, set.ID, p.Name, p.DeployMode, version, tarPath, jobKey, logPath)
	return jobKey, nil
}

func importJob(projectID, setID int64, name, mode string, version int, tarPath, jobKey, logPath string) {
	log := func(msg string) { appendLog(logPath, msg) }
	workDir := filepath.Join(SetDir(setID), ".import-"+randHex(8))
	os.MkdirAll(workDir, 0o755)
	defer os.RemoveAll(workDir)
	defer os.Remove(tarPath)
	var loaded []string
	fail := func(err error) {
		for _, t := range loaded {
			docker.RemoveImage(HostOf(name), t)
		}
		if mode == "compose" {
			os.RemoveAll(ComposeSnapshotDir(name, version))
		}
		logf(log, "── import failed: %v ──", err)
		finishCode(jobKey, 1, false)
	}
	defer func() {
		if r := recover(); r != nil {
			fail(fmt.Errorf("%v", r))
		}
	}()

	manifest, err := ReadManifest(tarPath)
	if err != nil {
		fail(err)
		return
	}
	mv := "None"
	if v, ok := manifest["version"]; ok && v != nil {
		mv = fmt.Sprint(v)
	}
	logf(log, "── importing backup of '%s' (v%s, %s) as v%d ──", mstr(manifest, "project"), mv, mstr(manifest, "deploy_mode"), version)
	if dm := mstr(manifest, "deploy_mode"); dm != "" && dm != mode {
		fail(fmt.Errorf("archive is a %s project but '%s' is %s — remove the project and import into a fresh name", dm, name, mode))
		return
	}
	img, container := VersionNames(name, version)
	var services []string
	for _, entry := range mlist(manifest, "images") {
		newTag := img
		if mode == "compose" {
			newTag = ComposeVersionTag(name, mstr(entry, "service"), version)
		}
		if err := loadArchiveImage(HostOf(name), tarPath, workDir, entry, newTag, log); err != nil {
			fail(err)
			return
		}
		loaded = append(loaded, newTag)
		if s := mstr(entry, "service"); s != "" {
			services = append(services, s)
		}
	}
	if mode == "compose" {
		snap := ComposeSnapshotDir(name, version)
		os.RemoveAll(snap)
		os.MkdirAll(snap, 0o755)
		if err := safeExtract(tarPath, "project/", snap); err != nil {
			fail(err)
			return
		}
		if !fileExists(filepath.Join(snap, "docker-compose.yml")) {
			fail(errors.New("archive has no project/docker-compose.yml — a compose version cannot be restored from it"))
			return
		}
		if err := writePinFile(snap, name, version, services); err != nil {
			fail(err)
			return
		}
		logf(log, "── snapshot restored to %s ──", snap)
	}

	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		fail(fmt.Errorf("project %d not found", projectID))
		return
	}
	v := &models.ProjectVersion{ProjectID: p.ID, Version: version, Status: models.VersionArchived}
	if mode != "compose" {
		v.ImageName, v.ContainerName = strPtr(img), strPtr(container)
	}
	if err := v.Insert(DB); err != nil {
		fail(err)
		return
	}
	p.VersionCounter = version
	if err := p.Save(DB); err != nil {
		fail(err)
		return
	}
	st, _ := os.Stat(tarPath)
	size := st.Size()
	sum, _ := sha256File(tarPath)
	kept := filepath.Join(SetDir(setID), fmt.Sprintf("%s-s%d-imported-v%d-%s.fhbak.tar", name, setID, version, timestamp()))
	if err := os.Rename(tarPath, kept); err != nil {
		if err := copyFile(tarPath, kept, 0o644); err != nil {
			fail(err)
			return
		}
	}
	row := &models.Backup{ProjectID: &p.ID, SetID: setID, Version: intPtr(version), Kind: "manual", Imported: true,
		Filename: filepath.Base(kept), Status: "ok", SizeBytes: &size, SHA256: &sum,
		HasImages: nonEmptyList(manifest["images"]), HasVolumes: nonEmptyList(manifest["volumes"]),
		HasEnv: nonEmptyList(manifest["env"]), HasProject: manifest["has_project"] == true,
		Message: fmt.Sprintf("imported as v%d", version)}
	if err := row.Insert(DB); err != nil {
		fail(err)
		return
	}
	if err := (&models.BackupCopy{BackupID: row.ID, Location: models.CopyMain, Status: "ok", SHA256: &sum}).Insert(DB); err != nil {
		fail(err)
		return
	}
	logf(log, "── v%d is now available as an archived version — roll back to it to activate ──", version)
	finishCode(jobKey, 0, false)
}

// ── data restore ────────────────────────────────────────────────────────────────

// FindDataBackup is the archive a data restore reads: backupID if given, else the newest
// `ok` backup of version. nil when there is none.
func FindDataBackup(p *models.Project, version *int, backupID *int64) (*models.Backup, error) {
	all, err := ListBackups(p)
	if err != nil {
		return nil, err
	}
	var best *models.Backup
	for _, b := range all {
		if b.Status != "ok" {
			continue
		}
		if backupID != nil {
			if b.ID == *backupID {
				return b, nil
			}
			continue
		}
		if version == nil || b.Version == nil || *b.Version != *version {
			continue
		}
		if best == nil || b.CreatedAt.After(best.CreatedAt.Time) ||
			(b.CreatedAt.Equal(best.CreatedAt.Time) && b.ID > best.ID) {
			best = b
		}
	}
	return best, nil
}

type archivedVolume struct {
	name, label string
	anonymous   bool
	path        string
}

func restoreDataMembers(tarPath, workDir string, log func(string)) ([]archivedVolume, map[string]string, error) {
	manifest, err := ReadManifest(tarPath)
	if err != nil {
		return nil, nil, err
	}
	os.MkdirAll(workDir, 0o755)
	var vols []archivedVolume
	for _, entry := range mlist(manifest, "volumes") {
		file := mstr(entry, "file")
		out := filepath.Join(workDir, slug(mstr(entry, "name"))+".tar")
		found, err := withMember(tarPath, file, func(r io.Reader) error {
			gz, err := gzip.NewReader(r)
			if err != nil {
				return err
			}
			w, err := os.Create(out)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, gz)
			w.Close()
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		if !found {
			logf(log, "  ~ archive is missing %s — skipped", file)
			continue
		}
		anon, _ := entry["anonymous"].(bool)
		vols = append(vols, archivedVolume{mstr(entry, "name"), mstr(entry, "label"), anon, out})
	}
	envs := map[string]string{}
	for _, entry := range mlist(manifest, "env") {
		file := mstr(entry, "file")
		withMember(tarPath, file, func(r io.Reader) error {
			data, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			base := filepath.Base(file)
			scope := ""
			if base != "_project.env" {
				scope = strings.TrimSuffix(strings.TrimPrefix(base, "svc-"), ".env")
			}
			envs[scope] = env.StripGenerated(strings.ToValidUTF8(string(data), "�"))
			return nil
		})
	}
	return vols, envs, nil
}

type volumeMatch struct {
	entry  archivedVolume
	target string
}

// matchVolumes pairs each archived volume with the volume here it restores into: named
// ones by name, anonymous ones by mount target (their 64-hex id means nothing elsewhere).
func matchVolumes(p *models.Project, entries []archivedVolume, log func(string)) []volumeMatch {
	current := ListProjectVolumes(p, false, false)
	byName := map[string]bool{}
	byLabel := map[string]string{}
	for _, v := range current {
		byName[v.Name] = true
		if v.Anonymous && v.Label != "" {
			if _, ok := byLabel[v.Label]; !ok {
				byLabel[v.Label] = v.Name
			}
		}
	}
	// An archive from before named volumes recorded an anonymous volume by its mount
	// path; the named volume now mounted at that path is where its data belongs.
	for _, v := range current {
		if v.Anonymous {
			continue
		}
		for _, t := range v.Targets {
			if prev, ok := byLabel[t]; !ok || anonRE.MatchString(prev) {
				byLabel[t] = v.Name
			}
		}
	}
	short := func(s string) string {
		if len(s) > 12 {
			return s[:12]
		}
		return s
	}
	var out []volumeMatch
	for _, e := range entries {
		if !e.anonymous && byName[e.name] {
			out = append(out, volumeMatch{e, e.name})
			continue
		}
		if target, ok := byLabel[e.label]; ok {
			if target != e.name {
				logf(log, "── volume %s → %s… (anonymous; archived as %s…) ──", e.label, short(target), short(e.name))
			}
			out = append(out, volumeMatch{e, target})
			continue
		}
		if byName[e.name] {
			out = append(out, volumeMatch{e, e.name})
			continue
		}
		label := e.label
		if label == "" {
			label = e.name
		}
		logf(log, "  ~ no volume on this server matches %s — skipped", label)
	}
	return out
}

func applyEnvFromArchive(p *models.Project, envs map[string]string, log func(string)) error {
	for _, scope := range sortedKeys(envs) {
		if err := models.UpsertEnvFile(DB, p.ID, scope, envs[scope]); err != nil {
			return err
		}
		shown := scope
		if shown == "" {
			shown = "project"
		}
		logf(log, "── env restored for scope '%s' ──", shown)
	}
	_, err := env.Materialize(DB, p)
	return err
}

// RestoreProblem says why a backup row cannot be restored from ("" = it can). An archive
// pruned locally is fine as long as its target can hand it back.
func RestoreProblem(row *models.Backup) string {
	if row.Status != "ok" {
		return fmt.Sprintf("backup %d is not usable (status %s)", row.ID, row.Status)
	}
	if row.LocalPresent() {
		return ""
	}
	rc := fetchableCopy(row)
	if rc == nil {
		return fmt.Sprintf("backup %d is no longer on this server and no other copy of it is left", row.ID)
	}
	name := rc.Location
	t := backuptargets.Get(name)
	switch {
	case t == nil:
		return fmt.Sprintf("backup %d is no longer on this server and its target '%s' does not exist any more", row.ID, name)
	case !t.CanDownload():
		return fmt.Sprintf("backup %d is only at %s target '%s', which freeholdy cannot fetch back — download it from there and upload it (fhcli backup-upload)", row.ID, t.Type, name)
	}
	return ""
}

// fetchableCopy is the copy a fetch-back reads: an `ok` one away from this server,
// preferring a target that can hand it back.
func fetchableCopy(row *models.Backup) *models.BackupCopy {
	var first *models.BackupCopy
	for _, c := range row.Copies {
		if c.Location == models.CopyMain || c.Status != "ok" {
			continue
		}
		if t := backuptargets.Get(c.Location); t != nil && t.CanDownload() {
			return c
		}
		if first == nil {
			first = c
		}
	}
	return first
}

// ensureLocal returns the archive's local path, fetching it back from another copy first
// when local retention removed it (and checking it against the recorded sha256).
func ensureLocal(row *models.Backup, log func(string)) (string, error) {
	path := ArchivePath(row)
	if row.LocalPresent() && fileExists(path) {
		return path, nil
	}
	rc := fetchableCopy(row)
	var t *backuptargets.Target
	if rc != nil {
		t = backuptargets.Get(rc.Location)
	}
	if t == nil || !t.CanDownload() {
		if row.LocalPresent() {
			return "", fmt.Errorf("backup archive is gone from disk (%s)", path)
		}
		return "", errors.New(RestoreProblem(row))
	}
	if row.SizeBytes != nil {
		if err := EnsureFree(host.LocalHost(), SetDir(row.SetID), *row.SizeBytes); err != nil {
			return "", err
		}
	}
	logf(log, "── fetching %s from %s ──", row.Filename, rc.Location)
	ok, msg := t.Download(row.Filename, path)
	if !ok {
		return "", errors.New(msg)
	}
	if row.SHA256 != nil && *row.SHA256 != "" {
		sum, err := sha256File(path)
		if err != nil {
			os.Remove(path)
			return "", err
		}
		if sum != *row.SHA256 {
			os.Remove(path)
			return "", fmt.Errorf("fetched archive does not match its checksum (got %s, want %s)", sum, *row.SHA256)
		}
	}
	main := row.Copy(models.CopyMain)
	if main == nil {
		main = &models.BackupCopy{BackupID: row.ID, Location: models.CopyMain, SHA256: row.SHA256}
	}
	main.Status, main.Message = "ok", ""
	var err error
	if main.ID == 0 {
		err = main.Insert(DB)
		row.Copies = append(row.Copies, main)
	} else {
		err = main.Save(DB)
	}
	if err != nil {
		return "", err
	}
	logf(log, "── fetched %s ──", row.Filename)
	return path, nil
}

// RestoreData puts an archive's volume contents (and, with restoreEnv, its env files)
// back, then brings the containers up, under the project's deploy job key. An archive
// kept only at a node is fetched back first, inside the job.
func RestoreData(projectID, backupID int64, restoreEnv bool) (string, error) {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", &ValueError{fmt.Sprintf("project %d not found", projectID)}
	}
	row, err := GetScopeBackup(p, backupID)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", &ValueError{fmt.Sprintf("backup %d not found for project '%s'", backupID, p.Name)}
	}
	if msg := RestoreProblem(row); msg != "" {
		return "", &ValueError{msg}
	}
	if !row.HasVolumes && !(restoreEnv && row.HasEnv) {
		return "", &ValueError{fmt.Sprintf("backup %d holds no volumes%s — nothing to restore", backupID,
			map[bool]string{true: " (and env restore was not asked for)", false: " and no env"}[row.HasEnv])}
	}
	jobKey := RestoreJobKey(p)
	logPath := registerMulti(jobKey, "backup_restore", []string{"backup-restore", p.Name, fmt.Sprint(backupID)})
	go func() {
		log := func(msg string) { appendLog(logPath, msg) }
		workDir := filepath.Join(SetDir(row.SetID), ".restore-"+randHex(8))
		defer os.RemoveAll(workDir)
		tarPath, err := ensureLocal(row, log)
		if err == nil {
			err = runRestorePhases(projectID, p.Name, p.DeployMode, deref(p.ContainerName), tarPath,
				absProjectDir(p.Name), workDir, jobKey, logPath, restoreEnv, log)
		}
		if err != nil {
			logf(log, "── data restore failed: %v ──", err)
			finishCode(jobKey, 1, false)
			return
		}
		finishCode(jobKey, 0, false)
	}()
	return jobKey, nil
}

// runRestorePhases: stop → restore volumes + env → start.
func runRestorePhases(projectID int64, name, mode, container, tarPath, projectDir, workDir, jobKey, logPath string,
	restoreEnv bool, log func(string)) error {
	logf(log, "── restoring data from %s ──", filepath.Base(tarPath))
	entries, envs, err := restoreDataMembers(tarPath, workDir, log)
	if err != nil {
		return err
	}
	if !restoreEnv && len(envs) > 0 {
		logf(log, "  ~ env files in the archive left alone (%d) — restore_env is off", len(envs))
		envs = nil
	}
	var matched []volumeMatch
	if p, _ := models.GetProjectByID(DB, projectID); p != nil {
		matched = matchVolumes(p, entries, log)
	}
	if mode == "compose" {
		runPhase(SyncedHost(name), jobKey, logPath, composeFilesCmd(name, projectDir, false, "", "stop"), "")
	} else if container != "" {
		runPhase(SyncedHost(name), jobKey, logPath, []string{"docker", "stop", "--timeout", "10", container}, "")
	}
	existing := ExistingVolumes(HostOf(name))
	var restored []string
	for _, m := range matched {
		if !existing[m.target] {
			logf(log, "  ~ volume %s does not exist here — skipped", m.target)
			continue
		}
		logf(log, "── restoring volume %s ──", m.target)
		if code := runPhase(SyncedHost(name), jobKey, logPath, VolumeRestoreCmd(m.target), m.entry.path); code != 0 {
			return fmt.Errorf("restore of volume '%s' failed (exit %d)", m.target, code)
		}
		restored = append(restored, m.target)
	}
	ForgetSizes(restored)
	if len(envs) > 0 {
		if p, _ := models.GetProjectByID(DB, projectID); p != nil {
			if err := applyEnvFromArchive(p, envs, log); err != nil {
				return err
			}
		}
	}
	if mode == "compose" {
		composeUp(name, projectDir, "", jobKey, logPath, nil)
	} else if container != "" {
		runPhase(SyncedHost(name), jobKey, logPath, []string{"docker", "start", container}, "")
	}
	logf(log, "── data restore complete (%d volume(s), %d env file(s)) ──", len(restored), len(envs))
	return nil
}

// restoreVersionData restores a backup's volumes + env as the tail of a rollback job,
// sharing its job and log. Never fails the rollback.
func restoreVersionData(projectID, backupID int64, jobKey string, log func(string)) {
	p, _ := models.GetProjectByID(DB, projectID)
	var row *models.Backup
	if p != nil {
		row, _ = GetScopeBackup(p, backupID)
	}
	if p == nil || row == nil || row.Status != "ok" {
		logf(log, "── no usable backup %d — volume data left as it is ──", backupID)
		return
	}
	tarPath, err := ensureLocal(row, log)
	if err != nil {
		logf(log, "── %v — volume data left as it is ──", err)
		return
	}
	logPath := ""
	if job := jobs.Get(jobKey); job != nil {
		logPath = job.LogPath
	} else {
		logPath = newLogFile()
	}
	workDir := filepath.Join(SetDir(row.SetID), ".restore-"+randHex(8))
	defer os.RemoveAll(workDir)
	defer func() {
		if r := recover(); r != nil {
			logf(log, "── data restore failed: %v — the version itself is active ──", r)
		}
	}()
	if err := runRestorePhases(projectID, p.Name, p.DeployMode, deref(p.ContainerName), tarPath,
		absProjectDir(p.Name), workDir, jobKey, logPath, true, log); err != nil {
		logf(log, "── data restore failed: %v — the version itself is active ──", err)
	}
}

// AfterDeploy takes a backup after a successful deploy when the project asked for one.
// Returns whether one was started; never fails.
func AfterDeploy(projectID int64, version int) bool {
	p, err := models.GetProjectByID(DB, projectID)
	if err != nil || p == nil {
		return false
	}
	cfg, err := GetBackupConfig(p)
	if err != nil || !(cfg.Enabled && cfg.OnDeploy) {
		return false
	}
	_, err = CreateBackup(&projectID, "deploy", &version, nil, nil, nil)
	return err == nil
}

// DeleteSet removes a backup set: its archives on this server, every remote copy its
// destination can delete, and the rows. Returns one line per thing done or left behind.
func DeleteSet(set *models.BackupSet) ([]string, error) {
	var details []string
	all, err := models.ListBackups(DB, set.ID)
	if err != nil {
		return nil, err
	}
	for _, b := range all {
		details = append(details, deleteRemoteCopies(b)...)
	}
	os.RemoveAll(filepath.Join(config.S.DataDir, "backups", "sets", fmt.Sprint(set.ID)))
	if err := models.DeleteBackupSet(DB, set.ID); err != nil {
		return details, err
	}
	details = append(details, fmt.Sprintf("Backup set %d ('%s', %d archive(s)) deleted", set.ID, set.Name, len(all)))
	return details, nil
}

// deleteRemoteCopies deletes b's copies away from this server, where the destination allows.
func deleteRemoteCopies(b *models.Backup) []string {
	var details []string
	for _, c := range b.Copies {
		if c.Location == models.CopyMain || c.Status != "ok" {
			continue
		}
		t := backuptargets.Get(c.Location)
		if t == nil {
			details = append(details, fmt.Sprintf("target '%s' is no longer declared — remote copy of %s kept", c.Location, b.Filename))
		} else if ok, msg := t.DeleteRemote(b.Filename); ok {
			details = append(details, msg)
		} else {
			details = append(details, fmt.Sprintf("remote delete of %s at %s failed: %s", b.Filename, c.Location, msg))
		}
	}
	return details
}

// MoveLegacyArchives moves archives from the per-name directories of before backup sets
// ({DATA_DIR}/backups/{project}/, _system/) into their sets' directories. It runs at
// start and changes nothing once done.
func MoveLegacyArchives() {
	sets, err := models.ListBackupSets(DB)
	if err != nil {
		return
	}
	for _, set := range sets {
		old := filepath.Join(config.S.DataDir, "backups", set.Name)
		if set.Kind == models.SetDatabase {
			old = filepath.Join(config.S.DataDir, "backups", SystemScope)
		}
		if set.ProjectID == nil && set.Kind == models.SetProject || !isDir(old) {
			continue
		}
		rows, err := models.ListBackups(DB, set.ID)
		if err != nil {
			continue
		}
		moved := 0
		for _, b := range rows {
			from := filepath.Join(old, filepath.Base(b.Filename))
			if !fileExists(from) {
				continue
			}
			if err := os.Rename(from, ArchivePath(b)); err == nil {
				moved++
			}
		}
		if moved > 0 {
			fmt.Fprintf(os.Stderr, "backups: moved %d archive(s) of '%s' into %s\n", moved, set.Name, SetDir(set.ID))
		}
		os.Remove(old) // only when empty
	}
}

// DeleteArchive removes one archive: the file on this server, with remote also its other
// copies (where the destination allows), then the row.
func DeleteArchive(row *models.Backup, remote bool) ([]string, error) {
	var details []string
	if err := os.Remove(ArchivePath(row)); err == nil {
		details = append(details, "removed "+row.Filename)
	} else {
		details = append(details, row.Filename+" was already gone from disk")
	}
	if remote {
		details = append(details, deleteRemoteCopies(row)...)
	}
	return details, models.DeleteBackup(DB, row.ID)
}
