package models

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

func scopeWhere(projectID *int64) (string, []any) {
	if projectID == nil {
		return `project_id IS NULL`, nil
	}
	return `project_id = ?`, []any{*projectID}
}

// Backup set kinds.
const (
	SetProject  = "project"
	SetDatabase = "database"
)

// CopyMain is the location of an archive copy on this server's own disk.
const CopyMain = "main"

// BackupSet is a row of `backup_sets`: the archives of one project (or of the freeholdy
// database). It outlives its project: deleting the project keeps the set (ProjectID nil,
// OrphanedAt set) unless the backups are deleted too.
type BackupSet struct {
	ID         int64
	Name       string // the project's name when the set was made (the database: "_system")
	Kind       string // project | database
	DeployMode *string
	Plugin     *string
	NodeID     *int64
	ProjectID  *int64
	OrphanedAt db.Time
	CreatedAt  db.Time
}

const setCols = `id, name, kind, deploy_mode, plugin, node_id, project_id, orphaned_at, created_at`

func scanSet(row interface{ Scan(...any) error }) (*BackupSet, error) {
	var s BackupSet
	if err := row.Scan(&s.ID, &s.Name, &s.Kind, &s.DeployMode, &s.Plugin, &s.NodeID, &s.ProjectID,
		&s.OrphanedAt, &s.CreatedAt); err != nil {
		return nil, err
	}
	return &s, nil
}

func oneSet(q Querier, where string, args ...any) (*BackupSet, error) {
	s, err := scanSet(q.QueryRow(`SELECT `+setCols+` FROM backup_sets WHERE `+where+` ORDER BY id LIMIT 1`, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

// FindScopeSet is a live project's set (projectID nil = the database set), or nil.
func FindScopeSet(q Querier, projectID *int64) (*BackupSet, error) {
	if projectID == nil {
		return oneSet(q, `kind = ?`, SetDatabase)
	}
	return oneSet(q, `project_id = ?`, *projectID)
}

// GetBackupSet loads a set by id, or nil.
func GetBackupSet(q Querier, id int64) (*BackupSet, error) {
	return oneSet(q, `id = ?`, id)
}

// ListBackupSets is every set, oldest first.
func ListBackupSets(q Querier) ([]*BackupSet, error) {
	rows, err := q.Query(`SELECT ` + setCols + ` FROM backup_sets ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BackupSet
	for rows.Next() {
		s, err := scanSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s *BackupSet) values() []any {
	return []any{s.Name, s.Kind, s.DeployMode, s.Plugin, s.NodeID, s.ProjectID, s.OrphanedAt, s.CreatedAt}
}

// Insert adds the row and sets s.ID.
func (s *BackupSet) Insert(q Querier) error {
	if !s.CreatedAt.Valid() {
		s.CreatedAt = db.Now()
	}
	if s.Kind == "" {
		s.Kind = SetProject
	}
	res, err := q.Exec(`INSERT INTO backup_sets (name, kind, deploy_mode, plugin, node_id, project_id, orphaned_at,
		created_at) VALUES (?,?,?,?,?,?,?,?)`, s.values()...)
	if err != nil {
		return err
	}
	s.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (s *BackupSet) Save(q Querier) error {
	_, err := q.Exec(`UPDATE backup_sets SET name=?, kind=?, deploy_mode=?, plugin=?, node_id=?, project_id=?,
		orphaned_at=?, created_at=? WHERE id=?`, append(s.values(), s.ID)...)
	return err
}

// DeleteBackupSet removes a set with its backups and their copies' rows.
func DeleteBackupSet(q Querier, id int64) error {
	for _, stmt := range []string{
		`DELETE FROM backup_copies WHERE backup_id IN (SELECT id FROM backups WHERE set_id = ?)`,
		`DELETE FROM backups WHERE set_id = ?`,
		`DELETE FROM backup_sets WHERE id = ?`,
	} {
		if _, err := q.Exec(stmt, id); err != nil {
			return err
		}
	}
	return nil
}

// detachProjectSets runs as part of a project delete: a set that holds backups is
// orphaned (kept, project_id cleared), an empty one goes.
func detachProjectSets(q Querier, projectID int64) error {
	for _, stmt := range []string{
		`DELETE FROM backup_sets WHERE project_id = ? AND NOT EXISTS (SELECT 1 FROM backups b WHERE b.set_id = backup_sets.id)`,
		`UPDATE backups SET project_id = NULL WHERE project_id = ?`,
	} {
		if _, err := q.Exec(stmt, projectID); err != nil {
			return err
		}
	}
	_, err := q.Exec(`UPDATE backup_sets SET project_id = NULL, orphaned_at = ? WHERE project_id = ?`, db.Now(), projectID)
	return err
}

// BackupCopy is a row of `backup_copies`: where one archive's bytes are.
type BackupCopy struct {
	ID        int64
	BackupID  int64
	Location  string // main | node:<name> | a .env target
	Status    string // pending | ok | error | pruned | postponed
	Path      *string
	SHA256    *string
	Message   string
	Attempts  int
	NextTryAt db.Time
	CreatedAt db.Time
}

const copyCols = `id, backup_id, location, status, path, sha256, message, attempts, next_try_at, created_at`

func scanCopy(row interface{ Scan(...any) error }) (*BackupCopy, error) {
	var c BackupCopy
	var msg sql.NullString
	if err := row.Scan(&c.ID, &c.BackupID, &c.Location, &c.Status, &c.Path, &c.SHA256, &msg, &c.Attempts,
		&c.NextTryAt, &c.CreatedAt); err != nil {
		return nil, err
	}
	c.Message = msg.String
	return &c, nil
}

// LoadCopies fills each backup's Copies (main first, then by id).
func LoadCopies(q Querier, backups ...*Backup) error {
	if len(backups) == 0 {
		return nil
	}
	byID := map[int64]*Backup{}
	ids := make([]any, 0, len(backups))
	for _, b := range backups {
		b.Copies = nil
		byID[b.ID] = b
		ids = append(ids, b.ID)
	}
	rows, err := q.Query(`SELECT `+copyCols+` FROM backup_copies WHERE backup_id IN (?`+
		strings.Repeat(",?", len(ids)-1)+`) ORDER BY location != 'main', id`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanCopy(rows)
		if err != nil {
			return err
		}
		if b := byID[c.BackupID]; b != nil {
			b.Copies = append(b.Copies, c)
		}
	}
	return rows.Err()
}

// CopiesAt is every copy at location, oldest archive first.
func CopiesAt(q Querier, setID int64, location string) ([]*BackupCopy, error) {
	rows, err := q.Query(`SELECT c.`+strings.ReplaceAll(copyCols, ", ", ", c.")+` FROM backup_copies c
		JOIN backups b ON b.id = c.backup_id WHERE b.set_id = ? AND c.location = ?
		ORDER BY b.created_at, b.id`, setID, location)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BackupCopy
	for rows.Next() {
		c, err := scanCopy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// OnlyCopiesAt counts the archives whose every usable copy is at location.
func OnlyCopiesAt(q Querier, location string) (int, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM backups b WHERE EXISTS (SELECT 1 FROM backup_copies c
		WHERE c.backup_id = b.id AND c.location = ? AND c.status = 'ok') AND NOT EXISTS (SELECT 1 FROM backup_copies c
		WHERE c.backup_id = b.id AND c.location != ? AND c.status = 'ok')`, location, location).Scan(&n)
	return n, err
}

func (c *BackupCopy) values() []any {
	return []any{c.BackupID, c.Location, c.Status, c.Path, c.SHA256, c.Message, c.Attempts, c.NextTryAt, c.CreatedAt}
}

// Insert adds the row and sets c.ID.
func (c *BackupCopy) Insert(q Querier) error {
	if !c.CreatedAt.Valid() {
		c.CreatedAt = db.Now()
	}
	if c.Status == "" {
		c.Status = "pending"
	}
	res, err := q.Exec(`INSERT INTO backup_copies (backup_id, location, status, path, sha256, message, attempts,
		next_try_at, created_at) VALUES (?,?,?,?,?,?,?,?,?)`, c.values()...)
	if err != nil {
		return err
	}
	c.ID, err = res.LastInsertId()
	return err
}

// Save writes every column back.
func (c *BackupCopy) Save(q Querier) error {
	_, err := q.Exec(`UPDATE backup_copies SET backup_id=?, location=?, status=?, path=?, sha256=?, message=?,
		attempts=?, next_try_at=?, created_at=? WHERE id=?`, append(c.values(), c.ID)...)
	return err
}

// DeleteCopy removes one copy row.
func DeleteCopy(q Querier, id int64) error {
	_, err := q.Exec(`DELETE FROM backup_copies WHERE id = ?`, id)
	return err
}

// CountCopies is how many copies (any status but pruned/error) an archive still has.
func CountCopies(q Querier, backupID int64) (int, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM backup_copies WHERE backup_id = ? AND status IN ('ok', 'pending', 'postponed')`,
		backupID).Scan(&n)
	return n, err
}
