// Package core is freeholdy's orchestration layer: provisioning, blue/green deploys,
// rollbacks, restarts, volumes, backups, the backup scheduler, git deploys, teardown and
// the base-domain move. It is the Go port of the logic the Python server kept in
// app/services/{deploy,volume,backup,backup_scheduler,domain,git}_service.py and in the
// helper functions of app/routers/{projects,compose,plugins}.py.
//
// The HTTP layer (internal/api) calls into it; it never imports the HTTP layer. Failures a
// client should see as a specific status are returned as *apierr.Error, where the Python
// code raised HTTPException.
//
// Database access goes through the package-level DB (the Python SessionLocal). Writes are
// autocommitted row by row; where the Python code relied on a session rollback to undo a
// half-done provision, the functions here restore the previous rows explicitly.
package core

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
)

// DB is the database every background job and service function uses.
var DB *sql.DB

// Init sets the database handle.
func Init(conn *sql.DB) { DB = conn }

// absProjectDir is the project's directory as an absolute path.
func absProjectDir(name string) string {
	p, err := filepath.Abs(compose.ProjectDir(name))
	if err != nil {
		return compose.ProjectDir(name)
	}
	return p
}

// AbsProjectDir is exported for the HTTP layer (exec sockets run in it).
func AbsProjectDir(name string) string { return absProjectDir(name) }

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// appendLog appends one line to a job log (adding the newline when missing).
func appendLog(path, msg string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	f.WriteString(msg)
}

func logf(log func(string), format string, a ...any) { log(fmt.Sprintf(format, a...)) }

func deref(s *string) string { return models.Deref(s) }

func intPtr(n int) *int { return &n }

func strPtr(s string) *string { return &s }

// copyTree copies src to dst like shutil.copytree(symlinks=True), optionally skipping
// every entry named ".git" at any depth (ignore_patterns(".git")).
func copyTree(src, dst string, skipGit bool) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		os.Remove(dst)
		return os.Symlink(target, dst)
	}
	if st.IsDir() {
		if err := os.MkdirAll(dst, st.Mode().Perm()|0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if skipGit && e.Name() == ".git" {
				continue
			}
			if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), skipGit); err != nil {
				return err
			}
		}
		os.Chmod(dst, st.Mode().Perm())
		os.Chtimes(dst, st.ModTime(), st.ModTime())
		return nil
	}
	return copyFile(src, dst, st.Mode().Perm())
}

func copyFile(src, dst string, perm os.FileMode) error {
	data, err := os.Open(src)
	if err != nil {
		return err
	}
	defer data.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := out.ReadFrom(data); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if st, err := os.Stat(src); err == nil {
		os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	return nil
}
