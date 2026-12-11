package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// app/routers/volumes.py

var volumesTag = []string{"volumes"}

const (
	volumeStagingTTL = 6 * time.Hour
	maxChunk         = 8 * 1024 * 1024
)

func (s *Server) registerVolumes() {
	reg(s, http.MethodGet, "/projects/{project_name}/volumes", "list_volumes_projects__project_name__volumes_get",
		"List the project's docker volumes with their measured sizes", volumesTag, s.listVolumes)
	reg(s, http.MethodPost, "/projects/{project_name}/volumes/{volume}/download",
		"prepare_download_projects__project_name__volumes__volume__download_post",
		"Archive a volume into staging and return an id to fetch it with", volumesTag, s.prepareDownload)
	s.raw(http.MethodGet, "/projects/{project_name}/volumes/{volume}/download/{download_id}",
		"download_chunk_projects__project_name__volumes__volume__download__download_id__get",
		"Fetch one piece of a staged volume archive", volumesTag, s.downloadChunk)
	reg(s, http.MethodDelete, "/projects/{project_name}/volumes/{volume}/download/{download_id}",
		"abort_download_projects__project_name__volumes__volume__download__download_id__delete",
		"Discard a staged volume archive", volumesTag, s.abortDownload)
	s.raw(http.MethodPost, "/projects/{project_name}/volumes/{volume}/upload/chunk",
		"upload_chunk_projects__project_name__volumes__volume__upload_chunk_post",
		"Append one piece of a volume archive at the given byte offset", volumesTag, s.volumeUploadChunk)
	reg(s, http.MethodPost, "/projects/{project_name}/volumes/{volume}/upload/complete",
		"complete_upload_projects__project_name__volumes__volume__upload_complete_post",
		"Validate the uploaded archive and restore it into the volume", volumesTag, s.completeVolumeUpload)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) projectVolume(p *models.Project, volume string) (*core.VolumeInfo, error) {
	v := core.FindVolume(p, volume)
	if v == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Volume '%s' not found in project '%s'", volume, p.Name))
	}
	return v, nil
}

func volumeStagingDir(project string) string {
	d := filepath.Join(config.S.DataDir, "volumes", project)
	os.MkdirAll(d, 0o755)
	return d
}

func volumeStagingPath(project, prefix, id string) (string, error) {
	if !uploadIDRE.MatchString(id) {
		return "", Err(http.StatusBadRequest, fmt.Sprintf("Invalid id '%s'", id))
	}
	return filepath.Join(volumeStagingDir(project), prefix+"-"+id+".tar"), nil
}

func sweepVolumeStaging(project string) {
	d := volumeStagingDir(project)
	entries, _ := os.ReadDir(d)
	for _, e := range entries {
		p := filepath.Join(d, e.Name())
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && time.Since(st.ModTime()) > volumeStagingTTL {
			os.Remove(p)
		}
	}
}

type volumesOut struct {
	Project    string            `json:"project"`
	Volumes    []core.VolumeInfo `json:"volumes"`
	TotalBytes int64             `json:"total_bytes"`
}

type listVolumesIn struct {
	ProjectName string `path:"project_name"`
	Refresh     bool   `query:"refresh" doc:"Re-measure sizes instead of using the cache"`
}

func (s *Server) listVolumes(ctx context.Context, in *listVolumesIn) (*body[volumesOut], error) {
	if _, err := s.requireProject(ctx, in.ProjectName); err != nil {
		return nil, err
	}
	p, err := s.getProject(in.ProjectName)
	if err != nil {
		return nil, err
	}
	if in.Refresh {
		var names []string
		for _, v := range core.ListProjectVolumes(p, false, false) {
			names = append(names, v.Name)
		}
		core.ForgetSizes(names)
	}
	vols := core.ListProjectVolumes(p, true, true)
	var total int64
	for _, v := range vols {
		if v.SizeBytes != nil {
			total += *v.SizeBytes
		}
	}
	return ok(volumesOut{Project: in.ProjectName, Volumes: vols, TotalBytes: total})
}

type volumePath struct {
	ProjectName string `path:"project_name"`
	Volume      string `path:"volume"`
}

type volumeDownloadOut struct {
	Status     string `json:"status"`
	Message    string `json:"message"`
	DownloadID string `json:"download_id"`
	Filename   string `json:"filename"`
	Size       int64  `json:"size"`
}

// volumeAccess runs the access check, then resolves project + volume.
func (s *Server) volumeAccess(ctx context.Context, project, volume string) (*models.Project, *core.VolumeInfo, error) {
	if _, err := s.requireProject(ctx, project); err != nil {
		return nil, nil, err
	}
	p, err := s.getProject(project)
	if err != nil {
		return nil, nil, err
	}
	v, err := s.projectVolume(p, volume)
	if err != nil {
		return nil, nil, err
	}
	return p, v, nil
}

func (s *Server) prepareDownload(ctx context.Context, in *volumePath) (*body[volumeDownloadOut], error) {
	p, info, err := s.volumeAccess(ctx, in.ProjectName, in.Volume)
	if err != nil {
		return nil, err
	}
	if !info.Exists {
		return nil, Err(http.StatusBadRequest, fmt.Sprintf(
			"Volume '%s' is declared but has not been created yet — deploy the project first", in.Volume))
	}
	sweepVolumeStaging(in.ProjectName)
	id := randomHex(16)
	path, _ := volumeStagingPath(in.ProjectName, "dl", id)
	success, msg := core.TarVolume(core.HostFor(p), in.Volume, path)
	if !success {
		os.Remove(path)
		return nil, Err(http.StatusInternalServerError, msg)
	}
	label := strings.ReplaceAll(strings.Trim(info.Label, "/"), "/", "-")
	if label == "" {
		label = in.Volume
	}
	st, _ := os.Stat(path)
	return ok(volumeDownloadOut{Status: "ok", Message: msg, DownloadID: id,
		Filename: fmt.Sprintf("%s-%s.tar", in.ProjectName, label), Size: st.Size()})
}

// optQueryInt reads an optional integer query parameter with bounds (FastAPI Query).
func optQueryInt(r *http.Request, key string, def, min, max int64) (int64, error) {
	raw := r.URL.Query().Get(key)
	if _, present := r.URL.Query()[key]; !present {
		return def, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key},
			Msg: "Input should be a valid integer, unable to parse string as an integer", Type: "int_parsing"}}}
	}
	if n < min {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key},
			Msg: fmt.Sprintf("Input should be greater than or equal to %d", min), Type: "greater_than_equal"}}}
	}
	if max > 0 && n > max {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"query", key},
			Msg: fmt.Sprintf("Input should be less than or equal to %d", max), Type: "less_than_equal"}}}
	}
	return n, nil
}

func (s *Server) downloadChunk(w http.ResponseWriter, r *http.Request) {
	project, volume, id := chiParam(r, "project_name"), chiParam(r, "volume"), chiParam(r, "download_id")
	offset, err := optQueryInt(r, "offset", 0, 0, 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	length, err := optQueryInt(r, "length", 1024*1024, 1, maxChunk)
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, _, err := s.volumeAccess(r.Context(), project, volume); err != nil {
		writeErr(w, err)
		return
	}
	path, err := volumeStagingPath(project, "dl", id)
	if err != nil {
		writeErr(w, err)
		return
	}
	serveChunk(w, path, offset, length, "No staged archive for this download_id")
}

// serveChunk answers with bytes [offset, offset+length) of path and the X-* size headers.
func serveChunk(w http.ResponseWriter, path string, offset, length int64, missing string) {
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, Err(http.StatusNotFound, missing))
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	if !st.Mode().IsRegular() {
		writeErr(w, Err(http.StatusNotFound, missing))
		return
	}
	buf := make([]byte, length)
	n, _ := f.ReadAt(buf, offset)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Total-Size", strconv.FormatInt(st.Size(), 10))
	w.Header().Set("X-Chunk-Offset", strconv.FormatInt(offset, 10))
	w.Header().Set("X-Chunk-Length", strconv.Itoa(n))
	w.Header().Set("Content-Length", strconv.Itoa(n))
	w.WriteHeader(http.StatusOK)
	w.Write(buf[:n])
}

type downloadIDPath struct {
	ProjectName string `path:"project_name"`
	Volume      string `path:"volume"`
	DownloadID  string `path:"download_id"`
}

func (s *Server) abortDownload(ctx context.Context, in *downloadIDPath) (*body[statusOnly], error) {
	if _, _, err := s.volumeAccess(ctx, in.ProjectName, in.Volume); err != nil {
		return nil, err
	}
	path, err := volumeStagingPath(in.ProjectName, "dl", in.DownloadID)
	if err != nil {
		return nil, err
	}
	os.Remove(path)
	return ok(statusOnly{"ok"})
}

func (s *Server) volumeUploadChunk(w http.ResponseWriter, r *http.Request) {
	project, volume := chiParam(r, "project_name"), chiParam(r, "volume")
	uploadID, err := queryStr(r, "upload_id")
	if err != nil {
		writeErr(w, err)
		return
	}
	offset, err := queryInt(r, "offset")
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := s.requireProject(r.Context(), project); err != nil {
		writeErr(w, err)
		return
	}
	if offset < 0 {
		writeErr(w, Err(http.StatusBadRequest, "offset must be >= 0"))
		return
	}
	p, err := s.getProject(project)
	if err == nil {
		_, err = s.projectVolume(p, volume)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	path, err := volumeStagingPath(project, "up", uploadID)
	if err != nil {
		writeErr(w, err)
		return
	}
	n, err := writeAt(path, offset, io.LimitReader(r.Body, 1<<40))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "received": n})
}

type volumeCompleteIn struct {
	ProjectName string `path:"project_name"`
	Volume      string `path:"volume"`
	Body        struct {
		UploadID  string `json:"upload_id" required:"true"`
		TotalSize *int64 `json:"total_size"`
	}
}

type volumeRestoreOut struct {
	Status     string  `json:"status"`
	Operation  string  `json:"operation"`
	Message    string  `json:"message"`
	Volume     string  `json:"volume"`
	WSPath     *string `json:"ws_path"`
	StatusPath *string `json:"status_path"`
}

func (s *Server) completeVolumeUpload(ctx context.Context, in *volumeCompleteIn) (*body[volumeRestoreOut], error) {
	p, info, err := s.volumeAccess(ctx, in.ProjectName, in.Volume)
	if err != nil {
		return nil, err
	}
	path, err := volumeStagingPath(in.ProjectName, "up", in.Body.UploadID)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, Err(http.StatusNotFound, "No staged upload for this upload_id")
	}
	fail := func(e error) (*body[volumeRestoreOut], error) {
		os.Remove(path)
		return nil, e
	}
	if in.Body.TotalSize != nil && st.Size() != *in.Body.TotalSize {
		return fail(Err(http.StatusBadRequest, "Staged upload is incomplete (size mismatch)"))
	}
	if !core.IsTarfile(path) {
		return fail(Err(http.StatusBadRequest, "Uploaded data is not a tar archive"))
	}
	if !info.Exists {
		return fail(Err(http.StatusBadRequest, fmt.Sprintf("Volume '%s' has not been created yet — deploy the project first", in.Volume)))
	}
	if p.DeployMode == "compose" {
		missing := core.ComposeMissingImages(p.Name, core.AbsProjectDir(p.Name), env.ProjectEnvFile(s.DB, p))
		if len(missing) > 0 {
			return fail(Err(http.StatusBadRequest, fmt.Sprintf(
				"Project '%s' has no built image for: %s — deploy it before restoring a volume, or the stack could not be started again afterwards.",
				p.Name, strings.Join(missing, ", "))))
		}
	}
	// The volume is wiped first, so only what the archive adds over its current size counts.
	h := core.HostFor(p)
	need := st.Size()
	if cur, _ := core.VolumeSize(h, in.Volume, true, false); cur != nil {
		need -= *cur
	}
	if err := core.EnsureFree(h, core.DockerRoot(h), need); err != nil {
		return fail(err)
	}
	if _, err := core.VolumeRestore(p.ID, in.Volume, path); err != nil {
		return fail(err)
	}
	statusPath := "/projects/" + p.Name + "/status"
	if p.DeployMode == "compose" {
		statusPath = "/projects/" + p.Name + "/compose/status"
	}
	wsPath := deployWSPath(p.Name)
	return ok(volumeRestoreOut{Status: "running", Operation: "volume_restore",
		Message: fmt.Sprintf("Restoring volume '%s' — the project's containers are stopped, the volume replaced, then started again", in.Volume),
		Volume:  in.Volume, WSPath: &wsPath, StatusPath: &statusPath})
}
