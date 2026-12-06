package models

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sort"

	"github.com/aafanasev-dev/freeholdy/internal/db"
)

// Token roles.
const (
	RoleAdmin = "admin"
	RoleGuest = "guest"
	// RoleNode may only register a FreeholdyNode (POST /nodes/register); every other
	// route refuses it.
	RoleNode = "node"
)

// Token is a row of `tokens`. The plaintext never touches the database: only its
// SHA-256 hex digest (HashToken) is stored.
type Token struct {
	ID        int64
	Name      string
	TokenHash string
	CreatedAt db.Time
	Active    bool
	Role      string
	// Projects are the names of the projects a guest token may act on, sorted. Filled by
	// the loaders below; empty for admin tokens.
	Projects []string
}

// IsAdmin is true for an admin token. A nil token (DEBUG mode, auth disabled) counts as
// admin too, as in app/auth.py.
func (t *Token) IsAdmin() bool { return t == nil || t.Role == RoleAdmin }

// HashToken is app/auth.py's hash_token.
func HashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// NewTokenSecret is Python's secrets.token_urlsafe(32): 32 random bytes, base64url, no
// padding (43 characters).
func NewTokenSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

const tokenCols = `id, name, token_hash, created_at, active, role`

func scanToken(row interface{ Scan(...any) error }) (*Token, error) {
	var t Token
	var active sql.NullBool
	if err := row.Scan(&t.ID, &t.Name, &t.TokenHash, &t.CreatedAt, &active, &t.Role); err != nil {
		return nil, err
	}
	t.Active = active.Valid && active.Bool
	return &t, nil
}

func loadTokenProjects(q Querier, t *Token) error {
	rows, err := q.Query(`SELECT p.name FROM token_projects tp JOIN projects p ON p.id = tp.project_id
		WHERE tp.token_id = ? ORDER BY p.name`, t.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	t.Projects = []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		t.Projects = append(t.Projects, n)
	}
	return rows.Err()
}

// FindActiveToken resolves a plaintext bearer token to its active row, or nil.
func FindActiveToken(q Querier, plain string) (*Token, error) {
	t, err := scanToken(q.QueryRow(`SELECT `+tokenCols+` FROM tokens WHERE token_hash = ? AND active = 1`,
		HashToken(plain)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, loadTokenProjects(q, t)
}

// GetToken loads one token by id, or nil.
func GetToken(q Querier, id int64) (*Token, error) {
	t, err := scanToken(q.QueryRow(`SELECT `+tokenCols+` FROM tokens WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, loadTokenProjects(q, t)
}

// ListTokens returns every token, oldest first.
func ListTokens(q Querier) ([]*Token, error) {
	rows, err := q.Query(`SELECT ` + tokenCols + ` FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []*Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, t := range out {
		if err := loadTokenProjects(q, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CreateToken inserts a token row with its project bindings and returns its id.
func CreateToken(q Querier, name, hash, role string, projectIDs []int64) (int64, error) {
	res, err := q.Exec(`INSERT INTO tokens (name, token_hash, created_at, active, role) VALUES (?, ?, ?, 1, ?)`,
		name, hash, db.Now(), role)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, SetTokenProjects(q, id, projectIDs)
}

// SetTokenProjects replaces a token's project bindings.
func SetTokenProjects(q Querier, tokenID int64, projectIDs []int64) error {
	if _, err := q.Exec(`DELETE FROM token_projects WHERE token_id = ?`, tokenID); err != nil {
		return err
	}
	ids := append([]int64(nil), projectIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, pid := range ids {
		if _, err := q.Exec(`INSERT OR IGNORE INTO token_projects (token_id, project_id) VALUES (?, ?)`,
			tokenID, pid); err != nil {
			return err
		}
	}
	return nil
}

// RevokeToken soft-deletes a token (active = false).
func RevokeToken(q Querier, id int64) error {
	_, err := q.Exec(`UPDATE tokens SET active = 0 WHERE id = ?`, id)
	return err
}
