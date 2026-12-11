package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// Backup sets: every scope's archives as one unit that outlives its project. A deleted
// project's backups stay as an orphaned set (project null, orphaned_at set) until an admin
// deletes them here. All routes are admin-only: a set may belong to no project any more,
// so no guest scope can reach it.

func (s *Server) registerBackupSets() {
	reg(s, http.MethodGet, "/backup-sets", "list_backup_sets_backup_sets_get",
		"Every backup set, the orphaned sets of deleted projects included", backupsTag, s.listBackupSets)
	reg(s, http.MethodGet, "/backup-sets/{set_id}", "get_backup_set_backup_sets__set_id__get",
		"One backup set with its archives", backupsTag, s.getBackupSet)
	reg(s, http.MethodDelete, "/backup-sets/{set_id}", "delete_backup_set_backup_sets__set_id__delete",
		"Delete a backup set: its archives here and every remote copy", backupsTag, s.deleteBackupSet)
	s.raw(http.MethodGet, "/backup-sets/{set_id}/backups/{backup_id}/download",
		"download_set_backup_backup_sets__set_id__backups__backup_id__download_get",
		"Fetch one piece of an archive of a backup set", backupsTag, s.downloadSetBackup)
	reg(s, http.MethodDelete, "/backup-sets/{set_id}/backups/{backup_id}",
		"delete_set_backup_backup_sets__set_id__backups__backup_id__delete",
		"Delete one archive of a backup set (and optionally its remote copies)", backupsTag, s.deleteSetBackup)
}

type backupSetInfo struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name" doc:"The project's name when the set was made"`
	Kind       string   `json:"kind" doc:"project | database"`
	DeployMode *string  `json:"deploy_mode"`
	Node       *string  `json:"node" doc:"The machine the project ran on (null = the main server)"`
	Project    *string  `json:"project" doc:"The live project; null once it was deleted"`
	Orphaned   bool     `json:"orphaned"`
	OrphanedAt *db.Time `json:"orphaned_at"`
	CreatedAt  *db.Time `json:"created_at"`
	Count      int      `json:"count" doc:"Archives with status ok"`
	TotalBytes int64    `json:"total_bytes" doc:"What this server's disk holds"`
	LastAt     *db.Time `json:"last_at"`
	Locations  []string `json:"locations" doc:"Every place holding an ok copy of some archive"`
}

type backupSetsOut struct {
	Sets []backupSetInfo `json:"sets"`
}

type backupSetOut struct {
	Set     backupSetInfo `json:"set"`
	Backups []backupInfo  `json:"backups"`
}

func optTime(t db.Time) *db.Time {
	if !t.Valid() {
		return nil
	}
	return &t
}

// setInfo summarizes a set; rows are its backups (with copies), newest first.
func (s *Server) setInfo(set *models.BackupSet, rows []*models.Backup) backupSetInfo {
	out := backupSetInfo{ID: set.ID, Name: set.Name, Kind: set.Kind, DeployMode: set.DeployMode,
		Orphaned: set.Kind == models.SetProject && set.ProjectID == nil, OrphanedAt: optTime(set.OrphanedAt),
		CreatedAt: optTime(set.CreatedAt), Locations: []string{}}
	if set.NodeID != nil {
		if n, _ := models.GetNodeByID(s.DB, *set.NodeID); n != nil {
			out.Node = &n.Name
		}
	}
	if set.ProjectID != nil {
		if p, _ := models.GetProjectByID(s.DB, *set.ProjectID); p != nil {
			out.Project = &p.Name
		}
	}
	seen := map[string]bool{}
	for _, b := range rows {
		if b.Status != "ok" {
			continue
		}
		out.Count++
		if out.LastAt == nil {
			out.LastAt = optTime(b.CreatedAt)
		}
		if b.SizeBytes != nil && b.LocalPresent() {
			out.TotalBytes += *b.SizeBytes
		}
		for _, c := range b.Copies {
			if c.Status == "ok" && !seen[c.Location] {
				seen[c.Location] = true
				out.Locations = append(out.Locations, c.Location)
			}
		}
	}
	return out
}

func (s *Server) listBackupSets(ctx context.Context, _ *struct{}) (*body[backupSetsOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	sets, err := models.ListBackupSets(s.DB)
	if err != nil {
		return nil, err
	}
	out := backupSetsOut{Sets: []backupSetInfo{}}
	for _, set := range sets {
		rows, err := models.ListBackups(s.DB, set.ID)
		if err != nil {
			return nil, err
		}
		out.Sets = append(out.Sets, s.setInfo(set, rows))
	}
	return ok(out)
}

type setIDIn struct {
	SetID int64 `path:"set_id"`
}

func (s *Server) adminSet(ctx context.Context, id int64) (*models.BackupSet, error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	set, err := models.GetBackupSet(s.DB, id)
	if err != nil {
		return nil, err
	}
	if set == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Backup set %d not found", id))
	}
	return set, nil
}

func (s *Server) getBackupSet(ctx context.Context, in *setIDIn) (*body[backupSetOut], error) {
	set, err := s.adminSet(ctx, in.SetID)
	if err != nil {
		return nil, err
	}
	rows, err := models.ListBackups(s.DB, set.ID)
	if err != nil {
		return nil, err
	}
	out := backupSetOut{Set: s.setInfo(set, rows), Backups: []backupInfo{}}
	for _, r := range rows {
		out.Backups = append(out.Backups, s.backupInfo(r))
	}
	return ok(out)
}

func (s *Server) deleteBackupSet(ctx context.Context, in *setIDIn) (*body[deleteBackupOut], error) {
	set, err := s.adminSet(ctx, in.SetID)
	if err != nil {
		return nil, err
	}
	if set.Kind == models.SetDatabase {
		return nil, Err(http.StatusBadRequest,
			"The freeholdy database's backup set cannot be deleted — delete single archives instead")
	}
	if set.ProjectID != nil && core.IsBusy(core.CreateJobKey(set.Name)) {
		return nil, Err(http.StatusConflict, fmt.Sprintf("A backup of '%s' is running — try again when it is done", set.Name))
	}
	details, err := core.DeleteSet(set)
	if err != nil {
		return nil, err
	}
	return ok(deleteBackupOut{"ok", details})
}

type setBackupIn struct {
	SetID    int64 `path:"set_id"`
	BackupID int64 `path:"backup_id"`
	Remote   bool  `query:"remote" doc:"Also delete the copies away from this server"`
}

func (s *Server) setBackup(ctx context.Context, setID, backupID int64) (*models.Backup, error) {
	set, err := s.adminSet(ctx, setID)
	if err != nil {
		return nil, err
	}
	row, err := models.GetBackup(s.DB, set.ID, backupID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, Err(http.StatusNotFound, fmt.Sprintf("Backup %d not found in backup set %d", backupID, set.ID))
	}
	return row, nil
}

func (s *Server) deleteSetBackup(ctx context.Context, in *setBackupIn) (*body[deleteBackupOut], error) {
	row, err := s.setBackup(ctx, in.SetID, in.BackupID)
	if err != nil {
		return nil, err
	}
	return s.deleteBackup(row, in.Remote)
}

func (s *Server) downloadSetBackup(w http.ResponseWriter, r *http.Request) {
	setID, err := pathInt(r, "set_id")
	if err != nil {
		writeErr(w, err)
		return
	}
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
	row, err := s.setBackup(r.Context(), setID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	serveBackupChunk(w, row, offset, length)
}
