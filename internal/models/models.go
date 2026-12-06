// Package models holds the row types of freeholdy's SQLite schema and the queries over
// them. It replaces app/models/orm.py: plain database/sql, with the ORM's cascades
// written out as explicit deletes where a parent row is removed.
package models

import (
	"context"
	"database/sql"
)

// Querier is satisfied by *sql.DB and *sql.Tx, so every query works inside or outside a
// transaction.
type Querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// InTx runs fn in a transaction, committing on success and rolling back on error.
func InTx(ctx context.Context, conn *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ProjectIDByName returns a project's id, or 0 when there is none.
func ProjectIDByName(q Querier, name string) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT id FROM projects WHERE name = ?`, name).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}
