package api

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
	"github.com/aafanasev-dev/freeholdy/internal/services/image"
	"github.com/aafanasev-dev/freeholdy/internal/ws"
)

// app/routers/projects.py

var projectsTag = []string{"projects"}

// Body422 is a 422 for a model-level validator (loc ["body"]).
func Body422(msg string) error {
	return &ValidationError{Detail: []ValidationItem{{Loc: []any{"body"}, Msg: "Value error, " + msg, Type: "value_error"}}}
}

// validateEnvField is schemas.validate_env_content as a 422 on field.
func validateEnvField(field string, content *string) error {
	if content == nil {
		return nil
	}
	if _, errs := env.Parse(*content); len(errs) > 0 {
		return Field422(field, "invalid .env content:\n  - "+strings.Join(errs, "\n  - "))
	}
	return nil
}

func (s *Server) registerProjects() {
	reg(s, http.MethodGet, "/projects/", "list_projects_projects__get", "List Projects", projectsTag, s.listProjects)
	reg(s, http.MethodPut, "/projects/order", "reorder_projects_projects_order_put",
		"Set the manual display order of projects", projectsTag, s.reorderProjects)
	reg(s, http.MethodDelete, "/projects/{project_name}", "delete_project_projects__project_name__delete",
		"Delete Project", projectsTag, s.deleteProject)
	s.raw(http.MethodPost, "/projects/{project_name}/upload", "upload_projects__project_name__upload_post",
		"Upload a file or folder, then auto-detect a Dockerfile/compose file and provision", projectsTag, s.uploadMultipart)
	s.raw(http.MethodPost, "/projects/{project_name}/upload/chunk", "upload_chunk_projects__project_name__upload_chunk_post",
		"Append one piece of a chunked upload at the given byte offset", projectsTag, s.uploadChunk)
	reg(s, http.MethodPost, "/projects/{project_name}/upload/complete", "upload_complete_projects__project_name__upload_complete_post",
		"Reassemble + unzip a chunked upload, then auto-detect and provision", projectsTag, s.uploadComplete)
	reg(s, http.MethodPost, "/projects/{project_name}/upload/inspect-image", "upload_inspect_image_projects__project_name__upload_inspect_image_post",
		"Read the ports / WebSocket hint / platform of a staged docker image archive", projectsTag, s.uploadInspectImage)
	reg(s, http.MethodDelete, "/projects/{project_name}/upload/{upload_id}", "upload_abort_projects__project_name__upload__upload_id__delete",
		"Abort a chunked upload and discard its staged data", projectsTag, s.uploadAbort)
	reg(s, http.MethodPost, "/projects/{project_name}/restart", "restart_project_projects__project_name__restart_post",
		"Recreate the project's container(s) from their existing images (no rebuild) so edited environment variables take effect",
		projectsTag, s.restartProject)
	reg(s, http.MethodPost, "/projects/{project_name}/redeploy", "redeploy_project_projects__project_name__redeploy_post",
		"Re-clone a git-backed project from its stored origin and redeploy it", projectsTag, s.redeployProject)
	s.ws("/projects/{project_name}/deploy", func(w http.ResponseWriter, r *http.Request) {
		s.deployStreamSession(w, r, chiParam(r, "project_name"))
	})
}

func (s *Server) listProjects(ctx context.Context, _ *struct{}) (*body[[]ProjectResponse], error) {
	t, err := s.requireToken(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := models.ListProjects(s.DB, guestProjectNames(t))
	if err != nil {
		return nil, err
	}
	if t != nil && !t.IsAdmin() && len(guestProjectNames(t)) == 0 {
		projects = nil
	}
	out := []ProjectResponse{}
	for _, p := range projects {
		out = append(out, s.projectResponseFor(p, t.IsAdmin()))
	}
	return ok(out)
}

// OrderItem is one entry of the full manual sequence: a project card or its backups card.
type OrderItem struct {
	Kind string `json:"kind" enum:"project,backup" doc:"project, or backup for the project's backups card"`
	Name string `json:"name" doc:"The project's name"`
}

type reorderIn struct {
	Body struct {
		Names []string    `json:"names" required:"true"`
		Items []OrderItem `json:"items,omitempty" required:"false" doc:"The whole sequence, backups cards included. Its project entries must be names, in the same order. Omitted: every backups card goes back to right after its project."`
	}
}

func (s *Server) reorderProjects(ctx context.Context, in *reorderIn) (*body[StatusMessage], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	names := in.Body.Names
	named := map[string]bool{}
	for _, n := range names {
		named[n] = true
	}
	if len(named) != len(names) {
		return nil, Err(http.StatusBadRequest, "duplicate project names in order")
	}
	all, err := models.ListProjects(s.DB, nil)
	if err != nil {
		return nil, err
	}
	byName := map[string]*models.Project{}
	for _, p := range all {
		byName[p.Name] = p
	}
	var missing []string
	for _, n := range names {
		if byName[n] == nil {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return nil, Err(http.StatusNotFound, "Project(s) not found: "+strings.Join(missing, ", "))
	}
	// The sequence each name gets its position in: items when given, else just the names.
	// A backups entry stores its position in backup_display_order; a project without one
	// gets NULL there, i.e. its backups card follows it.
	items := in.Body.Items
	if len(items) > 0 {
		var projectsInItems []string
		seenBackup := map[string]bool{}
		for _, it := range items {
			switch it.Kind {
			case "project":
				projectsInItems = append(projectsInItems, it.Name)
			case "backup":
				if byName[it.Name] == nil {
					return nil, Err(http.StatusNotFound, "Project not found: "+it.Name)
				}
				if seenBackup[it.Name] {
					return nil, Err(http.StatusBadRequest, "duplicate backup entry in order: "+it.Name)
				}
				seenBackup[it.Name] = true
			default:
				return nil, Err(http.StatusBadRequest, "unknown order item kind: "+it.Kind)
			}
		}
		if strings.Join(projectsInItems, "\x00") != strings.Join(names, "\x00") {
			return nil, Err(http.StatusBadRequest, "items must list the projects of names, in the same order")
		}
	} else {
		for _, n := range names {
			items = append(items, OrderItem{Kind: "project", Name: n})
		}
	}
	var rest []*models.Project
	for _, p := range all {
		if !named[p.Name] {
			rest = append(rest, p)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		if rest[i].DisplayOrder != rest[j].DisplayOrder {
			return rest[i].DisplayOrder < rest[j].DisplayOrder
		}
		return rest[i].Name < rest[j].Name
	})
	err = models.InTx(ctx, s.DB, func(q *sql.Tx) error {
		if _, err := q.Exec(`UPDATE projects SET backup_display_order = NULL`); err != nil {
			return err
		}
		for i, it := range items {
			col := "display_order"
			if it.Kind == "backup" {
				col = "backup_display_order"
			}
			if _, err := q.Exec(`UPDATE projects SET `+col+` = ? WHERE id = ?`, i, byName[it.Name].ID); err != nil {
				return err
			}
		}
		for i, p := range rest {
			if _, err := q.Exec(`UPDATE projects SET display_order = ? WHERE id = ?`, len(items)+i, p.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ok(StatusMessage{"ok", fmt.Sprintf("Order updated for %d project(s)", len(names))})
}

type deleteIn struct {
	ProjectName   string `path:"project_name"`
	DeleteVolumes bool   `query:"delete_volumes" default:"true"`
	DeleteBackups bool   `query:"delete_backups" default:"false" doc:"Also delete the project's backup archives (local and remote copies). By default they are kept as a backup set, deployable later."`
}

type deleteOut struct {
	Status  string   `json:"status"`
	Message string   `json:"message"`
	Details []string `json:"details"`
}

func (s *Server) deleteProject(ctx context.Context, in *deleteIn) (*body[deleteOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	res, err := core.DeleteProject(p, in.DeleteVolumes, in.DeleteBackups)
	if err != nil {
		return nil, err
	}
	core.DropPendingAnswers(p.Name)
	if res.Details == nil {
		res.Details = []string{}
	}
	return ok(deleteOut{res.Status, res.Message, res.Details})
}

// ── uploads ─────────────────────────────────────────────────────────────────────

// safeJoin resolves a client-supplied relative path under base, rejecting traversal.
func safeJoin(base, rel string) (string, error) {
	if rel == "" {
		return "", Err(http.StatusBadRequest, "Empty filename in upload")
	}
	clean := path.Clean(strings.ReplaceAll(rel, `\`, "/"))
	if path.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return "", Err(http.StatusBadRequest, fmt.Sprintf("Unsafe path '%s'", rel))
	}
	baseAbs, _ := filepath.Abs(base)
	dest := filepath.Join(baseAbs, filepath.FromSlash(clean))
	if dest != baseAbs && !strings.HasPrefix(dest, baseAbs+string(os.PathSeparator)) {
		return "", Err(http.StatusBadRequest, fmt.Sprintf("Unsafe path '%s'", rel))
	}
	return dest, nil
}

func relTo(base, p string) string {
	baseAbs, _ := filepath.Abs(base)
	r, err := filepath.Rel(baseAbs, p)
	if err != nil {
		return p
	}
	return r
}

func uploadMessage(p *models.Project, name string, count int, provisioned bool, mode string) string {
	if provisioned {
		msg := fmt.Sprintf("Uploaded %d file(s); detected %s project and provisioned '%s'", count, mode, name)
		if mode == "dockerfile" && p.LocalPort == nil {
			msg += " — the Dockerfile EXPOSEs no port, so it runs as a background worker with no nginx endpoint or URL"
		}
		return msg
	}
	if p.DeployMode == "dockerfile" || p.DeployMode == "compose" {
		return fmt.Sprintf("Uploaded %d file(s) to '%s'", count, name)
	}
	return fmt.Sprintf("Uploaded %d file(s); no Dockerfile or docker-compose.yml found in the root yet — '%s' is not deployed", count, name)
}

func (s *Server) uploadResponse(p *models.Project, name string, written []string, mode string) (UploadResponse, error) {
	provisioned := mode != ""
	sort.Strings(written)
	if written == nil {
		written = []string{}
	}
	out := UploadResponse{Status: "ok", Message: uploadMessage(p, name, len(written), provisioned, mode),
		Count: len(written), Files: written, DeployMode: p.DeployMode, Provisioned: provisioned}
	if provisioned {
		key, err := core.LaunchDeploy(p, "")
		if err != nil {
			return out, err
		}
		wsPath := deployWSPath(name)
		out.WSPath = &wsPath
		job := jobStatus(key, fmt.Sprintf("Provisioning '%s' (%s) — stream %s", name, mode, wsPath))
		out.Job = &job
		pr := s.projectResponse(p)
		out.Project = &pr
	}
	return out, nil
}

func (s *Server) uploadMultipart(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
	if _, err := s.requireAdmin(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		writeErr(w, &ValidationError{Detail: []ValidationItem{{Loc: []any{"body", "files"}, Msg: "Field required", Type: "missing"}}})
		return
	}
	// Spool parts first so a request with no files is rejected before a row is created.
	tmp, err := os.MkdirTemp(config.S.DataDir, ".upload-")
	if err != nil {
		writeErr(w, err)
		return
	}
	defer os.RemoveAll(tmp)
	type part struct{ name, spool string }
	var parts []part
	for {
		pt, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeErr(w, Err(http.StatusBadRequest, err.Error()))
			return
		}
		if pt.FormName() != "files" {
			continue
		}
		spool := filepath.Join(tmp, strconv.Itoa(len(parts)))
		f, err := os.Create(spool)
		if err != nil {
			writeErr(w, err)
			return
		}
		_, err = io.Copy(f, pt)
		f.Close()
		if err != nil {
			writeErr(w, Err(http.StatusBadRequest, err.Error()))
			return
		}
		parts = append(parts, part{rawFilename(pt.Header.Get("Content-Disposition"), pt.FileName()), spool})
	}
	if len(parts) == 0 {
		writeErr(w, Err(http.StatusBadRequest, "No files uploaded"))
		return
	}
	p, _, err := core.GetOrCreateProject(name)
	if err != nil {
		writeErr(w, err)
		return
	}
	base := compose.ProjectDir(name)
	os.MkdirAll(base, 0o755)
	var written []string
	for _, pt := range parts {
		dest, err := safeJoin(base, pt.name)
		if err != nil {
			writeErr(w, err)
			return
		}
		os.MkdirAll(filepath.Dir(dest), 0o755)
		if err := moveFile(pt.spool, dest); err != nil {
			writeErr(w, err)
			return
		}
		written = append(written, relTo(base, dest))
	}
	mode, err := core.Autoprovision(p, base)
	if err != nil {
		writeErr(w, err)
		return
	}
	p.Reload(s.DB)
	out, err := s.uploadResponse(p, name, written, mode)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

var filenameRE = regexp.MustCompile(`(?i)filename="((?:[^"\\]|\\.)*)"`)

// rawFilename keeps the directory part of a multipart filename (Go's FileName() strips
// it; Starlette did not — the relative path is how a folder upload is recreated).
func rawFilename(disposition, fallback string) string {
	if m := filenameRE.FindStringSubmatch(disposition); m != nil {
		return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(m[1])
	}
	return fallback
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

var uploadIDRE = regexp.MustCompile(`^[0-9a-f]{8,}$`)

// stagingZipPath is where a chunked upload is reassembled (outside the project dir).
func stagingZipPath(project, uploadID string) (string, error) {
	if !uploadIDRE.MatchString(uploadID) {
		return "", Err(http.StatusBadRequest, fmt.Sprintf("Invalid upload_id '%s'", uploadID))
	}
	if err := core.ValidateProjectName(project); err != nil {
		return "", err
	}
	dir := filepath.Join(config.S.DataDir, "uploads", project)
	os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, uploadID+".zip"), nil
}

// queryInt reads a required integer query parameter (FastAPI-shaped 422 when absent/bad).
func queryInt(r *http.Request, key string) (int64, error) {
	raw, present := r.URL.Query()[key]
	if !present || len(raw) == 0 {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key}, Msg: "Field required", Type: "missing"}}}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw[0]), 10, 64)
	if err != nil {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key},
			Msg: "Input should be a valid integer, unable to parse string as an integer", Type: "int_parsing"}}}
	}
	return n, nil
}

func queryStr(r *http.Request, key string) (string, error) {
	raw, present := r.URL.Query()[key]
	if !present || len(raw) == 0 {
		return "", &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key}, Msg: "Field required", Type: "missing"}}}
	}
	return raw[0], nil
}

// writeAt writes the request body into path at offset; returns bytes written.
func writeAt(path string, offset int64, r io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	return io.Copy(f, r)
}

func (s *Server) uploadChunk(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
	uploadID, err := queryStr(r, "upload_id")
	if err == nil {
		var offset int64
		if offset, err = queryInt(r, "offset"); err == nil {
			if _, err = s.requireAdmin(r.Context()); err == nil {
				if offset < 0 {
					err = Err(http.StatusBadRequest, "offset must be >= 0")
				} else {
					var p string
					if p, err = stagingZipPath(name, uploadID); err == nil {
						var n int64
						if n, err = writeAt(p, offset, r.Body); err == nil {
							writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "received": n})
							return
						}
					}
				}
			}
		}
	}
	writeErr(w, err)
}

func stagedUpload(project, uploadID string, totalSize *int64) (string, error) {
	p, err := stagingZipPath(project, uploadID)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return "", Err(http.StatusNotFound, "No staged upload for this upload_id")
	}
	if totalSize != nil && st.Size() != *totalSize {
		os.Remove(p)
		return "", Err(http.StatusBadRequest, "Staged upload is incomplete (size mismatch)")
	}
	return p, nil
}

type uploadCompleteIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		UploadID      string  `json:"upload_id" required:"true"`
		TotalSize     *int64  `json:"total_size"`
		Env           *string `json:"env"`
		Kind          string  `json:"kind" enum:"files,image" default:"files"`
		ContainerPort *int    `json:"container_port"`
		Headless      bool    `json:"headless"`
		Websocket     *bool   `json:"websocket"`
		Node          string  `json:"node" doc:"Deploy to this node instead of the main machine (a new project only; empty keeps it where it is)."`
	}
}

func (s *Server) uploadComplete(ctx context.Context, in *uploadCompleteIn) (*body[UploadResponse], error) {
	b := &in.Body
	if err := validateEnvField("env", b.Env); err != nil {
		return nil, err
	}
	if b.Kind == "image" {
		switch {
		case b.Headless && b.ContainerPort != nil:
			return nil, Body422("Pass either container_port or headless, not both")
		case !b.Headless && b.ContainerPort == nil:
			return nil, Body422("An image deploy needs container_port (or headless: true)")
		case b.ContainerPort != nil && (*b.ContainerPort < 1 || *b.ContainerPort > 65535):
			return nil, Body422("container_port must be 1..65535")
		}
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	name := in.ProjectName
	zipPath, err := stagedUpload(name, b.UploadID, b.TotalSize)
	if err != nil {
		return nil, err
	}
	if b.Kind == "image" {
		out, err := s.completeImageUpload(name, zipPath, in)
		if err != nil {
			return nil, err
		}
		return ok(out)
	}
	p, _, err := core.GetOrCreateProject(name)
	if err != nil {
		os.Remove(zipPath)
		return nil, err
	}
	if err := core.PlaceProject(p, b.Node); err != nil {
		os.Remove(zipPath)
		return nil, err
	}
	if _, err := core.ApplyDeployEnv(p, b.Env); err != nil {
		os.Remove(zipPath)
		return nil, err
	}
	base := compose.ProjectDir(name)
	os.MkdirAll(base, 0o755)
	written, err := extractZip(zipPath, base)
	os.Remove(zipPath)
	if err != nil {
		return nil, err
	}
	mode, err := core.Autoprovision(p, base)
	if err != nil {
		return nil, err
	}
	p.Reload(s.DB)
	out, err := s.uploadResponse(p, name, written, mode)
	if err != nil {
		return nil, err
	}
	return ok(out)
}

func extractZip(zipPath, base string) ([]string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, Err(http.StatusBadRequest, "Uploaded data is not a valid zip archive")
	}
	defer zr.Close()
	var written []string
	for _, m := range zr.File {
		if strings.HasSuffix(m.Name, "/") {
			continue
		}
		dest, err := safeJoin(base, m.Name)
		if err != nil {
			return nil, err
		}
		os.MkdirAll(filepath.Dir(dest), 0o755)
		src, err := m.Open()
		if err != nil {
			return nil, Err(http.StatusBadRequest, "Uploaded data is not a valid zip archive")
		}
		out, err := os.Create(dest)
		if err != nil {
			src.Close()
			return nil, err
		}
		_, err = io.Copy(out, src)
		src.Close()
		out.Close()
		if err != nil {
			if errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) {
				return nil, Err(http.StatusBadRequest, "Uploaded data is not a valid zip archive")
			}
			return nil, err
		}
		written = append(written, relTo(base, dest))
	}
	return written, nil
}

type imageInspectOut struct {
	Ports        []int    `json:"ports"`
	UDPPorts     []int    `json:"udp_ports"`
	Websocket    bool     `json:"websocket"`
	Architecture *string  `json:"architecture"`
	OS           *string  `json:"os"`
	RepoTags     []string `json:"repo_tags"`
}

// inspectStagedImage reads an uploaded archive and checks it can run on the target:
// the main machine, or the named node.
func inspectStagedImage(path, node string) (*image.Info, error) {
	arch := ""
	if node != "" {
		n, err := models.GetNode(core.DB, node)
		if err != nil {
			return nil, err
		}
		if n == nil {
			return nil, Err(http.StatusBadRequest, fmt.Sprintf("Node '%s' not found", node))
		}
		arch = n.Hardware.Arch
	}
	info, err := image.Inspect(path)
	if err == nil {
		err = image.CheckRunnable(info, arch)
	}
	if err != nil {
		var ue *image.UserError
		if errors.As(err, &ue) {
			return nil, Err(http.StatusBadRequest, ue.Msg)
		}
		return nil, err
	}
	return info, nil
}

type inspectImageIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		UploadID  string `json:"upload_id" required:"true"`
		TotalSize *int64 `json:"total_size"`
		Node      string `json:"node" doc:"Check the image against this node's architecture."`
	}
}

func nonNilInts(v []int) []int {
	if v == nil {
		return []int{}
	}
	return v
}

func nonNilStrs(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (s *Server) uploadInspectImage(ctx context.Context, in *inspectImageIn) (*body[imageInspectOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := stagedUpload(in.ProjectName, in.Body.UploadID, in.Body.TotalSize)
	if err != nil {
		return nil, err
	}
	info, err := inspectStagedImage(p, in.Body.Node)
	if err != nil {
		return nil, err
	}
	return ok(imageInspectOut{Ports: nonNilInts(info.Ports), UDPPorts: nonNilInts(info.UDPPorts), Websocket: info.Websocket,
		Architecture: info.Architecture, OS: info.OS, RepoTags: nonNilStrs(info.RepoTags)})
}

func (s *Server) completeImageUpload(name, staged string, in *uploadCompleteIn) (UploadResponse, error) {
	b := &in.Body
	imagesDir := filepath.Join(config.S.DataDir, "images", name)
	archive := filepath.Join(imagesDir, b.UploadID+".tar")
	launched := false
	defer func() {
		if !launched {
			os.Remove(staged)
			os.Remove(archive)
		}
	}()
	info, err := inspectStagedImage(staged, b.Node)
	if err != nil {
		return UploadResponse{}, err
	}
	p, _, err := core.GetOrCreateProject(name)
	if err != nil {
		return UploadResponse{}, err
	}
	if err := core.PlaceProject(p, b.Node); err != nil {
		return UploadResponse{}, err
	}
	if st, err := os.Stat(staged); err == nil {
		// docker load unpacks the archive into docker's data directory on the target host.
		h := core.HostFor(p)
		if err := core.EnsureFree(h, core.DockerRoot(h), 2*st.Size()); err != nil {
			return UploadResponse{}, err
		}
	}
	if p.DeployMode == "compose" {
		return UploadResponse{}, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' is a compose project — remove and recreate it to deploy an image archive.", name))
	}
	os.MkdirAll(imagesDir, 0o755)
	if err := moveFile(staged, archive); err != nil {
		return UploadResponse{}, err
	}
	if _, err := core.ApplyDeployEnv(p, b.Env); err != nil {
		return UploadResponse{}, err
	}
	p.GitURL, p.GitBranch, p.DockerfilePath = nil, nil, nil
	p.Source = ptr("image")
	if b.Headless {
		err = core.ProvisionDockerfileHeadless(p)
	} else {
		if err = core.ProvisionDockerfile(p, b.ContainerPort, nil); err == nil {
			wsFlag := info.Websocket
			if b.Websocket != nil {
				wsFlag = *b.Websocket
			}
			core.ApplyWebsocket(p, wsFlag)
			err = p.Save(s.DB)
		}
	}
	if err != nil {
		return UploadResponse{}, err
	}
	key, err := core.LaunchDeploy(p, archive)
	if err != nil {
		return UploadResponse{}, err
	}
	launched = true
	ref := "untagged image"
	if len(info.RepoTags) > 0 {
		ref = info.RepoTags[0]
	}
	where := fmt.Sprintf("serving container port %d", derefInt(b.ContainerPort))
	if b.Headless {
		where = "as a background worker (no port, no nginx endpoint)"
	}
	wsPath := deployWSPath(name)
	job := jobStatus(key, fmt.Sprintf("Loading + starting %s — stream %s", ref, wsPath))
	pr := s.projectResponse(p)
	return UploadResponse{Status: "ok", Message: fmt.Sprintf("Deploying image %s to '%s' %s", ref, name, where),
		Count: 1, Files: []string{}, DeployMode: p.DeployMode, Provisioned: true, Project: &pr, WSPath: &wsPath, Job: &job}, nil
}

func derefInt(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

type uploadAbortIn struct {
	ProjectName string `path:"project_name"`
	UploadID    string `path:"upload_id"`
}

type statusOnly struct {
	Status string `json:"status"`
}

func (s *Server) uploadAbort(ctx context.Context, in *uploadAbortIn) (*body[statusOnly], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	p, err := stagingZipPath(in.ProjectName, in.UploadID)
	if err != nil {
		return nil, err
	}
	os.Remove(p)
	return ok(statusOnly{"ok"})
}

// ── restart / redeploy ──────────────────────────────────────────────────────────

func (s *Server) restartProject(ctx context.Context, in *projectPath) (*body[JobStatus], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if p.DeployMode != "dockerfile" && p.DeployMode != "compose" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' has no deploy yet (deploy_mode=%s) — nothing to restart", p.Name, p.DeployMode))
	}
	key, msg, err := core.LaunchRestart(p)
	if err != nil {
		return nil, err
	}
	return ok(jobStatus(key, msg))
}

func (s *Server) redeployProject(ctx context.Context, in *projectPath) (*body[PluginAddResponse], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if models.Deref(p.GitURL) == "" {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Project '%s' was not deployed from git — there is no origin to re-clone. Deploy it from a repository first (`fhcli deploy %s <git-url>`).",
			p.Name, p.Name))
	}
	key, mode, err := core.DeployFromGit(p, *p.GitURL, p.GitBranch, nil)
	if err != nil {
		return nil, err
	}
	branch := models.Deref(p.GitBranch)
	if branch == "" {
		branch = "the default branch"
	}
	wsPath := deployWSPath(p.Name)
	return ok(PluginAddResponse{
		Status: "ok", Message: fmt.Sprintf("Project '%s' redeployed from %s", p.Name, branch),
		Project: s.projectResponse(p),
		Job:     jobStatus(key, fmt.Sprintf("Redeploying '%s' (%s) — stream %s", p.Name, mode, wsPath)),
		WSPath:  &wsPath,
	})
}

// ── deploy stream ───────────────────────────────────────────────────────────────

// deployStreamSession tails a project's build+run job to exit (WS /projects/{n}/deploy
// and WS /git/deploy/{n}). Guests scoped to the project are admitted.
func (s *Server) deployStreamSession(w http.ResponseWriter, r *http.Request, name string) {
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	if !ws.Authenticate(c, s.DB, name) {
		return
	}
	p, _ := models.GetProject(s.DB, name)
	if p == nil {
		c.Reject(4404, fmt.Sprintf("project '%s' not found — upload it first", name))
		return
	}
	key := core.ProjectJobKey(p)
	if jobsGet(key) == nil {
		c.Reject(4404, fmt.Sprintf("no deploy job for '%s' — upload it first", name))
		return
	}
	streamToExit(c, key)
}

// streamToExit sends ready, tails the job, then exit + close (nothing on a disconnect).
func streamToExit(c *ws.Conn, key string) {
	c.Send("ready")
	code := ws.StreamJob(c, key)
	if code == nil {
		return
	}
	c.Send("exit", "code", *code)
	c.Close(1000, "")
}
