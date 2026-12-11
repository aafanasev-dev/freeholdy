package api

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/aafanasev-dev/freeholdy/internal/core"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
)

// Deploy from backup (admin only): a project archive — one of any backup set, or one
// uploaded through POST /projects/{name}/backups/upload/chunk, which accepts a name that
// does not exist yet — becomes a new project under {project_name}. prepare stages it and
// proposes the env files rewritten for the new name; the deploy call creates the project
// with the reviewed env and streams the restore over WS /projects/{name}/deploy.

func (s *Server) registerRestoreProject() {
	p := "/projects/{project_name}/deploy-from-backup"
	reg(s, http.MethodPost, p+"/prepare", "prepare_deploy_from_backup_projects__project_name__deploy_from_backup_prepare_post",
		"Stage a backup archive to become a new project — review the env it proposes", backupsTag, s.prepareDeployFromBackup)
	reg(s, http.MethodPost, p, "deploy_from_backup_projects__project_name__deploy_from_backup_post",
		"Create the prepared project from its backup — stream WS /projects/{name}/deploy", backupsTag, s.deployFromBackup)
}

type prepareFromBackupIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		BackupID *int64  `json:"backup_id,omitempty" doc:"An archive of any backup set (GET /backup-sets/{id})"`
		UploadID *string `json:"upload_id,omitempty" doc:"An archive uploaded with POST /projects/{name}/backups/upload/chunk"`
		Node     *string `json:"node,omitempty" doc:"Run the new project on this node"`
	}
}

func (s *Server) prepareDeployFromBackup(ctx context.Context, in *prepareFromBackupIn) (*body[core.RestorePlan], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	b := in.Body
	if (b.BackupID == nil) == (b.UploadID == nil) {
		return nil, Err(http.StatusBadRequest, "Give exactly one of backup_id and upload_id")
	}
	src := core.RestoreSource{BackupID: b.BackupID}
	if b.UploadID != nil {
		path, err := backupStagingPath(in.ProjectName, *b.UploadID)
		if err != nil {
			return nil, err
		}
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return nil, Err(http.StatusNotFound, "No staged upload for this upload_id")
		}
		src.UploadPath = path
	}
	node := ""
	if b.Node != nil {
		node = *b.Node
	}
	plan, err := core.PrepareFromBackup(in.ProjectName, src, node)
	if err != nil {
		if src.UploadPath != "" {
			os.Remove(src.UploadPath)
		}
		return nil, err
	}
	return ok(*plan)
}

type deployFromBackupIn struct {
	ProjectName string `path:"project_name"`
	Body        struct {
		RestoreID         string            `json:"restore_id" required:"true"`
		Env               map[string]string `json:"env,omitempty" doc:"Reviewed env files, scope → dotenv text ('' = the project-level file); an absent scope takes the proposal"`
		PluginEnv         *string           `json:"plugin_env,omitempty" doc:"The reviewed project .env interpolation file"`
		DeleteDeadProject bool              `json:"delete_dead_project,omitempty" doc:"Delete the archive's own project, which is on a node that is not connected (its backups are kept)"`
	}
}

type deployFromBackupOut struct {
	Status  string     `json:"status"`
	Message string     `json:"message"`
	Project string     `json:"project"`
	Job     *JobStatus `json:"job"`
	WSPath  *string    `json:"ws_path"`
}

func (s *Server) deployFromBackup(ctx context.Context, in *deployFromBackupIn) (*body[deployFromBackupOut], error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return nil, err
	}
	b := in.Body
	p, key, err := core.DeployFromBackup(in.ProjectName, core.DeployRequest{RestoreID: b.RestoreID, Env: b.Env,
		PluginEnv: b.PluginEnv, DeleteDeadProject: b.DeleteDeadProject})
	if err != nil {
		return nil, err
	}
	op := "backup_deploy"
	wsPath := deployWSPath(p.Name)
	return ok(deployFromBackupOut{Status: "ok", Project: p.Name,
		Message: fmt.Sprintf("Deploying '%s' from backup — stream %s", p.Name, wsPath),
		Job:     &JobStatus{Status: "running", Operation: &op, Message: "Deploy from backup launched", Logs: jobs.Logs(key)},
		WSPath:  &wsPath})
}
