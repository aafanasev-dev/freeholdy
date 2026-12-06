// Package db opens freeholdy's SQLite database and owns its schema.
//
// The file and its schema are the ones the Python server used, unchanged: an existing
// install keeps its data across the switch to Go. The driver is modernc.org/sqlite (pure
// Go), so the binary builds with CGO_ENABLED=0 and needs no libsqlite on the host.
package db

import (
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Path is where the database lives under a data directory.
func Path(dataDir string) string { return filepath.Join(dataDir, "freeholdy.db") }

// Open opens (creating if needed) the database file. One connection is used for writes
// at a time by SQLite itself; busy_timeout makes concurrent writers wait instead of
// failing, which is what SQLAlchemy's default pool effectively gave the Python server.
func Open(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite serializes writers anyway; a single connection avoids SQLITE_BUSY between
	// our own goroutines and keeps transactions simple.
	conn.SetMaxOpenConns(1)
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return conn, nil
}

// SchemaStatement is one CREATE statement of the canonical schema.
type SchemaStatement struct {
	Kind string // "table" | "index"
	Name string
	SQL  string
}

// Schema returns the canonical schema, parents first.
func Schema() []SchemaStatement {
	var out []SchemaStatement
	for _, part := range strings.Split(schemaSQL, "\n;\n") {
		var lines []string
		for _, l := range strings.Split(part, "\n") {
			if strings.HasPrefix(l, "--") {
				continue
			}
			lines = append(lines, l)
		}
		stmt := strings.TrimSpace(strings.Join(lines, "\n"))
		stmt = strings.TrimSuffix(stmt, ";")
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		f := strings.Fields(stmt)
		st := SchemaStatement{SQL: stmt}
		if strings.EqualFold(f[1], "TABLE") {
			st.Kind, st.Name = "table", f[2]
		} else {
			st.Kind, st.Name = "index", f[3]
		}
		out = append(out, st)
	}
	return out
}

// EnsureSchema creates every table and index that does not exist yet and leaves existing
// ones alone — exactly SQLAlchemy's create_all. Schema changes to existing tables are
// Migrate's job, which must run first.
func EnsureSchema(conn *sql.DB) error {
	for _, st := range Schema() {
		var n int
		if err := conn.QueryRow(
			`SELECT count(*) FROM sqlite_master WHERE type = ? AND name = ?`, st.Kind, st.Name,
		).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := conn.Exec(st.SQL); err != nil {
			return fmt.Errorf("create %s %s: %w", st.Kind, st.Name, err)
		}
	}
	return nil
}
