package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/cron"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/backuptargets"
	"github.com/aafanasev-dev/freeholdy/internal/ws"
)

// app/routers/backups.py — project archives (router) and the /backups system routes.
// Access: a guest may list and download its own project's archives, and may back it up
// and restore from an archive only while an admin has enabled backups for the project
// (BackupConfig.enabled — guestBackupAllowed). Deleting an archive, choosing a destination
// for one backup (`target`), importing an archive, every backup config (read and write)
// and every /backups/* route are admin.

var backupsTag = []string{"backups"}

func (s *Server) registerBackups() {
	p := "/projects/{project_name}"
	reg(s, http.MethodGet, p+"/backups", "list_project_backups_projects__project_name__backups_get",
		"List the project's backup archives (newest first)", backupsTag, s.listProjectBackups)
	reg(s, http.MethodPost, p+"/backups", "create_project_backup_projects__project_name__backups_post",
		"Back the project up now — stream WS /projects/{name}/backup", backupsTag, s.createProjectBackup)
	s.raw(http.MethodGet, p+"/backups/{backup_id}/download",
		"download_project_backup_projects__project_name__backups__backup_id__download_get",
		"Fetch one piece of a backup archive", backupsTag, s.downloadProjectBackup)
	reg(s, http.MethodDelete, p+"/backups/{backup_id}", "delete_project_backup_projects__project_name__backups__backup_id__delete",
		"Delete a backup archive (and optionally its remote copy)", backupsTag, s.deleteProjectBackup)
	s.raw(http.MethodPost, p+"/backups/upload/chunk", "upload_backup_chunk_projects__project_name__backups_upload_chunk_post",
		"Append one piece of a backup archive at the given byte offset", backupsTag, s.uploadBackupChunk)
	reg(s, http.MethodPost, p+"/backups/upload/complete", "complete_backup_upload_projects__project_name__backups_upload_complete_post",
		"Import the uploaded archive as a new archived version", backupsTag, s.completeBackupUpload)
	reg(s, http.MethodGet, p+"/backup-config", "get_project_backup_config_projects__project_name__backup_config_get",
		"The project's automatic-backup settings (admin only)", backupsTag, s.getProjectBackupConfig)
	reg(s, http.MethodPut, p+"/backup-config", "set_project_backup_config_projects__project_name__backup_config_put",
		"Change the project's automatic-backup settings", backupsTag, s.setProjectBackupConfig)
	reg(s, http.MethodPost, p+"/backups/{backup_id}/restore", "restore_project_backup_projects__project_name__backups__backup_id__restore_post",
		"Restore the project's volumes (and optionally env) from an archive — stream WS /projects/{name}/deploy", backupsTag, s.restoreProjectBackup)
	s.ws(p+"/backup", s.backupStreamSession)

	reg(s, http.MethodGet, "/backups/targets", "list_backup_targets_backups_targets_get",
		"The backup destinations declared in the server's .env", backupsTag, s.listBackupTargets)
	reg(s, http.MethodPost, "/backups/targets/{name}/test", "test_backup_target_backups_targets__name__test_post",
		"Check that a destination is reachable and the credentials work", backupsTag, s.testBackupTarget)
	reg(s, http.MethodGet, "/backups/database", "list_database_backups_backups_database_get",
		"List backups of the freeholdy database itself", backupsTag, s.listDatabaseBackups)
	reg(s, http.MethodPost, "/backups/database", "create_database_backup_backups_database_post",
		"Back the freeholdy database up now", backupsTag, s.createDatabaseBackup)
	s.raw(http.MethodGet, "/backups/database/{backup_id}/download",
		"download_database_backup_backups_database__backup_id__download_get",
		"Fetch one piece of a database backup archive", backupsTag, s.downloadDatabaseBackup)
	reg(s, http.MethodDelete, "/backups/database/{backup_id}", "delete_database_backup_backups_database__backup_id__delete",
		"Delete a database backup archive", backupsTag, s.deleteDatabaseBackup)
	reg(s, http.MethodGet, "/backups/database/config", "get_database_backup_config_backups_database_config_get",
		"Automatic-backup settings for the freeholdy database", backupsTag, s.getDatabaseBackupConfig)
	reg(s, http.MethodPut, "/backups/database/config", "set_database_backup_config_backups_database_config_put",
		"Change the database's automatic-backup settings", backupsTag, s.setDatabaseBackupConfig)
}

// ── shapes ──────────────────────────────────────────────────────────────────────

type backupInfo struct {
	ID           int64    `json:"id"`
	Project      *string  `json:"project"`
	Version      *int     `json:"version"`
	Kind         string   `json:"kind"`
	Imported     bool     `json:"imported"`
	Filename     string   `json:"filename"`
	SizeBytes    *int64   `json:"size_bytes"`
	SHA256       *string  `json:"sha256"`
	HasImages    bool     `json:"has_images"`
	HasVolumes   bool     `json:"has_volumes"`
	HasEnv       bool     `json:"has_env"`
	HasProject   bool     `json:"has_project"`
	Status       string   `json:"status"`
	Message      string   `json:"message"`
	TargetName   *string  `json:"target_name"`
	RemoteStatus string   `json:"remote_status"`
	RemotePath   *string  `json:"remote_path"`
	CreatedAt    *db.Time `json:"created_at"`
	// LocalPresent is false when only the target still holds the archive.
	LocalPresent bool       `json:"local_present"`
	SetID        int64      `json:"set_id"`
	Copies       []copyInfo `json:"copies" doc:"Where the archive's bytes are: main (this server), node:<name> or a .env target"`
}

type copyInfo struct {
	Location  string   `json:"location"`
	Status    string   `json:"status"`
	Path      *string  `json:"path"`
	Message   string   `json:"message"`
	CreatedAt *db.Time `json:"created_at"`
}

type backupsOut struct {
	Project    *string      `json:"project"`
	Backups    []backupInfo `json:"backups"`
	TotalBytes int64        `json:"total_bytes"`
	Enabled    bool         `json:"enabled" doc:"An admin enabled backups for this scope; a guest token may back up and restore only then."`
}

type backupCreateOut struct {
	Status  string      `json:"status"`
	Message string      `json:"message"`
	Backup  *backupInfo `json:"backup"`
	Job     *JobStatus  `json:"job"`
	WSPath  *string     `json:"ws_path"`
}

type backupConfigOut struct {
	Project        *string  `json:"project"`
	Enabled        bool     `json:"enabled"`
	ScheduleCron   *string  `json:"schedule_cron"`
	OnDeploy       bool     `json:"on_deploy"`
	KeepLocal      int      `json:"keep_local"`
	KeepRemote     int      `json:"keep_remote"`
	TargetName     *string  `json:"target_name" doc:"The first of targets (the single destination of older clients)"`
	Targets        []string `json:"targets" doc:"Locations that get a copy besides home: node:<name>, a .env target, or main"`
	HomeSetting    *string  `json:"home_setting" doc:"main, node, or null = the project's node when it runs on one"`
	Home           string   `json:"home" doc:"Where archives are built and kept to keep_local: main or node:<name>"`
	Node           *string  `json:"node" doc:"The node the project runs on (null = this server): what home 'node' means"`
	IncludeVolumes bool     `json:"include_volumes"`
	LastRunAt      *db.Time `json:"last_run_at"`
	LastStatus     *string  `json:"last_status"`
	LastMessage    string   `json:"last_message"`
}

type createBackupBody struct {
	Version        *int    `json:"version"`
	IncludeVolumes *bool   `json:"include_volumes"`
	Upload         *bool   `json:"upload"`
	Target         *string `json:"target,omitempty" doc:"Copy this archive to this one location instead of the configured targets ('' = keep it at home only; admin only)"`
}

type setBackupConfigBody struct {
	Enabled        *bool     `json:"enabled"`
	ScheduleCron   *string   `json:"schedule_cron"`
	OnDeploy       *bool     `json:"on_deploy"`
	KeepLocal      *int      `json:"keep_local"`
	KeepRemote     *int      `json:"keep_remote"`
	TargetName     *string   `json:"target_name" doc:"Older clients: one destination ('' = none); replaces targets"`
	Targets        *[]string `json:"targets,omitempty" doc:"Every location that gets a copy besides home"`
	Home           *string   `json:"home,omitempty" doc:"main, node (the project's node), or '' = automatic"`
	IncludeVolumes *bool     `json:"include_volumes"`
}

func (b *setBackupConfigBody) validate() error {
	if b.ScheduleCron != nil && strings.TrimSpace(*b.ScheduleCron) != "" {
		expr := strings.TrimSpace(*b.ScheduleCron)
		if !cron.Valid(expr) {
			return Field422("schedule_cron", fmt.Sprintf(
				"'%s' is not a valid cron expression — five fields (minute hour day month weekday), e.g. '0 3 * * *' for 03:00 daily", expr))
		}
		b.ScheduleCron = &expr
	}
	if b.KeepLocal != nil && *b.KeepLocal < 1 {
		return Field422("keep_local", "keep_local must be >= 1")
	}
	if b.KeepRemote != nil && *b.KeepRemote < 0 {
		return Field422("keep_remote", "keep_remote must be >= 0 (0 = keep everything remotely)")
	}
	return nil
}

func (s *Server) backupInfo(row *models.Backup) backupInfo {
	out := backupInfo{ID: row.ID, Version: row.Version, Kind: row.Kind, Imported: row.Imported, Filename: row.Filename,
		SizeBytes: row.SizeBytes, SHA256: row.SHA256, HasImages: row.HasImages, HasVolumes: row.HasVolumes,
		HasEnv: row.HasEnv, HasProject: row.HasProject, Status: row.Status, Message: row.Message,
		TargetName: row.TargetName(), RemoteStatus: row.RemoteStatus(), LocalPresent: row.LocalPresent(),
		SetID: row.SetID, Copies: []copyInfo{}}
	if rc := row.Remote(); rc != nil {
		out.RemotePath = rc.Path
	}
	for _, c := range row.Copies {
		ci := copyInfo{Location: c.Location, Status: c.Status, Path: c.Path, Message: c.Message}
		if c.CreatedAt.Valid() {
			t := c.CreatedAt
			ci.CreatedAt = &t
		}
		out.Copies = append(out.Copies, ci)
	}
	if row.ProjectID != nil {
		if p, _ := models.GetProjectByID(s.DB, *row.ProjectID); p != nil {
			out.Project = &p.Name
		}
	} else if set, _ := models.GetBackupSet(s.DB, row.SetID); set != nil && set.Kind == models.SetProject {
		out.Project = &set.Name // a deleted project's set keeps the name it had
	}
	if row.CreatedAt.Valid() {
		t := row.CreatedAt
		out.CreatedAt = &t
	}
	return out
}

func scopeProjectName(p *models.Project) *string {
	if p == nil {
		return nil
	}
	return &p.Name
}

func (s *Server) backupsResponse(p *models.Project) (*body[backupsOut], error) {
	rows, err := core.ListBackups(p)
	if err != nil {
		return nil, err
	}
	out := backupsOut{Project: scopeProjectName(p), Backups: []backupInfo{}, Enabled: backupsEnabled(s.DB, p)}
	for _, r := range rows {
		out.Backups = append(out.Backups, s.backupInfo(r))
		if r.SizeBytes != nil && r.LocalPresent() { // what this server's disk holds
			out.TotalBytes += *r.SizeBytes
		}
	}
	return ok(out)
}

func (s *Server) configResponse(p *models.Project) (*body[backupConfigOut], error) {
	c, err := core.GetBackupConfig(p)
	if err != nil {
		return nil, err
	}
	out := backupConfigOut{Project: scopeProjectName(p), Enabled: c.Enabled, ScheduleCron: c.ScheduleCron,
		OnDeploy: c.OnDeploy, KeepLocal: c.KeepLocal, KeepRemote: c.KeepRemote, TargetName: c.TargetName(),
		Targets: nonNilStrings(c.Targets), HomeSetting: c.Home, Home: core.HomeLocation(p, c), Node: projectNodeName(p),
		IncludeVolumes: c.IncludeVolumes, LastStatus: c.LastStatus, LastMessage: c.LastMessage}
	if c.LastRunAt.Valid() {
		t := c.LastRunAt
		out.LastRunAt = &t
	}
	return ok(out)
}

func (s *Server) applyConfig(p *models.Project, b *setBackupConfigBody) (*body[backupConfigOut], error) {
	c, err := core.GetBackupConfig(p)
	if err != nil {
		return nil, err
	}
	if b.Enabled != nil {
		c.Enabled = *b.Enabled
	}
	if b.ScheduleCron != nil {
		c.ScheduleCron = optStr(strings.TrimSpace(*b.ScheduleCron))
	}
	if b.OnDeploy != nil {
		c.OnDeploy = *b.OnDeploy
	}
	if b.KeepLocal != nil {
		c.KeepLocal = *b.KeepLocal
	}
	if b.KeepRemote != nil {
		c.KeepRemote = *b.KeepRemote
	}
	var targets *[]string
	if b.TargetName != nil {
		t := []string{}
		if name := strings.TrimSpace(*b.TargetName); name != "" {
			t = []string{name}
		}
		targets = &t
	}
	if b.Targets != nil {
		targets = b.Targets
	}
	if targets != nil {
		var clean []string
		for _, name := range *targets {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			if name != models.CopyMain && backuptargets.Get(name) == nil {
				return nil, Err(http.StatusBadRequest, fmt.Sprintf(
					"No backup target '%s' — see GET /backups/targets for the configured destinations and nodes", name))
			}
			clean = append(clean, name)
		}
		c.Targets = core.ExtraTargets(clean, "")
	}
	if b.Home != nil {
		switch h := strings.TrimSpace(*b.Home); h {
		case "":
			c.Home = nil
		case core.HomeMain, core.HomeNode:
			if p == nil && h == core.HomeNode {
				return nil, Err(http.StatusBadRequest, "The freeholdy database is always backed up on this server")
			}
			c.Home = &h
		default:
			return nil, Err(http.StatusBadRequest, fmt.Sprintf("home must be 'main', 'node' or '' (automatic), not '%s'", h))
		}
	}
	if b.IncludeVolumes != nil {
		c.IncludeVolumes = *b.IncludeVolumes
	}
	if err := c.Save(s.DB); err != nil {
		return nil, err
	}
	if err := core.PruneLocal(p, func(string) {}); err != nil {
		return nil, err
	}
	return s.configResponse(p)
}

func (s *Server) launchBackup(p *models.Project, b *createBackupBody) (*body[backupCreateOut], error) {
	if b == nil {
		b = &createBackupBody{}
	}
	scope := core.ScopeName(p)
	key := core.CreateJobKey(scope)
	if job := jobs.Get(key); job != nil && job.Status() == jobs.Running {
		return nil, Err(http.StatusConflict, fmt.Sprintf("A backup of %s is already running", scope))
	}
	var pid *int64
	if p != nil {
		pid = &p.ID
		// The backup stops the project while it archives the volumes: not during a deploy.
		if job := jobs.Get(core.ProjectJobKey(p)); job != nil && job.Status() == jobs.Running {
			return nil, Err(http.StatusConflict, fmt.Sprintf(
				"Project '%s' is busy with a %s job — back it up when it finishes", p.Name, job.Operation))
		}
		// A quick check on what is already known (cached volume sizes); the job checks
		// again with every size measured.
		withVols := true
		if cfg, _ := core.GetBackupConfig(p); cfg != nil {
			withVols = cfg.IncludeVolumes
		}
		if b.IncludeVolumes != nil {
			withVols = *b.IncludeVolumes
		}
		need := core.EstimateBackupBytes(p, nil, withVols, false)
		if err := core.EnsureFree(host.LocalHost(), core.BackupsRoot(), 2*need); err != nil {
			return nil, err
		}
	}
	if _, err := core.CreateBackup(pid, "manual", b.Version, b.IncludeVolumes, b.Upload, b.Target); err != nil {
		var ve *core.ValueError
		if errors.As(err, &ve) {
			return nil, Err(http.StatusBadRequest, ve.Msg)
		}
		return nil, err
	}
	latest, err := core.ListBackups(p)
	if err != nil {
		return nil, err
	}
	var wsPath *string
	msg := "Backing up " + scope
	if p != nil {
		path := "/projects/" + p.Name + "/backup"
		wsPath = &path
		msg += " — stream " + path
	}
	out := backupCreateOut{Status: "ok", Message: msg, WSPath: wsPath}
	if len(latest) > 0 {
		info := s.backupInfo(latest[0])
		out.Backup = &info
	}
	job := jobStatus(key, "Backup launched")
	out.Job = &job
	return ok(out)
}

func (s *Server) scopedBackup(p *models.Project, id int64) (*models.Backup, error) {
	row, err := core.GetScopeBackup(p, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		scope := "the database"
		if p != nil {
			scope = fmt.Sprintf("project '%s'", p.Name)
		}
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Backup %d not found for %s", id, scope))
	}
	return row, nil
}

type deleteBackupOut struct {
	Status  string   `json:"status"`
	Details []string `json:"details"`
}

func (s *Server) deleteBackup(row *models.Backup, remote bool) (*body[deleteBackupOut], error) {
	details, err := core.DeleteArchive(row, remote)
	if err != nil {
		return nil, err
	}
	return ok(deleteBackupOut{"ok", details})
}

// ── project routes ──────────────────────────────────────────────────────────────

func (s *Server) projectAccess(ctx context.Context, name string, admin bool) (*models.Project, error) {
	var err error
	if admin {
		_, err = s.requireAdmin(ctx)
	} else {
		_, err = s.requireProject(ctx, name)
	}
	if err != nil {
		return nil, err
	}
	return s.getProject(name)
}

// backupsEnabled reports whether an admin turned backups on for the scope. FindBackupConfig,
// not core.GetBackupConfig: reading must not create a row.
func backupsEnabled(q models.Querier, p *models.Project) bool {
	var pid *int64
	if p != nil {
		pid = &p.ID
	}
	c, err := models.FindBackupConfig(q, pid)
	return err == nil && c != nil && c.Enabled
}

// guestBackupAllowed admits an admin always, and a guest only while an admin has enabled
// backups for the project: a guest may use the capability, never create it.
func (s *Server) guestBackupAllowed(ctx context.Context, p *models.Project) error {
	t, err := s.requireToken(ctx)
	if err != nil {
		return err
	}
	if t.IsAdmin() || backupsEnabled(s.DB, p) {
		return nil
	}
	return Err(http.StatusForbidden, fmt.Sprintf(
		"Backups are not enabled for project '%s' — ask the server administrator to enable them", p.Name))
}

func (s *Server) listProjectBackups(ctx context.Context, in *projectPath) (*body[backupsOut], error) {
	p, err := s.projectAccess(ctx, in.ProjectName, false)
	if err != nil {
		return nil, err
	}
	return s.backupsResponse(p)
}

type createProjectBackupIn struct {
	ProjectName string            `path:"project_name"`
	Body        *createBackupBody `required:"false"`
}

func (s *Server) createProjectBackup(ctx context.Context, in *createProjectBackupIn) (*body[backupCreateOut], error) {
	// Picking a destination is backup policy, which is the operator's.
	admin := in.Body != nil && in.Body.Target != nil
	p, err := s.projectAccess(ctx, in.ProjectName, admin)
	if err != nil {
		return nil, err
	}
	if err := s.guestBackupAllowed(ctx, p); err != nil {
		return nil, err
	}
	return s.launchBackup(p, in.Body)
}

type restoreBackupBody struct {
	RestoreEnv *bool `json:"restore_env,omitempty" doc:"Also put the archive's env files back (default true)"`
}

type restoreBackupIn struct {
	ProjectName string             `path:"project_name"`
	BackupID    int64              `path:"backup_id"`
	Body        *restoreBackupBody `required:"false"`
}

type restoreBackupOut struct {
	Status  string     `json:"status"`
	Message string     `json:"message"`
	Project string     `json:"project"`
	Job     *JobStatus `json:"job"`
	WSPath  *string    `json:"ws_path"`
}

// restoreProjectBackup replaces the project's volume contents (and optionally its env)
// with an archive's. An archive kept only at a node is fetched back inside the job.
func (s *Server) restoreProjectBackup(ctx context.Context, in *restoreBackupIn) (*body[restoreBackupOut], error) {
	p, err := s.projectAccess(ctx, in.ProjectName, false)
	if err != nil {
		return nil, err
	}
	if err := s.guestBackupAllowed(ctx, p); err != nil {
		return nil, err
	}
	row, err := s.scopedBackup(p, in.BackupID)
	if err != nil {
		return nil, err
	}
	restoreEnv := in.Body == nil || in.Body.RestoreEnv == nil || *in.Body.RestoreEnv
	key := core.RestoreJobKey(p)
	if job := jobs.Get(key); job != nil && job.Status() == jobs.Running {
		return nil, Err(http.StatusConflict, fmt.Sprintf(
			"Project '%s' is busy with a %s job — try again when it finishes", p.Name, job.Operation))
	}
	if row.SizeBytes != nil {
		if err := core.EnsureRestoreSpace(p, *row.SizeBytes); err != nil {
			return nil, err
		}
	}
	if _, err := core.RestoreData(p.ID, row.ID, restoreEnv); err != nil {
		var ve *core.ValueError
		if errors.As(err, &ve) {
			return nil, Err(http.StatusBadRequest, ve.Msg)
		}
		return nil, err
	}
	what := "volumes"
	if restoreEnv && row.HasEnv {
		what = "volumes and env"
	}
	from := ""
	if !row.LocalPresent() {
		from = " (fetching it from " + models.Deref(row.TargetName()) + " first)"
	}
	op := "backup_restore"
	wsPath := deployWSPath(p.Name)
	return ok(restoreBackupOut{Status: "ok", Project: p.Name,
		Message: fmt.Sprintf("Restoring %s of '%s' from %s%s — stream %s", what, p.Name, row.Filename, from, wsPath),
		Job:     &JobStatus{Status: "running", Operation: &op, Message: "Restore launched", Logs: jobs.Logs(key)},
		WSPath:  &wsPath})
}

// serveBackupChunk serves a piece of an archive that is on local disk.
func serveBackupChunk(w http.ResponseWriter, row *models.Backup, offset, length int64) {
	if !row.LocalPresent() {
		// Kept at a node (its home, or pruned here): read the piece from there.
		data, total, found, err := core.ReadNodeCopy(row, offset, length)
		if found && err == nil {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("X-Total-Size", strconv.FormatInt(total, 10))
			w.Header().Set("X-Chunk-Offset", strconv.FormatInt(offset, 10))
			w.Header().Set("X-Chunk-Length", strconv.Itoa(len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			return
		}
		if err != nil {
			writeErr(w, Err(http.StatusBadGateway, err.Error()))
			return
		}
		writeErr(w, Err(http.StatusConflict, fmt.Sprintf(
			"Backup %d is not on this server and no connected node holds it — only %s has it (a restore fetches it back)",
			row.ID, models.Deref(row.TargetName()))))
		return
	}
	serveChunk(w, core.ArchivePath(row), offset, length, "Backup archive is missing from disk")
}

func (s *Server) chunkParams(r *http.Request) (int64, int64, error) {
	offset, err := optQueryInt(r, "offset", 0, 0, 0)
	if err != nil {
		return 0, 0, err
	}
	length, err := optQueryInt(r, "length", 1024*1024, 1, maxChunk)
	return offset, length, err
}

func pathInt(r *http.Request, key string) (int64, error) {
	n, err := strconv.ParseInt(chiParam(r, key), 10, 64)
	if err != nil {
		return 0, &ValidationError{Detail: []ValidationItem{{Loc: []any{"path", key},
			Msg: "Input should be a valid integer, unable to parse string as an integer", Type: "int_parsing"}}}
	}
	return n, nil
}

func (s *Server) downloadProjectBackup(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
	id, err := pathInt(r, "backup_id")
	if err != nil {
		writeErr(w, err)
		return
	}
	offset, length, err := s.chunkParams(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.projectAccess(r.Context(), name, false)
	if err != nil {
		writeErr(w, err)
		return
	}
	row, err := s.scopedBackup(p, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	serveBackupChunk(w, row, offset, length)
}

type backupIDIn struct {
	ProjectName string `path:"project_name"`
	BackupID    int64  `path:"backup_id"`
	Remote      bool   `query:"remote" doc:"Also delete the copy at the target"`
}

func (s *Server) deleteProjectBackup(ctx context.Context, in *backupIDIn) (*body[deleteBackupOut], error) {
	// Retention is the operator's policy: a guest cannot discard restore points.
	p, err := s.projectAccess(ctx, in.ProjectName, true)
	if err != nil {
		return nil, err
	}
	row, err := s.scopedBackup(p, in.BackupID)
	if err != nil {
		return nil, err
	}
	return s.deleteBackup(row, in.Remote)
}

func backupStagingPath(scope, uploadID string) (string, error) {
	if !uploadIDRE.MatchString(uploadID) {
		return "", Err(http.StatusBadRequest, fmt.Sprintf("Invalid upload_id '%s'", uploadID))
	}
	d := filepath.Join(config.S.DataDir, "backups", "_staging", scope)
	os.MkdirAll(d, 0o755)
	return filepath.Join(d, "up-"+uploadID+".tar"), nil
}

func sweepBackupStaging(scope string) {
	d := filepath.Join(config.S.DataDir, "backups", "_staging", scope)
	entries, _ := os.ReadDir(d)
	for _, e := range entries {
		p := filepath.Join(d, e.Name())
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && time.Since(st.ModTime()) > volumeStagingTTL {
			os.Remove(p)
		}
	}
}

func (s *Server) uploadBackupChunk(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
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
	if _, err := s.requireAdmin(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	if offset < 0 {
		writeErr(w, Err(http.StatusBadRequest, "offset must be >= 0"))
		return
	}
	// The project need not exist: an archive is also uploaded to deploy a new project
	// from it (POST /projects/{name}/deploy-from-backup/prepare with upload_id).
	if err := core.ValidateProjectName(name); err != nil {
		writeErr(w, err)
		return
	}
	path, err := backupStagingPath(name, uploadID)
	if err != nil {
		writeErr(w, err)
		return
	}
	n, err := writeAt(path, offset, r.Body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "received": n})
}

type backupCompleteIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		UploadID  string `json:"upload_id" required:"true"`
		TotalSize *int64 `json:"total_size"`
	}
}

type backupImportOut struct {
	Status  string     `json:"status"`
	Message string     `json:"message"`
	Version int        `json:"version"`
	Project string     `json:"project"`
	Job     *JobStatus `json:"job"`
	WSPath  *string    `json:"ws_path"`
}

func (s *Server) completeBackupUpload(ctx context.Context, in *backupCompleteIn) (*body[backupImportOut], error) {
	p, err := s.projectAccess(ctx, in.ProjectName, true)
	if err != nil {
		return nil, err
	}
	sweepBackupStaging(p.Name)
	path, err := backupStagingPath(p.Name, in.Body.UploadID)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, Err(http.StatusNotFound, "No staged upload for this upload_id")
	}
	fail := func(e error) (*body[backupImportOut], error) {
		os.Remove(path)
		return nil, e
	}
	if in.Body.TotalSize != nil && st.Size() != *in.Body.TotalSize {
		return fail(Err(http.StatusBadRequest, "Staged upload is incomplete (size mismatch)"))
	}
	if !core.IsTarfile(path) {
		return fail(Err(http.StatusBadRequest, "Uploaded data is not a tar archive"))
	}
	manifest, err := core.ReadManifest(path)
	if err != nil {
		return fail(Err(http.StatusBadRequest, err.Error()))
	}
	if scope, _ := manifest["scope"].(string); scope != "project" {
		return fail(Err(http.StatusBadRequest,
			"This is a freeholdy database backup, not a project backup — restore it with scripts/restore_db.sh"))
	}
	if p.DeployMode == "pending" { // the staged upload stays for that call
		return nil, (Err(http.StatusBadRequest, fmt.Sprintf(
			"'%s' has never been deployed — deploy it from the archive instead: POST /projects/%s/deploy-from-backup/prepare with this upload_id",
			p.Name, p.Name)))
	}
	if dm, _ := manifest["deploy_mode"].(string); dm != "" && p.DeployMode != dm {
		return fail(Err(http.StatusBadRequest, fmt.Sprintf(
			"Archive is a %s project but '%s' is %s — import it into a fresh project name instead", dm, p.Name, p.DeployMode)))
	}
	key := core.RestoreJobKey(p)
	if job := jobs.Get(key); job != nil && job.Status() == jobs.Running {
		return fail(Err(http.StatusConflict, fmt.Sprintf(
			"Project '%s' is busy with a %s job — try again when it finishes", p.Name, job.Operation)))
	}
	if err := core.EnsureRestoreSpace(p, st.Size()); err != nil {
		return fail(err)
	}
	version := p.VersionCounter + 1
	if _, err := core.ImportBackup(p.ID, path); err != nil {
		return nil, err
	}
	op := "backup_import"
	wsPath := deployWSPath(p.Name)
	return ok(backupImportOut{Status: "ok",
		Message: fmt.Sprintf("Importing the archive as v%d of '%s' — it will appear as an archived version; roll back to it to activate", version, p.Name),
		Version: version, Project: p.Name,
		Job:    &JobStatus{Status: "running", Operation: &op, Message: "Import launched", Logs: jobs.Logs(key)},
		WSPath: &wsPath})
}

func (s *Server) getProjectBackupConfig(ctx context.Context, in *projectPath) (*body[backupConfigOut], error) {
	p, err := s.projectAccess(ctx, in.ProjectName, true)
	if err != nil {
		return nil, err
	}
	return s.configResponse(p)
}

type setProjectBackupConfigIn struct {
	ProjectName string `path:"project_name"`
	Body        setBackupConfigBody
}

func (s *Server) setProjectBackupConfig(ctx context.Context, in *setProjectBackupConfigIn) (*body[backupConfigOut], error) {
	if err := in.Body.validate(); err != nil {
		return nil, err
	}
	p, err := s.projectAccess(ctx, in.ProjectName, true)
	if err != nil {
		return nil, err
	}
	return s.applyConfig(p, &in.Body)
}

func (s *Server) backupStreamSession(w http.ResponseWriter, r *http.Request) {
	name := chiParam(r, "project_name")
	c, err := ws.Accept(w, r)
	if err != nil {
		return
	}
	if !ws.Authenticate(c, s.DB, name) {
		return
	}
	p, _ := models.GetProject(s.DB, name)
	if p == nil {
		c.Reject(4404, fmt.Sprintf("project '%s' not found", name))
		return
	}
	key := core.CreateJobKey(p.Name)
	if jobs.Get(key) == nil {
		c.Reject(4404, fmt.Sprintf("no backup job for '%s' — start one first", name))
		return
	}
	streamToExit(c, key)
}

// ── system routes ───────────────────────────────────────────────────────────────

type targetsOut struct {
	Targets []backuptargets.Public `json:"targets"`
}

func (s *Server) listBackupTargets(ctx context.Context, _ *struct{}) (*body[targetsOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	list := backuptargets.List()
	if list == nil {
		list = []backuptargets.Public{}
	}
	return ok(targetsOut{list})
}

type targetTestIn struct {
	Name string `path:"name"`
}

type targetTestOut struct {
	Status  string `json:"status"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

func (s *Server) testBackupTarget(ctx context.Context, in *targetTestIn) (*body[targetTestOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	t := backuptargets.Get(in.Name)
	if t == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("No backup target '%s' is declared in the server's .env", in.Name))
	}
	success, msg := t.Check()
	status := "error"
	if success {
		status = "ok"
	}
	return ok(targetTestOut{status, in.Name, msg})
}

func (s *Server) listDatabaseBackups(ctx context.Context, _ *struct{}) (*body[backupsOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return s.backupsResponse(nil)
}

type createDatabaseBackupIn struct {
	Body *createBackupBody `required:"false"`
}

func (s *Server) createDatabaseBackup(ctx context.Context, in *createDatabaseBackupIn) (*body[backupCreateOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return s.launchBackup(nil, in.Body)
}

func (s *Server) downloadDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "backup_id")
	if err != nil {
		writeErr(w, err)
		return
	}
	offset, length, err := s.chunkParams(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := s.requireAdmin(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	row, err := s.scopedBackup(nil, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	serveBackupChunk(w, row, offset, length)
}

type dbBackupIDIn struct {
	BackupID int64 `path:"backup_id"`
	Remote   bool  `query:"remote" doc:"Also delete the copy at the target"`
}

func (s *Server) deleteDatabaseBackup(ctx context.Context, in *dbBackupIDIn) (*body[deleteBackupOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	row, err := s.scopedBackup(nil, in.BackupID)
	if err != nil {
		return nil, err
	}
	return s.deleteBackup(row, in.Remote)
}

func (s *Server) getDatabaseBackupConfig(ctx context.Context, _ *struct{}) (*body[backupConfigOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return s.configResponse(nil)
}

type setDatabaseBackupConfigIn struct {
	Body setBackupConfigBody
}

func (s *Server) setDatabaseBackupConfig(ctx context.Context, in *setDatabaseBackupConfigIn) (*body[backupConfigOut], error) {
	if err := in.Body.validate(); err != nil {
		return nil, err
	}
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	return s.applyConfig(nil, &in.Body)
}

// projectNodeName is the node p runs on, or nil (this server, or the database scope).
func projectNodeName(p *models.Project) *string {
	if p == nil || p.NodeID == nil {
		return nil
	}
	if n, _ := models.GetNodeByID(core.DB, *p.NodeID); n != nil {
		return &n.Name
	}
	return nil
}
